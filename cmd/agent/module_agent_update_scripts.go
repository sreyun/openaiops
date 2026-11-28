package main

import (
	"fmt"
	"strings"

	"aiops-monitor/shared"
)

// Self-update restart helpers, as plain string builders.
//
// These scripts are the most failure-prone part of the whole product: they run
// while the agent that could report an error is being torn down, on hosts the
// CI never touches. Keeping them in a build-tag-free file (instead of next to
// their GOOS-specific launchers) means `go test ./cmd/agent` exercises the
// Windows helper and the macOS helper from a Linux CI runner — see
// module_agent_update_scripts_test.go.

// cgroupEscapeSh moves the helper out of the agent's own systemd cgroup.
//
// 为什么必须逃出 cgroup：`systemctl stop|restart aiops-agent` 会终止**整个 unit
// cgroup** 里的进程。升级助手是 Agent 派生的子进程，天然落在同一个 cgroup 里
// （Setsid 只脱离会话，管不了 cgroup），于是它一执行 stop 就把自己也一并杀掉——
// stop 之后的 enable/start 再也没机会跑，主机就永久停在"服务已停止"状态。
// 这正是批量自动升级把整个机群打离线的原因，务必保留这段逃逸。
const cgroupEscapeSh = `
escape_cgroup() {
  [ "$(id -u)" -eq 0 ] || return 0
  # cgroup v2 (unified): 根 cgroup 豁免 no-internal-processes 规则，可直接迁入。
  if [ -w /sys/fs/cgroup/cgroup.procs ]; then
    echo $$ > /sys/fs/cgroup/cgroup.procs 2>/dev/null && return 0
  fi
  # cgroup v1: systemd 控制器所在层级。
  for c in /sys/fs/cgroup/systemd /sys/fs/cgroup/name=systemd; do
    if [ -w "$c/cgroup.procs" ]; then
      echo $$ > "$c/cgroup.procs" 2>/dev/null && return 0
    fi
  done
  return 1
}
escape_cgroup || true
`

// agentUpdateLogSh appends helper progress to a file that survives the swap, so
// "升级后失联" can be diagnosed on the box even though the agent is gone.
const agentUpdateLogSh = `
LOG=/var/log/aiops-agent-update.log
( : >> "$LOG" ) 2>/dev/null || LOG=/tmp/aiops-agent-update.log
ulog() { echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*" >> "$LOG" 2>/dev/null || true; }
`

// agentProcAliveSh defines agent_proc_alive(): true only for a *daemon* agent
// process.
//
// 关键：远程桌面 worker 是同一个二进制、同一个进程名（`--desktop-worker`），跑在
// 独立会话里。`systemctl restart` / `launchctl kickstart -k` 直接 SIGKILL 守护
// 进程，它的清理逻辑（stopWorker）根本来不及跑，于是 worker 会残留。裸 `pgrep -x
// aiops-agent` 会把这个残留当成"agent 活着"，让看门狗误判升级成功并跳过回滚——
// 新二进制起不来的机器就这样静默变砖。必须按命令行把 worker 排除掉。
//
// 第二关：网关机可以同时装着 aiops-agent 与 aiops-relay（两个 unit、同一个
// 进程名 `aiops-agent`）。升级其中一个时，另一个仍在跑——若把兄弟进程当成
// "换版成功"，看门狗会跳过回滚，被换的那个 unit 就永久停在失败状态（中继挂了
// 则整网内网 Agent 全 502）。该 unit 确实由 systemd 管理时，要求进程落在它的
// cgroup 里；没有 systemd（OpenRC / 容器 / nohup 兜底）时 cgroup 里根本没有
// <unit>.service，原来照样过滤会把健康的新进程判死、每次升级都被回滚——这时改为
// 按可执行文件路径匹配（/proc/<pid>/exe 解析到 $EXE）。
const agentProcAliveSh = `
agent_unit_managed() {
  [ -n "${UNIT:-}" ] && [ -d /run/systemd/system ] && systemctl cat "$UNIT" >/dev/null 2>&1
}
agent_exe_is() {
  # $1 = pid; true when the process runs $EXE (also while the old inode is deleted).
  [ -n "${EXE:-}" ] || return 0
  [ -e "/proc/$1/exe" ] || return 0
  _pe=$(readlink "/proc/$1/exe" 2>/dev/null)
  _pe=${_pe% (deleted)}
  _want=$(readlink -f "$EXE" 2>/dev/null || echo "$EXE")
  [ "$_pe" = "$_want" ] || [ "$_pe" = "$EXE" ]
}
agent_proc_alive() {
  _cg=0
  agent_unit_managed && _cg=1
  for p in $(pgrep -x aiops-agent 2>/dev/null) $(pgrep -f '[/]aiops-agent( |$)' 2>/dev/null); do
    case "$(ps -o args= -p "$p" 2>/dev/null)" in
      *--desktop-worker*) continue ;;
      "") continue ;;
    esac
    if [ "$_cg" -eq 1 ] && [ -r "/proc/$p/cgroup" ]; then
      grep -q "[/-]${UNIT}\.service" "/proc/$p/cgroup" 2>/dev/null || continue
    else
      agent_exe_is "$p" || continue
    fi
    return 0
  done
  return 1
}
# Stop only the daemon(s) running $EXE: a gateway may also run aiops-relay from
# another install dir under the same process name.
kill_agent_exe() {
  for p in $(pgrep -x aiops-agent 2>/dev/null) $(pgrep -f '[/]aiops-agent( |$)' 2>/dev/null); do
    case "$(ps -o args= -p "$p" 2>/dev/null)" in
      *--desktop-worker*) continue ;;
    esac
    if [ -e "/proc/$p/exe" ]; then
      agent_exe_is "$p" || continue
    fi
    kill "$p" 2>/dev/null || true
  done
}
`

// darwinAgentLabelsSh lists every launchd label the agent can be installed
// under: --install-service writes com.aiops.monitor.agent, while the one-click
// install.sh writes com.aiops.agent (root LaunchDaemon or per-user LaunchAgent).
const darwinAgentLabelsSh = `
UIDN=$(id -u)
AGENT_LABELS="system/com.aiops.monitor.agent system/com.aiops.agent gui/$UIDN/com.aiops.agent gui/$UIDN/com.aiops.monitor.agent"
`

// buildLinuxAgentRestartScript returns the detached helper that unlocks the
// systemd unit, restarts it, and rolls back to .bak if the agent stays down.
func buildLinuxAgentRestartScript(exe, dir, cfgPath, unit string) string {
	return fmt.Sprintf(`%s%s%s
sleep 2
EXE=%s
DIR=%s
CFG=%s
UNIT=%s
BAK="$EXE.bak"
RESTARTED=0

# Run a command in the host mount namespace when possible (escape ProtectSystem).
host_run() {
  if [ "$(id -u)" -eq 0 ] && command -v nsenter >/dev/null 2>&1 && [ -e /proc/1/ns/mnt ]; then
    nsenter -t 1 -m -u -i -n -- "$@"
  else
    "$@"
  fi
}

# Shared body: unlock units (must execute inside host mount ns).
# 只改写单元文件，绝不 stop —— stop 会连助手一起杀掉（见 cgroupEscapeSh 注释）。
# 必须包含 aiops-relay：网关 unit 同样可能带着 ProtectSystem，漏解锁则 rename/
# restart 在只读挂载里失败，而下面的兄弟 unit 探测又会把失败掩盖成"成功"。
UNLOCK_SH='for u in aiops-agent aiops-monitor-agent aiops-relay; do
  for base in /etc/systemd/system /run/systemd/system /lib/systemd/system /usr/lib/systemd/system; do
    rm -rf "$base/${u}.service.d" 2>/dev/null || true
  done
  f="/etc/systemd/system/${u}.service"
  [ -f "$f" ] || continue
  sed -i \
    -e "s/^User=.*/User=root/" \
    -e "s/^Group=.*/Group=root/" \
    -e "s/^ProtectHome=.*/ProtectHome=false/" \
    -e "s/^ProtectSystem=.*/ProtectSystem=false/" \
    -e "s/^PrivateTmp=.*/PrivateTmp=false/" \
    -e "s/^NoNewPrivileges=.*/NoNewPrivileges=false/" \
    -e "s|^Environment=HOME=.*|Environment=HOME=/root|" \
    -e "s|^Environment=USER=.*|Environment=USER=root|" \
    -e "s|^Environment=LOGNAME=.*|Environment=LOGNAME=root|" \
    -e "s/^KillMode=.*/KillMode=process/" \
    -e "/^CapabilityBoundingSet=/d" \
    -e "/^ReadWritePaths=/d" \
    -e "/^ReadOnlyPaths=/d" \
    -e "/^InaccessiblePaths=/d" \
    -e "/^TemporaryFileSystem=/d" \
    "$f" 2>/dev/null || true
  grep -q "^User=root" "$f" 2>/dev/null || echo "User=root" >> "$f"
  grep -q "^ProtectHome=false" "$f" 2>/dev/null || echo "ProtectHome=false" >> "$f"
  grep -q "^ProtectSystem=false" "$f" 2>/dev/null || echo "ProtectSystem=false" >> "$f"
  grep -q "^PrivateTmp=false" "$f" 2>/dev/null || echo "PrivateTmp=false" >> "$f"
  grep -q "^NoNewPrivileges=false" "$f" 2>/dev/null || echo "NoNewPrivileges=false" >> "$f"
  grep -q "^KillMode=process" "$f" 2>/dev/null || echo "KillMode=process" >> "$f"
done
systemctl daemon-reload 2>/dev/null || true'

unit_file_exists() {
  for base in /etc/systemd/system /run/systemd/system /lib/systemd/system /usr/lib/systemd/system; do
    for u in "$UNIT" aiops-agent aiops-monitor-agent aiops-relay; do
      [ -f "$base/${u}.service" ] && return 0
    done
  done
  return 1
}

# 只认我们正在换版的那个 unit。aiops-agent 与 aiops-relay 常共机，把兄弟
# unit 的 is-active 当成成功会跳过回滚，被换的服务永久停死。
agent_alive() {
  if [ -n "$UNIT" ] && systemctl is-active --quiet "$UNIT" 2>/dev/null; then
    return 0
  fi
  agent_proc_alive
}

# Wait until the agent is back AND stays up (a crash-looping binary must not
# count as success — Restart=always would otherwise mask a broken upgrade).
wait_alive() {
  waited=0
  while [ "$waited" -lt 60 ]; do
    if agent_alive; then
      sleep 8
      agent_alive && return 0
    fi
    sleep 3
    waited=$((waited + 3))
  done
  return 1
}

# 只 restart 目标 unit。以前的回落链（relay 失败 → restart aiops-agent）会在
# 双 unit 主机上把"兄弟起来了"当成换版成功，网关死透却 exit 0。
start_units() {
  systemctl daemon-reload 2>/dev/null || true
  if [ -z "$UNIT" ]; then
    return 1
  fi
  systemctl restart "$UNIT" 2>/dev/null
}

ulog "update helper start: exe=$EXE unit=$UNIT cfg=$CFG"

if command -v systemctl >/dev/null 2>&1; then
  # 1) Unlock the existing unit in the host ns (no stop, no reinstall).
  if [ "$(id -u)" -eq 0 ]; then
    host_run sh -c "$UNLOCK_SH"
  elif command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then
    sudo -n nsenter -t 1 -m -- sh -c "$UNLOCK_SH" 2>/dev/null \
      || sudo -n sh -c "$UNLOCK_SH" 2>/dev/null || true
  fi
  # 2) No unit at all (first-time service adoption) → full --install-service.
  #    Reinstall is destructive (it stops+removes the unit), so it is reserved
  #    for the case where there is nothing to restart.
  if ! unit_file_exists && [ -n "$CFG" ] && [ -f "$CFG" ]; then
    if [ "$(id -u)" -eq 0 ]; then
      host_run "$EXE" --install-service --config "$CFG" >/tmp/aiops-agent-update-install.log 2>&1 && RESTARTED=1
    elif command -v sudo >/dev/null 2>&1 && sudo -n true >/dev/null 2>&1; then
      sudo -n nsenter -t 1 -m -u -i -n -- "$EXE" --install-service --config "$CFG" >/tmp/aiops-agent-update-install.log 2>&1 \
        || sudo -n "$EXE" --install-service --config "$CFG" >/tmp/aiops-agent-update-install.log 2>&1
      agent_alive && RESTARTED=1
    fi
  fi
  # 3) Normal upgrade path: one restart job (stop+start atomically queued).
  if [ "$RESTARTED" -eq 0 ] && start_units; then
    RESTARTED=1
  fi
fi

if [ "$RESTARTED" -eq 0 ]; then
  if [ -z "$CFG" ]; then
    for c in "$DIR/config.yaml" "$DIR/config.yml" "$HOME/.aiops-agent/config.yaml"; do
      [ -f "$c" ] && CFG="$c" && break
    done
  fi
  kill_agent_exe
  sleep 1
  if [ -n "$CFG" ]; then
    nohup "$EXE" --config "$CFG" >/dev/null 2>&1 &
  else
    nohup "$EXE" >/dev/null 2>&1 &
  fi
  sleep 1
  agent_alive && RESTARTED=1
fi

# 4) Watchdog: the swap is only "done" once the agent is running again. A dead
#    agent cannot be reached remotely any more, so rollback must happen here.
if wait_alive; then
  ulog "update helper ok: agent running after restart"
  exit 0
fi

ulog "agent did not come back after update — rolling back to $BAK"
if [ -f "$BAK" ]; then
  cp -f "$BAK" "$EXE" 2>/dev/null || true
  chmod +x "$EXE" 2>/dev/null || true
  start_units || {
    kill_agent_exe
    sleep 1
    if [ -n "$CFG" ]; then
      nohup "$EXE" --config "$CFG" >/dev/null 2>&1 &
    else
      nohup "$EXE" >/dev/null 2>&1 &
    fi
  }
  if wait_alive; then
    ulog "rollback ok: previous agent binary restored and running"
    echo "agent update failed, rolled back to previous binary" >&2
    exit 1
  fi
  ulog "rollback failed: agent still not running"
else
  ulog "no backup binary at $BAK — cannot roll back"
fi
echo "agent restart failed" >&2
exit 1
`, cgroupEscapeSh, agentUpdateLogSh, agentProcAliveSh,
		shellQuote(exe), shellQuote(dir), shellQuote(cfgPath), shellQuote(unit))
}

// buildDarwinAgentRestartScript returns the detached helper that kickstarts the
// launchd job and rolls back to .bak if the agent stays down.
func buildDarwinAgentRestartScript(exe, dir, cfgPath string) string {
	return fmt.Sprintf(`%s%s
sleep 2
EXE=%s
DIR=%s
CFG=%s
BAK="$EXE.bak"
xattr -dr com.apple.quarantine "$EXE" 2>/dev/null || true
RESTARTED=0

# launchd job state is authoritative only when the job's ProgramArguments name
# *this* EXE. AGENT_LABELS covers both install.sh (com.aiops.agent) and
# --install-service (com.aiops.monitor.agent), root LaunchDaemon and per-user
# LaunchAgent — a machine can legitimately have more than one leftover label.
# Treating "any label running" / bare pgrep as success is the Darwin cousin of
# the Linux sibling-unit false success: swap path A, path B's old job stays up,
# helper exits 0, .bak rollback is skipped, the updated install is bricked.
label_owns_exe() {
  label="$1"
  out=$(launchctl print "$label" 2>/dev/null) || return 1
  echo "$out" | grep -F "$EXE" >/dev/null 2>&1
}
agent_alive() {
  for label in $AGENT_LABELS; do
    label_owns_exe "$label" || continue
    if launchctl print "$label" 2>/dev/null | grep -q "state = running"; then
      return 0
    fi
  done
  for p in $(pgrep -x aiops-agent 2>/dev/null) $(pgrep -f '[/]aiops-agent( |$)' 2>/dev/null); do
    args=$(ps -o args= -p "$p" 2>/dev/null)
    case "$args" in
      *--desktop-worker*) continue ;;
      "") continue ;;
    esac
    case "$args" in
      *"$EXE"*) return 0 ;;
    esac
  done
  return 1
}
wait_alive() {
  waited=0
  while [ "$waited" -lt 60 ]; do
    if agent_alive; then
      sleep 8
      agent_alive && return 0
    fi
    sleep 3
    waited=$((waited + 3))
  done
  return 1
}
kickstart() {
  kicked=0
  for label in $AGENT_LABELS; do
    label_owns_exe "$label" || continue
    if launchctl kickstart -k "$label" 2>/dev/null; then
      kicked=1
    fi
  done
  [ "$kicked" -eq 1 ] && return 0
  # No label advertised our EXE (plist not loaded / print failed) — fall back
  # to kicking every known label so first-time and odd installs still recover.
  for label in $AGENT_LABELS; do
    launchctl kickstart -k "$label" 2>/dev/null && return 0
  done
  return 1
}

ulog "update helper start: exe=$EXE cfg=$CFG"
# launchd 已托管时只做 kickstart；--install-service 会 bootout 旧 job，
# 可能把助手一起带走，仅在没有任何 job 可踢时才回退到它。
if kickstart; then
  RESTARTED=1
elif [ -n "$CFG" ] && [ -f "$CFG" ]; then
  "$EXE" --install-service --config "$CFG" >/dev/null 2>&1 && RESTARTED=1
  kickstart && RESTARTED=1
fi
if [ "$RESTARTED" -eq 0 ]; then
  if [ -z "$CFG" ]; then
    for c in "$DIR/config.yaml" "$DIR/config.yml" "$HOME/.aiops-agent/config.yaml"; do
      [ -f "$c" ] && CFG="$c" && break
    done
  fi
  for p in $(pgrep -x aiops-agent 2>/dev/null) $(pgrep -f '[/]aiops-agent( |$)' 2>/dev/null); do
    case "$(ps -o args= -p "$p" 2>/dev/null)" in
      *"$EXE"*) kill "$p" 2>/dev/null || true ;;
    esac
  done
  sleep 1
  if [ -n "$CFG" ]; then
    nohup "$EXE" --config "$CFG" >/dev/null 2>&1 &
  else
    nohup "$EXE" >/dev/null 2>&1 &
  fi
  sleep 1
  agent_alive && RESTARTED=1
fi

if wait_alive; then
  ulog "update helper ok: agent running after restart"
  exit 0
fi
ulog "agent did not come back after update — rolling back to $BAK"
if [ -f "$BAK" ]; then
  cp -f "$BAK" "$EXE" 2>/dev/null || true
  chmod +x "$EXE" 2>/dev/null || true
  kickstart || {
    for p in $(pgrep -x aiops-agent 2>/dev/null) $(pgrep -f '[/]aiops-agent( |$)' 2>/dev/null); do
      case "$(ps -o args= -p "$p" 2>/dev/null)" in
        *"$EXE"*) kill "$p" 2>/dev/null || true ;;
      esac
    done
    sleep 1
    if [ -n "$CFG" ]; then
      nohup "$EXE" --config "$CFG" >/dev/null 2>&1 &
    else
      nohup "$EXE" >/dev/null 2>&1 &
    fi
  }
  if wait_alive; then
    ulog "rollback ok: previous agent binary restored and running"
    echo "agent update failed, rolled back to previous binary" >&2
    exit 1
  fi
fi
echo "agent restart failed" >&2
exit 1
`, agentUpdateLogSh, darwinAgentLabelsSh,
		shellQuote(exe), shellQuote(dir), shellQuote(cfgPath))
}

// windowsSelfUpdateTaskName is the one-shot Scheduled Task the agent-generated
// helper runs under. The server-side rescue path uses a different name
// (AIOpsAgentLegacyUpdate) on purpose, so one can clean up after the other.
const windowsSelfUpdateTaskName = "AIOpsAgentSelfUpdate"

// buildWindowsUpdateTaskScript returns the PowerShell that registers and starts
// the one-shot helper task.
//
// -Settings 不是可选项，省略它等于接受 New-ScheduledTaskSettingsSet 的默认值，
// 其中三条默认值会让 Windows 升级**无声失败**，而且失败点在我们所有日志之外：
//
//   - DisallowStartIfOnBatteries=True：主机靠电池供电时，Start-ScheduledTask 照常
//     返回成功，任务却被调度器直接判定为「不运行」（结果码 0x41325）。Windows 10/11
//     笔记本、平板，以及任何向来宾暴露电池的虚拟机全部中招——升级请求发出去了，
//     助手一次都没跑过，服务端只看到「restart scheduled」，然后版本号永远不动。
//   - StopIfGoingOnBatteries=True：升级途中掉电，调度器会在**停服务与重启服务之间**
//     把助手杀掉，主机停在「服务已停止」，比不升级更糟。
//   - MultipleInstances=IgnoreNew：上一轮吊死的实例还挂着「运行中」时，后续每一次
//     Start-ScheduledTask 都静默无操作，这台机器从此永久卡在旧版本。
//
// StopExisting 加事前 /End 是对第三条的双保险；ExecutionTimeLimit 让万一再吊死的实例
// 30 分钟后自己了结，而不是占着任务槽 72 小时（默认值）。
//
// 放在这个无 build tag 的文件里，是为了让 Linux CI 也能对它做断言——理由见文件头注释。
func buildWindowsUpdateTaskScript(task, ps, arguments string) string {
	return fmt.Sprintf(`
$ErrorActionPreference='Stop'
$task='%s'
$exe='%s'
$arg='%s'
# End a stale instance BEFORE unregistering: a helper that hung in a previous
# round keeps the task "Running", and with MultipleInstances=IgnoreNew every
# later Start-ScheduledTask silently does nothing at all.
try { & "$env:SystemRoot\System32\schtasks.exe" /End /TN $task 2>$null | Out-Null } catch {}
Unregister-ScheduledTask -TaskName $task -Confirm:$false -ErrorAction SilentlyContinue | Out-Null
$action = New-ScheduledTaskAction -Execute $exe -Argument $arg
# Far-future ONCE trigger satisfies older Windows; we only Start once (no double /Run).
$trigger = New-ScheduledTaskTrigger -Once -At ((Get-Date).AddYears(10))
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -MultipleInstances StopExisting -ExecutionTimeLimit (New-TimeSpan -Minutes 30)
$ok = $false
foreach ($uid in @('SYSTEM','NT AUTHORITY\SYSTEM')) {
  try {
    $prin = New-ScheduledTaskPrincipal -UserId $uid -LogonType ServiceAccount -RunLevel Highest
    Register-ScheduledTask -TaskName $task -Action $action -Trigger $trigger -Principal $prin -Settings $settings -Force | Out-Null
    $ok = $true
    break
  } catch {}
}
if (-not $ok) {
  # Current-user fallback MUST still ask for Highest: a limited (unelevated) token
  # cannot stop the service or write into Program Files, so the swap would fail.
  try {
    $prin = New-ScheduledTaskPrincipal -UserId ([Security.Principal.WindowsIdentity]::GetCurrent().Name) -LogonType Interactive -RunLevel Highest
    Register-ScheduledTask -TaskName $task -Action $action -Trigger $trigger -Principal $prin -Settings $settings -Force | Out-Null
    $ok = $true
  } catch {
    Register-ScheduledTask -TaskName $task -Action $action -Trigger $trigger -Settings $settings -Force | Out-Null
    $ok = $true
  }
}
if ($ok) {
  Start-ScheduledTask -TaskName $task -ErrorAction Stop
}
`, psSingleQuote(task), psSingleQuote(ps), psSingleQuote(arguments))
}

// buildWindowsUpdateHelperScript returns the detached PowerShell helper that
// stops the service, swaps the locked PE, restarts the agent and restores .bak
// on failure.
//
// **正文必须是纯 ASCII**（TestWindowsAgentScriptsAreASCII 强制）。Agent 把它以
// UTF-8、**不带 BOM** 写进 .ps1，而 Windows PowerShell 5.1 读无 BOM 的脚本用的是
// 系统 ANSI 代码页——中文机器上是 GBK。UTF-8 的中文字节在 GBK 下是非法多字节序列，
// 只能靠 MultiByteToWideChar 的替换字符兜底：这台机器上最关键的一段脚本，是否可解析
// 取决于一个未定义行为。它还会把本该解释失败原因的诊断文字变成乱码，而这段脚本恰恰
// 跑在 Agent 被杀之后的独立进程里，那份日志是唯一的证据。
//
// 服务端下发的那份助手（cmd/server/agent_update_script.go）早有同样的硬规则和测试，
// Agent 侧这份——也就是每台主机实际走的主路径——此前两者都没有。
// 中文说明一律留在 Go 注释里，与服务端保持一致。
func buildWindowsUpdateHelperScript(exe, staging, cfgPath, logPath, resultPath, altResult string) string {
	return fmt.Sprintf(`$ErrorActionPreference='Stop'
$log = '%s'
$resultPath = '%s'
$altResult = '%s'
$helperPid = $PID
function Write-Log($m){ try{ Add-Content -LiteralPath $log -Value ("[{0}] {1}" -f (Get-Date -Format o), $m) -Encoding UTF8 }catch{} }
function Write-Result($m){
  foreach ($p in @($resultPath, $altResult)) {
    if (-not $p) { continue }
    try { Set-Content -LiteralPath $p -Value $m -Encoding UTF8 } catch {}
  }
}
# Invoke-Native runs a native command WITHOUT merging its stderr into the success
# stream. Windows PowerShell 5.1 turns native stderr captured via 2>&1 into
# NativeCommandError records, and $ErrorActionPreference='Stop' promotes the
# first one to a terminating error - that alone aborted every self-update before
# the binary swap, because the agent prints a config warning on startup. Judge
# native commands by their exit code instead.
#
# The parameter must NOT be named $Args: that is a PowerShell automatic variable,
# and declaring it as a parameter silently clears it on every call, so
# "& $File @Args" degenerates into running the target with no arguments at all.
function Invoke-Native {
  param([string]$File,[string[]]$Arguments)
  $prevEAP = $ErrorActionPreference
  $out = ''
  $code = -1
  try {
    $ErrorActionPreference = 'Continue'
    $out = (& $File @Arguments 2>$null | Out-String)
    $code = $LASTEXITCODE
  } catch {
    $out = $_.Exception.Message
    $code = -1
  } finally {
    $ErrorActionPreference = $prevEAP
  }
  return [pscustomobject]@{ ExitCode = $code; Output = $out.Trim() }
}
`+shared.WindowsVersionProbePS+`function Wait-ServiceState([string]$Name, [string]$Want, [int]$Seconds) {
  for ($i=0; $i -lt $Seconds; $i++) {
    $s = Get-Service -Name $Name -ErrorAction SilentlyContinue
    if ($s -and $s.Status -eq $Want) { return $true }
    Start-Sleep -Seconds 1
  }
  return $false
}
function Get-AgentServiceNames {
  return @('AiopsMonitorAgent','AIOps-Agent','AIOpsAgent')
}
function Stop-AgentProcesses {
  $names = @('aiops-agent','aiops-agent-windows-amd64','aiops-agent-windows-arm64','aiops-agent-windows-amd64-win2012')
  Get-Process -Name $names -ErrorAction SilentlyContinue | Where-Object { $_.Id -ne $helperPid } | Stop-Process -Force -ErrorAction SilentlyContinue
  Get-CimInstance Win32_Process -ErrorAction SilentlyContinue |
    Where-Object {
      $_.ProcessId -ne $helperPid -and (
        $_.Name -match '^aiops-agent' -or ($_.ExecutablePath -and $_.ExecutablePath -match 'aiops-agent')
      ) -and (-not ($_.CommandLine -and $_.CommandLine -match 'aiops-agent-update-helper'))
    } |
    ForEach-Object { try { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue } catch {} }
}
# A leftover --desktop-worker (same exe, same process name, session 1) must not
# read as a healthy agent, or a failed swap would never roll back.
function Test-AgentRunning {
  $names = @('aiops-agent','aiops-agent-windows-amd64','aiops-agent-windows-arm64','aiops-agent-windows-amd64-win2012')
  foreach ($name in (Get-AgentServiceNames)) {
    $s = Get-Service -Name $name -ErrorAction SilentlyContinue
    if ($s -and $s.Status -eq 'Running') { return $true }
  }
  $procs = @(Get-Process -Name $names -ErrorAction SilentlyContinue)
  if ($procs.Count -eq 0) { return $false }
  $all = @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue)
  if ($all.Count -eq 0) {
    # CIM unavailable (hardened / legacy hosts, often the same ones that wrap
    # process creation). Command lines are unreadable here, so a leftover
    # --desktop-worker is indistinguishable from a real agent by name alone.
    # Session id still is: a service daemon lives in session 0, a desktop
    # worker is spawned into the interactive session.
    $svc0 = $procs | Where-Object { $_.Id -ne $helperPid -and $_.SessionId -eq 0 } | Select-Object -First 1
    if ($null -ne $svc0) { return $true }
    $hasSvc = $false
    foreach ($name in (Get-AgentServiceNames)) {
      if (Get-Service -Name $name -ErrorAction SilentlyContinue) { $hasSvc = $true; break }
    }
    if ($hasSvc) {
      # A registered Windows service install that is not Running and has no
      # session-0 process is DOWN. Returning $true here (the old behaviour)
      # let a leftover interactive --desktop-worker fake a healthy upgrade and
      # suppress .bak rollback - the service stayed Stopped forever.
      Write-Log 'CIM unavailable: service registered but no session-0 agent; treating as not running'
      return $false
    }
    # Pure user-mode install: an interactive-session process is expected.
    $any = $procs | Where-Object { $_.Id -ne $helperPid } | Select-Object -First 1
    if ($null -ne $any) {
      Write-Log 'CIM unavailable: user-mode install; accepting non-session-0 agent process'
      return $true
    }
    return $false
  }
  $daemon = $all | Where-Object {
    $_.Name -match '^aiops-agent' -and $_.ProcessId -ne $helperPid -and
    (-not ($_.CommandLine -and $_.CommandLine -match '--desktop-worker'))
  } | Select-Object -First 1
  return ($null -ne $daemon)
}
function Restart-AgentUserMode {
  param([string]$Exe,[string]$Cfg,[string]$Dir)
  if (-not $Cfg -or -not (Test-Path -LiteralPath $Cfg)) {
    Write-Log 'FATAL: no config beside exe; refusing bare Start-Process'
    return $false
  }
  $vbs = Join-Path $Dir 'start-agent.vbs'
  if (Test-Path -LiteralPath $vbs) {
    Write-Log 'user-mode: start-agent.vbs'
    Start-Process -FilePath "$env:SystemRoot\System32\wscript.exe" -ArgumentList (@('"'+$vbs+'"')) -WorkingDirectory $Dir -WindowStyle Hidden
    Start-Sleep -Seconds 4
    if (Test-AgentRunning) { Write-Log 'user-mode VBS ok'; return $true }
  }
  foreach ($tn in @('AIOpsAgent','AIOpsAgentKeepalive','AIOps Agent')) {
    $r = Invoke-Native "$env:SystemRoot\System32\schtasks.exe" @('/Run','/TN',$tn)
    Write-Log ("schtasks /Run $tn exit=" + $r.ExitCode + ": " + $r.Output)
    if ($r.ExitCode -eq 0) {
      Start-Sleep -Seconds 4
      if (Test-AgentRunning) { Write-Log ("user-mode schtasks ok: " + $tn); return $true }
    }
  }
  Write-Log ('user-mode Start-Process --config ' + $Cfg)
  # $Cfg MUST be quoted here. Start-Process -ArgumentList joins an array with
  # single spaces and adds NO quoting of its own, so the default install path
  # 'C:\Program Files\AIOps Agent\config.yaml' arrives at the agent as
  # '--config C:\Program' plus two stray positional arguments. The agent then
  # writes that truncated path into the service ImagePath, and every later start
  # cannot find its config: it falls back to localhost:8529 and the host is
  # offline forever while the service looks perfectly healthy. This is how a
  # SUCCESSFUL swap still took hosts down. (The wscript calls a few lines up were
  # already quoting for exactly this reason.)
  Start-Process -FilePath $Exe -ArgumentList @('--config', ('"'+$Cfg+'"')) -WorkingDirectory $Dir -WindowStyle Hidden
  Start-Sleep -Seconds 4
  return (Test-AgentRunning)
}
# Restart-AgentService returns one of three strings, never a boolean:
#   'service'  -- a Windows service reached Running. The only real success.
#   'usermode' -- the binary is running, but ONLY as a loose process. The host
#                 survives until that process or its logon session ends, and
#                 nothing brings it back on reboot. Reported as degraded.
#   'failed'   -- nothing is running; caller must roll back.
# Callers MUST compare the returned string against 'failed'. A boolean test would
# silently invert the meaning: in PowerShell every non-empty string is truthy, so
# 'failed' would be read as success and the rollback never fires.
function Restart-AgentService {
  param([string]$Exe,[string]$Cfg,[string]$Dir)
  $svcs = @()
  foreach ($name in (Get-AgentServiceNames)) {
    if (Get-Service -Name $name -ErrorAction SilentlyContinue) { $svcs += $name }
  }
  $hasSvc = ($svcs.Count -gt 0)
  Write-Log ("restart path hasService=$hasSvc services=" + ($svcs -join ',') + " cfg=$Cfg")
  if ($hasSvc -and $Cfg -and (Test-Path -LiteralPath $Cfg)) {
    Write-Log ("install-service with config: " + $Cfg)
    # $Cfg MUST be quoted here. Start-Process -ArgumentList joins an array with
    # single spaces and adds NO quoting of its own, so the default install path
    # 'C:\Program Files\AIOps Agent\config.yaml' arrives at the agent as
    # '--config C:\Program' plus two stray positional arguments. The agent then
    # writes that truncated path into the service ImagePath, and every later start
    # cannot find its config: it falls back to localhost:8529 and the host is
    # offline forever while the service looks perfectly healthy. This is how a
    # SUCCESSFUL swap still took hosts down. (The wscript calls a few lines up were
    # already quoting for exactly this reason.)
    $p = Start-Process -FilePath $Exe -ArgumentList @('--install-service','--config', ('"'+$Cfg+'"')) -WorkingDirectory $Dir -Wait -PassThru -WindowStyle Hidden
    # The exit code of a -PassThru object is NOT a usable verdict. On hosts where
    # process creation is intercepted or wrapped (EDR is the common case) the
    # ExitCode getter throws, PowerShell swallows the exception into $null, and
    # "-eq 0" is False for a run that fully succeeded. That is the same defect
    # that made the version probe reject a good binary; see WindowsVersionProbePS.
    # The verdict comes from the observable fact instead: did a service reach
    # Running. The code is kept only as a log breadcrumb.
    $code = 'unavailable'
    try { if ($null -ne $p) { $code = [string]$p.ExitCode } } catch { $code = 'unavailable' }
    if ([string]::IsNullOrEmpty($code)) { $code = 'unavailable' }
    Write-Log ("install-service exit=" + $code + " (advisory only; verdict comes from service state)")
    foreach ($name in (Get-AgentServiceNames)) {
      # Only wait on a service that EXISTS. Wait-ServiceState sleeps its full
      # budget on a name Get-Service cannot even find, so walking the whole
      # candidate list burned 45s per absent name -- up to 90s of extra downtime
      # for an install registered under the last name in the list, spent while
      # the agent is stopped and the panel is counting down its verify window.
      if (-not (Get-Service -Name $name -ErrorAction SilentlyContinue)) { continue }
      if (Wait-ServiceState $name 'Running' 45) {
        Write-Log ("service running: " + $name)
        Write-Log ("post-restart version: " + (Invoke-VersionProbe $Exe).Output)
        return 'service'
      }
    }
  }
  # A registered service already carries '--service --config <abs>' in its
  # ImagePath, so a plain start is the correct recovery -- including for installs
  # whose config does not sit beside the exe. Gating this on $Cfg is how a host
  # ended up with a freshly swapped binary and a service that never came back.
  foreach ($name in $svcs) {
    try {
      [void](Invoke-Native "$env:SystemRoot\System32\sc.exe" @('start',$name))
      Start-Service -Name $name -ErrorAction SilentlyContinue
    } catch {
      Write-Log ("Start-Service $name failed: " + $_.Exception.Message)
      continue
    }
    if (Wait-ServiceState $name 'Running' 45) { Write-Log ("Start-Service ok: " + $name); return 'service' }
  }
  if (Restart-AgentUserMode -Exe $Exe -Cfg $Cfg -Dir $Dir) {
    Write-Log 'WARNING: service did not come back; agent is running in user mode only'
    return 'usermode'
  }
  return 'failed'
}
try {
  Write-Log ("helper start pid=$helperPid")
  Write-Result ("running " + (Get-Date -Format o))
  # Let the module HTTP response finish before we stop the agent service.
  # 6s, not 3s: after the module returns, the agent still has to push the output
  # through the exec channel and see that POST land on the server. 3s is not
  # enough over a WAN, and an agent killed mid-response reads as abnormal --
  # an update that was about to succeed gets recorded as a failure.
  Start-Sleep -Seconds 6
  $exe = '%s'
  $new = '%s'
  $cfg = '%s'
  $dir = Split-Path -Parent $exe
  $bak = $exe + '.bak'
  $swapped = $false
  if (-not (Test-Path -LiteralPath $new)) { throw "staging missing: $new" }
  if (-not $cfg) {
    foreach ($n in @('config.yaml','config.yml','config.json')) {
      $c = Join-Path $dir $n
      if (Test-Path -LiteralPath $c) { $cfg = $c; break }
    }
  }
  Write-Log ("update begin exe=$exe cfg=$cfg")
  $probe = Invoke-VersionProbe $new
  if (-not (Test-ProbeRunnable $probe)) {
    throw ("staging binary not runnable before swap (exit=" + $probe.ExitCode + "): " + $probe.Output)
  }
  if ($null -eq $probe.ExitCode) { Write-Log ("staging --version exit code unavailable; accepted on output") }
  Write-Log ("staging --version: " + $probe.Output)
  foreach ($name in (Get-AgentServiceNames)) {
    $svc = Get-Service -Name $name -ErrorAction SilentlyContinue
    if ($svc) {
      try {
        [void](Invoke-Native "$env:SystemRoot\System32\sc.exe" @('stop',$name))
        Stop-Service -Name $name -Force -ErrorAction SilentlyContinue
      } catch {}
      [void](Wait-ServiceState $name 'Stopped' 40)
    }
  }
  Stop-AgentProcesses
  Start-Sleep -Milliseconds 1000
  # Second pass -- service recovery may have respawned the old PE.
  Stop-AgentProcesses
  Start-Sleep -Milliseconds 500
  if (Test-Path -LiteralPath $exe) {
    try { Copy-Item -Force -LiteralPath $exe -Destination $bak } catch {
      Write-Log ("backup Copy-Item warning: " + $_.Exception.Message)
    }
  }
  $moved = $false
  for ($i=0; $i -lt 15; $i++) {
    try {
      Move-Item -Force -LiteralPath $new -Destination $exe
      $moved = $true
      break
    } catch {
      Write-Log ("Move-Item attempt $($i+1) failed: " + $_.Exception.Message)
      try {
        Copy-Item -Force -LiteralPath $new -Destination $exe
        Remove-Item -Force -LiteralPath $new -ErrorAction SilentlyContinue
        $moved = $true
        Write-Log ("Copy-Item fallback ok on attempt $($i+1)")
        break
      } catch {
        Write-Log ("Copy-Item attempt $($i+1) failed: " + $_.Exception.Message)
      }
      Start-Sleep -Seconds 1
      Stop-AgentProcesses
    }
  }
  if (-not $moved) { throw "Move-Item/Copy-Item failed after retries" }
  $swapped = $true
  try { Unblock-File -Path $exe -ErrorAction SilentlyContinue } catch {}
  $restartMode = Restart-AgentService -Exe $exe -Cfg $cfg -Dir $dir
  if ($restartMode -eq 'failed') {
    throw 'agent failed to restart after binary replace'
  }
  $ver = (Invoke-VersionProbe $exe).Output
  if ($restartMode -eq 'usermode') {
    # The swap worked and something is running, but the service is stopped. This
    # is NOT a successful update: the process dies with its session and nothing
    # restarts it on reboot, so the fleet goes offline later while the console
    # still shows green. Report it as degraded and let the server surface it.
    Write-Log ("update degraded: binary is at " + $ver + " but the Windows service is NOT running")
    Write-Result ("degraded " + (Get-Date -Format o) + " version=" + $ver + " reason=service-not-running")
  } else {
    Write-Log ("update ok version=$ver")
    Write-Result ("ok " + (Get-Date -Format o) + " version=" + $ver)
  }
} catch {
  Write-Log ("update failed: " + $_.Exception.Message)
  Write-Result ("fail " + $_.Exception.Message)
  try {
    # try/catch share one scope, so $exe/$cfg are normally already set here. Only
    # fill them in when a very early throw left them empty -- re-assigning $cfg
    # unconditionally would DISCARD the config the try block discovered beside the
    # exe, and Restart-AgentUserMode refuses to start an agent without one. That is
    # a host left down by its own rollback path.
    if (-not $exe) { $exe = '%s' }
    if (-not $cfg) { $cfg = '%s' }
    $dir = Split-Path -Parent $exe
    $bak = $exe + '.bak'
    if ((Test-Path -LiteralPath $bak) -and ($swapped -or -not (Test-Path -LiteralPath $exe))) {
      Write-Log ("restoring backup (swapped=$swapped)")
      Copy-Item -Force -LiteralPath $bak -Destination $exe
    } else {
      Write-Log ("skip backup restore (swapped=$swapped exe_exists=$((Test-Path -LiteralPath $exe)))")
    }
    # Only restart what we actually disturbed. Most failures here happen BEFORE
    # the service is touched -- a missing staging file, a staging binary that will
    # not run -- and the agent is still healthy. Restarting anyway would tear down
    # a working service on every failed attempt, turning "download failed" into
    # "host offline" the moment --install-service cannot put it back.
    if ($swapped -or -not (Test-AgentRunning)) {
      $rbMode = Restart-AgentService -Exe $exe -Cfg $cfg -Dir $dir
      Write-Log ("rollback restart mode=" + $rbMode)
    } else {
      Write-Log 'agent still running and nothing was swapped; leaving it alone'
    }
  } catch {}
  exit 1
} finally {
  # Keep helper script for a while on failure (operators read TEMP); delete on success.
  try {
    if (Test-Path -LiteralPath $altResult) {
      $t = Get-Content -LiteralPath $altResult -Raw -ErrorAction SilentlyContinue
      if ($t -match '^ok ') { Remove-Item -Force -ErrorAction SilentlyContinue $PSCommandPath }
    }
  } catch {}
  # Cleanup one-shot task (best-effort).
  try { & "$env:SystemRoot\System32\schtasks.exe" /Delete /TN 'AIOpsAgentSelfUpdate' /F 2>$null | Out-Null } catch {}
}
`, psSingleQuote(logPath), psSingleQuote(resultPath), psSingleQuote(altResult),
		psSingleQuote(exe), psSingleQuote(staging), psSingleQuote(cfgPath),
		psSingleQuote(exe), psSingleQuote(cfgPath))
}

// utf8BOM is what Windows PowerShell 5.1 puts in front of every file it writes
// with -Encoding UTF8 (that encoding means "UTF-8 **with** BOM" there; the
// BOM-less default only arrives in PowerShell Core 6+).
const utf8BOM = "\uFEFF"

// helperProgressMarker reports whether a helper log/result file already proves
// the helper is running. These are the first things the helper writes.
//
// 必须先剥掉 BOM。助手正是用 `Set-Content -Encoding UTF8` 写 result 文件的，带着 BOM
// 做 HasPrefix，"running" / "ok " / "fail " 这三个标记在**任何一台真实 Windows 主机上
// 都永远匹配不到**：整套「助手起来了没有」的判定于是退化成只剩日志里的 "helper start"
// 一条（那条用的是 Contains，BOM 伤不到它）。日志文件一旦写不进去——计划任务退到受限
// 用户主体、EDR 锁住 ProgramData——就再没有任何东西能证明助手已经在跑，一次本来正常的
// 升级会被判成「助手没起来」，白白多走一遍 legacy 脚本。
//
// 放在这个无 build tag 的文件里，是为了让 Linux CI 也能对它做断言（理由见文件头注释）。
func helperProgressMarker(body string) bool {
	body = strings.TrimSpace(strings.TrimPrefix(body, utf8BOM))
	// "degraded " 也算助手跑过：那是助手换完版、重启完、判定完之后写下的**终局**结果
	// （二进制新了但服务没起来）。漏掉它，一台日志写不进去、只留下 result 的主机会被判成
	// 「助手根本没起来」，白白再走一遍 legacy 救援——两个助手抢同一次换版，正是最恶劣的
	// 那类故障。
	return strings.Contains(body, "helper start") || strings.HasPrefix(body, "running") ||
		strings.HasPrefix(body, "ok ") || strings.HasPrefix(body, "fail ") ||
		strings.HasPrefix(body, "degraded ")
}

// ---- quoting helpers (shared by the builders above) ----

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// psSingleQuote escapes s for use inside a PowerShell single-quoted string.
// PowerShell treats the typographic quotes U+2018 U+2019 U+201A U+201B as
// single-quote delimiters too, so each of them is doubled like "'"; doubling
// only the ASCII quote let a value such as ’$(Start-Process calc)’ break out.
func psSingleQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 4)
	for _, r := range s {
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			b.WriteRune(r)
			b.WriteRune(r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func quoteWinArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\"") {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}
