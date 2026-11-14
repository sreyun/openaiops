package main

import (
	"fmt"
	"regexp"
	"strings"
)

// CmdPolicyConfig controls playbook / remediation shell command safety.
// Mode: "advisory" = log-only for allowlist miss (still blocks danger); "strict" = reject non-allowlisted.
type CmdPolicyConfig struct {
	Mode            string   `json:"mode,omitempty"`             // advisory | strict (default strict for auto-remediation path)
	AllowPrefixes   []string `json:"allow_prefixes,omitempty"`   // optional extra allow prefixes
	DenyPatterns    []string `json:"deny_patterns,omitempty"`    // extra deny regexes
	DisableBuiltins bool     `json:"disable_builtins,omitempty"` // if true, only AllowPrefixes (dangerous)
}

var (
	dangerCmdRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\brm\s+(-[a-zA-Z]*f|-[a-zA-Z]*r)`),
		regexp.MustCompile(`(?i)\bmkfs(\.|$)`),
		regexp.MustCompile(`(?i)\bdd\s+if=`),
		regexp.MustCompile(`(?i)\b(shutdown|reboot|halt|poweroff)\b`),
		regexp.MustCompile(`(?i)\b(wipefs|shred)\b`),
		regexp.MustCompile(`(?i)\bcrontab\s+-r\b`),
		regexp.MustCompile(`(?i)\b(userdel|passwd)\b`),
		regexp.MustCompile(`(?i)>\s*/dev/sd`),
		regexp.MustCompile(`(?i)\bchmod\s+-R\s+777\b`),
		regexp.MustCompile(`(?i)\bcurl\b.*\|\s*(ba)?sh\b`),
		regexp.MustCompile(`(?i)\bwget\b.*\|\s*(ba)?sh\b`),
	}
)

// diagCommandAllowed 校验诊断命令是否为「只读命令 + 只读管道过滤」。
// 先按命令名白名单 / 元字符 / 敏感路径判定（evaluateDiagCommand），再逐段拦截
// 白名单命令自带的写入 / 破坏性参数（diagArgsReadOnly，见 cmdpolicy_diag_args.go）。
func diagCommandAllowed(command string) (bool, string) {
	if ok, reason := evaluateDiagCommand(command); !ok {
		return false, reason
	}
	return diagArgsReadOnly(command)
}

func evaluateDiagCommand(command string) (bool, string) {
	cmdTrim := strings.TrimSpace(command)
	if cmdTrim == "" {
		return false, "请指定诊断命令"
	}
	// Shell metacharacters + glob wildcards. Globs must be banned here: the command
	// runs under /bin/sh -c on the agent, so cat /etc/shado* expands after our
	// literal path denylist and would exfiltrate the real file.
	if strings.ContainsAny(cmdTrim, ";&$<>\n\r\\(){}`*?[") {
		return false, "诊断命令含被禁止的字符（; & $ < > ` * ? [ 等），仅允许只读命令与管道过滤"
	}
	allow := []string{
		"top", "df", "iostat", "vmstat", "mpstat", "sar", "pidstat", "netstat", "ss", "free",
		"ps", "uptime", "cat", "head", "tail", "grep", "egrep", "ls", "du", "lsof", "dmesg",
		"journalctl", "systemctl status", "docker ps", "docker logs", "docker stats",
		"kubectl get", "kubectl describe", "wc", "sort", "uniq", "cut", "tr", "nl", "tac",
		"column", "date", "hostname", "uname", "who", "w",
	}
	segOK := func(seg string) bool {
		seg = strings.ToLower(strings.TrimSpace(seg))
		for _, p := range allow {
			if seg == p || strings.HasPrefix(seg, p+" ") {
				return true
			}
		}
		return false
	}
	for _, seg := range strings.Split(cmdTrim, "|") {
		if !segOK(seg) {
			return false, fmt.Sprintf("诊断命令 %q 含非白名单命令，仅允许只读诊断命令（top/df/free/ps/ss/cat/grep/journalctl 等）及其管道过滤", command)
		}
		// Sensitive-path gate: scan the whole segment (quote-stripped) so spaced
		// Windows paths like "C:/Program Files/AIOps Agent/config.yaml" cannot
		// slip past strings.Fields tokenization, then also check each path token
		// via deniedSensitivePath (Clean / ../ normalization).
		if hit, label := diagSegmentSensitiveHit(seg); hit {
			return false, fmt.Sprintf("诊断命令包含敏感路径 %q，已拦截", label)
		}
	}
	return true, ""
}

// diagSegmentSensitiveHit reports whether a diagnostic pipeline segment touches a
// sensitive path. Returns the matched label for the error message.
func diagSegmentSensitiveHit(seg string) (bool, string) {
	// Quote-stripped flat scan catches paths with spaces (Windows Program Files).
	flat := strings.ToLower(strings.ReplaceAll(seg, `\`, `/`))
	flat = strings.Map(func(r rune) rune {
		if r == '"' || r == '\'' {
			return -1
		}
		return r
	}, flat)
	deniedSubs := []string{
		"/etc/shadow", "/etc/gshadow", "/etc/master.passwd",
		".ssh/", ".gnupg/", ".aws/", ".kube/config",
		"/etc/sudoers", "/root/.bash_history",
		"/system32/config/sam", "/system32/config/security",
	}
	for _, dp := range deniedSubs {
		if strings.Contains(flat, dp) {
			return true, dp
		}
	}
	if strings.Contains(flat, "/proc/") && strings.Contains(flat, "/environ") {
		return true, "/proc/*/environ"
	}
	// Agent install credentials: match any aiops* install dir, including the
	// Windows default "AIOps Agent" (space, no hyphen) that the old
	// /aiops-agent/ substring missed.
	if strings.Contains(flat, "aiops") {
		for _, f := range []string{"config.yaml", "config.json", "agent_state.json"} {
			if strings.Contains(flat, f) {
				return true, f
			}
		}
	}
	for _, tok := range strings.Fields(seg) {
		if !strings.ContainsAny(tok, `/\`) {
			continue
		}
		trimmed := strings.Trim(tok, `"'`)
		if deniedSensitivePath(trimmed) {
			return true, trimmed
		}
	}
	return false, ""
}

// evaluatePlaybookCommand checks a playbook/remediation shell command.
// Returns (ok, forceApproval, reason). forceApproval is set when advisory mode
// would still prefer human gate for risky commands.
func evaluatePlaybookCommand(command string, pol CmdPolicyConfig) (ok bool, forceApproval bool, reason string) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return false, false, "命令不能为空"
	}
	if pol.Mode == "" {
		pol.Mode = "strict"
	}
	// Always block known-dangerous patterns.
	for _, re := range dangerCmdRes {
		if re.MatchString(cmd) {
			return false, true, "命令匹配危险模式，已拦截（如 rm -rf / mkfs / shutdown / curl|sh）"
		}
	}
	for _, pat := range pol.DenyPatterns {
		pat = strings.TrimSpace(pat)
		if pat == "" {
			continue
		}
		re, err := regexp.Compile("(?i)" + pat)
		if err != nil {
			continue
		}
		if re.MatchString(cmd) {
			return false, true, "命令匹配自定义拒绝规则"
		}
	}

	allow := append([]string{}, pol.AllowPrefixes...)
	if !pol.DisableBuiltins {
		// Intentionally omit nice/renice: they are pure argv wrappers and would
		// let any binary past a first-word allowlist (nice /bin/bash -c …).
		allow = append(allow,
			"systemctl", "service", "docker", "kubectl", "nginx", "apachectl",
			"supervisorctl", "pm2", "kill", "pkill",
			"ip", "iptables", "nft", "sysctl", "echo", "printf", "true", ":",
			"sleep", "logger", "date", "hostname", "uname", "cat",
			"sed", "awk", "grep", "head", "tail", "ls", "df", "free", "ps",
			"ss", "netstat",
		)
	}
	if len(allow) == 0 {
		// Fail closed: empty allowlist after builtins disabled must deny.
		if pol.Mode == "advisory" {
			return true, true, "允许前缀列表为空，建议人工审批后执行"
		}
		return false, true, "允许前缀列表为空（strict 模式拒绝）"
	}
	// Validate every pipe segment's first word (not only the left-most command).
	segments := strings.Split(cmd, "|")
	for _, seg := range segments {
		seg = strings.TrimSpace(seg)
		if seg == "" {
			continue
		}
		// Peel argv wrappers (nice/renice/…) so the real binary is checked.
		// Also reject ip netns/namespace exec, which is an intentional exec trampoline.
		checkSeg := peelPlaybookArgvWrappers(seg)
		if ipNamespaceExec(checkSeg) {
			if pol.Mode == "advisory" {
				return true, true, "ip netns/namespace exec 可启动任意命令，建议人工审批后执行"
			}
			return false, true, "ip netns/namespace exec 可绕过命令白名单（strict 模式拒绝）"
		}
		first := firstShellWord(checkSeg)
		hit := false
		for _, p := range allow {
			p = strings.ToLower(strings.TrimSpace(p))
			if p == "" {
				continue
			}
			low := strings.ToLower(checkSeg)
			if first == p || strings.HasPrefix(low, p+" ") || strings.HasPrefix(low, p+"\t") {
				hit = true
				break
			}
		}
		if !hit {
			if pol.Mode == "advisory" {
				return true, true, "管道段命令不在允许前缀列表，建议人工审批后执行"
			}
			return false, true, fmt.Sprintf("命令 %q 不在允许前缀列表（strict 模式）", first)
		}
	}
	// Always scan full command for classic injection meta (even when pipes are used).
	if pol.Mode == "strict" && strings.ContainsAny(cmd, ";$<>`") {
		return false, true, "命令含注入风险元字符"
	}
	return true, false, ""
}

func firstShellWord(cmd string) string {
	cmd = strings.TrimSpace(cmd)
	// strip simple env assignments PREFIX=val cmd
	for {
		sp := strings.IndexAny(cmd, " \t")
		tok := cmd
		if sp >= 0 {
			tok = cmd[:sp]
		}
		if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "=") {
			if sp < 0 {
				return ""
			}
			cmd = strings.TrimSpace(cmd[sp:])
			continue
		}
		return strings.ToLower(tok)
	}
}

// peelPlaybookArgvWrappers strips leading nice/renice/nohup/time (and their
// flags) so allowlist checks see the wrapped binary. Without this, a first-word
// hit on "nice" would accept `nice /bin/bash -c id` under Mode=strict.
func peelPlaybookArgvWrappers(cmd string) string {
	wrappers := map[string]bool{
		"nice": true, "renice": true, "nohup": true, "time": true,
	}
	for {
		cmd = strings.TrimSpace(cmd)
		first := firstShellWord(cmd)
		if !wrappers[first] {
			return cmd
		}
		rest := skipShellWord(cmd)
		// Consume leading option tokens (-n 19, -p PID, -- …) after the wrapper.
		for {
			rest = strings.TrimSpace(rest)
			if rest == "" {
				return ""
			}
			tok, after := splitFirstShellToken(rest)
			if tok == "" {
				return rest
			}
			if tok == "--" {
				rest = after
				break
			}
			if strings.HasPrefix(tok, "-") {
				// Flags that take a separate argument: nice -n 19, renice -p 1234.
				if tok == "-n" || tok == "-p" || tok == "-u" || tok == "-g" ||
					strings.HasPrefix(tok, "--adjustment") || strings.HasPrefix(tok, "--pid") ||
					strings.HasPrefix(tok, "--user") || strings.HasPrefix(tok, "--group") {
					if !strings.Contains(tok, "=") {
						rest = after
						_, rest = splitFirstShellToken(rest)
						continue
					}
				}
				rest = after
				continue
			}
			break
		}
		if rest == "" || rest == cmd {
			return cmd
		}
		cmd = rest
	}
}

func skipShellWord(cmd string) string {
	_, rest := splitFirstShellToken(strings.TrimSpace(cmd))
	return rest
}

func splitFirstShellToken(cmd string) (tok, rest string) {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return "", ""
	}
	sp := strings.IndexAny(cmd, " \t")
	if sp < 0 {
		return cmd, ""
	}
	return cmd[:sp], strings.TrimSpace(cmd[sp:])
}

// ipNamespaceExec reports whether cmd uses `ip` as an arbitrary-exec trampoline
// (`ip netns exec …` or `ip -n NAME exec …` / `ip --namespace NAME exec …`).
func ipNamespaceExec(cmd string) bool {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(cmd)))
	if len(fields) < 3 || fields[0] != "ip" {
		return false
	}
	// ip netns exec <ns> <cmd>…
	for i := 1; i+1 < len(fields); i++ {
		if fields[i] == "netns" && fields[i+1] == "exec" {
			return true
		}
	}
	// ip -n|--namespace <name> exec <cmd>…
	for i := 1; i+2 < len(fields); i++ {
		if (fields[i] == "-n" || fields[i] == "--namespace") && fields[i+2] == "exec" {
			return true
		}
	}
	return false
}

// validatePlaybookCommands / playbookNeedsForcedApproval → playbook_modules.go
