//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// r1-12: the self-update work dir ends up writable only by SYSTEM and
// Administrators, whatever ACL or owner it had before.
func TestSecureWindowsAdminDir(t *testing.T) {
	d := filepath.Join(t.TempDir(), "aiops-agent-update")
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(d, "planted.ps1"), []byte("x"), 0o644)
	if err := secureWindowsAdminDir(d); err != nil {
		t.Skipf("needs administrator rights: %v", err)
	}
	out, err := exec.Command("icacls", d).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(strings.TrimPrefix(ln, d))
		if ln == "" || !strings.Contains(ln, ":(") {
			continue
		}
		if !strings.Contains(ln, "SYSTEM") && !strings.Contains(ln, "Administrators") && !strings.Contains(ln, "S-1-5-18") && !strings.Contains(ln, "S-1-5-32-544") {
			t.Fatalf("unexpected ACE left: %q\n%s", ln, s)
		}
	}
}
