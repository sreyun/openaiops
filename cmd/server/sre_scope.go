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

// scopedTopologyRCASummary renders the topology RCA summary of hostID as the
// caller may see it: rows on out-of-scope hosts are dropped and the summary is
// rebuilt from what remains (computeTopologyRCA renders it from the full,
// unfiltered result). Unrestricted callers get the full summary.
func (s *Server) scopedTopologyRCASummary(r *http.Request, hostID string) string {
	rca := s.computeTopologyRCA(hostID, 7)
	can := s.requestHostScope(r)
	if can == nil {
		return rca.Summary
	}
	rca = s.filterTopologyRCAForUser(r, rca)
	cats := s.hostCategorySnapshot()
	keepNode := func(ref string) bool {
		ref = normalizeTopoRef(ref)
		if topoRefKind(ref) == "host" {
			id := topoRefValue(ref)
			return id == hostID || can(id)
		}
		hids := s.expandTopoRefToHosts(ref, cats)
		if len(hids) == 0 {
			return true
		}
		for _, id := range hids {
			if id == hostID || can(id) {
				return true
			}
		}
		return false
	}
	filterNodes := func(list []TopologyNodeHit) []TopologyNodeHit {
		out := make([]TopologyNodeHit, 0, len(list))
		for _, n := range list {
			if keepNode(n.Ref) {
				out = append(out, n)
			}
		}
		return out
	}
	rca.Upstream = filterNodes(rca.Upstream)
	rca.Downstream = filterNodes(rca.Downstream)
	// Hints were derived from the unfiltered lists; the rows above speak for themselves.
	rca.Hints = nil
	return formatTopologyRCASummary(rca)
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
