package main

import (
	"database/sql"
	"net/http"
	"strings"
)

// Host-scope helpers for the SRE / alerting / AI surfaces (SLOs, topology edges,
// log diagnosis, AI inspection, incident prompts, Sreyun sessions).
//
// Same rule as host_rbac.go: admins and accounts without AllowedFolderIDs /
// AllowedHostIDs / AllowedTags are unrestricted; host-less (platform-level)
// objects stay visible to everyone; anything bound to hosts is visible only
// when every bound host is in scope.

// requestHostScope returns the caller's host predicate, or nil when the caller
// is not host-restricted (admin / unrestricted account / no session).
func (s *Server) requestHostScope(r *http.Request) func(string) bool {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return nil
	}
	return s.hostAccessFor(u)
}

// actorHostScope is requestHostScope for an agent tool call made on behalf of
// actor (empty actor = system-initiated: unrestricted).
func (h *SreyunCore) actorHostScope(actor string) func(string) bool {
	if actor == "" || h == nil || h.s == nil || h.s.cfg == nil {
		return nil
	}
	u, ok := h.s.cfg.UserByName(actor)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return nil
	}
	return h.s.hostAccessFor(u)
}

// hostsAllAllowed reports whether every non-empty id passes can (nil = unrestricted).
func hostsAllAllowed(can func(string) bool, ids []string) bool {
	if can == nil {
		return true
	}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id != "" && !can(id) {
			return false
		}
	}
	return true
}

// ---- SLO ----

// sloVisibleWith reports whether an SLO may be shown under predicate can.
func (s *Server) sloVisibleWith(can func(string) bool, slo SLO) bool {
	return hostsAllAllowed(can, sloScopeHostIDs(s.cfg, slo))
}

// requireSLOWriteAccess gates create / update / delete of an SLO for host-scoped
// accounts. A metric SLO reads the bound host's metric history (its trend is a
// per-bucket good/total ratio that reconstructs the metric), and a breaching SLO
// opens incidents and a freeze window over the hosts it measures — so a scoped
// account may only manage SLOs bound to hosts that are all in its scope.
// Platform-level SLOs (PromQL, HTTP checks, API endpoints of systems without
// hosts) would freeze every host and run arbitrary PromQL; like global change
// windows they are not configurable by host-scoped accounts.
func (s *Server) requireSLOWriteAccess(w http.ResponseWriter, r *http.Request, slo SLO) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return true
	}
	hosts := sloScopeHostIDs(s.cfg, slo)
	if len(hosts) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "主机范围授权账号只能为授权主机配置 SLO（指标源 / 业务系统接口 / 进程拨测须绑定授权主机）"})
		return false
	}
	return s.requireHostIDsAccess(w, r, hosts)
}

// findSLO returns the stored SLO with id.
func (s *Server) findSLO(id string) (SLO, bool) {
	id = strings.TrimSpace(id)
	if id == "" || s.cfg == nil {
		return SLO{}, false
	}
	for _, x := range s.cfg.SLOs() {
		if x.ID == id {
			return x, true
		}
	}
	return SLO{}, false
}

// ---- topology edges ----

// topologyEdgeHostIDsWith resolves the concrete hosts an edge binds (host: refs
// and cat: refs expanded against one category snapshot), like topologyRefsHostIDs
// but without re-snapshotting every host for each edge of a list.
func (s *Server) topologyEdgeHostIDsWith(cats map[string]string, e TopologyEdge) []string {
	var out []string
	for _, raw := range []string{e.From, e.To} {
		ref := normalizeTopoRef(raw)
		switch topoRefKind(ref) {
		case "host":
			out = append(out, topoRefValue(ref))
		case "cat":
			out = append(out, s.expandTopoRefToHosts(ref, cats)...)
		}
	}
	return out
}

// filterTopologyEdgesForUser hides edges that bind out-of-scope hosts: the edge
// list itself discloses other teams' hosts and dependencies, and the edge IDs
// are what upsert/delete address.
func (s *Server) filterTopologyEdgesForUser(r *http.Request, edges []TopologyEdge) []TopologyEdge {
	can := s.requestHostScope(r)
	if can == nil {
		return edges
	}
	cats := s.hostCategorySnapshot()
	out := make([]TopologyEdge, 0, len(edges))
	for _, e := range edges {
		if hostsAllAllowed(can, s.topologyEdgeHostIDsWith(cats, e)) {
			out = append(out, e)
		}
	}
	return out
}

// hostIDsByID returns incident ID → host ID for every stored incident in one
// pass under the lock (no Incident copies), for filters that resolve many
// ticket → incident links per request.
func (m *incidentManager) hostIDsByID() map[int64]string {
	if m == nil {
		return map[int64]string{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[int64]string, len(m.incidents))
	for i := range m.incidents {
		out[m.incidents[i].ID] = m.incidents[i].HostID
	}
	return out
}

// ---- incident timelines ----

// incidentTopologyRCAHidden replaces stored topology RCA timeline entries in
// incident lists returned to host-scoped callers (the detail view re-renders
// the RCA from in-scope rows instead, see scopeIncidentForUser).
const incidentTopologyRCAHidden = "拓扑 RCA 原文可能涉及授权范围外的主机，列表中不展示；请打开事件详情查看按授权范围重算的拓扑 RCA。"

// scopeIncidentTimeline returns inc with its topology_rca timeline entries
// rewritten to text(). Timeline is copied first: the slice shares its backing
// array with the incident manager's state.
func scopeIncidentTimeline(inc Incident, text func() string) Incident {
	idx := -1
	for i, e := range inc.Timeline {
		if e.Kind == "topology_rca" {
			idx = i
			break
		}
	}
	if idx < 0 {
		return inc
	}
	tl := make([]IncidentEvent, len(inc.Timeline))
	copy(tl, inc.Timeline)
	for i := idx; i < len(tl); i++ {
		if tl[i].Kind == "topology_rca" {
			tl[i].Text = text()
		}
	}
	inc.Timeline = tl
	return inc
}

// scopeIncidentForUser prepares one incident for the requesting user.
//
// appendTopologyRCAToIncident stores the RCA summary computed over every
// related host — foreign hostnames, their open incidents (ID and title) and the
// latest change on them — in the incident's own timeline, which anyone who may
// view the incident reads. For host-scoped callers those entries are replaced
// with the RCA re-rendered from in-scope rows (computed at most once per call).
func (s *Server) scopeIncidentForUser(r *http.Request, inc Incident) Incident {
	can := s.requestHostScope(r)
	if can == nil {
		return inc
	}
	var cached *string
	return scopeIncidentTimeline(inc, func() string {
		if cached == nil {
			v := incidentTopologyRCAHidden
			if inc.HostID != "" {
				v = s.scopeTopologyRCA(can, s.computeTopologyRCA(inc.HostID, 7)).Summary
			}
			cached = &v
		}
		return *cached
	})
}

// scopeIncidentsForUser is scopeIncidentForUser for lists: re-computing the RCA
// of every listed incident would cost a topology walk (and PG queries) per row,
// so stored entries are replaced with a pointer to the detail view.
func (s *Server) scopeIncidentsForUser(r *http.Request, list []Incident) []Incident {
	if s.requestHostScope(r) == nil {
		return list
	}
	out := make([]Incident, len(list))
	for i, inc := range list {
		out[i] = scopeIncidentTimeline(inc, func() string { return incidentTopologyRCAHidden })
	}
	return out
}

// scopeIncidentBriefForUser is the cheap single-incident variant used for the
// echo of mutations (ack / resolve / comment / assign): the UI re-opens the
// detail view afterwards, which re-renders the scoped RCA.
func (s *Server) scopeIncidentBriefForUser(r *http.Request, inc Incident) Incident {
	if s.requestHostScope(r) == nil {
		return inc
	}
	return scopeIncidentTimeline(inc, func() string { return incidentTopologyRCAHidden })
}

// ---- logs ----

// recentErrorsScoped returns up to limit error/warn lines since a timestamp,
// restricted to hostID when set and to hosts passing visible (nil = all).
func (ls *logStore) recentErrorsScoped(since int64, limit int, hostID string, visible func(string) bool) []StoredLog {
	ls.mu.RLock()
	defer ls.mu.RUnlock()
	out := []StoredLog{}
	for i := len(ls.logs) - 1; i >= 0 && len(out) < limit; i-- {
		l := ls.logs[i]
		if l.Ts < since || (l.Level != "error" && l.Level != "warn") {
			continue
		}
		if hostID != "" && l.HostID != hostID {
			continue
		}
		if visible != nil && !visible(l.HostID) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// errorCountScoped counts error lines since a timestamp, restricted like
// recentErrorsScoped. The predicate runs once per host, outside the store lock.
func (ls *logStore) errorCountScoped(since int64, hostID string, visible func(string) bool) int {
	perHost := map[string]int{}
	ls.mu.RLock()
	for _, l := range ls.logs {
		if l.Ts >= since && l.Level == "error" && (hostID == "" || l.HostID == hostID) {
			perHost[l.HostID]++
		}
	}
	ls.mu.RUnlock()
	n := 0
	for id, c := range perHost {
		if visible == nil || visible(id) {
			n += c
		}
	}
	return n
}

// ---- Sreyun sessions ----

// sreyunSessionAccessible reports whether user u may read / continue / edit a
// session with the given owner. Admins see every session; everyone else only
// their own. Sessions persisted before ownership was recorded (empty owner) may
// hold another user's conversation and tool results, so they are admin-only.
func sreyunSessionAccessible(u AccountConfig, owner string) bool {
	if roleRank(u.Role) >= roleRank(RoleAdmin) {
		return true
	}
	owner = strings.TrimSpace(owner)
	return owner != "" && strings.EqualFold(owner, u.Username)
}

// requireSreyunSessionAccess enforces sreyunSessionAccessible for session id.
// A session that does not exist passes (nothing to disclose; callers 404 on
// their own). Foreign sessions answer 404 so session IDs cannot be probed.
func (s *Server) requireSreyunSessionAccess(w http.ResponseWriter, r *http.Request, id int64) bool {
	if s.pg == nil || id <= 0 {
		return true
	}
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	owner, exists, err := s.pg.sreyunSessionOwner(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取会话失败"})
		return false
	}
	if !exists || sreyunSessionAccessible(u, owner) {
		return true
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "会话不存在"})
	return false
}

// sreyunSessionOwner returns the recorded owner of a session ("" for legacy rows)
// and whether the session exists.
func (p *pgStore) sreyunSessionOwner(id int64) (string, bool, error) {
	var owner sql.NullString
	err := p.db.QueryRow(`SELECT owner FROM hermes_sessions WHERE id=$1`, id).Scan(&owner)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return owner.String, true, nil
}

// claimSreyunSession records owner on a session that has none yet (the session
// row is created by the chat loop; ownership is attached right after).
func (p *pgStore) claimSreyunSession(id int64, owner string) error {
	owner = strings.TrimSpace(owner)
	if id <= 0 || owner == "" {
		return nil
	}
	_, err := p.db.Exec(`UPDATE hermes_sessions SET owner=$1 WHERE id=$2 AND COALESCE(owner,'')=''`, owner, id)
	return err
}
