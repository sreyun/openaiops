package main

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"aiops-monitor/shared"
)

// r1-4: every spelling flag.Parse accepts for -config must be honoured by the
// pre-parse scan, and the values of other flags must not be mistaken for it.
func TestArgsConfigPathAllSpellings(t *testing.T) {
	cases := []struct {
		args []string
		want string
		ok   bool
	}{
		{[]string{"-config", "/a.yaml"}, "/a.yaml", true},
		{[]string{"--config", "/b.yaml"}, "/b.yaml", true},
		{[]string{"-config=/c.yaml"}, "/c.yaml", true},
		{[]string{"--config=/d.yaml", "--install-service"}, "/d.yaml", true},
		{[]string{"--token", "--config", "--server", "http://x"}, "", false}, // "--config" is the token's value
		{[]string{"--config", "/e.yaml", "--config=/f.yaml"}, "/f.yaml", true},
		{[]string{"run", "--config", "/g.yaml"}, "", false}, // stops at the first non-flag
		{[]string{"--", "--config", "/h.yaml"}, "", false},
	}
	for _, c := range cases {
		got, ok := argsConfigPath(c.args)
		if got != c.want || ok != c.ok {
			t.Errorf("argsConfigPath(%q) = %q,%v want %q,%v", c.args, got, ok, c.want, c.ok)
		}
	}
}

// r1-11: the http→https config upgrade rewrites only whole URL values, never a
// different URL that merely shares the prefix.
func TestReplaceConfigURLTokenWholeValuesOnly(t *testing.T) {
	in := "server: http://mon\nservers:\n  - server: \"http://mon/\"\n  - server: http://mon-dr:8529\nbmc_url: http://mon.internal/redfish\n"
	got := string(replaceConfigURLToken([]byte(in), "http://mon", "https://mon"))
	want := "server: https://mon\nservers:\n  - server: \"https://mon/\"\n  - server: http://mon-dr:8529\nbmc_url: http://mon.internal/redfish\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

// r1-1: the atomic config rewrite must keep a 0600 config 0600 (it holds the
// install token, relay secret and BMC credentials).
func TestUpgradeConfigServerURLKeepsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte("server: http://mon\ntoken: secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upgradeConfigServerURL(p, "http://mon", "https://mon", io.Discard)
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "server: https://mon") {
		t.Fatalf("config not upgraded: %s", b)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", fi.Mode().Perm())
	}
}

// r1-6: the plugin-event backlog is bounded (newest kept) and a single report
// carries at most maxEventsPerReport events.
func TestPendingEventsBounded(t *testing.T) {
	a := &Agent{}
	evs := make([]shared.Event, maxPendingEvents+250)
	for i := range evs {
		evs[i].Message = strings.Repeat("x", 10)
		evs[i].Timestamp = int64(i)
	}
	evs[len(evs)-1].Message = strings.Repeat("y", maxEventMessageBytes*2)
	a.queueEventsLocked(evs, false)
	if len(a.pendingEvents) != maxPendingEvents {
		t.Fatalf("pending = %d, want %d", len(a.pendingEvents), maxPendingEvents)
	}
	if a.pendingEvents[0].Timestamp != 250 {
		t.Fatalf("oldest kept = %d, want 250 (newest kept)", a.pendingEvents[0].Timestamp)
	}
	if n := len(a.pendingEvents[len(a.pendingEvents)-1].Message); n > maxEventMessageBytes+32 {
		t.Fatalf("oversized message kept %d bytes", n)
	}
	batch := a.takeReportEventsLocked()
	if len(batch) != maxEventsPerReport || len(a.pendingEvents) != maxPendingEvents-maxEventsPerReport {
		t.Fatalf("batch=%d left=%d", len(batch), len(a.pendingEvents))
	}
	// A failed send re-queues the batch ahead of newer events, still bounded.
	a.queueEventsLocked(batch, true)
	if len(a.pendingEvents) != maxPendingEvents || a.pendingEvents[0].Timestamp != 250 {
		t.Fatalf("requeue: len=%d first=%d", len(a.pendingEvents), a.pendingEvents[0].Timestamp)
	}
}
