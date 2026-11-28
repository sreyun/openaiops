package main

import (
	"os/exec"
	"strings"
	"testing"
)

// r1-3 / r1-4 / r1-5: command output keeps its line and tab structure, so the
// multi-line parsers behind cmdOut (df, ss, ps, dpkg-query, rpm, find …) work.
func TestDecodeCmdOutKeepsLines(t *testing.T) {
	got := decodeCmdOut([]byte("openssl\t3.0.2-0ubuntu1\r\nbash\t5.1-6\r\n\x00\x07"))
	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	if f := strings.Split(lines[0], "\t"); len(f) != 2 || f[0] != "openssl" || f[1] != "3.0.2-0ubuntu1" {
		t.Fatalf("fields = %q", f)
	}
	if strings.ContainsAny(got, "\r\x00\x07") {
		t.Fatalf("control characters kept: %q", got)
	}
}

// r1-6: a negative chunk size is a parse failure, not a panic.
func TestDechunkRejectsNegativeSize(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("dechunk panicked: %v", r)
		}
	}()
	if _, done := dechunk([]byte("-1\r\nabc\r\n0\r\n\r\n")); done {
		t.Fatal("negative chunk accepted")
	}
	req := []byte("POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n-1\r\nabc\r\n0\r\n\r\n")
	if _, ok := parseReqCompleteT(req, false, true); ok {
		t.Fatal("malformed chunked request reported complete")
	}
}

// r1-7: a request whose body exceeds the reassembly cap completes with its
// head and the body prefix instead of waiting for bytes that never arrive.
func TestParseReqCompleteCappedBody(t *testing.T) {
	req := []byte("POST /api/upload HTTP/1.1\r\nHost: files.example.com\r\nContent-Length: 10240\r\n\r\n" + strings.Repeat("a", 4000))
	if _, ok := parseReqCompleteT(req, false, false); ok {
		t.Fatal("incomplete body reported complete without the cap")
	}
	h, ok := parseReqCompleteT(req, true, false)
	if !ok || h.method != "POST" || h.host != "files.example.com" || h.path != "/api/upload" || len(h.body) != 4000 {
		t.Fatalf("capped request: ok=%v %+v (body %d)", ok, h, len(h.body))
	}
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 99999\r\n\r\nhello")
	sh, ok := parseRespCompleteT(resp, true, false)
	if !ok || sh.status != 200 || sh.body != "hello" {
		t.Fatalf("capped response: ok=%v %+v", ok, sh)
	}
}

// r1-2: the Linux update helper stays valid shell and only applies the cgroup
// filter when systemd really manages the unit.
func TestLinuxUpdateHelperShellSyntax(t *testing.T) {
	sh, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	script := buildLinuxAgentRestartScript("/opt/aiops-agent/aiops-agent", "/opt/aiops-agent", "/opt/aiops-agent/config.yaml", "aiops-agent")
	if !strings.Contains(script, "agent_unit_managed && _cg=1") || !strings.Contains(script, "kill_agent_exe") {
		t.Fatal("helper lacks the systemd-aware liveness check")
	}
	if strings.Contains(script, "pkill -x aiops-agent 2>/dev/null || pkill -f") {
		t.Fatal("fallback still kills every aiops-agent process")
	}
	cmd := exec.Command(sh, "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v\n%s", err, out)
	}
}

// r1-11: typographic single quotes are PowerShell quote delimiters too.
func TestPSSingleQuoteUnicodeQuotes(t *testing.T) {
	got := psSingleQuote("a'b’$(calc)‘c")
	if got != "a''b’’$(calc)‘‘c" {
		t.Fatalf("got %q", got)
	}
}
