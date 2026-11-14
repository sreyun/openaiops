package main

import (
	"net/http"
	"strings"
)

// Host/folder-scoped RBAC: empty AllowedFolderIDs means unrestricted (legacy).
// When set, the user may only see/act on hosts assigned to those folders
// (or nested under them). Admins always bypass.

func (u AccountConfig) hostScopeRestricted() bool {
	return len(u.AllowedFolderIDs) > 0 || len(u.AllowedHostIDs) > 0 || len(u.AllowedTags) > 0
}

func (s *Server) userCanAccessHost(u AccountConfig, hostID string) bool {
	return s.hostAccessFor(u)(hostID)
}

// hostAccessFor 为一个账号预先算好授权判定所需的全部静态输入，返回一个按主机 ID 判定的
// 闭包。判定规则与原来逐台调用 userCanAccessHost 完全一致，只是把「复制整张
// host→folder 映射 + 展开授权文件夹子树」从每台主机一次提到每次请求一次。
//
// 原来 filterHostsForUser / filterAlertsForUser 对**每一台主机、每一条告警**都重复这两步：
// 受限账号看一次主机列表就是 5000 次整表复制，看一次告警面是几千次；而这两个接口每个
// 控制台每 5 秒各打一次。
func (s *Server) hostAccessFor(u AccountConfig) func(hostID string) bool {
	if roleRank(u.Role) >= roleRank(RoleAdmin) || !u.hostScopeRestricted() {
		return func(string) bool { return true }
	}
	allowedIDs := make(map[string]bool, len(u.AllowedHostIDs))
	for _, id := range u.AllowedHostIDs {
		allowedIDs[id] = true
	}
	tags := make([]string, 0, len(u.AllowedTags))
	for _, t := range u.AllowedTags {
		tags = append(tags, strings.TrimSpace(t))
	}
	var assign map[string]string
	var allowedFolders map[string]bool
	if len(u.AllowedFolderIDs) > 0 {
		assign = s.cfg.HostFolderAssign()
		allowedFolders = map[string]bool{}
		for _, fid := range u.AllowedFolderIDs {
			allowedFolders[fid] = true
			for _, child := range s.cfg.FolderDescendantIDs(fid) {
				allowedFolders[child] = true
			}
		}
	}
	return func(hostID string) bool {
		if allowedIDs[hostID] {
			return true
		}
		h, ok := s.store.GetHost(hostID)
		if !ok {
			return false
		}
		if len(tags) > 0 {
			cat := strings.TrimSpace(h.Category)
			for _, t := range tags {
				if strings.EqualFold(t, cat) {
					return true
				}
			}
		}
		if allowedFolders == nil {
			// Only host-id / tag rules apply; the id rule was already checked above.
			return false
		}
		folderID := assign[hostID]
		if folderID == "" {
			return false
		}
		return allowedFolders[folderID]
	}
}

func (s *Server) filterHostsForUser(r *http.Request, hosts []*Host) []*Host {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return hosts
	}
	can := s.hostAccessFor(u)
	out := make([]*Host, 0, len(hosts))
	for _, h := range hosts {
		if h != nil && can(h.ID) {
			out = append(out, h)
		}
	}
	return out
}

func (s *Server) requireHostAccess(w http.ResponseWriter, r *http.Request, hostID string) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if s.userCanAccessHost(u, hostID) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权访问该主机（主机组/标签授权）"})
	return false
}

// requireForwardRuleAccess resolves a forwarding rule by id and enforces the
// caller's host scope on it.
//
// 端口转发规则本身就是一条**通往某台主机的网络通路**：把规则改到别的主机、复制一份、
// 或者把停用的规则重新打开，等价于给自己开一条到那台机器的隧道。此前只有"新建"
// 这一个入口检查了主机授权（forward_api.go 的 handleForwardCreate / handleHTTPProxyCreate），
// 编辑 / 删除 / 启停 / 复制、以及整组操作全都没检查——被主机组授权限制住的 operator
// 可以照样操作范围外主机的规则。
func (s *Server) requireForwardRuleAccess(w http.ResponseWriter, r *http.Request, ruleID string) (*forwardRule, bool) {
	rule := s.forward.getRule(ruleID)
	if rule == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "forward.rule_not_found")})
		return nil, false
	}
	if !s.requireHostAccess(w, r, rule.hostID) {
		return nil, false
	}
	return rule, true
}

// requireForwardGroupAccess enforces the caller's host scope on every rule in a
// port-range group. 整组操作里只要有一条落在授权范围外就整体拒绝——放行"部分成功"
// 只会让人以为组里剩下的规则不存在。
func (s *Server) requireForwardGroupAccess(w http.ResponseWriter, r *http.Request, gid string) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return true
	}
	for _, id := range s.forward.groupRuleIDs(gid) {
		if rule := s.forward.getRule(id); rule != nil && !s.userCanAccessHost(u, rule.hostID) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权访问该主机（主机组/标签授权）"})
			return false
		}
	}
	return true
}

// requireHTTPProxyAccess mirrors requireForwardRuleAccess for HTTP proxy entries.
func (s *Server) requireHTTPProxyAccess(w http.ResponseWriter, r *http.Request, proxyID string) bool {
	for _, p := range s.cfg.ListHTTPProxies() {
		if p.ID == proxyID {
			return s.requireHostAccess(w, r, p.HostID)
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	return false
}

// filterForwardRulesForUser drops rules whose host is outside the caller's scope.
// 与 handleHTTPProxyList 的既有做法一致：列表本身就会暴露"有哪些主机、开了哪些端口"。
func (s *Server) filterForwardRulesForUser(r *http.Request, rules []forwardInfo) []forwardInfo {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return rules
	}
	out := make([]forwardInfo, 0, len(rules))
	for _, rule := range rules {
		if s.userCanAccessHost(u, rule.HostID) {
			out = append(out, rule)
		}
	}
	return out
}

// requireIncidentAccess enforces the caller's host scope on one incident.
//
// SRE 事件挂在具体主机上（HostID），而事件详情、AI 诊断、闭环操作会把这台主机的
// 指标、日志乃至终端摘要一并拉出来——对被主机组/标签限制住的账号，这等于绕开授权
// 读取范围外主机的运行数据。没有主机归属的平台级事件（HostID 为空）照常放行，
// 与 filterAlertsForUser 对无主机告警的处理一致。
func (s *Server) requireIncidentAccess(w http.ResponseWriter, r *http.Request, hostID string) bool {
	if strings.TrimSpace(hostID) == "" {
		return true
	}
	return s.requireHostAccess(w, r, hostID)
}

// requirePlaybookExecutionHostAccess denies get/cancel/approve/reject when any host
// recorded on the execution is outside the caller's scope. Manual execute already
// filters via filterHostsForUser; previously list/get/cancel returned full
// HostResults (including command Output) for foreign hosts, and schedule-approval
// launched the full unfiltered online target set.
func (s *Server) requirePlaybookExecutionHostAccess(w http.ResponseWriter, r *http.Request, exec PlaybookExecution) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return true
	}
	can := s.hostAccessFor(u)
	for hid := range exec.HostResults {
		if strings.TrimSpace(hid) == "" {
			continue
		}
		if !can(hid) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权访问该主机（主机组/标签授权）"})
			return false
		}
	}
	return true
}

// memoHostAccess caches a host predicate per host ID for one request: list
// filters ask about the same few hosts over and over (every incident / run /
// record of a host), and each miss of hostAccessFor's closure copies the host.
// Not safe for concurrent use; keep it inside one request goroutine.
func memoHostAccess(can func(string) bool) func(string) bool {
	cache := map[string]bool{}
	return func(id string) bool {
		if v, ok := cache[id]; ok {
			return v
		}
		v := can(id)
		cache[id] = v
		return v
	}
}

// listHostAccess returns the caller's memoised host predicate for filtering a
// list, or nil when the caller is not host-restricted (no filtering needed).
//
// The predicate's static inputs (host→folder map copy, folder subtree
// expansion) are built once per request — the per-row userCanAccessHost calls
// these filters used to make rebuilt them for every row.
func (s *Server) listHostAccess(r *http.Request) func(string) bool {
	can := s.requestHostScope(r)
	if can == nil {
		return nil
	}
	return memoHostAccess(can)
}

// filterPlaybookExecutionsForUser drops executions that touch any out-of-scope host.
// Partial redaction would still leak that foreign hosts were targeted; hide the row.
func (s *Server) filterPlaybookExecutionsForUser(r *http.Request, list []PlaybookExecution) []PlaybookExecution {
	can := s.listHostAccess(r)
	if can == nil {
		return list
	}
	out := make([]PlaybookExecution, 0, len(list))
	for _, e := range list {
		allowed := true
		for hid := range e.HostResults {
			if strings.TrimSpace(hid) == "" {
				continue
			}
			if !can(hid) {
				allowed = false
				break
			}
		}
		if allowed {
			out = append(out, e)
		}
	}
	return out
}

// filterIncidentsForUser drops host-bound incidents outside the caller's scope.
func (s *Server) filterIncidentsForUser(r *http.Request, list []Incident) []Incident {
	can := s.listHostAccess(r)
	if can == nil {
		return list
	}
	out := make([]Incident, 0, len(list))
	for _, inc := range list {
		if strings.TrimSpace(inc.HostID) == "" || can(inc.HostID) {
			out = append(out, inc)
		}
	}
	return out
}

// filterAlertsForUser drops alerts whose HostID is outside the caller's scope.
// Alerts without a host_id (global checks) are kept for scoped users only when
// they are not host-bound; host-bound entries are always filtered.
func (s *Server) filterAlertsForUser(r *http.Request, alerts []Alert) []Alert {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return alerts
	}
	can := s.hostAccessFor(u)
	out := make([]Alert, 0, len(alerts))
	for _, a := range alerts {
		if a.HostID == "" || can(a.HostID) {
			out = append(out, a)
		}
	}
	return out
}

// filterAlertRecordsForUser mirrors filterAlertsForUser for persistent history.
func (s *Server) filterAlertRecordsForUser(r *http.Request, records []AlertRecord) []AlertRecord {
	can := s.listHostAccess(r)
	if can == nil {
		return records
	}
	out := make([]AlertRecord, 0, len(records))
	for _, rec := range records {
		if rec.HostID == "" || can(rec.HostID) {
			out = append(out, rec)
		}
	}
	return out
}

// filterDeskSessionsForUser drops desktop session metadata outside the caller's
// host scope. List/replay previously returned every host's sessions while
// open/WS already required requireHostAccess.
func (s *Server) filterDeskSessionsForUser(r *http.Request, sessions []deskSessionInfo) []deskSessionInfo {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return sessions
	}
	can := s.hostAccessFor(u)
	out := make([]deskSessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		if sess.HostID == "" || can(sess.HostID) {
			out = append(out, sess)
		}
	}
	return out
}

// filterTermSessionsForUser drops terminal session metadata outside the caller's
// host scope. Live open already gates; list/replay/observe must match.
func (s *Server) filterTermSessionsForUser(r *http.Request, sessions []termSessionInfo) []termSessionInfo {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return sessions
	}
	can := s.hostAccessFor(u)
	out := make([]termSessionInfo, 0, len(sessions))
	for _, sess := range sessions {
		if sess.HostID == "" || can(sess.HostID) {
			out = append(out, sess)
		}
	}
	return out
}

// filterInventoryRows keeps only inventory maps whose host_id the caller may access.
func (s *Server) filterInventoryRows(r *http.Request, rows []map[string]any) []map[string]any {
	can := s.listHostAccess(r)
	if can == nil {
		return rows
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		hid, _ := row["host_id"].(string)
		if hid != "" && can(hid) {
			out = append(out, row)
		}
	}
	return out
}

// HostFolderAssign returns a copy of hostID → folderID map.
func (cs *ConfigStore) HostFolderAssign() map[string]string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	out := make(map[string]string, len(cs.cfg.HostFolderAssign))
	for k, v := range cs.cfg.HostFolderAssign {
		out[k] = v
	}
	return out
}

// FolderDescendantIDs returns all folder IDs under root (not including root).
func (cs *ConfigStore) FolderDescendantIDs(root string) []string {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	n := findFolderNode(cs.cfg.HostFolders, root)
	if n == nil {
		return nil
	}
	var out []string
	var walk func([]HostFolderNode)
	walk = func(list []HostFolderNode) {
		for _, c := range list {
			out = append(out, c.ID)
			walk(c.Children)
		}
	}
	walk(n.Children)
	return out
}

// requireHostIDsAccess enforces host scope on every non-empty host id in the list.
// CMDB / 拓扑 / API 监控 / 变更单 / 冻结窗把 host_ids 当成作用范围：只要有一台落在授权范围外就整单拒绝——
// 否则受限账号可以给范围外主机伪造「已批准」变更，从而打开 remoteGateCheck 的冻结/高危闸门。
func (s *Server) requireHostIDsAccess(w http.ResponseWriter, r *http.Request, hostIDs []string) bool {
	for _, id := range hostIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !s.requireHostAccess(w, r, id) {
			return false
		}
	}
	return true
}

// requirePlaybookTargetsAccess denies saving a playbook whose step targets bind
// hosts outside the caller's AllowedHostIDs / folder / tag scope.
//
// Manual execute already filters via filterHostsForUser, but upsert + schedule
// did not: a scoped operator could POST target=host:<foreign> (or "all") with
// schedule.enabled and the server-side scheduler would fire read-only modules
// (gather_facts / file_head / …) on unauthorized agents with no approval gate.
func (s *Server) requirePlaybookTargetsAccess(w http.ResponseWriter, r *http.Request, pb Playbook) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return true
	}
	if s.playbooks == nil {
		return true
	}
	allHosts := s.store.ListHosts()
	seen := map[string]bool{}
	var ids []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		ids = append(ids, id)
	}
	for _, step := range pb.Steps {
		parts := splitPlaybookTargets(step.Target)
		if len(parts) == 0 {
			parts = []string{"all"}
		}
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" || part == "all" {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "主机范围授权账号不能将剧本目标设为全部主机"})
				return false
			}
			if strings.HasPrefix(part, "host:") {
				add(part[len("host:"):])
				continue
			}
			for _, h := range s.playbooks.resolveOneTarget(part, allHosts) {
				if h != nil {
					add(h.ID)
				}
			}
		}
	}
	return s.requireHostIDsAccess(w, r, ids)
}

// topologyRefsHostIDs extracts concrete host ids referenced by topology node refs
// (host:<id> or bare id). Category refs expand to every host currently in that
// category — binding a cat: node is equivalent to binding that whole set.
func (s *Server) topologyRefsHostIDs(refs ...string) []string {
	cats := s.hostCategorySnapshot()
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, raw := range refs {
		ref := normalizeTopoRef(raw)
		if ref == "" {
			continue
		}
		switch topoRefKind(ref) {
		case "host":
			add(topoRefValue(ref))
		case "cat":
			for _, hid := range s.expandTopoRefToHosts(ref, cats) {
				add(hid)
			}
		}
	}
	return out
}

// requireTopologyEdgeAccess gates creating/updating a topology edge so a scoped
// operator cannot attach out-of-scope hosts (directly or via cat: expansion).
func (s *Server) requireTopologyEdgeAccess(w http.ResponseWriter, r *http.Request, e TopologyEdge) bool {
	return s.requireHostIDsAccess(w, r, s.topologyRefsHostIDs(e.From, e.To))
}

// filterTopologyRCAForUser drops related hosts / incidents / changes outside the
// caller's host scope. RCA already gates the seed host; without this filter,
// same_category soft links and crafted edges disclose foreign host timelines.
func (s *Server) filterTopologyRCAForUser(r *http.Request, rca TopologyRCA) TopologyRCA {
	can := s.requestHostScope(r)
	if can == nil {
		return rca
	}
	return s.scopeTopologyRCA(can, rca)
}

// scopeTopologyRCA narrows an RCA result to the hosts can accepts (the seed host
// itself is always kept: callers gate it before computing the RCA).
//
// Every derived field is rebuilt from the narrowed lists: Summary is rendered by
// computeTopologyRCA from the full result and names foreign hosts, their open
// incidents and the latest foreign change; Upstream / Downstream carry host:<id>
// refs; Hints were derived from the unfiltered lists.
func (s *Server) scopeTopologyRCA(can func(string) bool, rca TopologyRCA) TopologyRCA {
	seed := rca.HostID
	ok := func(id string) bool {
		id = strings.TrimSpace(id)
		return id == "" || id == seed || can(id)
	}
	hosts := make([]TopologyHostHit, 0, len(rca.RelatedHosts))
	for _, h := range rca.RelatedHosts {
		if ok(h.HostID) {
			hosts = append(hosts, h)
		}
	}
	rca.RelatedHosts = hosts
	incs := make([]TopologyIncHit, 0, len(rca.OpenIncidents))
	for _, inc := range rca.OpenIncidents {
		if ok(inc.HostID) {
			incs = append(incs, inc)
		}
	}
	rca.OpenIncidents = incs
	chs := make([]TopologyChangeHit, 0, len(rca.RecentChanges))
	for _, c := range rca.RecentChanges {
		// Ops change records carry every bound host joined with ",".
		all := true
		for _, id := range strings.Split(c.HostID, ",") {
			if !ok(id) {
				all = false
				break
			}
		}
		if all {
			chs = append(chs, c)
		}
	}
	rca.RecentChanges = chs
	// Node refs: host:<id> must be in scope; cat:<name> only when every host of
	// that category is (the same rule as edge visibility). svc/vm/container refs
	// name no host and come from edges whose other end is the in-scope seed.
	cats := s.hostCategorySnapshot()
	keepNode := func(ref string) bool {
		ref = normalizeTopoRef(ref)
		switch topoRefKind(ref) {
		case "host":
			return ok(topoRefValue(ref))
		case "cat":
			for _, id := range s.expandTopoRefToHosts(ref, cats) {
				if !ok(id) {
					return false
				}
			}
		}
		return true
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
	edgesConfigured := true
	for _, h := range rca.Hints {
		if h == topoHintNoEdges {
			edgesConfigured = false
		}
	}
	// Same order as computeTopologyRCA: the summary is rendered before hints are set.
	rca.Hints = nil
	if rca.HostID != "" {
		rca.Summary = formatTopologyRCASummary(rca)
	}
	rca.Hints = topologyRCAHints(rca, edgesConfigured)
	return rca
}

// changeRecordHostIDs collects HostIDs plus any host-typed OpsLink targets.
func changeRecordHostIDs(rec ChangeRecord) []string {
	out := make([]string, 0, len(rec.HostIDs)+len(rec.Links))
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	for _, id := range rec.HostIDs {
		add(id)
	}
	for _, l := range rec.Links {
		if strings.EqualFold(strings.TrimSpace(l.Type), "host") {
			add(l.ID)
		}
	}
	return out
}

// requireChangeAccess enforces host scope on an existing change record.
func (s *Server) requireChangeAccess(w http.ResponseWriter, r *http.Request, rec ChangeRecord) bool {
	return s.requireHostIDsAccess(w, r, changeRecordHostIDs(rec))
}

// filterChangesForUser drops change records that bind any out-of-scope host.
// 无主机绑定的平台级变更对受限账号仍可见（与无主机事件一致）；一旦挂了 host_id，
// 必须全部在授权范围内才返回——避免列表本身泄露「范围外主机正在做变更」。
func (s *Server) filterChangesForUser(r *http.Request, list []ChangeRecord) []ChangeRecord {
	can := s.listHostAccess(r)
	if can == nil {
		return list
	}
	out := make([]ChangeRecord, 0, len(list))
	for _, rec := range list {
		ids := changeRecordHostIDs(rec)
		if len(ids) == 0 || hostsAllAllowed(can, ids) {
			out = append(out, rec)
		}
	}
	return out
}

// requireChangeWindowHosts gates freeze-window mutate: global windows (no host_ids
// and no categories) are admin-only; listed hosts must be in scope; categories expand
// freeze to every host in that category (OR-matched with host_ids in activeFreezeWindow),
// so they require a matching AllowedTags entry (or admin).
func (s *Server) requireChangeWindowHosts(w http.ResponseWriter, r *http.Request, hostIDs, categories []string) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	hasHosts, hasCats := false, false
	for _, id := range hostIDs {
		if strings.TrimSpace(id) != "" {
			hasHosts = true
			break
		}
	}
	cats := make([]string, 0, len(categories))
	for _, c := range categories {
		c = strings.TrimSpace(c)
		if c != "" {
			hasCats = true
			cats = append(cats, c)
		}
	}
	if !hasHosts && !hasCats {
		if roleRank(u.Role) < roleRank(RoleAdmin) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "全局变更窗口仅管理员可配置"})
			return false
		}
		return true
	}
	if hasCats && roleRank(u.Role) < roleRank(RoleAdmin) {
		if len(u.AllowedTags) == 0 {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "分类范围变更窗口仅管理员或标签授权账号可配置"})
			return false
		}
		allowed := map[string]bool{}
		for _, t := range u.AllowedTags {
			allowed[strings.ToLower(strings.TrimSpace(t))] = true
		}
		for _, c := range cats {
			if !allowed[strings.ToLower(c)] {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权配置该分类的变更窗口"})
				return false
			}
		}
	}
	if hasHosts && !s.requireHostIDsAccess(w, r, hostIDs) {
		return false
	}
	return true
}

// hostLogVisibility 返回一个"这台主机的日志能不能给这个人看"的谓词，不受限时返回 nil
// （调用方据此跳过过滤，零开销）。
//
// 与 filterHostsForUser 用同一套判定：解析不出用户、未设限、管理员，三种情况都不过滤。
// 单独抽出来是因为日志检索要在**环形缓冲的扫描循环里**逐条问一次，不能每条都去解析会话。
func (s *Server) hostLogVisibility(r *http.Request) func(string) bool {
	// 结果缓存在闭包里：一次检索会对同一批 host_id 反复提问，而授权判定要查主机、
	// 查分组、展开子分组，逐条现算会把日志检索拖慢一个量级。判定的静态输入
	// （分组映射、子分组展开）也只在这里算一次，不再每台主机重算。
	return s.listHostAccess(r)
}

func (s *Server) filterRemediationRunsForUser(r *http.Request, list []RemediationRun) []RemediationRun {
	can := s.listHostAccess(r)
	if can == nil {
		return list
	}
	out := make([]RemediationRun, 0, len(list))
	for _, run := range list {
		if run.HostID == "" || can(run.HostID) {
			out = append(out, run)
		}
	}
	return out
}

func (s *Server) filterTicketsForUser(r *http.Request, list []Ticket) []Ticket {
	can := s.listHostAccess(r)
	if can == nil {
		return list
	}
	// One snapshot of incident → host for the whole list instead of a locked
	// linear incidents.Get scan per ticket link.
	incHosts := s.incidents.hostIDsByID()
	lookup := func(id int64) (string, bool) {
		h, ok := incHosts[id]
		return h, ok
	}
	out := make([]Ticket, 0, len(list))
	for _, tk := range list {
		if hostsAllAllowed(can, ticketHostIDsWith(tk, lookup)) {
			out = append(out, tk)
		}
	}
	return out
}

// requireIncidentByID loads an incident and enforces host scope on it.
// Used by mutate paths (ack/resolve/comment) that previously only looked up by id.
func (s *Server) requireIncidentByID(w http.ResponseWriter, r *http.Request, id int64) (Incident, bool) {
	inc, found := s.incidents.Get(id)
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "incident.not_found")})
		return Incident{}, false
	}
	if !s.requireIncidentAccess(w, r, inc.HostID) {
		return Incident{}, false
	}
	return inc, true
}

// requireRemediationRunAccess enforces host scope before approve/reject.
// Approving a pending run launches a playbook on run.HostID — without this check,
// a folder-scoped operator can execute change modules on out-of-scope hosts.
func (s *Server) requireRemediationRunAccess(w http.ResponseWriter, r *http.Request, runID int64) (RemediationRun, bool) {
	var run RemediationRun
	found := false
	for _, rr := range s.remediation.Runs() {
		if rr.ID == runID {
			run, found = rr, true
			break
		}
	}
	if !found && s.pg != nil {
		for _, rr := range s.pg.listRemediationRuns(1000) {
			if rr.ID == runID {
				run, found = rr, true
				break
			}
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": Tr(r, "remediation.run_not_found")})
		return RemediationRun{}, false
	}
	if !s.requireHostAccess(w, r, run.HostID) {
		return RemediationRun{}, false
	}
	return run, true
}

func (s *Server) requireTicketAccess(w http.ResponseWriter, r *http.Request, tk Ticket) bool {
	u, ok := s.currentUser(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return false
	}
	if s.userCanAccessTicket(u, tk) {
		return true
	}
	writeJSON(w, http.StatusForbidden, map[string]string{"error": "无权访问该主机（主机组/标签授权）"})
	return false
}

// requireTicketHostBindings enforces host scope on incident_id / host|incident links
// a caller is about to attach (create / update / link).
func (s *Server) requireTicketHostBindings(w http.ResponseWriter, r *http.Request, incidentID int64, links []OpsLink) bool {
	if incidentID > 0 {
		if inc, ok := s.incidents.Get(incidentID); ok {
			if !s.requireIncidentAccess(w, r, inc.HostID) {
				return false
			}
		}
	}
	for _, l := range links {
		switch strings.ToLower(strings.TrimSpace(l.Type)) {
		case "host":
			if id := strings.TrimSpace(l.ID); id != "" && !s.requireHostAccess(w, r, id) {
				return false
			}
		case "incident":
			if id := parseOpsLinkInt(l.ID); id > 0 {
				if inc, ok := s.incidents.Get(id); ok && !s.requireIncidentAccess(w, r, inc.HostID) {
					return false
				}
			}
		}
	}
	return true
}

// ticketHostIDs returns every host this ticket is bound to: linked incident host
// plus any OpsLink of type "host". Empty means platform-level (no host scope).
func (s *Server) ticketHostIDs(tk Ticket) []string {
	return ticketHostIDsWith(tk, func(id int64) (string, bool) {
		inc, ok := s.incidents.Get(id)
		return inc.HostID, ok
	})
}

// ticketHostIDsWith is ticketHostIDs with the incident → host lookup supplied by
// the caller (list filters pass one snapshot map for the whole list).
func ticketHostIDsWith(tk Ticket, incidentHost func(int64) (string, bool)) []string {
	seen := map[string]bool{}
	var out []string
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			return
		}
		seen[id] = true
		out = append(out, id)
	}
	if tk.IncidentID > 0 {
		if h, ok := incidentHost(tk.IncidentID); ok {
			add(h)
		}
	}
	for _, l := range tk.Links {
		if strings.EqualFold(l.Type, "host") {
			add(l.ID)
		}
		if strings.EqualFold(l.Type, "incident") {
			if id := parseOpsLinkInt(l.ID); id > 0 {
				if h, ok := incidentHost(id); ok {
					add(h)
				}
			}
		}
	}
	return out
}

// userCanAccessTicket reports whether every host bound to the ticket is in scope.
// Tickets with no host binding stay visible (same rule as host-less incidents).
func (s *Server) userCanAccessTicket(u AccountConfig, tk Ticket) bool {
	if roleRank(u.Role) >= roleRank(RoleAdmin) || !u.hostScopeRestricted() {
		return true
	}
	hosts := s.ticketHostIDs(tk)
	if len(hosts) == 0 {
		return true
	}
	return hostsAllAllowed(s.hostAccessFor(u), hosts)
}
