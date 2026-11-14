package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	// First-time folder migration rebuilds HostFolders/HostFolderAssign from the
	// host list it is given. Always migrate from the full fleet — a scoped
	// operator's filtered view must not decide (and permanently drop) other
	// hosts' category folders. See TestMigrationRebuildsFromEveryHostNotJustVisibleOnes.
	allHosts := s.store.ListHosts()
	if s.cfg.ensureHostFoldersMigrated(allHosts) {
		_ = s.cfg.save()
	}
	hosts := s.filterHostsForUser(r, allHosts)
	now := time.Now().Unix()
	offline := int64(s.cfg.Thresholds().OfflineAfter.Seconds())
	// staleAfter 是"数据滞后但主机尚未判离线"的阈值。它必须高于正常上报节奏（默认 30s），
	// 否则每个上报周期后半段都会误报 ⚠。取离线阈值的 2/3（默认 60s → 40s），既随阈值档位
	// 自适应，又始终落在 [staleAfter, offline) 的告警带内，避免与正常节拍冲突而频繁闪烁。
	staleAfter := offline * 2 / 3
	if staleAfter < 1 {
		staleAfter = 1
	}

	folders, assign := s.cfg.hostFoldersSnapshot()
	paths := folderPathMap(folders)

	type hostView struct {
		*Host
		Online     bool   `json:"online"`
		Stale      bool   `json:"stale"`
		FolderID   string `json:"folder_id"`
		FolderPath string `json:"folder_path,omitempty"`
	}
	views := make([]hostView, 0, len(hosts))
	for _, h := range hosts {
		if cat, ok := s.cfg.CategoryOverride(h.ID); ok {
			h.Category = cat // manual override wins over the agent-reported category
		}
		// SECURITY: never expose the agent fingerprint to the browser. It is the
		// sole credential authenticating the agent reverse channels (terminal
		// rx/tx, report, logs, forward); leaking it to any viewer would let them
		// hijack terminals or spoof host telemetry. h is a copy (hostMeta), so
		// blanking it here does not affect the stored host.
		h.Fingerprint = ""
		age := now - h.LastSeen
		online := age <= offline
		fid := assign[h.ID]
		if fid == "" {
			fid = HostFolderUngroupedID
		}
		fpath := paths[fid]
		views = append(views, hostView{Host: h, Online: online, Stale: online && age > staleAfter, FolderID: fid, FolderPath: fpath})
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].FolderPath != views[j].FolderPath {
			return views[i].FolderPath < views[j].FolderPath
		}
		if views[i].Category != views[j].Category {
			return views[i].Category < views[j].Category
		}
		return views[i].Hostname < views[j].Hostname
	})
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleHostMetrics(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.requireHostAccess(w, r, id) {
		return
	}
	samples, ok := s.store.GetSamples(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.host_not_found")})
		return
	}
	writeJSON(w, http.StatusOK, samples)
}

// handleHostHistory returns time-series data for a host within [from, to] range.
// Query params: from (unix timestamp), to (unix timestamp).
// Defaults: from = now - 24h, to = now.
func (s *Server) handleHostHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.requireHostAccess(w, r, id) {
		return
	}
	now := time.Now().Unix()

	// Parse query parameters
	fromStr := r.URL.Query().Get("from")
	toStr := r.URL.Query().Get("to")

	var from, to int64
	if toStr != "" {
		var err error
		to, err = strconv.ParseInt(toStr, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_to_param")})
			return
		}
	} else {
		to = now
	}

	if fromStr != "" {
		var err error
		from, err = strconv.ParseInt(fromStr, 10, 64)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_from_param")})
			return
		}
	} else {
		from = now - 86400 // default: last 24 hours
	}

	if from >= to {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.from_less_than_to")})
		return
	}

	const hostHistoryAPIMaxPts = 600
	out, source, ok := s.loadDurableHostHistorySource(id, from, to, nil)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.host_not_found")})
		return
	}
	// The body stays a bare array (the classic console does Array.isArray on it),
	// so provenance rides on a header. A degraded read is the difference between
	// "this host has no data" and "VictoriaMetrics did not answer" — which used to
	// be indistinguishable from the outside.
	w.Header().Set("X-AIOps-History-Source", source)
	if source == historySourceFallback {
		// 把「为什么」也带上：查询失败 / 熔断 / 窗口为空的处置方向完全不同，
		// 只说「没返回数据」等于把人推回猜测。见 vm_diag.go。
		if reason := historyFallbackReasonFor(id); reason != "" {
			w.Header().Set("X-AIOps-History-Reason", reason)
		}
		s.warnHistoryFallback(id, from, to)
	}

	writeJSON(w, http.StatusOK, downsampleSamples(out, hostHistoryAPIMaxPts))
}

// handleSetCategory sets (or clears, when empty) a manual category override.
func (s *Server) handleSetCategory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.requireHostAccess(w, r, id) {
		return
	}
	var req struct {
		Category string `json:"category"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	cat := strings.TrimSpace(req.Category)
	_ = s.cfg.SetCategory(id, cat)
	label := s.hostLabelForID(id)
	msg := Tz("log.set_category", label, cat)
	if cat == "" {
		msg = Tz("log.clear_category", label)
	}
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info", Host: label, Message: msg})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "host_id": id, "category": cat})
}

func (s *Server) handleDeleteHost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.requireHostAccess(w, r, id) {
		return
	}
	label := s.hostLabelForID(id)
	ok := s.store.DeleteHost(id)
	lastHistoryFallbackReason.Delete(id) // 主机没了，它的降级留痕也该走
	_ = s.cfg.SetCategory(id, "")        // drop override + folder assign for the removed host
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "common.host_not_found")})
		return
	}
	// 主机删了，连带清掉该 host_id 下的 Hyper-V 清单，避免虚拟机树留下幽灵宿主机。
	s.removeHyperVForHost(id)
	s.forgetHostTelemetry(id) // 硬件/SNMP/NetFlow 内存态：不清会一直以幽灵告警出现
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "warning", Host: label, Message: Tz("log.delete_host", label)})
	writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "host_id": id})
}

// handleAlerts: GET /api/v1/alerts — active alerts (real-time evaluation) plus
// recently resolved history, filtered by the caller's host scope (collectAlerts).
// Without ?limit the whole array is returned exactly as before; with ?limit the
// server-side filter / sort / page contract of alerts_page.go applies (body is
// still an array, counts travel in X-Total-Count / X-Alert-* headers).
func (s *Server) handleAlerts(w http.ResponseWriter, r *http.Request) {
	alerts := s.collectAlerts(r)
	if q, ok := parseAlertPageQuery(r); ok {
		writeAlertPage(w, alerts, q)
		return
	}
	writeJSON(w, http.StatusOK, alerts)
}

// handleAlertHistory returns the full persistent alert history for audit and
// historical queries. Supports: ?limit=N&status=firing|resolved|all
func (s *Server) handleAlertHistory(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	statusFilter := r.URL.Query().Get("status")
	activeOnly := statusFilter == "firing"
	records := s.store.AlertHistory(limit, activeOnly)
	if statusFilter == "resolved" {
		filtered := records[:0]
		for _, rec := range records {
			if rec.ResolvedAt > 0 {
				filtered = append(filtered, rec)
			}
		}
		records = filtered
	}
	if records == nil {
		records = []AlertRecord{}
	}
	records = s.filterAlertRecordsForUser(r, records)
	writeJSON(w, http.StatusOK, records)
}

// handleEvents returns recent plugin-generated events (the Python/AI layer's findings).
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	events := s.store.RecentEvents()
	if events == nil {
		events = []storedEvent{}
	}
	writeJSON(w, http.StatusOK, events)
}

// handleActivity returns the unified activity log (operations + system + plugin).
// Messages / Host fields are sanitized so operators never see raw host IDs.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	items := s.store.RecentActivity()
	if items == nil {
		items = []LogEntry{}
	}
	labels := s.buildHostLabelMap()
	out := make([]LogEntry, len(items))
	for i, e := range items {
		out[i] = s.sanitizeActivityEntry(e, labels)
	}
	writeJSON(w, http.StatusOK, out)
}

// handleHostsMeta returns minimal host info (id + hostname) for the process-check UI.
func (s *Server) handleHostsMeta(w http.ResponseWriter, r *http.Request) {
	hosts := s.filterHostsForUser(r, s.store.ListHosts())
	type hostMeta struct {
		ID       string `json:"id"`
		Hostname string `json:"hostname"`
	}
	out := make([]hostMeta, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, hostMeta{ID: h.ID, Hostname: h.Hostname})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSummary(w http.ResponseWriter, r *http.Request) {
	hosts := s.filterHostsForUser(r, s.store.ListHosts())
	now := time.Now().Unix()
	th := s.cfg.Thresholds()
	offline := int64(th.OfflineAfter.Seconds())

	online := 0
	for _, h := range hosts {
		if now-h.LastSeen <= offline {
			online++
		}
	}
	crit, warn := 0, 0
	summ := append(append(Evaluate(hosts, th), s.checks.DownAlerts()...), EvaluateForward(s.forward.Snapshot(), th)...)
	summ = append(summ, EvaluateHyperV(s.hv)...)
	summ = append(summ, EvaluateSNMP(s.snmp, th)...)
	summ = append(summ, EvaluateNetFlow(s.nf, th)...)
	summ = s.filterAlertsForUser(r, summ)
	for _, a := range summ {
		if a.Level == "critical" {
			crit++
		} else {
			warn++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_hosts":      len(hosts),
		"online_hosts":     online,
		"offline_hosts":    len(hosts) - online,
		"critical_alerts":  crit,
		"warning_alerts":   warn,
		"plugin_events":    len(s.store.RecentEvents()),
		"server_time_unix": now,
		"version":          appVersion,
		"terminal_enabled": s.cfg.TerminalEnabled(),
		"desktop_enabled":  s.cfg.TerminalEnabled(),
	})
}

// alertAckSilenceReq is the JSON body for ack/silence operations.
type alertAckSilenceReq struct {
	HostID string `json:"host_id"`
	Type   string `json:"type"`
	Scope  string `json:"scope"`
}

func (s *Server) handleAlertAck(w http.ResponseWriter, r *http.Request) {
	var req alertAckSilenceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if req.HostID != "" && !s.requireHostAccess(w, r, req.HostID) {
		return
	}
	key := req.HostID + "/" + req.Type + "/" + req.Scope
	s.store.SetAlertState(key, "acknowledged")
	label := s.hostLabelForID(req.HostID)
	msg := Tz("log.alert_ack", label, req.Type)
	if req.Scope != "" {
		msg = Tz("log.alert_ack_scope", label, req.Type, req.Scope)
	}
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info", Host: label, Message: msg})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "key": key, "new_status": "acknowledged"})
}

func (s *Server) handleAlertSilence(w http.ResponseWriter, r *http.Request) {
	var req alertAckSilenceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if req.HostID != "" && !s.requireHostAccess(w, r, req.HostID) {
		return
	}
	key := req.HostID + "/" + req.Type + "/" + req.Scope
	s.store.SetAlertState(key, "silenced")
	label := s.hostLabelForID(req.HostID)
	msg := Tz("log.alert_silence", label, req.Type)
	if req.Scope != "" {
		msg = Tz("log.alert_silence_scope", label, req.Type, req.Scope)
	}
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info", Host: label, Message: msg})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "key": key, "new_status": "silenced"})
}

func (s *Server) handleAlertClear(w http.ResponseWriter, r *http.Request) {
	var req alertAckSilenceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// Same host-scope gate as ack/silence — b9e35f3 dropped this check while
	// leaving the regression test (TestAlertClearRespectsHostScope) intact.
	if req.HostID != "" && !s.requireHostAccess(w, r, req.HostID) {
		return
	}
	key := req.HostID + "/" + req.Type + "/" + req.Scope
	s.store.ClearAlertState(key)
	label := s.hostLabelForID(req.HostID)
	s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info", Host: label, Message: Tz("log.alert_clear", label, req.Type)})
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "key": key, "new_status": ""})
}
