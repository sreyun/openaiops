//go:build windows

package main

import (
	"strings"
	"testing"
)

// r1-11: a non-GUID vm_id never reaches the PowerShell text, and a VM name
// with typographic quotes cannot close the string.
func TestHyperVVMSelectPSInjection(t *testing.T) {
	ps := hypervVMSelectPS("’$(Start-Process calc)’", "")
	if strings.Contains(ps, "Start-Process") {
		t.Fatalf("vm id injected: %s", ps)
	}
	ok := hypervVMSelectPS("6F1D2C3B-1A2B-4C5D-8E9F-0123456789AB", "")
	if !strings.Contains(ok, "-Id '6F1D2C3B-1A2B-4C5D-8E9F-0123456789AB'") {
		t.Fatalf("valid id rejected: %s", ok)
	}
	byName := hypervVMSelectPS("", "web’; Stop-Computer; ’")
	if !strings.Contains(byName, "web’’; Stop-Computer; ’’'") {
		t.Fatalf("name not escaped: %s", byName)
	}
}
