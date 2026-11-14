package main

import (
	"strings"
	"testing"

	"aiops-monitor/shared"
)

func TestLoopVerifySignalKind(t *testing.T) {
	cases := []struct {
		inc  Incident
		want string
	}{
		{Incident{Type: "diskio", Title: "disk io high"}, "diskio"},
		{Incident{Type: "iops"}, "iops"},
		{Incident{Type: "disk", Title: "disk full"}, "disk"},
		{Incident{Type: "memory"}, "memory"},
		{Incident{Type: "load"}, "load"},
		{Incident{Type: "", Key: "h1/diskio/", Title: "x"}, "diskio"},
		{Incident{Type: "", Title: "磁盘IO 打满"}, "diskio"},
		{Incident{Type: "", Title: "upload service slow"}, ""},
		{Incident{Type: "", Title: "CPU 飙高"}, "cpu"},
	}
	for _, c := range cases {
		if got := loopVerifySignalKind(c.inc); got != c.want {
			t.Errorf("loopVerifySignalKind(%+v) = %q, want %q", c.inc, got, c.want)
		}
	}
}

// r1-14: a disk-IO incident is verified against IO utilisation, not capacity. It
// used to match "disk", compare DiskPercent and report 「磁盘已回落」 while IO was
// still saturated.
func TestLoopVerifyDiskIOUsesIOUtilisation(t *testing.T) {
	srv, _ := newTestServer(t)
	const fp = "fp-ioioioioioioioioioioioioioioioioio"
	_ = srv.store.RegisterHost("host-io", "io-node", fp)
	_, _ = srv.store.UpsertAuthenticated(shared.Report{HostID: "host-io", Hostname: "io-node", Fingerprint: fp,
		Metrics: shared.Metrics{DiskPercent: 20, DiskIOUtilPercent: 99, CPUCores: 4, Load5: 1}}, fp)

	ok, notes := srv.loopVerifyHostSignals(Incident{HostID: "host-io", Type: "diskio", Title: "disk io saturated"})
	if ok {
		t.Fatalf("IO still saturated but verification passed: %v", notes)
	}
	joined := strings.Join(notes, ";")
	if !strings.Contains(joined, "IO") || strings.Contains(joined, "磁盘已回落") {
		t.Fatalf("verification judged the wrong signal: %v", notes)
	}

	ok, notes = srv.loopVerifyHostSignals(Incident{HostID: "host-io", Type: "disk", Title: "disk full"})
	if !ok {
		t.Fatalf("disk capacity is fine (20%%), expected pass: %v", notes)
	}
}
