package main

import (
	"fmt"
	"path"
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

// diagCommandAllowedOnHost is diagCommandAllowed plus the cmd.exe rules for
// Windows targets: the agent runs diagnostics there through `cmd /c`, which
// expands %VAR% (including substrings like %ComSpec:~7,1% that rebuild any
// character the POSIX checks ban), honours ^ escapes and, with delayed expansion
// enabled, !VAR!. None of that exists under /bin/sh, so it is only enforced when
// the host is known to be Windows (POSIX diagnostics legitimately use %, e.g.
// ps -o %cpu or date +%F).
func diagCommandAllowedOnHost(command, hostOS string) (bool, string) {
	if ok, reason := diagCommandAllowed(command); !ok {
		return false, reason
	}
	if normalizeWhenToken(hostOS) == "windows" && strings.ContainsAny(command, "%^!") {
		return false, "Windows 主机的诊断命令不能包含 % ^ !（cmd.exe 会做变量展开 / 转义），仅允许只读命令与管道过滤"
	}
	return true, ""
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
		if words := diagShellWords(seg); len(words) > 0 {
			if reason := diagRecursiveRead(strings.ToLower(words[0]), words[1:]); reason != "" {
				return false, fmt.Sprintf("诊断命令 %q 使用了递归读取参数（%s），可能读出敏感文件，已拦截", strings.TrimSpace(seg), reason)
			}
		}
	}
	return true, ""
}

// diagCredentialFiles are the agent's install credentials (install token,
// relay_secret, fingerprint state). They sit in the agent's install directory,
// which is also the working directory diagnostic commands run in.
var diagCredentialFiles = []string{"config.yaml", "config.yml", "config.json", "agent_state.json"}

// diagSafeDevices are /dev entries that carry no host data.
var diagSafeDevices = map[string]bool{
	"/dev/null": true, "/dev/zero": true, "/dev/random": true, "/dev/urandom": true,
	"/dev/stdin": true, "/dev/stdout": true, "/dev/stderr": true, "/dev/tty": true,
	"/dev/full": true,
}

// diagMetadataOnly are allowlisted commands that never read a file's CONTENT
// (they stat, list or look up open handles), so device paths are fine for them.
var diagMetadataOnly = map[string]bool{"ls": true, "df": true, "du": true, "lsof": true, "iostat": true}

var procMemPath = regexp.MustCompile(`^/proc/[^/]+/(task/[^/]+/)?mem$`)

// procRootCwd matches the /proc/<pid>/root and /proc/<pid>/cwd magic links: the
// first re-enters "/" (so /proc/self/root/dev/sda1 is /dev/sda1), the second is
// the process's working directory — the agent install dir for diagnostics.
var procRootCwd = regexp.MustCompile(`^/proc/[^/]+/(task/[^/]+/)?(root|cwd)(/|$)`)

// diagPathCandidates returns the path-like values a shell word can carry: the word
// itself, the value of --opt=VALUE, and the attached value of a short option
// (-fFILE).
func diagPathCandidates(word string) []string {
	out := []string{word}
	if strings.HasPrefix(word, "-") {
		if _, v, ok := strings.Cut(word, "="); ok && v != "" {
			out = append(out, v)
		}
		if !strings.HasPrefix(word, "--") && len(word) > 2 {
			out = append(out, word[2:])
		}
	}
	return out
}

func isAbsDiagPath(p string) bool {
	p = strings.ReplaceAll(p, `\`, `/`)
	if strings.HasPrefix(p, "/") {
		return true
	}
	// C:/... drive-letter paths
	return len(p) >= 3 && p[1] == ':' && p[2] == '/' &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z'))
}

// diagWordSensitive checks one candidate path for the cases a substring scan of
// the segment cannot see: relative references to the agent's credential files
// (the command's cwd IS the install dir), raw block / memory devices, and kernel
// or process memory under /proc.
func diagWordSensitive(cmdName, cand string) (bool, string) {
	if cand == "" {
		return false, ""
	}
	norm := strings.ToLower(strings.ReplaceAll(cand, `\`, `/`))
	clean := path.Clean(norm)
	if deniedSensitivePath(cand) {
		return true, cand
	}
	relative := !isAbsDiagPath(norm)
	if m := procRootCwd.FindStringSubmatch(clean); m != nil {
		rest := strings.TrimPrefix(clean[len(m[0])-len(m[3]):], "/")
		if m[2] == "root" {
			clean = path.Clean("/" + rest)
			if deniedSensitivePath(clean) {
				return true, cand
			}
		} else {
			clean = path.Clean(rest)
			relative = true
		}
	}
	if relative {
		base := path.Base(clean)
		for _, f := range diagCredentialFiles {
			if base == f {
				return true, cand
			}
		}
	}
	if clean == "/proc/kcore" || procMemPath.MatchString(clean) {
		return true, cand
	}
	if strings.HasPrefix(clean, "/dev/") && !diagMetadataOnly[cmdName] {
		if diagSafeDevices[clean] || strings.HasPrefix(clean, "/dev/fd/") || strings.HasPrefix(clean, "/dev/shm/") {
			return false, ""
		}
		return true, cand
	}
	return false, ""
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
	if strings.Contains(flat, "/proc/kcore") {
		return true, "/proc/kcore"
	}
	// Per-word checks on the argv the shell will actually build (quotes removed).
	// Every word is checked, not only ones containing "/": `cat config.yaml` reads
	// the agent's install token because diagnostics run in the install directory.
	words := diagShellWords(seg)
	if len(words) == 0 {
		return false, ""
	}
	cmdName := strings.ToLower(words[0])
	for _, w := range words[1:] {
		for _, cand := range diagPathCandidates(w) {
			if hit, label := diagWordSensitive(cmdName, cand); hit {
				return true, label
			}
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
	// 大小写 / 空白 / 未知取值一律归一：原来 Mode="Strict" 会执行白名单，却因为
	// 元字符检查写的是 pol.Mode == "strict" 而整段跳过。
	pol.Mode = normalizeCmdPolicyMode(pol.Mode)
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
	// Validate the first word of EVERY command the shell will run, not only the
	// left-most one. Commands start after | || && & ; and newlines (sh), and after
	// & | in cmd.exe; splitting on each separator character regardless of quoting
	// yields a superset of the real command starts in either shell. Splitting only
	// on "|" let `systemctl status x && sh /tmp/x` (or a second line) through with
	// forceApproval=false — the same allowlist bypass the nice/renice fix closed.
	forceReason := ""
	for _, seg := range playbookCommandSegments(cmd) {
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
		// Allowlisted interpreters that can themselves run arbitrary programs.
		if reason := playbookSegmentExecRisk(first, checkSeg); reason != "" {
			if pol.Mode == "advisory" {
				return true, true, reason + "，建议人工审批后执行"
			}
			return false, true, reason + "（strict 模式拒绝）"
		}
		if forceReason == "" {
			forceReason = playbookSegmentWriteRisk(first, checkSeg)
		}
	}
	// Always scan full command for classic injection meta (even when pipes are used).
	if pol.Mode == "strict" && strings.ContainsAny(cmd, ";$<>`") {
		return false, true, "命令含注入风险元字符"
	}
	if forceReason != "" {
		return true, true, forceReason
	}
	return true, false, ""
}

// normalizeCmdPolicyMode maps a configured mode to "advisory" or "strict";
// anything that is not explicitly advisory is strict (fail closed).
func normalizeCmdPolicyMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "advisory") {
		return "advisory"
	}
	return "strict"
}

// playbookRedirectRe matches fd-duplication / combined redirections (2>&1, >&2,
// &>file, <&0) whose "&" is not a command separator.
var playbookRedirectRe = regexp.MustCompile(`[0-9]*[<>]&[0-9]*-?|&>>?`)

// playbookCommandSegments splits a playbook command at every character that can
// start a new command (| & ; newline). fd redirections are neutralised first so
// `cmd 2>&1` stays one segment.
func playbookCommandSegments(cmd string) []string {
	cmd = playbookRedirectRe.ReplaceAllString(cmd, " ")
	return strings.FieldsFunc(cmd, func(r rune) bool {
		return r == '|' || r == '&' || r == ';' || r == '\n' || r == '\r'
	})
}

var (
	awkSystemRe = regexp.MustCompile(`(?i)\bsystem\s*\(`)
	// sed `e` command / s///e flag execute the pattern space as a shell command.
	sedExecRe = regexp.MustCompile(`(^|[;{}\s'"0-9$/!])e(\s|$|['";}])|/[gpiImM0-9]*e[gpiImM0-9]*(\s|$|['";}])`)
	// sed -i / --in-place and the w command / s///w flag write files.
	sedWriteRe = regexp.MustCompile(`(^|\s)(-[a-zA-Z]*i|--in-place)|(^|[;{}\s'"0-9$/!])w\s|/[gpiImM0-9]*w\s`)
)

// playbookSegmentExecRisk reports allowlisted text processors used as exec
// trampolines: awk's system(), sed's e command / e flag.
func playbookSegmentExecRisk(first, seg string) string {
	rest := skipShellWord(seg)
	switch first {
	case "awk", "gawk", "mawk", "nawk":
		if awkSystemRe.MatchString(rest) {
			return "awk system() 可执行任意命令"
		}
	case "sed", "gsed":
		if sedExecRe.MatchString(rest) {
			return "sed e 命令 / s///e 标志可执行任意命令"
		}
	}
	return ""
}

// playbookSegmentWriteRisk reports in-place file edits that should go through a
// human approval even when the command is allowlisted.
func playbookSegmentWriteRisk(first, seg string) string {
	switch first {
	case "sed", "gsed":
		if sedWriteRe.MatchString(skipShellWord(seg)) {
			return "sed -i / w 会改写文件，建议人工审批后执行"
		}
	}
	return ""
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
