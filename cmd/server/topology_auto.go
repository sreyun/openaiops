package main

import (
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

var reComposeProject = regexp.MustCompile(`^([a-zA-Z0-9][a-zA-Z0-9_.-]*)_[a-zA-Z0-9][a-zA-Z0-9_.-]*_\d+$`)

const (
	// autoTopoCacheTTL：发现要逐个调用 K8s API Server、全表扫 Hyper-V / 容器清单，
	// 而预览是 viewer 可用的 GET，不能每次点开都重跑一遍。
	autoTopoCacheTTL = 45 * time.Second
	// autoTopoMaxApply 单次合并写入的自动边上限：几千台跑容器的主机一次就是上万条边，
	// 每条 RCA 都要对它们做 O(E²) 扩展。
	autoTopoMaxApply   = 5000
	autoTopoNotePrefix = "[auto] "
)

// autoTopoCache memoises discoverAutoTopologyEdges for autoTopoCacheTTL.
type autoTopoCache struct {
	mu    sync.Mutex
	at    time.Time
	edges []TopologyEdge
}

// discoverAutoTopologyEdgesCached returns a recent discovery result (the slice is
// shared: callers must not modify its elements in place).
func (s *Server) discoverAutoTopologyEdgesCached() []TopologyEdge {
	c := &s.autoTopo
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < autoTopoCacheTTL {
		return c.edges
	}
	c.edges = s.discoverAutoTopologyEdges()
	c.at = time.Now()
	return c.edges
}

// discoverAutoTopologyEdges derives lightweight dependency edges from K8s, Hyper-V
// and container inventories already linked to managed hosts.
//
// 容器 / 虚拟机 / Compose 项目引用都带上所在主机：container:<hostID>/<name>、
// vm:<hvHostID>/<name>、svc:compose:<hostID>/<project>（与资源搜索、定位接口的 ref 口径一致）。
// 原来只写 container:<name>，RCA 展开时会把所有跑着同名容器（node-exporter、redis、nginx…）
// 的主机都当成彼此的上下游，事件时间线和 AI 提示里塞满不相干的主机；Hyper-V 同名虚拟机同理。
func (s *Server) discoverAutoTopologyEdges() []TopologyEdge {
	seen := map[string]bool{}
	var edges []TopologyEdge
	add := func(from, to, kind, note string) {
		from = normalizeTopoRef(from)
		to = normalizeTopoRef(to)
		kind = normalizeTopoKind(kind)
		if from == "" || to == "" || from == to {
			return
		}
		key := from + "|" + to + "|" + kind
		if seen[key] {
			return
		}
		seen[key] = true
		edges = append(edges, TopologyEdge{
			ID: "auto-" + genToken()[:8], From: from, To: to, Kind: kind, Note: note,
		})
	}

	clusters := s.cfg.ListK8sClusters()
	var idx k8sHostIndex
	if len(clusters) > 0 {
		idx = s.buildK8sHostIndex() // 一次请求只建一次主机索引（原来每个节点重建一次）
	}
	for _, cluster := range clusters {
		if !cluster.Enabled {
			continue
		}
		cli, err := newK8sRESTClient(cluster)
		if err != nil {
			continue
		}
		nodes, err := cli.ListNodes()
		if err != nil {
			continue
		}
		for _, it := range nodes {
			_, name := k8sMetaName(it)
			row := map[string]any{"name": name}
			s.enrichK8sNodeRowWithIndex(it, row, idx)
			hid, _ := row["linked_host_id"].(string)
			if hid == "" {
				continue
			}
			svc := "svc:k8s:" + cluster.ID + ":node:" + name
			add("host:"+hid, svc, "runs_on", "K8s 节点 "+name+" @ "+cluster.Name)
			add(svc, "host:"+hid, "depends_on", "节点承载于纳管主机")
		}
	}

	if s.pg != nil {
		if hvRows, err := s.pg.getAllHyperVInventories(); err == nil {
			s.enrichHyperVLinks(hvRows)
			for _, row := range hvRows {
				hvHost, _ := row["host_id"].(string)
				if hvHost == "" {
					continue
				}
				guests, _ := row["guests"].([]any)
				for _, gi := range guests {
					g, ok := gi.(map[string]any)
					if !ok {
						continue
					}
					gname, _ := g["name"].(string)
					gname = strings.ToLower(strings.TrimSpace(gname))
					if gname == "" {
						continue
					}
					vmRef := "vm:" + hvHost + "/" + gname
					add(vmRef, "host:"+hvHost, "runs_on", "Hyper-V 虚拟机 @ "+hvHost)
					if lid, _ := g["linked_host_id"].(string); lid != "" && lid != hvHost {
						add("host:"+lid, vmRef, "depends_on", "纳管主机运行于 Hyper-V")
					}
				}
			}
		}
		if ctRows, err := s.pg.getAllContainerInventories(); err == nil {
			type proj struct{ host, name string }
			projects := map[proj]bool{}
			for _, row := range ctRows {
				hostID, _ := row["host_id"].(string)
				if hostID == "" {
					continue
				}
				raw, _ := row["containers"].([]any)
				for _, ci := range raw {
					c, ok := ci.(map[string]any)
					if !ok {
						continue
					}
					name, _ := c["name"].(string)
					name = strings.TrimSpace(name)
					if name == "" {
						continue
					}
					add("container:"+hostID+"/"+name, "host:"+hostID, "runs_on", "容器 @ "+hostID)
					if m := reComposeProject.FindStringSubmatch(name); len(m) == 2 {
						projects[proj{hostID, m[1]}] = true
					}
				}
			}
			for p := range projects {
				add("svc:compose:"+p.host+"/"+p.name, "host:"+p.host, "runs_on", "Compose 项目 "+p.name)
			}
		}
	}

	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	return edges
}

// autoTopoQualifiedHost returns the host a host-qualified auto ref lives on
// (container:<host>/<name>, vm:<host>/<name>, svc:compose:<host>/<project>).
func autoTopoQualifiedHost(ref string) string {
	ref = normalizeTopoRef(ref)
	val := topoRefValue(ref)
	switch topoRefKind(ref) {
	case "container", "vm":
	case "svc":
		if !strings.HasPrefix(val, "compose:") {
			return ""
		}
		val = strings.TrimPrefix(val, "compose:")
	default:
		return ""
	}
	if i := strings.IndexByte(val, '/'); i > 0 {
		return val[:i]
	}
	return ""
}

// autoEdgeHostIDs lists every managed host an auto-discovered edge reveals
// (topologyRefsHostIDs also resolves the host of qualified container/vm refs).
func (s *Server) autoEdgeHostIDs(e TopologyEdge) []string {
	return s.topologyRefsHostIDs(e.From, e.To)
}

// isLegacyAutoTopologyEdge reports whether e was written by an earlier
// auto-discovery whose container / vm / compose refs were not host-qualified.
func isLegacyAutoTopologyEdge(e TopologyEdge) bool {
	if !strings.HasPrefix(strings.TrimSpace(e.Note), autoTopoNotePrefix) {
		return false
	}
	for _, ref := range []string{e.From, e.To} {
		ref = normalizeTopoRef(ref)
		val := topoRefValue(ref)
		switch topoRefKind(ref) {
		case "container", "vm":
			if !strings.Contains(val, "/") {
				return true
			}
		case "svc":
			if strings.HasPrefix(val, "compose:") && !strings.Contains(val, "/") {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleDiscoverAutoTopology(w http.ResponseWriter, r *http.Request) {
	// 发现会扫全舰队（K8s 节点、Hyper-V 虚拟机名、容器名）。受限账号的预览与写入都只限
	// 授权范围内的边——此前预览原样返回全量结果，绕过了容器/虚拟机列表的主机范围过滤。
	can := s.requestHostScope(r)
	inScope := func(e TopologyEdge) bool {
		if can == nil {
			return true
		}
		for _, hid := range s.autoEdgeHostIDs(e) {
			if !can(hid) {
				return false
			}
		}
		return true
	}
	all := s.discoverAutoTopologyEdgesCached()
	edges := make([]TopologyEdge, 0, len(all))
	for _, e := range all {
		if inScope(e) {
			edges = append(edges, e)
		}
	}
	apply := (r.URL.Query().Get("apply") == "1" || r.URL.Query().Get("apply") == "true") && r.Method == http.MethodPost
	added, removed, truncated := 0, 0, false
	if apply {
		toAdd := make([]TopologyEdge, 0, len(edges))
		for _, e := range edges {
			if len(toAdd) >= autoTopoMaxApply {
				truncated = true
				break
			}
			e.ID = ""
			if note := strings.TrimSpace(e.Note); note != "" && !strings.HasPrefix(note, autoTopoNotePrefix) {
				e.Note = autoTopoNotePrefix + note
			}
			toAdd = append(toAdd, e)
		}
		// 旧版自动发现写下的未带主机限定的 container:/vm:/compose 边正是 RCA 误关联的来源，
		// 重新合并时一并替换掉（只动带 [auto] 标记、且在调用者授权范围内的边；手工边不碰）。
		drop := map[string]bool{}
		for _, e := range s.cfg.TopologyEdges() {
			if isLegacyAutoTopologyEdge(e) && inScope(e) {
				drop[e.ID] = true
			}
		}
		var err error
		added, removed, err = s.cfg.MergeTopologyEdges(toAdd, drop)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		if added > 0 || removed > 0 {
			s.addAuditLog(r, LogEntry{Kind: KindOperation, Level: "info",
				Message: "拓扑自动发现合并写入：新增 " + itoa(added) + " 条，替换旧版自动边 " + itoa(removed) + " 条"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"edges": edges, "count": len(edges), "added": added, "removed": removed,
		"truncated": truncated, "applied": apply,
		"hint": "GET 仅预览；POST ?apply=1 合并写入（已有手工边优先，不覆盖）。",
	})
}

// MergeTopologyEdges appends the edges whose (from, to, kind) is not stored yet
// and drops the edges whose ID is in remove, all under one lock and ONE save.
//
// 自动发现原来每条边调一次 UpsertTopologyEdge，每次都整份配置序列化 + 加密 + 写 PG：
// 几千条边就是几千次全量落盘，一个请求跑几分钟。
func (cs *ConfigStore) MergeTopologyEdges(add []TopologyEdge, remove map[string]bool) (added, removed int, err error) {
	cs.mu.Lock()
	kept := make([]TopologyEdge, 0, len(cs.cfg.TopologyEdges)+len(add))
	existing := make(map[string]bool, len(cs.cfg.TopologyEdges)+len(add))
	for _, e := range cs.cfg.TopologyEdges {
		if remove[e.ID] {
			removed++
			continue
		}
		kept = append(kept, e)
		existing[normalizeTopoRef(e.From)+"|"+normalizeTopoRef(e.To)+"|"+normalizeTopoKind(e.Kind)] = true
	}
	for _, e := range add {
		e.From = normalizeTopoRef(e.From)
		e.To = normalizeTopoRef(e.To)
		e.Kind = normalizeTopoKind(e.Kind)
		if e.From == "" || e.To == "" || e.From == e.To {
			continue
		}
		key := e.From + "|" + e.To + "|" + e.Kind
		if existing[key] {
			continue // 手工边优先：同 from/to/kind 不覆盖
		}
		existing[key] = true
		e.ID = genToken()[:8]
		kept = append(kept, e)
		added++
	}
	if added == 0 && removed == 0 {
		cs.mu.Unlock()
		return 0, 0, nil
	}
	cs.cfg.TopologyEdges = kept // 新切片：TopologyEdges() 的快照不受影响
	cs.mu.Unlock()
	return added, removed, cs.save()
}
