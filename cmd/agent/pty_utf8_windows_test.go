//go:build windows

package main

import "testing"

// r1-5: valid UTF-8 split inside a multi-byte character is held back, not
// re-decoded as the ANSI code page.
func TestEnsureUTF8HoldSplitUTF8(t *testing.T) {
	full := []byte("磁盘使用率正常 └── 目录")
	cut := len(full) - 2 // inside the last character
	out, hold := ensureUTF8Hold(full[:cut])
	if string(out) != "磁盘使用率正常 └── 目" {
		t.Fatalf("out = %q", out)
	}
	out2, hold2 := ensureUTF8Hold(append(hold, full[cut:]...))
	if string(out2) != "录" || len(hold2) != 0 {
		t.Fatalf("second chunk = %q hold=%q", out2, hold2)
	}
}
