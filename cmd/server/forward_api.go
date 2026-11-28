package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
)

// ============================================================
// Port Forwarding API — Refactored Interface Layer
//
// This file defines the clean API contract for TCP and HTTP
// forwarding. It separates request/response types from the
// core forward.go implementation, making the interface easy
// to understand, document, and maintain.
// ============================================================

// --- TCP Forwarding API ---

// TCPForwardRequest creates a persistent TCP port mapping.
//
// Example (curl):
//
//	curl -X POST http://localhost:8529/api/v1/forward \
//	  -H "Content-Type: application/json" \
//	  -H "Cookie: aiops_session=<your-session>" \
//	  -d '{"host_id":"abc123","target_port":3306,"local_port":13306}'
//
// This opens 0.0.0.0:13306 on the server (configurable via forward_listen),
// relaying all TCP traffic through the agent to localhost:3306 on the target host.
// Use any MySQL client to connect:
//
//	mysql -h 127.0.0.1 -P 13306 -u root -p
type TCPForwardRequest struct {
	HostID     string `json:"host_id"`              // Required: monitored host ID
	TargetPort int    `json:"target_port"`          // Required: port on the target host (1-65535)
	LocalPort  int    `json:"local_port,omitempty"` // Optional: local listen port (0 = auto-assign)
}

// TCPForwardResponse is returned when a TCP forward rule is created.
type TCPForwardResponse struct {
	ID         string `json:"id"` // Rule ID (use for deletion)
	HostID     string `json:"host_id"`
	Hostname   string `json:"hostname"`
	TargetPort int    `json:"target_port"`
	LocalPort  int    `json:"local_port"`
	ListenAddr string `json:"listen_addr"` // e.g. "0.0.0.0:13306"
	Status     string `json:"status"`      // always "active"
	CreatedAt  int64  `json:"created_at"`
	Operator   string `json:"operator"`
	Sessions   int    `json:"sessions"` // current active connections
}

// --- HTTP Forwarding API ---

// HTTPForwardUsage shows how to use the HTTP proxy endpoint.
//
// The HTTP proxy is stateless — no rule creation needed. Just
// send any HTTP request to the proxy URL:
//
//   GET  /proxy/{hostID}/{port}/{path}
//   POST /proxy/{hostID}/{port}/{path}
//   PUT  /proxy/{hostID}/{port}/{path}
//   DELETE /proxy/{hostID}/{port}/{path}
//
// Example (curl):
//   curl http://localhost:8529/proxy/abc123/8080/api/health
//   curl -X POST http://localhost:8529/proxy/abc123/3000/api/users \
//     -H "Content-Type: application/json" \
//     -d '{"name":"test"}'
//
// The proxy tunnels the request through the agent to
// localhost:{port} on the target host. WebSocket upgrades
// are also supported:
//   ws://localhost:8529/proxy/abc123/8080/ws

// ForwardStatsResponse exposes aggregate forwarding metrics.
type ForwardStatsResponse struct {
	ActiveSessions int   `json:"active_sessions"`
	TotalSessions  int64 `json:"total_sessions"`
	TotalBytes     int64 `json:"total_bytes"`
	Errors         int64 `json:"errors"`
	MaxSessions    int   `json:"max_sessions"`
}

// handleForwardStats returns aggregate forwarding statistics.
// GET /api/v1/forward/stats
func (s *Server) handleForwardStats(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, ForwardStatsResponse{
		ActiveSessions: int(atomic.LoadInt64(&s.forward.stats.ActiveSessions)),
		TotalSessions:  atomic.LoadInt64(&s.forward.stats.TotalSessions),
		TotalBytes:     atomic.LoadInt64(&s.forward.stats.TotalBytes),
		Errors:         atomic.LoadInt64(&s.forward.stats.Errors),
		MaxSessions:    maxForwardSessions,
	})
}

// handleForwardGroupDelete 删除同一端口范围组的所有转发规则（一次删完，免逐条删除）。
// DELETE /api/v1/forward/group/{gid}
func (s *Server) handleForwardGroupDelete(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("gid")
	if gid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	if !s.requireForwardGroupAccess(w, r, gid) {
		return
	}
	deleted := 0
	for _, id := range s.forward.groupRuleIDs(gid) {
		if s.forward.removeRule(id) {
			deleted++
		}
	}
	if deleted == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "forward.rule_not_found")})
		return
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r),
		Message: fmt.Sprintf("删除端口范围转发组 %s（%d 条）", gid, deleted)})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

// handleForwardGroupToggle 整组启用 / 停用同一端口范围组的所有规则。
// PUT /api/v1/forward/group/{gid}/toggle
func (s *Server) handleForwardGroupToggle(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("gid")
	if gid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if !s.requireForwardGroupAccess(w, r, gid) {
		return
	}
	type ruleFailure struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	toggled := 0
	var changed []string
	var rejected, failed []ruleFailure
	for _, id := range s.forward.groupRuleIDs(gid) {
		rule, didChange, err := s.forward.setRuleEnabled(id, req.Enabled)
		if err != nil {
			continue
		}
		if didChange {
			changed = append(changed, id)
		}
		if req.Enabled && !s.forward.ruleBound(rule) {
			// 重新启用：按协议重建监听。白名单闸门拒绝的规则回滚为停用——
			// 与单条启停、restoreRules 一致，非本机地址无白名单绝不绑定。
			if err := s.rebindRuleListener(rule); err != nil {
				if errors.Is(err, errForwardWhitelistRequired) {
					_, _, _ = s.forward.setRuleEnabled(id, false)
					rejected = append(rejected, ruleFailure{ID: id, Error: err.Error()})
					continue
				}
				failed = append(failed, ruleFailure{ID: id, Error: err.Error()})
			}
		}
		toggled++
	}
	// 整组只保存一次配置（逐条保存 = 最多 100 次全量写库）。
	s.forward.persistRules(changed...)
	if toggled == 0 {
		if len(rejected) > 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": rejected[0].Error, "rejected": rejected})
			return
		}
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "forward.rule_not_found")})
		return
	}
	out := map[string]any{"toggled": toggled, "enabled": req.Enabled}
	if len(rejected) > 0 {
		out["rejected"] = rejected
	}
	if len(failed) > 0 {
		out["failed"] = failed
	}
	writeJSON(w, http.StatusOK, out)
}

// handleForwardGroupCopy 复制同一端口范围组的所有转发规则（整组克隆）。
// POST /api/v1/forward/group/{gid}/copy
func (s *Server) handleForwardGroupCopy(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("gid")
	if gid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	user, _ := s.currentUser(r)
	operator := s.clientIP(r)
	if user.Username != "" {
		operator = user.Username
	}
	if !s.requireForwardGroupAccess(w, r, gid) {
		return
	}
	listenHost := s.cfg.ForwardListenAddr()
	var created []forwardInfo
	for _, id := range s.forward.groupRuleIDs(gid) {
		orig := s.forward.getRule(id)
		if orig == nil {
			continue
		}
		wlOn, wlList, _ := orig.whitelistSnapshot()
		newRule, err := s.forward.createRule(orig.hostID, orig.hostname, orig.targetPort, 0, listenHost, orig.protocol, "", operator, orig.remoteTarget, wlOn, wlList)
		if err != nil {
			continue
		}
		go s.serveRule(newRule)
		created = append(created, infoFromRule(newRule, 0, 0))
	}
	if len(created) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "forward.rule_not_found")})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"copied": len(created), "rules": created})
}

// handleForwardGroupEdit 批量编辑同一端口范围组的所有转发规则（host / target port / local port）。
// PUT /api/v1/forward/group/{gid}
func (s *Server) handleForwardGroupEdit(w http.ResponseWriter, r *http.Request) {
	gid := r.PathValue("gid")
	if gid == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req struct {
		HostID     string `json:"host_id"`
		TargetPort int    `json:"target_port"`
		LocalPort  int    `json:"local_port"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// 组内每一条规则都得在授权范围内（改到新主机的授权在下面单独检查）。
	if !s.requireForwardGroupAccess(w, r, gid) {
		return
	}
	// 收集组内旧规则（目标端口 / 主机 / 协议），并求最小端口作为整段平移的基准。
	// 关键修复：此前把 req.TargetPort 直接套到组内每一条 → 整段塌成同一个端口、只剩一条能
	// 绑定；改为「按最小端口平移」，保留各端口的相对偏移（TCP / UDP 通用）。
	type oldRule struct {
		id               string
		target, local    int
		hostID, hostname string
		protocol         string
		remoteTarget     string // 跳板目标：整组编辑不改它，必须原样带过去
		enabled          bool
		wlEnabled        bool
		whitelist        []string
	}
	var olds []oldRule
	oldStart := 0
	for _, id := range s.forward.groupRuleIDs(gid) {
		rule := s.forward.getRule(id)
		if rule == nil {
			continue
		}
		wlOn, wlList, _ := rule.whitelistSnapshot()
		s.forward.mu.Lock()
		o := oldRule{
			id: id, target: rule.targetPort, local: rule.localPort,
			hostID: rule.hostID, hostname: rule.hostname, protocol: rule.protocol,
			remoteTarget: rule.remoteTarget, enabled: rule.enabled,
			wlEnabled: wlOn, whitelist: wlList,
		}
		s.forward.mu.Unlock()
		olds = append(olds, o)
		if oldStart == 0 || o.target < oldStart {
			oldStart = o.target
		}
	}
	if len(olds) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "forward.rule_not_found")})
		return
	}
	// 可选：整组改到新主机。
	newHost, newHostname := "", ""
	if req.HostID != "" {
		if !s.requireHostAccess(w, r, req.HostID) {
			return
		}
		newHost = req.HostID
		newHostname = s.hostLabelForID(req.HostID)
	}
	newStart := req.TargetPort
	if newStart < 1 || newStart > 65535 {
		newStart = oldStart // 未改端口则不平移
	}
	delta := newStart - oldStart
	user, _ := s.currentUser(r)
	operator := s.clientIP(r)
	if user.Username != "" {
		operator = user.Username
	}
	listenHost := s.cfg.ForwardListenAddr()
	// 先整体预检，任何一条通不过就整组不动（400）：以前是先删光再逐条重建，重建失败
	// 的规则（端口越界、非本机监听却没有白名单……）就此消失，整组可能被删空。
	for _, o := range olds {
		nt := o.target + delta
		if nt < 1 || nt > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "forward.invalid_port")})
			return
		}
		if forwardListenNeedsWhitelist(listenHost) && (!o.wlEnabled || len(o.whitelist) == 0) {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": fmt.Sprintf("非本机监听地址 %s 必须启用源 IP 白名单（whitelist_enabled + whitelist）", listenHost),
			})
			return
		}
	}
	// 先删旧规则（关掉全部旧监听），再按平移后的端口整段重建——避免就地改端口时新旧端口
	// 区间重叠导致的绑定冲突。沿用同一 group id，组关系不变；本地端口镜像目标端口。
	for _, o := range olds {
		s.forward.removeRule(o.id)
	}
	var created []forwardInfo
	var createdIDs []string
	var createErr error
	for _, o := range olds {
		host, hostname := o.hostID, o.hostname
		if newHost != "" {
			host, hostname = newHost, newHostname
		}
		nt := o.target + delta
		rule, err := s.forward.createRule(host, hostname, nt, nt, listenHost, o.protocol, gid, operator, o.remoteTarget, o.wlEnabled, o.whitelist)
		if err != nil {
			createErr = err
			break
		}
		createdIDs = append(createdIDs, rule.id)
		if !o.enabled {
			// 停用的规则编辑后仍保持停用（createRule 总是建成启用并绑定监听）。
			rule, _ = s.forward.toggleRule(rule.id, false)
		} else {
			go s.serveRule(rule)
		}
		created = append(created, infoFromRule(rule, 0, 0))
	}
	if createErr != nil {
		// 中途失败：撤掉已建的新规则，按原参数重建旧规则，整组回到编辑前。
		for _, id := range createdIDs {
			s.forward.removeRule(id)
		}
		for _, o := range olds {
			if rule, err := s.forward.createRule(o.hostID, o.hostname, o.target, o.local, listenHost, o.protocol, gid, operator, o.remoteTarget, o.wlEnabled, o.whitelist); err == nil {
				if !o.enabled {
					_, _ = s.forward.toggleRule(rule.id, false)
				} else {
					go s.serveRule(rule)
				}
			}
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "整组编辑失败：" + createErr.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"edited": len(created), "rules": created})
}

// handleForwardHealth checks if forwarding is available.
// GET /api/v1/forward/health
func (s *Server) handleForwardHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":     s.cfg.ForwardEnabled(),
		"max_body":    maxForwardBodySize,
		"max_session": maxForwardSessions,
	})
}

// --- HTTP Proxy Shortcuts API ---

// httpProxyInfo is the API view of an HTTP proxy shortcut, enriched with live
// connection counts (active + cumulative) tracked by the forward manager.
type httpProxyInfo struct {
	HTTPProxyConfig
	Sessions      int   `json:"sessions"`       // 当前活跃连接（请求）数
	TotalSessions int64 `json:"total_sessions"` // 累计总连接（请求）数
}

// handleHTTPProxyList returns all saved HTTP proxy configurations with live stats.
// GET /api/v1/http-proxy
func (s *Server) handleHTTPProxyList(w http.ResponseWriter, r *http.Request) {
	proxies := s.cfg.ListHTTPProxies()
	m := s.forward
	m.mu.Lock()
	out := make([]httpProxyInfo, 0, len(proxies))
	for _, p := range proxies {
		active, total := m.counts(sessionCounterKey("", p.HostID, p.TargetPort))
		out = append(out, httpProxyInfo{HTTPProxyConfig: p, Sessions: active, TotalSessions: total})
	}
	m.mu.Unlock()
	if u, ok := s.currentUser(r); ok && u.hostScopeRestricted() && roleRank(u.Role) < roleRank(RoleAdmin) {
		filtered := out[:0]
		for _, p := range out {
			if s.userCanAccessHost(u, p.HostID) {
				filtered = append(filtered, p)
			}
		}
		out = filtered
	}
	writeJSON(w, http.StatusOK, out)
}

// handleHTTPProxyCreate creates a new HTTP proxy shortcut.
// POST /api/v1/http-proxy
func (s *Server) handleHTTPProxyCreate(w http.ResponseWriter, r *http.Request) {
	var req HTTPProxyConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if req.HostID == "" || req.TargetPort < 1 || req.TargetPort > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "forward.host_port_required")})
		return
	}
	if !s.requireHostAccess(w, r, req.HostID) {
		return
	}
	// Lookup hostname
	for _, h := range s.store.ListHosts() {
		if h.ID == req.HostID {
			req.Hostname = h.Hostname
			break
		}
	}
	user, _ := s.currentUser(r)
	req.Operator = user.Username
	if req.Operator == "" {
		req.Operator = s.clientIP(r)
	}
	if err := s.cfg.AddHTTPProxy(req); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	// Return the created proxy with ID
	proxies := s.cfg.ListHTTPProxies()
	for _, p := range proxies {
		if p.HostID == req.HostID && p.TargetPort == req.TargetPort {
			writeJSON(w, http.StatusOK, p)
			return
		}
	}
	writeJSON(w, http.StatusOK, req)
}

// handleProxyToken generates a short-lived, single-use token for
// authenticating HTTP proxy requests opened via window.open().
// The token is returned as JSON AND set as a SameSite=Lax cookie so the
// new tab automatically carries it — no query-param gymnastics needed.
// GET /api/v1/proxy-token
func (s *Server) handleProxyToken(w http.ResponseWriter, r *http.Request) {
	user, ok := s.currentUser(r)
	if !ok || user.Username == "" {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": Tr(r, "auth.unauthorized")})
		return
	}
	tok := s.auth.generateProxyToken(user.Username)
	// Set as a short-lived SameSite=Lax cookie so the subsequent window.open
	// automatically carries it. Using raw header write to avoid any potential
	// interaction with gzip-wrapped ResponseWriter.
	// HttpOnly so page JS can't read the proxy token; Secure when served over TLS.
	secure := ""
	if s.isHTTPS(r) {
		secure = "; Secure"
	}
	ck := fmt.Sprintf("proxy_token=%s; Path=/; Max-Age=%d; HttpOnly; SameSite=Lax%s", tok, int(proxyTokenTTL.Seconds()), secure)
	w.Header().Add("Set-Cookie", ck)
	writeJSON(w, http.StatusOK, map[string]string{"token": tok})
}

// handleHTTPProxyDelete deletes an HTTP proxy shortcut.
// DELETE /api/v1/http-proxy/{id}
func (s *Server) handleHTTPProxyDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	if !s.requireHTTPProxyAccess(w, r, id) {
		return
	}
	if err := s.cfg.DeleteHTTPProxy(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"message": "deleted"})
}

// --- TCP Forward Enhanced API ---

// handleForwardToggle enables or disables a TCP forwarding rule.
// PUT /api/v1/forward/{id}/toggle
func (s *Server) handleForwardToggle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if _, ok := s.requireForwardRuleAccess(w, r, id); !ok {
		return
	}
	rule, err := s.forward.toggleRule(id, req.Enabled)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	// v5.4.1: re-create the listener when re-enabling a rule that was stopped.
	// 按协议重建：UDP 用 ListenPacket + serveForwardUDP，TCP 用 Listen + serveForwardListener。
	if req.Enabled && !s.forward.ruleBound(rule) {
		if err := s.rebindRuleListener(rule); err != nil {
			if errors.Is(err, errForwardWhitelistRequired) {
				// Roll the toggle back so we do not leave "enabled" without a listener
				// after rejecting an unauthenticated public bind.
				_, _ = s.forward.toggleRule(id, false)
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
	}
	// Count sessions belonging to this rule (under lock)
	sessions := 0
	s.forward.mu.Lock()
	for _, sess := range s.forward.sessions {
		if sess.ruleID == id {
			sessions++
		}
	}
	s.forward.mu.Unlock()
	writeJSON(w, http.StatusOK, infoFromRule(rule, sessions, 0))
}

// handleForwardEdit updates a TCP forwarding rule (host, target port, local port).
// PUT /api/v1/forward/{id}
func (s *Server) handleForwardEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req struct {
		HostID           string   `json:"host_id"`
		TargetPort       int      `json:"target_port"`
		LocalPort        int      `json:"local_port"`
		RemoteTarget     *string  `json:"remote_target"` // nil = leave unchanged; "" = clear jump
		WhitelistEnabled *bool    `json:"whitelist_enabled"`
		Whitelist        []string `json:"whitelist"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if req.TargetPort < 1 || req.TargetPort > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "forward.invalid_port")})
		return
	}
	cur, ok := s.requireForwardRuleAccess(w, r, id)
	if !ok {
		return
	}
	// Lookup hostname when host_id is provided
	var hostname string
	if req.HostID != "" {
		// 改到新主机同样要有新主机的授权，否则等于用一条自己有权的规则，
		// 把隧道的另一端换成一台无权访问的机器。
		if !s.requireHostAccess(w, r, req.HostID) {
			return
		}
		hostname = s.hostLabelForID(req.HostID)
	}
	rt := ""
	setRT := req.RemoteTarget != nil
	if setRT {
		rt = *req.RemoteTarget
	}
	// 先校验、后落地：以前先 updateRule（改端口、关旧监听、写库）再校验白名单，
	// 白名单不合法时返回 400，规则却已挪到新端口、旧监听已关、显示启用但哪都没在听。
	// 编辑只改端口不改监听主机，所以闸门按当前监听主机 + 编辑后的白名单判断。
	curWLOn, curWL, _ := cur.whitelistSnapshot()
	setWL := req.WhitelistEnabled != nil || req.Whitelist != nil
	wlOn, wl := curWLOn, curWL
	if setWL {
		if req.WhitelistEnabled != nil {
			wlOn = *req.WhitelistEnabled
		}
		wlIn := req.Whitelist
		if wlIn == nil {
			wlIn = curWL
		}
		var wlErr error
		if wl, wlErr = normalizeWhitelist(wlOn, wlIn); wlErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": wlErr.Error()})
			return
		}
	}
	s.forward.mu.Lock()
	curEnabled := cur.enabled
	s.forward.mu.Unlock()
	listenHost := ruleListenHost(cur)
	if (setWL || curEnabled) && forwardListenNeedsWhitelist(listenHost) && (!wlOn || len(wl) == 0) {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("非本机监听地址 %s 必须启用源 IP 白名单（whitelist_enabled + whitelist）", listenHost),
		})
		return
	}
	rule, err := s.forward.updateRule(id, req.HostID, hostname, req.TargetPort, req.LocalPort, rt, setRT)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	if setWL {
		updated, wlUpdErr := s.forward.updateRuleWhitelist(id, wlOn, wl)
		if wlUpdErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": wlUpdErr.Error()})
			return
		}
		rule = updated
	}
	// v5.4.1: when localPort changed, the old listener was closed — rebind
	// v5.5.76: handle both TCP and UDP re-listen after edit
	s.forward.mu.Lock()
	enabled := rule.enabled
	s.forward.mu.Unlock()
	if enabled && !s.forward.ruleBound(rule) {
		if err := s.rebindRuleListener(rule); err != nil {
			code := http.StatusInternalServerError
			if errors.Is(err, errForwardWhitelistRequired) {
				code = http.StatusBadRequest
			}
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
	}
	// Count sessions belonging to this rule (under lock)
	sessions := 0
	s.forward.mu.Lock()
	for _, sess := range s.forward.sessions {
		if sess.ruleID == id {
			sessions++
		}
	}
	s.forward.mu.Unlock()
	writeJSON(w, http.StatusOK, infoFromRule(rule, sessions, 0))
}

// handleForwardCopy duplicates a TCP forwarding rule.
// POST /api/v1/forward/{id}/copy
func (s *Server) handleForwardCopy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	// Look up the original rule to copy its parameters
	orig, ok := s.requireForwardRuleAccess(w, r, id)
	if !ok {
		return
	}
	user, _ := s.currentUser(r)
	operator := s.clientIP(r)
	if user.Username != "" {
		operator = user.Username
	}
	// v5.4.1: use createRule (which creates a real listener) instead of
	// copyRule (which leaves listener=nil, causing a panic in serveForwardListener).
	listenHost := s.cfg.ForwardListenAddr()
	wlOn, wlList, _ := orig.whitelistSnapshot()
	newRule, err := s.forward.createRule(orig.hostID, orig.hostname, orig.targetPort, 0, listenHost, orig.protocol, "", operator, orig.remoteTarget, wlOn, wlList)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	go s.serveRule(newRule)
	// Count sessions for the new rule (under lock)
	sessions := 0
	s.forward.mu.Lock()
	for _, sess := range s.forward.sessions {
		if sess.ruleID == newRule.id {
			sessions++
		}
	}
	s.forward.mu.Unlock()
	writeJSON(w, http.StatusOK, infoFromRule(newRule, sessions, 0))
}

// --- HTTP Proxy Enhanced API ---

// handleHTTPProxyToggle enables or disables an HTTP proxy shortcut.
// PUT /api/v1/http-proxy/{id}/toggle
func (s *Server) handleHTTPProxyToggle(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	// 与删除 / 编辑一致：只能启停自己授权范围内主机的 HTTP 转发（停用即失效，
	// 范围外的人既不能把别人的停掉，也不能把管理员停用的重新打开）。
	if !s.requireHTTPProxyAccess(w, r, id) {
		return
	}
	if err := s.cfg.ToggleHTTPProxy(id, req.Enabled); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	// Return updated proxy
	proxies := s.cfg.ListHTTPProxies()
	for _, p := range proxies {
		if p.ID == id {
			writeJSON(w, http.StatusOK, p)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// handleHTTPProxyEdit updates an HTTP proxy shortcut configuration.
// PUT /api/v1/http-proxy/{id}
func (s *Server) handleHTTPProxyEdit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	var req HTTPProxyConfig
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if req.HostID == "" || req.TargetPort < 1 || req.TargetPort > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "forward.host_port_required")})
		return
	}
	if !s.requireHTTPProxyAccess(w, r, id) || !s.requireHostAccess(w, r, req.HostID) {
		return
	}
	// Lookup hostname
	for _, h := range s.store.ListHosts() {
		if h.ID == req.HostID {
			req.Hostname = h.Hostname
			break
		}
	}
	if err := s.cfg.UpdateHTTPProxy(id, req); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	// Return updated proxy
	proxies := s.cfg.ListHTTPProxies()
	for _, p := range proxies {
		if p.ID == id {
			writeJSON(w, http.StatusOK, p)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
}

// handleHTTPProxyCopy duplicates an HTTP proxy shortcut.
// POST /api/v1/http-proxy/{id}/copy
func (s *Server) handleHTTPProxyCopy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_id")})
		return
	}
	// 复制会把原条目的 host_id / hostname / target_port 带进响应：范围外主机的条目不能复制。
	if !s.requireHTTPProxyAccess(w, r, id) {
		return
	}
	newProxy, err := s.cfg.CopyHTTPProxy(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, newProxy)
}
