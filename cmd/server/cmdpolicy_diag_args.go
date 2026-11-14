package main

import (
	"fmt"
	"regexp"
	"strings"
)

// diagArgsReadOnly rejects the write / destructive OPTIONS of commands that sit on
// the read-only diagnostic allowlist (evaluateDiagCommand).
//
// The allowlist only checks the command NAME, but several of those "read-only"
// tools have flags that write files, change system state or even execute other
// programs — and run_diagnostic executes on the managed host (usually as root),
// reachable by any MCP token with the "sre" scope and by prompt-injected AI:
//
//	cat /dev/null | sort -o /etc/passwd     sort -o overwrites any file;
//	                                        --compress-program EXECUTES a program
//	uniq /etc/hosts /etc/passwd             2nd operand is an OUTPUT file
//	journalctl --vacuum-time=1s / --rotate  deletes the system journal
//	dmesg -C / dmesg -n 1                   clears the ring buffer / console level
//	date -s ... / date 010100002020         sets the system clock
//	hostname evil                           renames the host
//	ss -K dst 10.0.0.5                      force-kills live connections
//	sar -o /etc/x 1 1                       writes a data file anywhere
//	kubectl get secrets -o yaml             dumps cluster secrets
//
// Rules are conservative: an ambiguous form (option clusters, abbreviated GNU
// long options, options after "--") is rejected rather than parsed optimistically.
//
// Arguments are compared in the form the shell hands to the program
// (diagShellWords): sh drops quotes INSIDE a word, so --"output"=F, vacuum"-time,
// 01010000""20 and sec""rets reach the tool as --output=F, vacuum-time,
// 0101000020 and secrets. Trimming quotes only at the ends of a token (as before)
// let every one of those through.
func diagArgsReadOnly(command string) (bool, string) {
	for _, seg := range strings.Split(command, "|") {
		toks := diagShellWords(seg)
		if len(toks) == 0 {
			continue
		}
		name := strings.ToLower(toks[0])
		if reason := diagArgViolation(name, toks[1:]); reason != "" {
			return false, fmt.Sprintf("诊断命令 %q 使用了写入/破坏性参数（%s），只读诊断通道已拦截", strings.TrimSpace(seg), reason)
		}
	}
	return true, ""
}

// diagShellWords splits one pipeline segment into the argv /bin/sh would build.
// Only ' and " quoting can occur here ($ ` \ are rejected by evaluateDiagCommand),
// so a word is the concatenation of its quoted and unquoted pieces with the quote
// characters removed. When quotes do not balance inside the segment (the caller
// split on a "|" that sat inside quotes), it falls back to whitespace fields with
// every quote character dropped — a view that can only make the checks stricter.
func diagShellWords(seg string) []string {
	var words []string
	var cur strings.Builder
	inWord := false
	quote := rune(0)
	for _, r := range seg {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inWord = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\v' || r == '\f':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		fields := strings.Fields(seg)
		out := make([]string, 0, len(fields))
		for _, f := range fields {
			out = append(out, strings.Map(func(r rune) rune {
				if r == '"' || r == '\'' {
					return -1
				}
				return r
			}, f))
		}
		return out
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// dateSetOperand matches the positional form that SETS the clock:
// [MMDDhhmm[[CC]YY][.ss]] (GNU and BSD date).
var dateSetOperand = regexp.MustCompile(`^[0-9]{8}([0-9]{2}){0,2}(\.[0-9]{2})?$`)

// winSortSwitch matches Windows sort.exe's output / temp-dir switches (/O[UTPUT],
// /T[EMPORARY]): run_diagnostic on a Windows host goes through cmd /c, where
// "sort /o C:/x" overwrites a file just like GNU sort -o.
var winSortSwitch = regexp.MustCompile(`(?i)^/(o|t)[a-z]*$`)

func diagArgViolation(name string, args []string) string {
	switch name {
	case "sort":
		if shortOptHas(args, "oT", "kSt") ||
			longOptHas(args, "output", "compress-program", "temporary-directory", "random-source", "files0-from") {
			return "sort -o/--output/--compress-program/-T/--random-source/--files0-from"
		}
		for _, a := range args {
			if winSortSwitch.MatchString(a) {
				return "sort /o /t（Windows 输出文件 / 临时目录）"
			}
		}
	case "wc", "du":
		// --files0-from 把文件内容当文件名读，内容会原样出现在报错里。
		if longOptHas(args, "files0-from") {
			return name + " --files0-from"
		}
	case "uniq":
		if uniqHasOutputOperand(args) {
			return "uniq 的第二个操作数是输出文件"
		}
	case "sar":
		if shortOptHas(args, "o", "fiseIPmn") {
			return "sar -o"
		}
	case "journalctl":
		if longOptHas(args, "vacuum-size", "vacuum-time", "vacuum-files", "rotate", "flush", "sync",
			"relinquish-var", "smart-relinquish-var", "setup-keys", "update-catalog") {
			return "journalctl --vacuum-*/--rotate/--flush 等"
		}
	case "dmesg":
		if shortOptHas(args, "cCnDE", "lfsF") || longOptHas(args, "clear", "read-clear", "console-level", "console-off", "console-on") {
			return "dmesg -c/-C/-n/-D/-E"
		}
	case "date":
		if shortOptHas(args, "s", "dfIr") || longOptHas(args, "set") {
			return "date -s/--set"
		}
		for _, a := range args {
			if dateSetOperand.MatchString(a) {
				return "date MMDDhhmm 设置时间"
			}
		}
		if dateHasPositionalOperand(args) {
			// GNU/BSD date 的位置参数只有 +FORMAT 与"设置时间"两种；Windows 上 date 是
			// cmd 内建命令，除 /t 外的任何参数都会直接改系统日期。
			return "date 位置参数（设置系统时间）"
		}
	case "hostname":
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				return "hostname <新主机名>"
			}
		}
		if shortOptHas(args, "Fb", "") || longOptHas(args, "file", "boot") {
			return "hostname -F/-b"
		}
	case "ss":
		if shortOptHas(args, "KD", "AfFN") || longOptHas(args, "kill", "diag") {
			return "ss -K/--kill/-D"
		}
	case "kubectl":
		if len(args) > 0 && strings.EqualFold(args[0], "get") {
			for _, a := range args[1:] {
				if strings.Contains(strings.ToLower(a), "secret") {
					return "kubectl get secrets"
				}
			}
		}
	}
	return ""
}

// shortOptHas reports whether any single-dash option cluster contains one of the
// letters in bad. Walking stops at the first letter in argTaking, because the rest
// of the cluster is that option's argument (e.g. date -Iseconds, dmesg -lcrit).
//
// "--" is NOT treated as end-of-options: it may itself be the value of an option
// that takes one (sort --random-source -- -o FILE), in which case everything after
// it is still parsed as options. Checking past it can only over-reject.
func shortOptHas(args []string, bad, argTaking string) bool {
	for _, a := range args {
		if len(a) < 2 || a[0] != '-' || a[1] == '-' {
			continue
		}
		for _, c := range a[1:] {
			if strings.ContainsRune(bad, c) {
				return true
			}
			if strings.ContainsRune(argTaking, c) {
				break
			}
		}
	}
	return false
}

// longOptHas reports whether any --option names one of the given long options,
// including the unambiguous abbreviations getopt_long accepts (--out → --output).
// Like shortOptHas it keeps scanning past "--".
func longOptHas(args []string, names ...string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		n := a[2:]
		if i := strings.IndexByte(n, '='); i >= 0 {
			n = n[:i]
		}
		if n == "" {
			continue
		}
		for _, name := range names {
			if strings.HasPrefix(name, n) {
				return true
			}
		}
	}
	return false
}

// dateHasPositionalOperand reports whether date got a positional argument other
// than +FORMAT (GNU/BSD: the clock-setting operand) or /t (Windows display form).
// Values of the argument-taking options -d/-r/-f (and --date/--reference/--file/
// --rfc-3339 without "=") are skipped.
func dateHasPositionalOperand(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "" || a == "--":
			continue
		case strings.HasPrefix(a, "--"):
			n := a[2:]
			if strings.Contains(n, "=") {
				continue
			}
			for _, name := range []string{"date", "reference", "file", "rfc-3339"} {
				if strings.HasPrefix(name, n) {
					i++ // separate value
					break
				}
			}
		case a[0] == '-':
			// Short cluster: an arg-taking letter consumes the rest of the cluster,
			// or the next word when it ends the cluster (date -ud yesterday).
			for j := 1; j < len(a); j++ {
				if strings.IndexByte("drf", a[j]) >= 0 {
					if j == len(a)-1 {
						i++
					}
					break
				}
			}
		case a[0] == '+':
			continue
		case strings.EqualFold(a, "/t"):
			continue
		default:
			return true
		}
	}
	return false
}

// diagRecursiveRead reports recursive-read options of the content readers on the
// diagnostic allowlist. grep -r /etc prints /etc/shadow lines although the only
// path the sensitive-path gate ever sees is "/etc".
func diagRecursiveRead(name string, args []string) string {
	if name != "grep" && name != "egrep" && name != "fgrep" {
		return ""
	}
	if longOptHas(args, "recursive", "dereference-recursive") {
		return "grep --recursive"
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			n, val, hasVal := strings.Cut(a[2:], "=")
			if n != "" && strings.HasPrefix("directories", n) {
				if !hasVal && i+1 < len(args) {
					val = args[i+1]
					i++
				}
				if strings.HasPrefix(strings.ToLower(val), "rec") {
					return "grep --directories=recurse"
				}
			}
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue
		}
		for j := 1; j < len(a); j++ {
			c := a[j]
			if c == 'r' || c == 'R' {
				return "grep -r/-R"
			}
			if strings.IndexByte("ABCDdefm", c) >= 0 {
				if c == 'd' {
					val := a[j+1:]
					if val == "" && i+1 < len(args) {
						val = args[i+1]
					}
					if strings.HasPrefix(strings.ToLower(val), "rec") {
						return "grep -d recurse"
					}
				}
				if j == len(a)-1 {
					i++ // the value is the next word
				}
				break
			}
		}
	}
	return ""
}

// uniqHasOutputOperand reports whether uniq got a second operand ([INPUT [OUTPUT]]).
func uniqHasOutputOperand(args []string) bool {
	positional := 0
	endOfOpts := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !endOfOpts {
			switch {
			case a == "--":
				endOfOpts = true
				continue
			case a == "-f" || a == "-s" || a == "-w" ||
				a == "--skip-fields" || a == "--skip-chars" || a == "--check-chars":
				i++ // option value
				continue
			case len(a) > 1 && a[0] == '-':
				continue
			}
		}
		positional++
	}
	return positional >= 2
}
