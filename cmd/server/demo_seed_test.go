package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDemoSeedPopulatesAndIsIdempotent(t *testing.T) {
	t.Setenv("AIOPS_DEMO_USER", "demo")
	t.Setenv("AIOPS_DEMO_PASSWORD", "Demo@2026")
	t.Setenv("AIOPS_DEMO_SEED", "1")
	srv, _ := newTestServer(t)
	dir := t.TempDir()
	srv.setupDemoMode(dir)

	countDemoHosts := func() (total, offline int) {
		srv.store.mu.RLock()
		defer srv.store.mu.RUnlock()
		now := time.Now().Unix()
		for id, h := range srv.store.hosts {
			if strings.HasPrefix(id, demoHostIDPrefix) {
				total++
				if now-h.LastSeen > 3600 {
					offline++
				}
			}
		}
		return
	}
	total, offline := countDemoHosts()
	if total != len(demoFleet) || offline != 2 {
		t.Fatalf("demo hosts = %d (offline %d), want %d (offline 2)", total, offline, len(demoFleet))
	}
	if _, err := os.Stat(filepath.Join(dir, demoSeedMarker)); err != nil {
		t.Fatalf("seed marker not written: %v", err)
	}
	nInc, nTk, nLogs := len(srv.incidents.List()), len(srv.tickets.List("")), srv.logs.count()
	if nInc < 9 || nTk < 10 || nLogs < len(demoFleet)*50 {
		t.Fatalf("history too small: incidents=%d tickets=%d logs=%d", nInc, nTk, nLogs)
	}
	nChecks, nSLO, nEdges, nSvc := len(srv.cfg.Checks()), len(srv.cfg.SLOs()), len(srv.cfg.TopologyEdges()), len(srv.cfg.BusinessServices())
	if nChecks < 8 || nSLO < 4 || nEdges < 16 || nSvc < 7 {
		t.Fatalf("config not seeded: checks=%d slos=%d edges=%d services=%d", nChecks, nSLO, nEdges, nSvc)
	}
	folders, assign := srv.cfg.hostFoldersSnapshot()
	if findFolderNode(folders, demoFolderProd) == nil || assign["demo-mysql-01"] != "demo-f-db" {
		t.Fatalf("asset tree not seeded (mysql-01 → %q)", assign["demo-mysql-01"])
	}
	for _, u := range []string{"zhangwei", "lina", "wangqiang", "chenjing"} {
		if _, ok := srv.cfg.UserByName(u); !ok {
			t.Fatalf("demo user %s missing", u)
		}
	}

	// A restart must not duplicate history or config.
	srv.setupDemoMode(dir)
	if len(srv.incidents.List()) != nInc || len(srv.tickets.List("")) != nTk {
		t.Fatalf("restart duplicated history: incidents %d→%d tickets %d→%d", nInc, len(srv.incidents.List()), nTk, len(srv.tickets.List("")))
	}
	if len(srv.cfg.Checks()) != nChecks || len(srv.cfg.SLOs()) != nSLO || len(srv.cfg.TopologyEdges()) != nEdges {
		t.Fatal("restart duplicated config objects")
	}
	if total2, _ := countDemoHosts(); total2 != total {
		t.Fatalf("restart changed host count %d→%d", total, total2)
	}
}

func TestDemoMetricsRangesAndAnomalies(t *testing.T) {
	epoch := time.Date(2026, 11, 25, 15, 0, 0, 0, time.Local).Unix()
	byName := map[string]demoHostSpec{}
	for _, h := range demoFleet {
		byName[h.Name] = h
		for _, dt := range []int64{-7 * 86400, -3600, 0, 3600, 2 * 86400} {
			m := demoMetrics(h, epoch+dt, epoch)
			if m.CPUPercent <= 0 || m.CPUPercent > 100 || m.MemPercent <= 0 || m.MemPercent > 100 ||
				m.DiskPercent <= 0 || m.DiskPercent > 100 || m.MemUsed > m.MemTotal || m.DiskUsed > m.DiskTotal {
				t.Fatalf("%s at %+d: out-of-range metrics %+v", h.Name, dt, m)
			}
			if m.CPUCores != h.Cores || len(m.Disks) != len(h.Disks) || len(m.GPUs) != h.GPUs {
				t.Fatalf("%s: shape mismatch", h.Name)
			}
		}
	}
	// Deterministic: backfill and live render the same point.
	a := demoMetrics(byName["web-01"], epoch-1234, epoch)
	b := demoMetrics(byName["web-01"], epoch-1234, epoch)
	if a.CPUPercent != b.CPUPercent || a.NetRecvRate != b.NetRecvRate {
		t.Fatal("demoMetrics is not deterministic")
	}
	// The anomalous hosts sit in alert territory at seeding time (15:00, a weekday).
	if m := demoMetrics(byName["web-03"], epoch, epoch); m.CPUPercent < 85 {
		t.Errorf("web-03 cpu_hot = %.1f, want >= 85", m.CPUPercent)
	}
	if m := demoMetrics(byName["app-03"], epoch, epoch); m.MemPercent < 85 {
		t.Errorf("app-03 mem_leak = %.1f, want >= 85", m.MemPercent)
	}
	if m := demoMetrics(byName["kafka-02"], epoch, epoch); m.DiskPercent < 90 {
		t.Errorf("kafka-02 disk_full = %.1f, want >= 90", m.DiskPercent)
	}
	if m := demoMetrics(byName["web-05"], epoch, epoch); m.NetConns < 5000 {
		t.Errorf("web-05 conn_surge = %d, want >= 5000", m.NetConns)
	}
	if m := demoMetrics(byName["web-01"], epoch, epoch); m.CPUPercent > 70 || m.MemPercent > 80 {
		t.Errorf("healthy web-01 looks unhealthy: cpu=%.1f mem=%.1f", m.CPUPercent, m.MemPercent)
	}
}

func TestDemoLogLines(t *testing.T) {
	levels := map[string]int{}
	for _, h := range demoFleet {
		for k := uint64(0); k < 50; k++ {
			l := demoLogLine(h, 1_800_000_000+int64(k)*37, k*31)
			if l.Message == "" || l.Source == "" || strings.Contains(l.Message, "%!") {
				t.Fatalf("%s: bad log line %+v", h.Name, l)
			}
			levels[l.Level]++
		}
	}
	if levels["info"] == 0 || levels["warn"] == 0 || levels["error"] == 0 || levels["info"] < levels["error"] {
		t.Fatalf("unexpected level mix %v", levels)
	}
}
