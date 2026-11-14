package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// gatherLiveDiagnoseEvidence pulls fresh host/alert signals into the diagnose prompt
// before the LLM runs — deterministic, no LLM round-trip.
//
// canHost is the requester's host scope (nil = unrestricted). Host-scoped users
// may diagnose platform-level incidents (HostID == ""), and for those every active
// alert used to qualify — the top five from ANY host went into the prompt and,
// as citations, straight to the client. Alerts bound to a host outside the scope
// are now skipped.
func (s *Server) gatherLiveDiagnoseEvidence(inc Incident, canHost func(hostID string) bool) (extra string, cites []RAGCitation) {
	if s == nil {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("\n\n【实时证据刷新】\n")
	n := 0
	if hid := strings.TrimSpace(inc.HostID); hid != "" && s.store != nil {
		if h, ok := s.store.GetHost(hid); ok && h != nil {
			age := time.Now().Unix() - h.LastSeen
			online := age <= 180
			line := fmt.Sprintf("- 主机 %s (%s)：心跳 %ds 前 · %s",
				firstNonEmptyOrDash(h.Hostname, hid), hid, age, map[bool]string{true: "在线", false: "离线/超时"}[online])
			b.WriteString(line + "\n")
			cites = append(cites, RAGCitation{Kind: "inspect", Source: "host:" + hid, Title: "主机心跳", Summary: line})
			n++
			if h.Latest != nil {
				m := h.Latest.Metrics
				ml := fmt.Sprintf("- 实时指标：CPU %.1f%% · Mem %.1f%% · Disk %.1f%% · Load1 %.2f",
					m.CPUPercent, m.MemPercent, m.DiskPercent, m.Load1)
				b.WriteString(ml + "\n")
				cites = append(cites, RAGCitation{Kind: "metric", Source: "host:" + hid, Title: "host.metrics", Summary: ml})
				n++
			}
			now := time.Now().Unix()
			if samples, ok := s.loadDurableHostHistory(hid, now-6*3600, now, vmNamesForMetricKeys([]string{"cpu", "memory", "disk", "load"})); ok {
				if tl := formatHostTrendLine(samples, 6); tl != "" {
					line := "- " + tl + "（VictoriaMetrics）"
					b.WriteString(line + "\n")
					cites = append(cites, RAGCitation{Kind: "metric", Source: "host:" + hid, Title: "host.trend.6h", Summary: line})
					n++
				}
			}
		}
	}
	if s.notifier != nil {
		type scoredAlert struct {
			level int
			sum   string
			key   string
			typ   string
		}
		var cand []scoredAlert
		for _, a := range s.notifier.ActiveAlerts() {
			if inc.HostID != "" && a.HostID != "" && a.HostID != inc.HostID {
				continue
			}
			if canHost != nil && a.HostID != "" && !canHost(a.HostID) {
				continue
			}
			lvl := 1
			switch strings.ToLower(a.Level) {
			case "critical", "crit", "fatal":
				lvl = 3
			case "warning", "warn":
				lvl = 2
			}
			// Prefer exact key match.
			if inc.Key != "" && alertKey(a) == inc.Key {
				lvl += 10
			}
			cand = append(cand, scoredAlert{
				level: lvl,
				sum:   fmt.Sprintf("%s %s %s", a.Level, a.Type, a.Message),
				key:   alertKey(a),
				typ:   a.Type,
			})
		}
		sort.Slice(cand, func(i, j int) bool { return cand[i].level > cand[j].level })
		firing := 0
		for _, a := range cand {
			if firing >= 5 {
				break
			}
			firing++
			b.WriteString("- 活动告警：" + a.sum + "\n")
			cites = append(cites, RAGCitation{Kind: "alert", Source: a.key, Title: a.typ, Summary: a.sum})
			n++
		}
		if firing == 0 && inc.Key != "" {
			b.WriteString("- 关联告警 key 当前未 firing（可能已恢复）\n")
			cites = append(cites, RAGCitation{Kind: "alert", Source: inc.Key, Title: "alert.cleared", Summary: "key 未 firing"})
			n++
		}
	}
	if n == 0 {
		return "", nil
	}
	return b.String(), cites
}

// loopVerifyHostSignals extends post-fix checks with live metric thresholds
// aligned to configured alert Thresholds (CPUCrit/MemCrit/DiskCrit).
func (s *Server) loopVerifyHostSignals(inc Incident) (ok bool, notes []string) {
	ok = true
	if s == nil || strings.TrimSpace(inc.HostID) == "" {
		return true, nil
	}
	if s.store == nil {
		return false, []string{"无法读取主机指标（store 不可用）"}
	}
	h, found := s.store.GetHost(inc.HostID)
	if !found || h == nil {
		return false, []string{"主机不存在，无法做指标回验"}
	}
	if h.Latest == nil {
		return false, []string{"主机无最新采样，无法做指标回验"}
	}
	m := h.Latest.Metrics
	th := StandardThresholds()
	if s.cfg != nil {
		th = s.cfg.Thresholds()
		def := StandardThresholds()
		for _, p := range []struct{ v, d *float64 }{
			{&th.CPUCrit, &def.CPUCrit}, {&th.MemCrit, &def.MemCrit}, {&th.DiskCrit, &def.DiskCrit},
			{&th.DiskIOCrit, &def.DiskIOCrit}, {&th.IOPSCrit, &def.IOPSCrit}, {&th.LoadCrit, &def.LoadCrit},
		} {
			if *p.v <= 0 {
				*p.v = *p.d
			}
		}
	}
	switch loopVerifySignalKind(inc) {
	case "cpu":
		if m.CPUPercent >= th.CPUCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("CPU 仍高（%.1f%% ≥ 严重阈值 %.0f%%）", m.CPUPercent, th.CPUCrit))
		} else {
			notes = append(notes, fmt.Sprintf("CPU 已回落（%.1f%% < %.0f%%）", m.CPUPercent, th.CPUCrit))
		}
	case "memory":
		if m.MemPercent >= th.MemCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("内存仍高（%.1f%% ≥ 严重阈值 %.0f%%）", m.MemPercent, th.MemCrit))
		} else {
			notes = append(notes, fmt.Sprintf("内存已回落（%.1f%% < %.0f%%）", m.MemPercent, th.MemCrit))
		}
	case "disk":
		// 与告警同口径：有分区明细时取最满的挂载点，而不是整机汇总值。
		usage, where := m.DiskPercent, ""
		for i, d := range m.Disks {
			if i == 0 || d.Percent > usage {
				usage, where = d.Percent, d.Path
			}
		}
		label := "磁盘"
		if where != "" {
			label = "磁盘 " + where
		}
		if usage >= th.DiskCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("%s 仍高（%.1f%% ≥ 严重阈值 %.0f%%）", label, usage, th.DiskCrit))
		} else {
			notes = append(notes, fmt.Sprintf("%s 已回落（%.1f%% < %.0f%%）", label, usage, th.DiskCrit))
		}
	case "diskio":
		// 磁盘 IO 事件比对 IO 利用率，而不是磁盘容量——容量正常不代表 IO 已不再打满。
		if m.DiskIOUtilPercent >= th.DiskIOCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("磁盘 IO 仍高（利用率 %.1f%% ≥ 严重阈值 %.0f%%）", m.DiskIOUtilPercent, th.DiskIOCrit))
		} else {
			notes = append(notes, fmt.Sprintf("磁盘 IO 已回落（利用率 %.1f%% < %.0f%%）", m.DiskIOUtilPercent, th.DiskIOCrit))
		}
	case "iops":
		iops := m.DiskReadIOPS + m.DiskWriteIOPS
		if iops >= th.IOPSCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("IOPS 仍高（%.0f ≥ 严重阈值 %.0f）", iops, th.IOPSCrit))
		} else {
			notes = append(notes, fmt.Sprintf("IOPS 已回落（%.0f < %.0f）", iops, th.IOPSCrit))
		}
	case "load":
		if m.CPUCores <= 0 {
			notes = append(notes, fmt.Sprintf("负载 Load5 %.2f（未上报 CPU 核数，无法按阈值回验）", m.Load5))
			break
		}
		crit := float64(m.CPUCores) * th.LoadCrit
		if m.Load5 >= crit {
			ok = false
			notes = append(notes, fmt.Sprintf("负载仍高（Load5 %.2f ≥ %d 核 × %.1f）", m.Load5, m.CPUCores, th.LoadCrit))
		} else {
			notes = append(notes, fmt.Sprintf("负载已回落（Load5 %.2f < %d 核 × %.1f）", m.Load5, m.CPUCores, th.LoadCrit))
		}
	default:
		// Generic: fail if both CPU and Mem remain critical (system still stressed).
		if m.CPUPercent >= th.CPUCrit && m.MemPercent >= th.MemCrit {
			ok = false
			notes = append(notes, fmt.Sprintf("主机仍高压：CPU %.1f%% / Mem %.1f%%", m.CPUPercent, m.MemPercent))
		} else {
			notes = append(notes, fmt.Sprintf("抽样指标 CPU %.1f%% / Mem %.1f%% / Disk %.1f%%", m.CPUPercent, m.MemPercent, m.DiskPercent))
		}
	}
	return ok, notes
}

// loopVerifySignalKind maps an incident to the host signal its post-fix check
// should compare. The exact alert type wins (alerts.go emits cpu / memory / disk /
// diskio / iops / load); substring matching over type+key+title is only the
// fallback for free-form incidents, and tests the IO kinds before "disk" — a
// "diskio" incident used to match "disk" and was judged on capacity, reporting
// "磁盘已回落" while IO could still be saturated.
func loopVerifySignalKind(inc Incident) string {
	switch t := strings.ToLower(strings.TrimSpace(inc.Type)); t {
	case "cpu", "disk", "diskio", "iops", "load":
		return t
	case "memory", "mem":
		return "memory"
	}
	typ := strings.ToLower(inc.Type + " " + inc.Key + " " + inc.Title)
	switch {
	case strings.Contains(typ, "diskio") || strings.Contains(typ, "disk io") || strings.Contains(typ, "io util") ||
		strings.Contains(typ, "磁盘 io") || strings.Contains(typ, "磁盘io"):
		return "diskio"
	case strings.Contains(typ, "iops"):
		return "iops"
	case strings.Contains(typ, "cpu"):
		return "cpu"
	case strings.Contains(typ, "mem") || strings.Contains(typ, "内存"):
		return "memory"
	case strings.Contains(typ, "disk") || strings.Contains(typ, "磁盘"):
		return "disk"
	case strings.Contains(typ, "负载") || strings.Contains(typ, "load average") || strings.Contains(typ, "loadavg") ||
		strings.Contains(typ, "load1") || strings.Contains(typ, "load5"):
		return "load" // 不用裸 "load"：会误中 upload / download
	}
	return ""
}
