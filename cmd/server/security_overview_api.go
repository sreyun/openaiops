package main

import (
	"net/http"
	"strings"
	"time"
)

func (s *Server) handleSecurityOverview(w http.ResponseWriter, r *http.Request) {
	hostCfg := s.cfg.HostSecurity()
	webCfg := s.cfg.WebSecurity()

	// 主机组授权受限的账号只统计自己范围内的主机（与主机安全列表/汇总口径一致）；
	// nil 表示不受限。Web 目标不归属主机，不按主机范围过滤。
	canHost := s.listHostAccess(r)
	counts := s.countOpenSecurityFindingsDetail(canHost)
	hostRunning, hostStuck := s.hostSec.scanActivity(hostCfg.TimeoutSec, canHost)
	webRunning, webStuck := s.webSec.scanActivity(webCfg.TimeoutSec)

	hostSched := scheduleHealthFromPlaybook(hostCfg.Enabled, hostCfg.Schedule)
	webScheduled := 0
	for _, t := range webCfg.Targets {
		if t.Enabled && t.Schedule != nil && t.Schedule.Enabled {
			webScheduled++
		}
	}
	webSched := map[string]any{
		"enabled":           webScheduled > 0,
		"scheduled_targets": webScheduled,
		"total_targets":     len(webCfg.Targets),
	}
	healthy := (!hostSched["enabled"].(bool) || hostSched["healthy"].(bool)) &&
		(webScheduled == 0 || webSched["enabled"].(bool))

	writeJSON(w, http.StatusOK, map[string]any{
		"open_critical":      counts.Critical,
		"open_high":          counts.High,
		"host_open_critical": counts.HostCritical,
		"host_open_high":     counts.HostHigh,
		"web_open_critical":  counts.WebCritical,
		"web_open_high":      counts.WebHigh,
		"schedule": map[string]any{
			"healthy": healthy,
			"host":    hostSched,
			"web":     webSched,
		},
		"scans": map[string]any{
			"host_running":  hostRunning,
			"web_running":   webRunning,
			"host_stuck":    hostStuck,
			"web_stuck":     webStuck,
			"total_running": hostRunning + webRunning,
			"total_stuck":   hostStuck + webStuck,
		},
	})
}

type openSecurityCounts struct {
	Critical, High         int
	HostCritical, HostHigh int
	WebCritical, WebHigh   int
}

// countOpenSecurityFindingsDetail counts open critical/high findings from the
// latest completed scan of every host and web target.
//
//   - canHost (nil = unrestricted) limits host findings to the caller's host scope;
//   - hosts no longer in the store and web targets no longer configured are
//     skipped, otherwise their last scan keeps the KPI up forever while the
//     drill-down pages (which only list existing hosts/targets) show nothing.
//
// The scan maps are only snapshotted under their locks; host-scope, store and
// finding-status lookups run after the locks are released.
func (s *Server) countOpenSecurityFindingsDetail(canHost func(string) bool) openSecurityCounts {
	var out openSecurityCounts
	type hostSnap struct {
		hostID   string
		findings []HostFinding
	}
	s.hostSec.mu.Lock()
	hostScans := make([]hostSnap, 0, len(s.hostSec.lastByHost))
	for _, scan := range s.hostSec.lastByHost {
		if scan == nil || scan.Status != "completed" {
			continue
		}
		// Findings slices are replaced wholesale, never mutated in place, so the
		// header taken under the lock stays valid after it is released.
		hostScans = append(hostScans, hostSnap{hostID: scan.HostID, findings: scan.Findings})
	}
	s.hostSec.mu.Unlock()
	for _, hs := range hostScans {
		if s.store != nil {
			if _, ok := s.store.GetHost(hs.hostID); !ok {
				continue // 主机已删除
			}
		}
		if canHost != nil && !canHost(hs.hostID) {
			continue
		}
		findings := mergeHostFindingStatus(s.secFindings, hs.hostID, hs.findings)
		for _, f := range findings {
			if !findingOpen(f.Status) {
				continue
			}
			switch strings.ToLower(f.Level) {
			case "critical", "crit":
				out.Critical++
				out.HostCritical++
			case "high":
				out.High++
				out.HostHigh++
			}
		}
	}

	targets := map[string]bool{}
	for _, t := range s.cfg.WebSecurity().Targets {
		targets[t.ID] = true
	}
	type webSnap struct {
		targetID   string
		finishedAt int64
		findings   []WebFinding
	}
	latestWeb := map[string]webSnap{}
	s.webSec.mu.Lock()
	for _, sc := range s.webSec.scans {
		if sc == nil || sc.Status != "completed" || !targets[sc.TargetID] {
			continue // 未完成，或目标已删除
		}
		prev, ok := latestWeb[sc.TargetID]
		if !ok || sc.FinishedAt > prev.finishedAt {
			latestWeb[sc.TargetID] = webSnap{targetID: sc.TargetID, finishedAt: sc.FinishedAt, findings: sc.Findings}
		}
	}
	s.webSec.mu.Unlock()
	for _, sc := range latestWeb {
		findings := mergeWebFindingStatus(s.secFindings, sc.targetID, sc.findings)
		for _, f := range findings {
			if !findingOpen(f.Status) {
				continue
			}
			switch strings.ToLower(f.Severity) {
			case "critical", "crit":
				out.Critical++
				out.WebCritical++
			case "high":
				out.High++
				out.WebHigh++
			}
		}
	}
	return out
}

func scheduleHealthFromPlaybook(enabled bool, sc *PlaybookSchedule) map[string]any {
	out := map[string]any{
		"enabled": false,
		"healthy": true,
		"kind":    "",
	}
	if !enabled || sc == nil || !sc.Enabled {
		return out
	}
	out["enabled"] = true
	out["kind"] = sc.Kind
	switch sc.Kind {
	case "interval":
		if sc.IntervalMin < 15 {
			out["healthy"] = false
			out["detail"] = "interval below 15m minimum"
		}
	case "daily", "weekly":
		if _, ok := parseHHMM(sc.At); !ok {
			out["healthy"] = false
			out["detail"] = "invalid schedule time"
		}
	default:
		out["healthy"] = false
		out["detail"] = "unknown schedule kind"
	}
	return out
}

func findingOpen(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "resolved", "false_positive", "ack", "accepted":
		return false
	default:
		return true
	}
}

// scanActivity counts running / stuck host scans. canHost (nil = all) limits
// the count to the caller's host scope; it is evaluated after the lock is
// released so no store/config lookups run under m.mu.
func (m *hostSecurityManager) scanActivity(timeoutSec int, canHost func(string) bool) (running, stuck int) {
	if timeoutSec <= 0 {
		timeoutSec = 180
	}
	grace := int64(60)
	limit := int64(timeoutSec) + grace
	now := time.Now().Unix()
	type runSnap struct {
		hostID    string
		startedAt int64
	}
	m.mu.Lock()
	runs := make([]runSnap, 0, 8)
	for _, sc := range m.scans {
		if sc == nil || sc.Status != "running" {
			continue
		}
		runs = append(runs, runSnap{hostID: sc.HostID, startedAt: sc.StartedAt})
	}
	m.mu.Unlock()
	for _, rs := range runs {
		if canHost != nil && !canHost(rs.hostID) {
			continue
		}
		running++
		if rs.startedAt > 0 && now-rs.startedAt > limit {
			stuck++
		}
	}
	return running, stuck
}

func (m *webScanManager) scanActivity(timeoutSec int) (running, stuck int) {
	if timeoutSec <= 0 {
		timeoutSec = 300
	}
	grace := int64(120)
	limit := int64(timeoutSec) + grace
	now := time.Now().Unix()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, sc := range m.scans {
		if sc == nil || sc.Status != "running" {
			continue
		}
		running++
		if sc.StartedAt > 0 && now-sc.StartedAt > limit {
			stuck++
		}
	}
	return running, stuck
}
