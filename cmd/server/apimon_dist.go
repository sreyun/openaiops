package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"aiops-monitor/shared"
)

// ============================================================================
// 分布式多点探测（迭代 D）
//
// 标记为「分布式」的 API 接口，由各地 agent 作为探针执行 HTTP 探测并回报结果。服务端
// 按 agent(host) 归为多个探测点，聚合出：某接口在「部分地域」失败(区域性故障) 还是
// 「全部地域」失败(全局故障)——这是服务端单点探测看不到的视角。任务经上报响应下发，
// 结果经 /api/v1/agent/probe-results 回报。独特优势：复用已有 agent 网络，免额外部署探针。
// ============================================================================

// distResult 是某接口在某探测点(agent)的最新结果。
type distResult struct {
	HostID    string  `json:"host_id"`
	Hostname  string  `json:"hostname"`
	OK        bool    `json:"ok"`
	LatencyMs float64 `json:"latency_ms"`
	Code      int     `json:"code"`
	Msg       string  `json:"msg,omitempty"`
	Ts        int64   `json:"ts"`
}

// distAgg 是某接口跨探测点的聚合。
type distAgg struct {
	TaskID  string       `json:"task_id"`
	Name    string       `json:"name"`
	Total   int          `json:"total"`    // 有效探测点数
	OKCount int          `json:"ok_count"` // 正常探测点数
	Scope   string       `json:"scope"`    // ok | regional | global
	Points  []distResult `json:"points"`   // 各探测点明细
}

// distScope 判定故障范围：全部点失败=global，部分失败=regional，否则=ok。
func distScope(total, okCount int) string {
	if total == 0 {
		return "ok"
	}
	if okCount == 0 {
		return "global"
	}
	if okCount < total {
		return "regional"
	}
	return "ok"
}

// distTask 是一条分布式探测任务及其探测周期（秒）。
type distTask struct {
	task     shared.ProbeTask
	interval int64
}

const (
	distTaskCacheTTL  = 5 * time.Second // 任务表缓存：每分钟成千上万次 report 不必各自复制全部业务系统
	distScopeGraceMin = int64(120)      // 重启/新接口首次出现后，非 ok 范围至少观察这么久才告警
	distDispatchIdle  = int64(86400)    // 一天没再下发过任务的主机，清掉它的下发记录
)

// distProbeManager 归集各 agent 回报的探测结果并聚合，并按周期给每个 agent 下发任务。
type distProbeManager struct {
	mu        sync.Mutex
	results   map[string]map[string]distResult // taskID -> hostID -> 最新结果
	scope     map[string]string                // taskID -> 上次告警的范围，用于转换检测
	firstSeen map[string]int64                 // taskID -> 本进程首次收到结果的时间（判定观察期）
	interval  map[string]int64                 // taskID -> 探测周期（秒），决定过期与观察期
	dispatch  map[string]map[string]int64      // hostID -> taskID -> 上次下发时间
	ttlSec    int64                            // 探测点过期时间下限（超过则不计入聚合）

	tasks   []distTask // 任务表缓存
	tasksAt time.Time
}

func newDistProbeManager() *distProbeManager {
	return &distProbeManager{
		results: map[string]map[string]distResult{}, scope: map[string]string{},
		firstSeen: map[string]int64{}, interval: map[string]int64{},
		dispatch: map[string]map[string]int64{}, ttlSec: 600,
	}
}

// ttlForLocked 返回某任务探测点的有效期：周期很长（如 1h）的接口，探测点不能 10 分钟就过期。
func (m *distProbeManager) ttlForLocked(taskID string) int64 {
	ttl := m.ttlSec
	if iv := m.interval[taskID]; 3*iv > ttl {
		ttl = 3 * iv
	}
	return ttl
}

// ingest 归集一个 agent 回报的一批结果（调用方负责校验任务 ID 与时间戳）。
func (m *distProbeManager) ingest(hostID, hostname string, results []shared.ProbeResult) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range results {
		byHost := m.results[r.TaskID]
		if byHost == nil {
			byHost = map[string]distResult{}
			m.results[r.TaskID] = byHost
		}
		byHost[hostID] = distResult{HostID: hostID, Hostname: hostname, OK: r.OK, LatencyMs: r.LatencyMs, Code: r.Code, Msg: r.Msg, Ts: r.Ts}
	}
}

// aggregate 计算某接口的跨探测点聚合（剔除过期点）。
func (m *distProbeManager) aggregate(taskID string, now int64) distAgg {
	m.mu.Lock()
	defer m.mu.Unlock()
	agg := distAgg{TaskID: taskID, Scope: "ok"}
	ttl := m.ttlForLocked(taskID)
	for _, r := range m.results[taskID] {
		if now-r.Ts > ttl {
			continue // 过期探测点不计入
		}
		agg.Total++
		if r.OK {
			agg.OKCount++
		}
		agg.Points = append(agg.Points, r)
	}
	sort.Slice(agg.Points, func(i, j int) bool { return agg.Points[i].Hostname < agg.Points[j].Hostname })
	agg.Scope = distScope(agg.Total, agg.OKCount)
	return agg
}

// scopeTransition 记录并判定范围是否变化（用于「转换才告警」，避免重复推送）。
//
// 范围只在内存里：重启后（或接口刚开启分布式时）上一次的范围是未知的，不能当成 ""
// 与第一份聚合比较——那样第一份 ok 会推一条莫名其妙的「已恢复」，第一个回报的 agent
// 恰好失败时又会以 1/1 推出「全局故障」。首次看到 ok 时静默记下；首次看到非 ok 时先
// 观察一段（至少 distScopeGraceMin，周期长的接口为两个周期），等其它探测点回报后再判。
func (m *distProbeManager) scopeTransition(taskID, scope string, now int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	prev, known := m.scope[taskID]
	if !known {
		first := m.firstSeen[taskID]
		if first == 0 {
			first = now
			m.firstSeen[taskID] = now
		}
		if scope == "ok" {
			m.scope[taskID] = scope
			return false
		}
		grace := distScopeGraceMin
		if iv := m.interval[taskID]; 2*iv > grace {
			grace = 2 * iv
		}
		if now-first < grace {
			return false
		}
		m.scope[taskID] = scope
		return true
	}
	if prev == scope {
		return false
	}
	m.scope[taskID] = scope
	return true
}

// setTasks installs a freshly built task list and drops every piece of runtime
// state that belongs to endpoints no longer distributed (deleted, disabled,
// regenerated IDs): results, scope, intervals and per-host dispatch records.
func (m *distProbeManager) setTasks(tasks []distTask, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tasks, m.tasksAt = tasks, now
	live := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		live[t.task.ID] = true
		m.interval[t.task.ID] = t.interval
	}
	for id := range m.results {
		if !live[id] {
			delete(m.results, id)
		}
	}
	for id := range m.scope {
		if !live[id] {
			delete(m.scope, id)
		}
	}
	for id := range m.firstSeen {
		if !live[id] {
			delete(m.firstSeen, id)
		}
	}
	for id := range m.interval {
		if !live[id] {
			delete(m.interval, id)
		}
	}
	unix := now.Unix()
	for host, per := range m.dispatch {
		for id, last := range per {
			if !live[id] || unix-last > distDispatchIdle {
				delete(per, id)
			}
		}
		if len(per) == 0 {
			delete(m.dispatch, host)
		}
	}
}

// cachedTasks returns the cached task list while it is fresh.
func (m *distProbeManager) cachedTasks(now time.Time) ([]distTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tasksAt.IsZero() || now.Sub(m.tasksAt) >= distTaskCacheTTL {
		return nil, false
	}
	return m.tasks, true
}

// dueFor picks the tasks hostID has not been given within their interval and
// records them as dispatched now.
func (m *distProbeManager) dueFor(hostID string, tasks []distTask, now int64) []shared.ProbeTask {
	if hostID == "" || len(tasks) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	per := m.dispatch[hostID]
	if per == nil {
		per = map[string]int64{}
		m.dispatch[hostID] = per
	}
	var out []shared.ProbeTask
	for _, t := range tasks {
		if last, ok := per[t.task.ID]; ok && now-last < t.interval {
			continue
		}
		per[t.task.ID] = now
		out = append(out, t.task)
	}
	return out
}

// ---- Server：任务下发 / 结果归集 / 告警 / 看板 ----

// buildDistTasks 构建当前所有「分布式」接口的探测任务。请求的方法 / 头 / 体与服务端
// 单点探测完全一致（toCheck：公共头合并、公共体字段级合并、GraphQL 包装成 POST JSON）——
// 此前只拷了头、没合公共体、也不做 GraphQL 变换，依赖公共参数或 GraphQL 的接口在
// 每个 agent 上都必然失败，推出假的「全局故障」。WebSocket 接口 agent 不支持，不下发。
func buildDistTasks(systems []APISystem) []distTask {
	var tasks []distTask
	for _, sys := range systems {
		if !sys.Enabled {
			continue
		}
		iv := int64(sys.IntervalSec)
		if iv < 5 {
			iv = 60
		}
		for _, ep := range sys.Endpoints {
			if !ep.Enabled || !ep.Distributed || ep.URL == "" || ep.Protocol == "websocket" {
				continue
			}
			to := ep.TimeoutSec
			if to <= 0 {
				to = 10
			}
			c := ep.toCheck(sys.CommonHeaders, sys.CommonBody)
			tasks = append(tasks, distTask{interval: iv, task: shared.ProbeTask{
				ID: ep.ID, Name: sys.Name + " / " + ep.Name, URL: ep.URL, Method: c.Method,
				Headers: c.Headers, Body: c.Body, ExpectStatus: ep.ExpectStatus, TimeoutSec: to,
			}})
		}
	}
	return tasks
}

// distTaskList returns the (briefly cached) list of distributed probe tasks.
func (s *Server) distTaskList() []distTask {
	now := time.Now()
	if tasks, ok := s.distProbes.cachedTasks(now); ok {
		return tasks
	}
	tasks := buildDistTasks(s.cfg.APISystems())
	s.distProbes.setTasks(tasks, now)
	return tasks
}

// distProbeTasks returns every current distributed probe task (dashboard view).
func (s *Server) distProbeTasks() []shared.ProbeTask {
	list := s.distTaskList()
	out := make([]shared.ProbeTask, 0, len(list))
	for _, t := range list {
		out = append(out, t.task)
	}
	return out
}

// distProbeTasksForHost returns the tasks due for one agent in this report cycle.
//
// 任务随每次 /agent/report 响应下发（约 10 秒一次）。原来不看接口周期、每次都全量下发：
// 2000 台 agent × 5 个分布式接口 ≈ 每秒 1000 次请求打到被监控的生产接口上，interval_sec
// 形同虚设，每个 agent 每轮还要回报一次结果。现在每台 agent 每个接口每个周期只下发一次。
func (s *Server) distProbeTasksForHost(hostID string) []shared.ProbeTask {
	return s.distProbes.dueFor(hostID, s.distTaskList(), time.Now().Unix())
}

// acceptProbeResults keeps only results for currently distributed endpoints
// (one per task) and pins their timestamps into [now-ttl, now].
//
// agent 回报的 task_id / ts 都不可信：任意 task_id 会让 results/scope 无限增长，并以
// 攻击者自拟的名字往告警通道推消息；未来时间戳会让探测点永不过期。
func (s *Server) acceptProbeResults(results []shared.ProbeResult, now int64) []shared.ProbeResult {
	live := map[string]bool{}
	for _, t := range s.distTaskList() {
		live[t.task.ID] = true
	}
	seen := map[string]bool{}
	out := make([]shared.ProbeResult, 0, len(results))
	for _, r := range results {
		if !live[r.TaskID] || seen[r.TaskID] {
			continue
		}
		seen[r.TaskID] = true
		if r.Ts <= 0 || r.Ts > now {
			r.Ts = now
		}
		s.distProbes.mu.Lock()
		ttl := s.distProbes.ttlForLocked(r.TaskID)
		s.distProbes.mu.Unlock()
		if now-r.Ts > ttl {
			continue // 已经过期的结果不入账
		}
		if len(r.Msg) > 512 {
			r.Msg = truncateRunes(r.Msg, 200)
		}
		out = append(out, r)
	}
	return out
}

// handleProbeResults 接收 agent 回报的分布式探测结果，归集并按范围(区域性/全局)转换告警。
func (s *Server) handleProbeResults(w http.ResponseWriter, r *http.Request) {
	var rep shared.ProbeResultReport
	if err := json.NewDecoder(r.Body).Decode(&rep); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if rep.HostID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.host_required")})
		return
	}
	fp := r.Header.Get("X-Agent-Fingerprint")
	if fp == "" {
		fp = r.URL.Query().Get("fp")
	}
	if !s.forwardFingerprintOKByHost(rep.HostID, fp) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "fingerprint mismatch"})
		return
	}
	now := time.Now().Unix()
	results := s.acceptProbeResults(rep.Results, now)
	s.distProbes.ingest(rep.HostID, rep.Hostname, results)
	for _, res := range results {
		agg := s.distProbes.aggregate(res.TaskID, now)
		if s.distProbes.scopeTransition(res.TaskID, agg.Scope, now) {
			s.distAlert(res.TaskID, agg)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// distAlert 按聚合范围推送告警（global=紧急 / regional=警告 / ok=恢复），走 pushChannels（已含治理）。
func (s *Server) distAlert(taskID string, agg distAgg) {
	name := s.apiEndpointName(taskID)
	var level, msg string
	switch agg.Scope {
	case "global":
		level = "critical"
		msg = fmt.Sprintf("分布式探测·全局故障：接口「%s」在全部 %d 个探测点均失败", name, agg.Total)
	case "regional":
		level = "warning"
		msg = fmt.Sprintf("分布式探测·区域性故障：接口「%s」在 %d/%d 个探测点失败（部分地域不可达）", name, agg.Total-agg.OKCount, agg.Total)
	default:
		level = "info"
		msg = fmt.Sprintf("分布式探测已恢复：接口「%s」全部 %d 个探测点正常", name, agg.Total)
	}
	a := Alert{Level: level, Type: "api_dist", Scope: taskID, Hostname: name, Message: msg, Timestamp: time.Now().Unix()}
	s.store.AddLog(LogEntry{Kind: KindSystem, Level: level, Actor: "分布式探测", Host: name, Message: msg})
	if s.endpointInMaintenance(taskID) {
		return // 维护窗口内抑制分布式告警推送
	}
	if cfg := s.cfg.Get(); cfg.AlertsEnabled {
		s.notifier.enqueuePush(cfg, a, agg.Scope != "ok")
	}
}

// endpointInMaintenance 判断某接口所属业务系统当前是否处于维护窗口（窗口内抑制告警）。
func (s *Server) endpointInMaintenance(endpointID string) bool {
	now := time.Now().Unix()
	for _, sys := range s.cfg.APISystems() {
		if sys.MaintUntil <= now {
			continue
		}
		for _, ep := range sys.Endpoints {
			if ep.ID == endpointID {
				return true
			}
		}
	}
	return false
}

// apiEndpointName 由接口 ID 找展示名（系统 / 接口）。
func (s *Server) apiEndpointName(id string) string {
	for _, sys := range s.cfg.APISystems() {
		for _, ep := range sys.Endpoints {
			if ep.ID == id {
				return sys.Name + " / " + ep.Name
			}
		}
	}
	return id
}

// handleDistStatus 供看板：所有分布式接口的跨探测点聚合（含各点明细）。
// 探测点明细是各 agent 的 host_id / 主机名：主机范围受限的账号只看得到授权内的探测点
// （聚合计数与范围是接口本身的状态，照常给出）。
func (s *Server) handleDistStatus(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	can := s.requestHostScope(r)
	out := []distAgg{}
	for _, t := range s.distProbeTasks() {
		agg := s.distProbes.aggregate(t.ID, now)
		agg.Name = t.Name
		if can != nil && len(agg.Points) > 0 {
			pts := make([]distResult, 0, len(agg.Points))
			for _, p := range agg.Points {
				if can(p.HostID) {
					pts = append(pts, p)
				}
			}
			agg.Points = pts
		}
		out = append(out, agg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"distributed": out})
}
