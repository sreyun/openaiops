//go:build windows

package shared

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Invoke-VersionProbe must time out (and kill) a binary that never exits while
// holding its pipes open, instead of blocking on synchronous ReadToEnd forever.
func TestWindowsVersionProbeTimesOut(t *testing.T) {
	ps, err := exec.LookPath("powershell.exe")
	if err != nil {
		t.Skip("powershell not available")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go toolchain not available")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\n\nimport (\n\t\"fmt\"\n\t\"time\"\n)\n\nfunc main() {\n\tfmt.Println(\"hanging\")\n\ttime.Sleep(time.Minute)\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "hang.exe")
	build := exec.Command(goBin, "build", "-o", exe, src)
	build.Dir = dir
	build.Env = append(os.Environ(), "GO111MODULE=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("cannot build helper: %v %s", err, out)
	}
	script := filepath.Join(dir, "probe.ps1")
	body := WindowsVersionProbePS + "\n" +
		"$r = Invoke-VersionProbe -File '" + exe + "' -TimeoutSec 2\n" +
		"Write-Output ('EXIT=' + $r.ExitCode + ' OUT=' + $r.Output)\n"
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, _ := exec.Command(ps, "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script).CombinedOutput()
	el := time.Since(start)
	s := string(out)
	if el > 25*time.Second {
		t.Fatalf("probe blocked for %s (timeout never fired): %s", el, s)
	}
	if !strings.Contains(s, "EXIT=-1") || !strings.Contains(s, "timed out") {
		t.Fatalf("hung binary not reported as timeout: %s", s)
	}
}
