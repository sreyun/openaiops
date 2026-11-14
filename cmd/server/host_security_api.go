package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

func writeSecErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) handleHostSecurityScan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HostIDs []string `json:"host_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeSecErr(w, http.StatusBadRequest, "bad json")
		return
	}
	if len(req.HostIDs) == 0 {
		writeSecErr(w, http.StatusBadRequest, "host_ids required")
		return
	}
	if len(req.HostIDs) > 50 {
		writeSecErr(w, http.StatusBadRequest, "too many hosts")
		return
	}
	op := s.actorName(r)
	type row struct {
		HostID string          `json:"host_id"`
		Scan   *HostScanResult `json:"scan,omitempty"`
		Error  string          `json:"error,omitempty"`
	}
	out := make([]row, 0, len(req.HostIDs))
	ids := make([]string, 0, len(req.HostIDs))
	can := func(string) bool { return true }
	if u, ok := s.currentUser(r); ok {
		can = s.hostAccessFor(u)
	}
	for _, id := range req.HostIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			out = append(out, row{Error: "empty host_id"})
			continue
		}
		if !can(id) {
			out = append(out, row{HostID: id, Error: "无权访问该主机（主机组/标签授权）"})
			continue
		}
		scan := s.beginHostSecurityScan(id, op, "manual")
		out = append(out, row{HostID: id, Scan: scan})
		if scan != nil && scan.Status == "running" {
			ids = append(ids, scan.ID)
		} else if scan != nil && scan.Error != "" {
			out[len(out)-1].Error = scan.Error
		}
	}
	// Finish asynchronously so HTTP is not blocked for agent+OSV duration.
	go s.finishHostSecurityScans(ids)
	s.store.AddLog(LogEntry{
		Kind: KindOperation, Level: "info", Actor: op, IP: s.clientIP(r),
		Message: "host security scan: " + strings.Join(req.HostIDs, ","),
	})
	writeJSON(w, http.StatusAccepted, map[string]any{"results": out, "async": true})
}

func (s *Server) handleHostSecurityScans(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
			if limit > 200 {
				limit = 200
			}
		}
	}
	var list []*HostScanResult
	if u, ok := s.currentUser(r); ok && u.hostScopeRestricted() && roleRank(u.Role) < roleRank(RoleAdmin) {
		// 先按授权过滤再截断：原来先取全网最新 limit 条再丢掉范围外的，忙碌的集群里
		// 受限账号常常一条自己的扫描都看不到（历史里其实存着最多 200 条）。
		list = s.hostSec.listFiltered(limit, s.hostAccessFor(u))
	} else {
		list = s.hostSec.list(limit)
	}
	writeJSON(w, http.StatusOK, map[string]any{"scans": list})
}

func (s *Server) handleHostSecurityScanGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	scan := s.hostSec.get(id)
	if scan == nil {
		writeSecErr(w, http.StatusNotFound, "not found")
		return
	}
	if scan.HostID != "" && !s.requireHostAccess(w, r, scan.HostID) {
		return
	}
	if s.secFindings != nil && scan.HostID != "" && len(scan.Findings) > 0 {
		cp := *scan
		cp.Findings = mergeHostFindingStatus(s.secFindings, scan.HostID, scan.Findings)
		// 合规汇总按读取时的处置状态重算：扫描完成时冻结的快照里所有发现都还是"未处置"，
		// 运维标记误报/已修复/已确认后，合规面板的数字必须随之下降。
		cp.Compliance = summarizeCompliance(cp.Findings)
		writeJSON(w, http.StatusOK, &cp)
		return
	}
	writeJSON(w, http.StatusOK, scan)
}

func (s *Server) handleHostSecuritySummary(w http.ResponseWriter, r *http.Request) {
	hosts := s.hostSec.summary()
	if u, ok := s.currentUser(r); ok && u.hostScopeRestricted() && roleRank(u.Role) < roleRank(RoleAdmin) {
		can := s.hostAccessFor(u)
		filtered := make([]map[string]any, 0, len(hosts))
		for _, h := range hosts {
			hid, _ := h["host_id"].(string)
			if hid != "" && can(hid) {
				filtered = append(filtered, h)
			}
		}
		hosts = filtered
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

func (s *Server) handleGetHostSecurityConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.HostSecurity()
	cfg.EnableClamAV = cfg.clamAVEnabled()
	cfg.FIMEnabled = cfg.fimEnabled()
	cfg.FIMContentDiff = cfg.fimContentDiffEnabled()
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleSetHostSecurityConfig(w http.ResponseWriter, r *http.Request) {
	var raw map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		writeSecErr(w, http.StatusBadRequest, "bad json")
		return
	}
	cur := s.cfg.HostSecurity()
	c := cur
	b, _ := json.Marshal(raw)
	if err := json.Unmarshal(b, &c); err != nil {
		writeSecErr(w, http.StatusBadRequest, "bad json")
		return
	}
	// Only change ClamAV opt-out when the client explicitly sent a flag.
	if _, ok := raw["disable_clamav"]; ok {
		// decoded into c.DisableClamAV
	} else if v, ok := raw["enable_clamav"]; ok {
		var on bool
		_ = json.Unmarshal(v, &on)
		c.DisableClamAV = !on
	} else {
		c.DisableClamAV = cur.DisableClamAV
	}
	c.EnableClamAV = !c.DisableClamAV
	if _, ok := raw["disable_fim"]; ok {
		// decoded into c.DisableFIM
	} else if v, ok := raw["fim_enabled"]; ok {
		var on bool
		_ = json.Unmarshal(v, &on)
		c.DisableFIM = !on
	} else {
		c.DisableFIM = cur.DisableFIM
	}
	c.FIMEnabled = !c.DisableFIM
	if _, ok := raw["disable_fim_content_diff"]; ok {
		// decoded
	} else if v, ok := raw["fim_content_diff"]; ok {
		var on bool
		_ = json.Unmarshal(v, &on)
		c.DisableFIMContentDiff = !on
	} else {
		c.DisableFIMContentDiff = cur.DisableFIMContentDiff
	}
	c.FIMContentDiff = !c.DisableFIMContentDiff
	if _, ok := raw["auto_ai_summary"]; !ok {
		c.AutoAISummary = cur.AutoAISummary
	}
	if err := s.cfg.SetHostSecurity(c); err != nil {
		writeSecErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.store.AddLog(LogEntry{
		Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r),
		Message: "updated host security config",
	})
	out := s.cfg.HostSecurity()
	out.EnableClamAV = out.clamAVEnabled()
	out.FIMEnabled = out.fimEnabled()
	out.FIMContentDiff = out.fimContentDiffEnabled()
	writeJSON(w, http.StatusOK, out)
}
