package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// 自动升级是一台主机一个 job：50 个槽位在二十台的机队上只够两三轮，历史刚好在
	// 「昨晚到底怎么了」还没被问出口之前就被冲掉。单个 job 只有几百字节，放宽很便宜。
	agentUpdateMaxJobs     = 400
	agentUpdateConcurrency = 3
	agentUpdateTimeoutSec  = 600
	agentUpdateMaxRetries  = 2
	// Cooldown after enqueue so success-before-version-ack cannot storm.
	agentUpdateInFlightSec  = 1800 // hard cooldown after enqueue
	agentUpdateSoftRetrySec = 360  // >= pending_verify window so soft-retry won't overlap an in-flight swap
	agentUpdateMaxSkips     = 500  // cap of per-host "why not upgraded" records kept for observability
)

// agentUpdateVerifyWindow is how long one host may sit in pending_verify after a
// detached helper reported "restart scheduled", before we treat the swap as
// failed. Windows helpers answer long before the new binary is actually running,
// so the only real proof is agent_version catching up.
const agentUpdateVerifyWindow = 5 * time.Minute

// agentUpdateJobFinalizeWindow must cover the WHOLE ladder a single host can walk
// before it leaves pending_verify:
//
//	module helper verify (agentUpdateVerifyWindow)
//	  → legacy rescue exec  (up to agentUpdateTimeoutSec)
//	  → rescue verify       (agentUpdateVerifyWindow)
//
// 短于这条链路的话，job 会在主机还挂在 pending_verify 时就被标记 done：UI 停止轮询，
// 后来的 success/failed 写进一个已经收摊的 job，操作台上留下的就是"已完成，但这台没升级"
// ——恰恰是最需要看清楚的那种情况。原值 6 分钟，只覆盖到第一段。
const agentUpdateJobFinalizeWindow = 2*agentUpdateVerifyWindow + agentUpdateTimeoutSec*time.Second + 2*time.Minute

// agentUpdateSkipInfo records why a host was not auto-enqueued, so operators
// can answer "为什么这台没升级" from the UI instead of silent no-ops.
type agentUpdateSkipInfo struct {
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
	At     int64  `json:"at"`
}

type agentUpdateHostResult struct {
	HostID   string `json:"host_id"`
	Hostname string `json:"hostname"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	FromVer  string `json:"from_version,omitempty"`
	Status   string `json:"status"`           // pending|running|success|failed|skipped|pending_verify
	Method   string `json:"method,omitempty"` // module|script|rollback
	Message  string `json:"message,omitempty"`
	Updated  int64  `json:"updated_at,omitempty"`
}

type agentUpdateJob struct {
	ID         string                   `json:"id"`
	CreatedAt  int64                    `json:"created_at"`
	Actor      string                   `json:"actor"`
	TargetVer  string                   `json:"target_version"`
	ServerURL  string                   `json:"server_url"`
	Force      bool                     `json:"force"`
	Rollback   bool                     `json:"rollback"`
	Status     string                   `json:"status"` // queued|running|done
	Hosts      []*agentUpdateHostResult `json:"hosts"`
	FinishedAt int64                    `json:"finished_at,omitempty"`
}

type agentUpdateManager struct {
	mu   sync.Mutex
	jobs map[string]*agentUpdateJob
	// inFlight prevents overlapping updates for the same host (manual + auto).
	inFlight map[string]int64
	// skipReasons: host_id → latest auto-update skip cause (observability).
	skipReasons map[string]agentUpdateSkipInfo
	// failStreaks: host_id → 连续同因失败状态。见 agent_update_failstreak.go：
	// 无限次重试一个不会自愈的原因，等价于把它藏起来。
	failStreaks map[string]agentUpdateFailStreak
	// lastScanAt is updated by the periodic fleet scanner.
	lastScanAt int64
	// rollbackHolds: host_id → 回滚时的目标版本。操作员把一台主机回滚之后，自动升级
	// 不能在下一次上报时又把同一个坏版本推回去（回滚恰恰是降级告警里给出的处置手段）。
	// 手工推送一次非回滚升级、或服务端换了目标版本，才解除。
	rollbackHolds map[string]string
	// slots is the fleet-wide execution limit shared by every job. Auto-update is
	// one job per host, so a per-job semaphore alone never throttles anything:
	// after a server upgrade every lagging host would download and restart at once.
	slots chan struct{}
}

// agentUpdateGlobalConcurrency caps how many hosts execute an update at the same
// time across ALL jobs (manual and auto). Hosts beyond it stay "pending" in their
// job — still visible, still holding their in-flight stamp — until a slot frees.
const agentUpdateGlobalConcurrency = 8

func newAgentUpdateManager() *agentUpdateManager {
	return &agentUpdateManager{
		jobs:          map[string]*agentUpdateJob{},
		inFlight:      map[string]int64{},
		skipReasons:   map[string]agentUpdateSkipInfo{},
		failStreaks:   map[string]agentUpdateFailStreak{},
		rollbackHolds: map[string]string{},
		slots:         make(chan struct{}, agentUpdateGlobalConcurrency),
	}
}

// acquireFleetSlot blocks until a fleet-wide execution slot is free and returns
// its release func. While waiting, the host row says why it has not started.
func (m *agentUpdateManager) acquireFleetSlot(hr *agentUpdateHostResult) (release func()) {
	if m == nil || m.slots == nil {
		return func() {}
	}
	select {
	case m.slots <- struct{}{}:
	default:
		if hr != nil {
			m.mu.Lock()
			if hr.Status == "pending" {
				hr.Message = fmt.Sprintf("queued: waiting for a fleet-wide update slot (at most %d hosts update at once)", cap(m.slots))
				hr.Updated = time.Now().Unix()
			}
			m.mu.Unlock()
		}
		m.slots <- struct{}{}
	}
	var once sync.Once
	return func() { once.Do(func() { <-m.slots }) }
}

// setRollbackHold records that an operator rolled hostID back from target.
func (m *agentUpdateManager) setRollbackHold(hostID, target string) {
	if m == nil || hostID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rollbackHolds == nil {
		m.rollbackHolds = map[string]string{}
	}
	m.rollbackHolds[hostID] = target
}

// rollbackHold returns the target version hostID was rolled back from, if any.
func (m *agentUpdateManager) rollbackHold(hostID string) (string, bool) {
	if m == nil || hostID == "" {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.rollbackHolds[hostID]
	return v, ok
}

func (m *agentUpdateManager) clearRollbackHold(hostID string) {
	if m == nil || hostID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rollbackHolds, hostID)
}

// hostResultStatus reads hr.Status under the manager lock.
func (m *agentUpdateManager) hostResultStatus(hr *agentUpdateHostResult) string {
	if m == nil || hr == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return hr.Status
}

// agentUpdateJobSeq disambiguates job ids minted within one clock tick. The
// Windows wall clock advances in coarse steps, so back-to-back auto-update
// enqueues used to get the same UnixNano and overwrite each other in m.jobs.
var agentUpdateJobSeq atomic.Uint64

func newAgentUpdateJobID() string {
	return fmt.Sprintf("au-%d-%d", time.Now().UnixNano(), agentUpdateJobSeq.Add(1))
}

// put stores a job, evicting the oldest **finished** one when over cap.
//
// 「按 CreatedAt 淘汰最老的一个」在自动升级下是个陷阱：自动路径是**一台主机一个 job**，
// 一支二十台的机队几轮就能把 50 个槽位填满，于是**还在跑的 job 被挤掉**。后果不是少一条
// 历史记录，而是三件事同时发生：
//
//   - hostPendingAgentUpdate 再也看不见它 → 跳过原因从 pending_job 退化成 cooldown，
//     操作台上写着「冷却期内」，可实际上那台机器正躺在一个没人看得见的 job 里换版；
//   - markHostUpdateVerified / markHostUpdateVerifyFailed 按 job.ID 回表，查不到就静默
//     什么都不做 → 这台主机的真实结果（含 Windows 助手日志尾巴）永远不会出现在
//     「最近的升级任务」表里；
//   - finalizeAgentUpdateJobWhenVerified 查到 nil 当作「没有待校验主机」，立刻收摊。
//
// 也就是说，机队越大、越需要看清楚的时候，证据丢得越干净。所以：只淘汰已经收摊（done）
// 的 job；若一个 done 的都没有，宁可暂时超出上限，也不能让一个活着的 job 凭空消失。
func (m *agentUpdateManager) put(job *agentUpdateJob) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A different job under the same id would silently replace a live one (its
	// verify outcome and evidence lost). Never overwrite: re-key the newcomer.
	for base, n := job.ID, 1; ; n++ {
		if cur, dup := m.jobs[job.ID]; !dup || cur == job {
			break
		}
		job.ID = fmt.Sprintf("%s-%d", base, n)
	}
	m.jobs[job.ID] = job
	for len(m.jobs) > agentUpdateMaxJobs {
		var oldest string
		var oldestTS int64 = 1<<63 - 1
		for id, j := range m.jobs {
			if j == nil || j.Status != "done" || id == job.ID {
				continue
			}
			if j.CreatedAt < oldestTS {
				oldestTS = j.CreatedAt
				oldest = id
			}
		}
		if oldest == "" {
			return // 全都还活着：超出上限也不动它们
		}
		delete(m.jobs, oldest)
	}
}

func cloneAgentUpdateJob(j *agentUpdateJob) *agentUpdateJob {
	if j == nil {
		return nil
	}
	cp := *j
	if j.Hosts != nil {
		cp.Hosts = make([]*agentUpdateHostResult, len(j.Hosts))
		for i, h := range j.Hosts {
			if h == nil {
				continue
			}
			hc := *h
			cp.Hosts[i] = &hc
		}
	}
	return &cp
}

func (m *agentUpdateManager) snapshot(id string) *agentUpdateJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return cloneAgentUpdateJob(m.jobs[id])
}

func (m *agentUpdateManager) list(limit int) []*agentUpdateJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*agentUpdateJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		out = append(out, cloneAgentUpdateJob(j))
	}
	// 冒泡换成 sort：槽位从 50 放宽到 400 之后，每次轮询都跑一遍 O(n²) 没有道理。
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (m *agentUpdateManager) setJobStatus(job *agentUpdateJob, status string, finished bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	job.Status = status
	if finished {
		job.FinishedAt = time.Now().Unix()
	}
}

func (m *agentUpdateManager) setHostResult(hr *agentUpdateHostResult, status, method, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	hr.Status = status
	if method != "" {
		hr.Method = method
	}
	hr.Message = message
	hr.Updated = time.Now().Unix()
}

func (m *agentUpdateManager) tryMarkInFlight(hostID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().Unix()
	if ts, ok := m.inFlight[hostID]; ok && now-ts < agentUpdateInFlightSec {
		return false
	}
	m.inFlight[hostID] = now
	return true
}

// tryMarkInFlightOrSoftRetry allows a second enqueue when the host is still
// version-behind after a soft window (previous "restart scheduled" often failed
// silently on Windows). Within softRetrySec it still blocks duplicates.
//
// 第二个返回值是**还要等多少秒**，给跳过原因用。原来那条理由写死「入队后 1800s 内不
// 重复触发」，而一台版本还落后的主机走的是 360s 的软重试窗——屏幕上的数字比现实大五倍，
// 于是「等一会儿就好」和「这台已经躺了半小时」看起来一模一样。数字要么是真的，要么
// 不如不写。
func (m *agentUpdateManager) tryMarkInFlightOrSoftRetry(hostID string, stillBehind bool) (bool, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().Unix()
	if ts, ok := m.inFlight[hostID]; ok {
		age := now - ts
		if age < agentUpdateSoftRetrySec {
			return false, agentUpdateSoftRetrySec - age
		}
		if stillBehind {
			m.inFlight[hostID] = now
			return true, 0
		}
		if age < agentUpdateInFlightSec {
			return false, agentUpdateInFlightSec - age
		}
	}
	m.inFlight[hostID] = now
	return true, 0
}

func (m *agentUpdateManager) clearInFlight(hostID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.inFlight, hostID)
}

func (m *agentUpdateManager) refreshInFlight(hostID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inFlight[hostID] = time.Now().Unix()
}

// touchInFlightIfPresent refreshes an existing in-flight stamp without ever
// creating one. A hold's heartbeat must not resurrect a host the caller already
// released — that would freeze it for the full hard cooldown.
func (m *agentUpdateManager) touchInFlightIfPresent(hostID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.inFlight[hostID]; ok {
		m.inFlight[hostID] = time.Now().Unix()
	}
}

// agentUpdateHoldInterval is how often a live hold re-stamps in-flight. Anything
// below agentUpdateSoftRetrySec works; a third of it survives one missed tick.
// 变量而非常量：测试要把它调小到毫秒级，否则「心跳是否真的挡住了软重试」只能靠读代码
// 相信，而这条正是最需要被钉住的行为。
var agentUpdateHoldInterval = agentUpdateSoftRetrySec / 3 * time.Second

// holdHostInFlight keeps a host marked busy for as long as the caller is still
// working on it, and returns a release func that stops the hold synchronously.
//
// 为什么必须有这个：inFlight 的时间戳只在**入队**和**进入 pending_verify** 时各打一次，
// 而一台主机的完整升级阶梯远长于 agentUpdateSoftRetrySec(360s)：
//
//	module exec（最长 600s，最多 3 次）→ 5 分钟 verify
//	  → legacy 救援 exec（最长 600s）  → 再 5 分钟 verify
//
// 软重试的判定是「时间戳超过 360s 且版本还落后就再来一次」——而升级进行中的主机版本
// 当然还落后。于是**同一台主机上会并发跑第二次升级**：Linux 上顶多多下一遍二进制
// （换版是 rename，systemd 还会把它拉起来）；Windows 上却是两个助手抢同一次换版——
// 一个刚把服务停掉，另一个正在覆盖同一个 PE，主机最后停在「服务已停止」，版本永远不动。
// 这正是「Linux 升得上去、Windows 升不上去」里最难复现的那一类。
//
// 心跳只刷新**已存在**的条目（touchInFlightIfPresent）。这一点很关键：调用方往往在
// release 之前就 clearInFlight 了，若心跳能凭空写回条目，一次晚到的刷新就会把刚放行的
// 主机重新冻结 agentUpdateInFlightSec(30 分钟)——把并发缺陷换成了拒绝升级的缺陷。
// release 仍然是同步的（等心跳协程退出），只是正确性不再依赖调用顺序。
func (s *Server) holdHostInFlight(hostID string) (release func()) {
	if s == nil || s.agentUpdates == nil || strings.TrimSpace(hostID) == "" {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(agentUpdateHoldInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.agentUpdates.touchInFlightIfPresent(hostID)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stop)
			<-done
		})
	}
}

// recordSkip stores the latest "why not upgraded" cause for a host (capped).
func (m *agentUpdateManager) recordSkip(hostID, reason, detail string) {
	if m == nil || hostID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.skipReasons[hostID] = agentUpdateSkipInfo{Reason: reason, Detail: detail, At: time.Now().Unix()}
	if len(m.skipReasons) > agentUpdateMaxSkips {
		var oldest string
		var oldestTS int64 = 1<<63 - 1
		for id, si := range m.skipReasons {
			if si.At < oldestTS {
				oldestTS = si.At
				oldest = id
			}
		}
		if oldest != "" {
			delete(m.skipReasons, oldest)
		}
	}
}

func (m *agentUpdateManager) clearSkip(hostID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.skipReasons, hostID)
}

type agentUpdateSkipView struct {
	agentUpdateSkipInfo
	HostID   string `json:"host_id"`
	Hostname string `json:"hostname"`
}

func (m *agentUpdateManager) skipSnapshot(s *Server) []agentUpdateSkipView {
	m.mu.Lock()
	cp := make(map[string]agentUpdateSkipInfo, len(m.skipReasons))
	for k, v := range m.skipReasons {
		cp[k] = v
	}
	m.mu.Unlock()
	out := make([]agentUpdateSkipView, 0, len(cp))
	for id, si := range cp {
		v := agentUpdateSkipView{agentUpdateSkipInfo: si, HostID: id}
		if s != nil && s.store != nil {
			if h, ok := s.store.GetHost(id); ok && h != nil {
				v.Hostname = h.Hostname
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out
}

// ---------- HTTP handlers ----------

func (s *Server) handleAgentDistManifest(w http.ResponseWriter, r *http.Request) {
	arts := s.listAgentDistManifest()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":    appVersion,
		"comparable": isComparableAgentVer(appVersion),
		"artifacts":  arts,
		"count":      len(arts),
	})
}

type agentUpdateRequest struct {
	HostIDs  []string `json:"host_ids"`
	Category string   `json:"category"`
	All      bool     `json:"all"`
	Force    bool     `json:"force"`
	Rollback bool     `json:"rollback"`
	Confirm  bool     `json:"confirm"`
}

func (s *Server) handleAgentUpdateStart(w http.ResponseWriter, r *http.Request) {
	if s.agentUpdates == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent update manager unavailable"})
		return
	}
	var req agentUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if !req.Confirm {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "confirm=true required for agent fleet update"})
		return
	}
	// Fleet OTA replaces agent binaries — host-scoped operators must not push
	// updates (or all:true) onto hosts outside AllowedHostIDs / folders.
	hosts := s.filterHostsForUser(r, s.resolveAgentUpdateTargets(req))
	if len(hosts) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no matching hosts"})
		return
	}

	var allowed []*Host
	var skipped []*agentUpdateHostResult
	for _, h := range hosts {
		ok, reason := s.remoteGateCheck(h.ID, s.actorName(r), true, s.actorIsAdmin(r) && (r.URL.Query().Get("break_glass") == "1" || r.Header.Get("X-Break-Glass") == "1"))
		if !ok {
			skipped = append(skipped, &agentUpdateHostResult{
				HostID: h.ID, Hostname: h.Hostname, OS: h.OS, Arch: h.Arch,
				FromVer: h.AgentVersion, Status: "skipped", Message: reason,
			})
			continue
		}
		if !s.agentUpdates.tryMarkInFlight(h.ID) {
			skipped = append(skipped, &agentUpdateHostResult{
				HostID: h.ID, Hostname: h.Hostname, OS: h.OS, Arch: h.Arch,
				FromVer: h.AgentVersion, Status: "skipped", Message: "update already in progress (cooldown)",
			})
			continue
		}
		allowed = append(allowed, h)
	}
	if len(allowed) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":   "no hosts allowed (remote gate or in-flight)",
			"code":    "remote_gate_required",
			"skipped": skipped,
		})
		return
	}

	// Prefer each host's reported agent base (relay URL). Fallback for legacy
	// script path when a host has not reported server_url yet. Module updates may
	// proceed with an empty job base (agent uses its configured report URL).
	fallback := strings.TrimRight(s.serverURL(r), "/")
	if fallback == "" {
		fallback = s.agentPublicBaseURL()
	}
	needConcreteBase := false
	for _, h := range allowed {
		if agentReportedDownloadBase(h) == "" && !hostSupportsAgentUpdateModule(h) {
			needConcreteBase = true
			break
		}
	}
	if needConcreteBase && fallback == "" {
		for _, h := range allowed {
			s.agentUpdates.clearInFlight(h.ID)
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "cannot resolve server URL for /dl downloads"})
		return
	}
	if !req.Rollback {
		// 人明确地再推一次升级 = 撤销之前那次回滚的「别再自动推」。
		for _, h := range allowed {
			s.agentUpdates.clearRollbackHold(h.ID)
		}
	}
	job := s.createAgentUpdateJob(allowed, s.actorName(r), fallback, req.Force, req.Rollback, skipped...)
	s.store.AddLog(LogEntry{
		Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r),
		Message: fmt.Sprintf("批量更新 Agent：job=%s hosts=%d skipped=%d target=%s rollback=%v",
			job.ID, len(allowed), len(skipped), job.TargetVer, req.Rollback),
	})
	writeJSON(w, http.StatusAccepted, s.agentUpdates.snapshot(job.ID))
}

// agentUpdateHostFilter returns the caller's host-scope predicate, or nil when
// the caller sees the whole fleet (admin, unrestricted account, auth disabled).
//
// 升级任务表、跳过原因、熔断记录里每一行都带着主机身份、版本、失败原文，Windows 那一行
// 还挂着助手现场证据（目录清单、计划任务结果）。按主机组/标签受限的账号在主机列表里看
// 不到的机器，不能从这几个接口绕出来。
func (s *Server) agentUpdateHostFilter(r *http.Request) func(string) bool {
	u, ok := s.currentUser(r)
	if !ok || !u.hostScopeRestricted() || roleRank(u.Role) >= roleRank(RoleAdmin) {
		return nil
	}
	return s.hostAccessFor(u)
}

// scopeAgentUpdateJob drops the host rows the caller may not see. It returns nil
// when nothing visible is left, so the job itself does not leak either.
func scopeAgentUpdateJob(job *agentUpdateJob, can func(string) bool) *agentUpdateJob {
	if job == nil || can == nil {
		return job
	}
	kept := make([]*agentUpdateHostResult, 0, len(job.Hosts))
	for _, hr := range job.Hosts {
		if hr != nil && can(hr.HostID) {
			kept = append(kept, hr)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	job.Hosts = kept
	return job
}

func (s *Server) handleAgentUpdateJob(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	job := scopeAgentUpdateJob(s.agentUpdates.snapshot(id), s.agentUpdateHostFilter(r))
	if job == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "job not found"})
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleAgentUpdateJobs(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := strings.TrimSpace(r.URL.Query().Get("limit")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, agentUpdateMaxJobs)
		}
	}
	can := s.agentUpdateHostFilter(r)
	if can == nil {
		writeJSON(w, http.StatusOK, map[string]any{"jobs": s.agentUpdates.list(limit)})
		return
	}
	// Scope first, then apply the limit — otherwise a scoped user's own jobs can
	// be pushed out of the window by jobs they are not allowed to see.
	out := make([]*agentUpdateJob, 0, limit)
	for _, j := range s.agentUpdates.list(0) {
		if j = scopeAgentUpdateJob(j, can); j != nil {
			out = append(out, j)
			if len(out) >= limit {
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

type agentAutoUpdatePolicyRequest struct {
	Enabled          bool     `json:"agent_auto_update"`
	Window           string   `json:"agent_auto_update_window"`
	ExemptCategories []string `json:"agent_auto_update_exempt_categories"`
	ExemptHosts      []string `json:"agent_auto_update_exempt_hosts"`
}

func (s *Server) handleAgentAutoUpdatePolicyGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_auto_update":                   cfg.AgentAutoUpdate,
		"agent_auto_update_window":            cfg.AgentAutoUpdateWindow,
		"agent_auto_update_exempt_categories": cfg.AgentAutoUpdateExemptCategories,
		"agent_auto_update_exempt_hosts":      cfg.AgentAutoUpdateExemptHosts,
		"public_url":                          s.cfg.PublicURL(),
		"target_version":                      appVersion,
		"comparable":                          isComparableAgentVer(appVersion),
	})
}

func (s *Server) handleAgentAutoUpdatePolicySet(w http.ResponseWriter, r *http.Request) {
	var req agentAutoUpdatePolicyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	cats := normalizeCSVList(req.ExemptCategories)
	hosts := normalizeCSVList(req.ExemptHosts)
	// 维护窗写错一个字符（中文输入法的全角冒号、漏了冒号、用 ~ 连接）以前会被原样存下，
	// 而判定函数把解析失败当成「全天开放」——升级在业务高峰照样重启 Agent、停 Windows
	// 服务，屏幕上一个错字都没有。这里先归一化常见写法，仍不合格就当场拒绝。
	window, ok := normalizeAgentAutoUpdateWindow(req.Window)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "agent_update.window_invalid", strings.TrimSpace(req.Window))})
		return
	}
	req.Window = window
	if err := s.cfg.SetAgentAutoUpdatePolicy(req.Enabled, req.Window, cats, hosts); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.store.AddLog(LogEntry{
		Kind: KindOperation, Level: "info", Actor: s.actorName(r), IP: s.clientIP(r),
		Message: fmt.Sprintf("Agent 自动更新策略：enabled=%v window=%q exempt_cat=%d exempt_hosts=%d",
			req.Enabled, strings.TrimSpace(req.Window), len(cats), len(hosts)),
	})
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func normalizeCSVList(in []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		for _, p := range strings.Split(s, ",") {
			p = strings.TrimSpace(p)
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) resolveAgentUpdateTargets(req agentUpdateRequest) []*Host {
	all := s.store.ListHosts()
	offlineSec := int64(s.cfg.Thresholds().OfflineAfter.Seconds())
	now := time.Now().Unix()
	var out []*Host
	want := map[string]bool{}
	for _, id := range req.HostIDs {
		want[strings.TrimSpace(id)] = true
	}
	cat := strings.TrimSpace(req.Category)
	for _, h := range all {
		if h == nil {
			continue
		}
		if now-h.LastSeen > offlineSec {
			continue
		}
		if req.All {
			out = append(out, h)
			continue
		}
		if len(want) > 0 && want[h.ID] {
			out = append(out, h)
			continue
		}
		if cat != "" && (h.Category == cat || strings.EqualFold(h.Category, cat)) {
			out = append(out, h)
		}
	}
	return out
}

func (s *Server) createAgentUpdateJob(hosts []*Host, actor, serverURL string, force, rollback bool, preSkipped ...*agentUpdateHostResult) *agentUpdateJob {
	job := &agentUpdateJob{
		ID:        newAgentUpdateJobID(),
		CreatedAt: time.Now().Unix(),
		Actor:     actor,
		TargetVer: appVersion,
		ServerURL: serverURL,
		Force:     force,
		Rollback:  rollback,
		Status:    "queued",
	}
	for _, h := range hosts {
		job.Hosts = append(job.Hosts, &agentUpdateHostResult{
			HostID: h.ID, Hostname: h.Hostname, OS: h.OS, Arch: h.Arch,
			FromVer: h.AgentVersion, Status: "pending",
		})
	}
	job.Hosts = append(job.Hosts, preSkipped...)
	s.agentUpdates.put(job)
	go s.runAgentUpdateJob(job)
	return job
}

func (s *Server) runAgentUpdateJob(job *agentUpdateJob) {
	s.agentUpdates.setJobStatus(job, "running", false)
	sem := make(chan struct{}, agentUpdateConcurrency)
	var wg sync.WaitGroup
	// Only execute pending hosts (skipped hosts from gate/in-flight stay skipped).
	for _, hr := range job.Hosts {
		hr := hr
		if hr.Status == "skipped" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s.executeAgentUpdateHost(job, hr)
			s.noteRollbackOutcome(job, hr)
			// Release or refresh in-flight based on outcome / version ack.
			s.finishHostInFlight(job, hr)
		}()
	}
	wg.Wait()
	// Windows helpers report "restart scheduled" before version bumps — keep the
	// job open until pending_verify clears (or verify timeout), so the UI polls.
	go s.finalizeAgentUpdateJobWhenVerified(job)
}

// noteRollbackOutcome records a rollback hold once a rollback has been dispatched
// to a host (success, or pending_verify on Windows). Without it auto-update sees
// the host behind again on its next report and pushes the very binary the
// operator just rolled back from.
func (s *Server) noteRollbackOutcome(job *agentUpdateJob, hr *agentUpdateHostResult) {
	if s == nil || s.agentUpdates == nil || job == nil || hr == nil || !job.Rollback {
		return
	}
	if st := s.agentUpdates.hostResultStatus(hr); st == "success" || st == "pending_verify" {
		s.agentUpdates.setRollbackHold(hr.HostID, job.TargetVer)
	}
}

func (s *Server) finalizeAgentUpdateJobWhenVerified(job *agentUpdateJob) {
	if job == nil {
		return
	}
	deadline := time.Now().Add(agentUpdateJobFinalizeWindow)
	for time.Now().Before(deadline) {
		pending := 0
		if s.agentUpdates != nil {
			s.agentUpdates.mu.Lock()
			j := s.agentUpdates.jobs[job.ID]
			if j != nil {
				for _, hr := range j.Hosts {
					if hr != nil && hr.Status == "pending_verify" {
						pending++
					}
				}
			}
			s.agentUpdates.mu.Unlock()
		}
		if pending == 0 {
			s.agentUpdates.setJobStatus(job, "done", true)
			return
		}
		time.Sleep(3 * time.Second)
	}
	s.agentUpdates.setJobStatus(job, "done", true)
}

func (s *Server) finishHostInFlight(job *agentUpdateJob, hr *agentUpdateHostResult) {
	if hr == nil {
		return
	}
	switch hr.Status {
	case "skipped", "failed", "success":
		// Terminal success without pending_verify: release cooldown immediately.
		s.agentUpdates.clearInFlight(hr.HostID)
	case "pending_verify":
		// Keep cooldown until the host actually reports the new version (or TTL).
		s.agentUpdates.refreshInFlight(hr.HostID)
		go s.waitVersionAckOrExpire(job, hr.HostID, job.TargetVer, job.Rollback)
	default:
		s.agentUpdates.clearInFlight(hr.HostID)
	}
}

func (s *Server) waitVersionAckOrExpire(job *agentUpdateJob, hostID, target string, rollback bool) {
	// verify 窗口 + legacy 救援（exec + 第二个 verify 窗口）加起来最长 20 分钟，是整条
	// 阶梯里最长的一段，也是最容易被软重试插进来的一段——救援脚本正在换版时再下发一次
	// 升级，Windows 上就是两个助手抢同一个 PE。见 holdHostInFlight。
	defer s.holdHostInFlight(hostID)()
	if rollback || !isComparableAgentVer(target) {
		// Rollback / uncomparable targets cannot be verified by agent_version —
		// clear pending_verify so the job/UI do not stick, then release cooldown.
		time.Sleep(2 * time.Minute)
		if s.agentUpdates != nil {
			s.agentUpdates.mu.Lock()
			if job != nil {
				if j := s.agentUpdates.jobs[job.ID]; j != nil {
					for _, hr := range j.Hosts {
						if hr != nil && hr.HostID == hostID && hr.Status == "pending_verify" {
							hr.Status = "success"
							if strings.TrimSpace(hr.Message) == "" {
								hr.Message = "update accepted (version not comparable; skipped verify)"
							}
						}
					}
				}
			}
			s.agentUpdates.mu.Unlock()
			s.agentUpdates.clearInFlight(hostID)
		}
		return
	}
	// Give the helper a few report cycles to come back with the new version.
	// The soft-retry window (agentUpdateSoftRetrySec) is deliberately >= this
	// deadline, so a re-queue can never overlap a swap that is still in flight.
	deadline := time.Now().Add(agentUpdateVerifyWindow)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		h := s.hostByID(hostID)
		if h == nil {
			continue
		}
		if !agentVersionBehind(h.AgentVersion, target) {
			s.agentUpdates.clearInFlight(hostID)
			if job != nil {
				s.markHostUpdateVerified(job, hostID, h.AgentVersion)
			}
			return
		}
	}
	// Timed out without version ack. On Windows this is the signature of an
	// agent-side helper that started but never finished the swap — and the helper
	// is generated by the AGENT's own binary, so a fix shipped in a new release
	// cannot reach a fleet that is unable to upgrade itself. Retry once through the
	// legacy script, whose text the SERVER generates and can therefore fix
	// unilaterally. See rescueWindowsAgentUpdate.
	if s.rescueWindowsAgentUpdate(job, hostID, target) {
		return
	}
	// Timed out without version ack — mark failed so UI/auto-retry can act.
	if job != nil {
		s.markHostUpdateVerifyFailed(job, hostID, target)
	}
	// Clear hard cooldown so soft-retry / manual push can proceed immediately
	// after a known verify failure (do not block operators for 30 minutes).
	if s.agentUpdates != nil {
		s.agentUpdates.clearInFlight(hostID)
	}
}

func (s *Server) markHostUpdateVerified(job *agentUpdateJob, hostID, ver string) {
	if s.agentUpdates == nil || job == nil {
		return
	}
	// 版本号追上了 ≠ 服务起来了。Windows 上助手可能只把二进制拉成了一个游离进程
	// （usermode），那个进程照样上报、版本号照样追上，于是这一行本来会判 success 并变绿，
	// 而主机会在下一次重启后彻底掉线。助手自己已经把这件事写进 result 文件了，问它一句。
	// 必须在加锁之前问：这条 exec 最长 30 秒，而每一次任务读取（包括操作台轮询）都要过
	// 同一把 m.mu。
	if verdict := s.windowsSwapDegraded(s.hostByID(hostID), ver); verdict != "" {
		s.markHostUpdateDegraded(job, hostID, ver, verdict)
		return
	}
	s.agentUpdates.mu.Lock()
	defer s.agentUpdates.mu.Unlock()
	j := s.agentUpdates.jobs[job.ID]
	if j == nil {
		return
	}
	for _, hr := range j.Hosts {
		if hr != nil && hr.HostID == hostID && (hr.Status == "pending_verify" || hr.Status == "success") {
			hr.Status = "success"
			hr.Message = truncateRun("verified agent_version="+ver, 500)
			hr.Updated = time.Now().Unix()
			// 这里已经持有 m.mu，不能再走 clearFailStreak（同一把锁）。
			delete(s.agentUpdates.failStreaks, hostID)
			return
		}
	}
}

// markHostUpdateVerifyFailed writes the verdict for "we dispatched an update and
// the version never moved".
//
// 这条路径是 Windows 上最常走到的终点，而它长期是**整张表里唯一不带证据的一条**：
// legacy 救援分支（rescueWindowsAgentUpdate）会在下判决前把助手日志拉回来，可救援只对
// method=module 的主机开；凡是已经走过 script 的主机直接落到这里，得到的只有一句
// 「restart scheduled but agent_version still behind vX（helper may have failed）」——
// 「可能失败了」正是操作员已经知道的那部分，而真正写着原因的
// ProgramData\aiops-agent-update\aiops-agent-update.log 就在那台机器上，没人去取。
// 判决前取一次：此刻主机通常还活着（换版没做成，Agent 还是旧的那个在跑），是最后一个
// 能问它的时机。
func (s *Server) markHostUpdateVerifyFailed(job *agentUpdateJob, hostID, target string) {
	if s.agentUpdates == nil || job == nil {
		return
	}
	// Fetch evidence BEFORE taking the lock: this exec can sit for up to 60s and
	// every job read (console polling included) goes through the same mutex.
	evidence := s.windowsUpdateEvidence(s.hostByID(hostID))
	// 加锁段收进闭包，因为出锁之后还要记一次「连续同因失败」——noteAgentUpdateFailure
	// 要拿同一把 m.mu，写成 defer 会因为 LIFO 顺序排在 Unlock 之前，直接自锁。
	failMsg, failFrom := func() (string, string) {
		s.agentUpdates.mu.Lock()
		defer s.agentUpdates.mu.Unlock()
		j := s.agentUpdates.jobs[job.ID]
		if j == nil {
			return "", ""
		}
		for _, hr := range j.Hosts {
			if hr != nil && hr.HostID == hostID && hr.Status == "pending_verify" {
				hr.Status = "failed"
				hr.Message = truncateRun("restart scheduled but agent_version still behind "+target+
					" (the update helper never completed the swap; will soft-retry)"+evidence, 1200)
				hr.Updated = time.Now().Unix()
				return hr.Message, hr.FromVer
			}
		}
		return "", ""
	}()
	// 指纹算的是**含证据**的整条消息：助手日志尾巴里那句 "update failed: …" 才是真正
	// 区分「哪一类失败」的东西，只看开场白的话所有 Windows 失败都长一个样。
	if failMsg != "" {
		s.noteAgentUpdateFailure(hostID, failFrom, failMsg)
	}
}

// windowsUpdateEvidenceCommand prints the tail of the update helper's own
// log/result files, which is the ONLY record of what happened during the swap.
//
// 换版发生在 Agent 被杀之后的一个独立进程里，所以失败原因既不在服务端日志里，也不在
// Agent 日志里，只落在主机本地的 ProgramData\aiops-agent-update\。没人会去几百台机器上
// 逐台翻这个文件，于是「Windows 升不上去」长期只能靠猜——每一轮修复都是在没有证据的
// 情况下押一个假设。这条命令把证据取回操作台。
//
// 必须走 -EncodedCommand：现网那批 Agent 把 exec 命令交给 cmd.exe 时会被 Go 的 CRT 式
// `\"` 转义弄坏（见 cmd/agent 的 useRawCmdLine），任何带双引号的命令在**老 Agent 上**
// 都会被改写。base64 正文里没有引号，因此是唯一在整个现网都能原样送达的形式。
func windowsUpdateEvidenceCommand() string {
	// 现网问的第一个问题就是「这个日志文件我没看到」。所以取证不能只在文件存在时才输出：
	// **目录里有什么、以及目录本身在不在**，本身就是最有分量的那条证据——
	//   - 目录不存在 → 助手从未落地（引导脚本没跑到写文件那一步）；
	//   - 只有 .result 没有 .log → 助手起来了但写日志被挡（EDR / 权限），继续看 result 的 stage=；
	//   - 两个都在但时间戳是上一轮的 → 这一轮压根没启动。
	// 另外查一次计划任务：via=task 时它的"上次结果"能直接给出助手为什么没跑——
	// 0x41325 就是"被电池策略拒绝运行"这类调度器自己的判定，主机上任何日志都不会有。
	// ProgramData 之外还要看 TEMP：`md $W` 失败时引导脚本会整体退到那里。
	//
	// 两组文件名都要读：module 路径（Agent 自己生成的助手）写 aiops-agent-update.*，
	// legacy 路径（服务端下发的助手）写 aiops-agent-legacy-update.*。它们曾经同名，
	// 结果是后跑的那条把先跑的那条的失败原因删掉了——现网丢过一次，见
	// TestUpdateHelperFileNamesDoNotCollide。
	ps := `$ErrorActionPreference='SilentlyContinue'
foreach($d in @("$env:ProgramData\aiops-agent-update","$env:TEMP\aiops-agent-update")){
if(-not(Test-Path -LiteralPath $d)){Write-Output "--- $d MISSING";continue}
Write-Output "--- $d"
Get-ChildItem -LiteralPath $d -Force|ForEach-Object{Write-Output ("  "+$_.Name+" "+$_.Length+"B "+$_.LastWriteTime)}
foreach($f in @('aiops-agent-update.result','aiops-agent-update.log','aiops-agent-legacy-update.result','aiops-agent-legacy-update.log')){$q=Join-Path $d $f
if(Test-Path -LiteralPath $q){Write-Output "--- $f";Get-Content -LiteralPath $q -Tail 25}}}
foreach($t in @('AIOpsAgentLegacyUpdate','AIOpsAgentSelfUpdate')){
$r=& "$env:SystemRoot\System32\schtasks.exe" /Query /TN $t /V /FO LIST 2>$null
if($r){Write-Output "--- task $t"
$r|Where-Object{$_ -match 'Result|Run Time|Status|结果|运行|状态'}|ForEach-Object{Write-Output ("  "+$_.Trim())}}}`
	return `%SystemRoot%\System32\WindowsPowerShell\v1.0\powershell.exe ` +
		`-NoProfile -NonInteractive -ExecutionPolicy Bypass -EncodedCommand ` + psEncodedCommand(ps)
}

// windowsUpdateEvidence fetches that tail, best-effort. Returns "" when the host
// is not Windows, is unreachable, or has nothing to say — never an error string,
// because this only ever decorates a failure message that already exists.
func (s *Server) windowsUpdateEvidence(h *Host) string {
	if s == nil || h == nil {
		return ""
	}
	if goos, _ := hostGOOSArch(h); goos != "windows" {
		return ""
	}
	// A host that never came back after the swap cannot answer, and exec would
	// sit on execPickupTimeout (90s) per host before admitting it. In a fleet-wide
	// failure that is the difference between a slow verdict and a stuck one.
	if cur := s.hostByID(h.ID); cur != nil && s.cfg != nil {
		offlineSec := int64(s.cfg.Thresholds().OfflineAfter.Seconds())
		if cur.LastSeen <= 0 || time.Now().Unix()-cur.LastSeen > offlineSec {
			return " | host is offline after the swap; read " +
				`ProgramData\aiops-agent-update\aiops-agent-update.log on it`
		}
	}
	out, _, err := s.execCommandOnHost(h, windowsUpdateEvidenceCommand(), 60)
	return helperEvidenceSummary(out, err)
}

// helperEvidenceSummary turns the evidence exec's raw result into the clause
// appended to a failure verdict.
//
// 空输出不是「没有证据」，它本身就是最强的一条证据：助手把 result/log 写在主流程的第一
// 步，两个文件都不存在就意味着**助手根本没跑起来**——拉起它的那条路（WMI / 计划任务 /
// cmd）静默失败了。这跟「跑起来了但换版失败」是两种完全不同的故障，需要查的东西也完全
// 不同，而从前它们都被一句 `return ""` 抹成同样的沉默。
func helperEvidenceSummary(out string, err error) string {
	if err != nil {
		return " | could not read the helper log on the host: " + truncateRun(err.Error(), 120)
	}
	if strings.TrimSpace(out) == "" {
		return ` | no helper log on the host (ProgramData\aiops-agent-update has neither .result nor .log):` +
			" the helper never started — the spawn path was blocked, not the swap"
	}
	return " | host evidence: " + truncateRun(sanitizePowerShellOutput(out), 700)
}

// handleAgentUpdateEvidence pulls the update helper's own files from a host on
// demand, so nobody has to log into the machine to answer "日志文件我没看到".
//
// 换版发生在 Agent 被杀之后的一个独立进程里，证据只落在主机本地。服务端一直有取这份
// 证据的能力（windowsUpdateEvidence），但只在写失败判决时才用——于是主机还挂在
// pending_verify 的那十几分钟里，唯一能回答"到底怎么了"的东西谁也拿不到，只能远程桌面
// 上去翻。这个接口把同一条命令变成一次点击。
//
// POST 而不是 GET：它要在目标主机上真的执行一条命令（只读，但仍是执行），按 routeAllowed
// 的规则落在 operator+，与"查看"区分开。
func (s *Server) handleAgentUpdateEvidence(w http.ResponseWriter, r *http.Request) {
	var req struct {
		HostID string `json:"host_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	h := s.hostByID(strings.TrimSpace(req.HostID))
	if h == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "host not found"})
		return
	}
	if !s.requireHostAccess(w, r, h.ID) {
		return
	}
	if goos, _ := hostGOOSArch(h); goos != "windows" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "升级助手取证目前只适用于 Windows 主机（Linux/macOS 的换版由 shell 脚本内联完成，结果直接回在任务消息里）",
		})
		return
	}
	out, _, err := s.execCommandOnHost(h, windowsUpdateEvidenceCommand(), 90)
	resp := map[string]any{
		"host_id":  h.ID,
		"hostname": h.Hostname,
		"output":   sanitizePowerShellOutput(out),
		"summary":  strings.TrimPrefix(helperEvidenceSummary(out, err), " | "),
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	if s.store != nil {
		s.store.AddLog(LogEntry{
			Kind: KindOperation, Level: "info", Actor: s.actorName(r), Host: h.ID,
			Message: "读取 Agent 升级助手现场证据（ProgramData\\aiops-agent-update）",
		})
	}
	writeJSON(w, http.StatusOK, resp)
}

// rescueWindowsAgentUpdate is the escape hatch for a Windows fleet that cannot
// upgrade itself.
//
// 为什么非要有这条路：Windows 的升级助手脚本是**运行中的 Agent 用自己的代码**生成的
// （buildWindowsUpdateHelperScript）。一旦某个已发布版本的助手有致命缺陷，装在现网的
// Agent 会一遍遍生成同一段坏脚本——新版本里的修复永远送不到它们手上，因为「把新版本
// 装上去」这件事本身就要靠那段坏脚本。这不是假想：$Args 这个 PowerShell 自动变量被
// 声明成参数后每次调用都被清空，于是 helper 里的 "& $new --version" 退化成裸跑刚下载
// 的 Agent，管道永不结束，助手在换二进制之前就永久吊死（详见
// module_agent_update_scripts.go 里 Invoke-Native 的注释）。
//
// 这类缺陷有一个共同的可观测特征：module 路径**报告成功**（"restart scheduled"），
// 但版本号永远不追上。原有逻辑只在 module 返回错误时才回退到 legacy 脚本，所以这条
// 特征恰恰绕开了兜底，主机就永久卡在旧版本。这里补上：verify 超时 = 助手没干成活，
// 用服务端下发的 legacy 脚本再来一次。legacy 脚本的文本完全由服务端生成，因此只要
// 服务端升级了，现网所有老 Agent 就都能被救回来，不需要人工重装。
//
// 安全性：只在 pending_verify 的 5 分钟窗口耗尽后触发，此时若 module 助手真的还在
// 正常工作，版本早该跳了；每台主机每个 job 至多触发一次（本函数由 waitVersionAckOrExpire
// 每主机调用一次）。已经走过 script 路径的主机不再重试——那说明问题不在助手脚本上。
func (s *Server) rescueWindowsAgentUpdate(job *agentUpdateJob, hostID, target string) bool {
	if job == nil || job.Rollback || s.agentUpdates == nil {
		return false
	}
	h := s.hostByID(hostID)
	if h == nil {
		return false
	}
	if goos, _ := hostGOOSArch(h); goos != "windows" {
		return false
	}
	// Only rescue a host whose failed attempt went through the agent-generated
	// module helper; a failed script run means the fault lies elsewhere.
	var hr *agentUpdateHostResult
	s.agentUpdates.mu.Lock()
	if j := s.agentUpdates.jobs[job.ID]; j != nil {
		for _, cand := range j.Hosts {
			if cand != nil && cand.HostID == hostID {
				hr = cand
				break
			}
		}
	}
	rescuable := hr != nil && hr.Status == "pending_verify" && hr.Method == "module"
	if rescuable {
		hr.Method = "script-rescue"
		hr.Message = truncateRun("module helper reported success but the version never moved — retrying via the server-generated legacy script", 500)
		hr.Updated = time.Now().Unix()
	}
	s.agentUpdates.mu.Unlock()
	if !rescuable {
		return false
	}

	base := s.agentUpdateDownloadBase(h, job.ServerURL)
	if base == "" {
		s.agentUpdates.mu.Lock()
		if hr.Status == "pending_verify" {
			hr.Status = "failed"
			hr.Message = truncateRun("helper never completed the swap and no download base is known for the legacy rescue "+
				"(set host server_url or the dashboard public_url)", 500)
			hr.Updated = time.Now().Unix()
		}
		s.agentUpdates.mu.Unlock()
		s.agentUpdates.clearInFlight(hostID)
		return true
	}

	slog.Warn("Windows Agent 升级助手未完成换版，改用服务端 legacy 脚本救援",
		"host", hostID, "hostname", h.Hostname, "from", h.AgentVersion, "target", target)
	out, _, err := s.runLegacyAgentUpdateScriptKind(h, base, true)
	out = sanitizePowerShellOutput(out)
	if err != nil {
		evidence := s.windowsUpdateEvidence(h)
		s.agentUpdates.mu.Lock()
		if hr.Status == "pending_verify" {
			hr.Status = "failed"
			hr.Message = truncateRun("legacy rescue failed: "+err.Error()+": "+out+evidence, 1200)
			hr.Updated = time.Now().Unix()
		}
		s.agentUpdates.mu.Unlock()
		s.agentUpdates.clearInFlight(hostID)
		return true
	}
	// 救援脚本已经下发成功，接下来是最长 5 分钟的静默等待。把引导脚本说了什么写回行里
	// （现在它会带上 via=wmi|task|cmd 与助手日志路径），否则这几分钟里操作台上停留的仍是
	// 「正在改用 legacy 脚本重试」——一句读不出进展的话。
	s.agentUpdates.mu.Lock()
	if hr.Status == "pending_verify" {
		hr.Message = truncateRun("legacy rescue dispatched, waiting for the version to move: "+out, 700)
		hr.Updated = time.Now().Unix()
	}
	s.agentUpdates.mu.Unlock()

	// The legacy helper is detached too, so verify the same way: by version ack.
	deadline := time.Now().Add(agentUpdateVerifyWindow)
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		cur := s.hostByID(hostID)
		if cur == nil {
			continue
		}
		if !agentVersionBehind(cur.AgentVersion, target) {
			s.agentUpdates.clearInFlight(hostID)
			s.markHostUpdateVerified(job, hostID, cur.AgentVersion)
			return true
		}
	}
	// Pull the helper's own log back before writing the verdict: this is the last
	// moment the host is known to be reachable, and that file is the only place
	// the real cause was ever written.
	evidence := s.windowsUpdateEvidence(h)
	s.agentUpdates.mu.Lock()
	if hr.Status == "pending_verify" {
		hr.Status = "failed"
		hr.Message = truncateRun("both the agent helper and the legacy rescue failed to reach "+target+
			evidence, 1200)
		hr.Updated = time.Now().Unix()
	}
	s.agentUpdates.mu.Unlock()
	s.agentUpdates.clearInFlight(hostID)
	return true
}

// pendingVerifyNextStep spells out the deadline and the automatic next move for
// a row that is about to sit in pending_verify.
//
// 这几分钟里，行上原本只有 Agent 回的那句 "restart scheduled"——它描述的是**过去**
// （命令下发了），而读表的人要的是**未来**（还要等多久、等不到会怎样）。两者的差别就是
// "系统正在按计划推进"和"这台是不是又卡死了"的差别，而后者会让人去做多余的手工干预。
func pendingVerifyNextStep(goos, method string, job *agentUpdateJob) string {
	mins := int(agentUpdateVerifyWindow / time.Minute)
	base := fmt.Sprintf(" · 校验中：等它上报新版本，最多 %d 分钟", mins)
	if goos != "windows" || job == nil || job.Rollback {
		return base + "；超时后本行会转为 failed 并附上主机上的现场证据"
	}
	if method == "module" {
		// 只有 module 路径能被救援（走过 script 的说明问题不在 Agent 侧助手上）。
		return base + fmt.Sprintf("；超时后自动改用服务端下发的 legacy 脚本再救一次（method 会变成 script-rescue），"+
			"再等 %d 分钟仍不动才判失败，并带回助手日志", mins)
	}
	return base + "；超时后本行会转为 failed，并带回主机上的助手日志"
}

func (s *Server) executeAgentUpdateHost(job *agentUpdateJob, hr *agentUpdateHostResult) {
	// 这一段最长可以跑 3×600s，远超软重试窗口——不按住 in-flight，同一台主机会被
	// 第二次入队，两次升级并发抢同一次换版。见 holdHostInFlight。
	defer s.holdHostInFlight(hr.HostID)()
	// 全机队并发上限：排队期间 in-flight 由上面的 hold 持续续期，行状态保持 pending
	// （hostPendingAgentUpdate 因此不会让同一台主机再入队一次）。
	defer s.agentUpdates.acquireFleetSlot(hr)()
	s.agentUpdates.setHostResult(hr, "running", "", "")
	h := s.hostByID(hr.HostID)
	if h == nil {
		s.agentUpdates.setHostResult(hr, "failed", "", "host not found")
		return
	}
	goos, goarch := hostGOOSArch(h)
	distName, distOK := s.agentDistResolveForHost(h)
	if !job.Rollback && !distOK {
		s.agentUpdates.setHostResult(hr, "skipped", "", fmt.Sprintf("server dist missing binary for %s/%s (need aiops-agent.exe; Server 2012/R2 requires aiops-agent-windows-amd64-win2012.exe under dist/)", goos, goarch))
		return
	}
	_ = distName
	if !job.Force && !job.Rollback && !agentVersionBehind(h.AgentVersion, job.TargetVer) {
		s.agentUpdates.setHostResult(hr, "skipped", "", "already up to date")
		return
	}

	var lastErr error
	var lastKind execKind
	var out string
	method := ""
	for attempt := 0; attempt <= agentUpdateMaxRetries; attempt++ {
		// Module path: only pass the agent-reported base (relay LAN URL). Never inject
		// cloud PublicURL — agents behind a gateway cannot reach it, and validateUpdateServerURL
		// would reject it against allowedBases. Empty server → agent uses configured report base.
		moduleBase := agentReportedDownloadBase(h)
		scriptBase := s.agentUpdateDownloadBase(h, job.ServerURL)
		if hostSupportsAgentUpdateModule(h) {
			args := map[string]string{
				"force": bool01(job.Force || job.Rollback),
			}
			if moduleBase != "" {
				args["server"] = moduleBase
			}
			if job.TargetVer != "" {
				args["version"] = job.TargetVer
			}
			// Tell agent which /dl name exists on this server (Windows has two aliases).
			if distOK && distName != "" {
				args["bin"] = distName
			}
			method = "module"
			if job.Rollback {
				args["rollback"] = "1"
				method = "rollback"
			}
			s.agentUpdates.setHostResult(hr, "running", method, "")
			out, lastKind, lastErr = s.runAgentModuleKind(h.ID, "agent_update", args, agentUpdateTimeoutSec)
			if lastErr != nil && !job.Rollback && shouldLegacyAgentUpdateFallback(out, lastErr) {
				if scriptBase == "" {
					lastErr = fmt.Errorf("legacy update needs a download base (host server_url or public_url)")
					lastKind = execExit
				} else {
					method = "script"
					s.agentUpdates.setHostResult(hr, "running", method, "")
					out, lastKind, lastErr = s.runLegacyAgentUpdateScriptKind(h, scriptBase, job.Force)
				}
			}
		} else {
			if job.Rollback {
				s.agentUpdates.setHostResult(hr, "skipped", "", "rollback requires agent_update module")
				return
			}
			if scriptBase == "" {
				s.agentUpdates.setHostResult(hr, "skipped", "", "no download base (host server_url or public_url)")
				return
			}
			method = "script"
			s.agentUpdates.setHostResult(hr, "running", method, "")
			out, lastKind, lastErr = s.runLegacyAgentUpdateScriptKind(h, scriptBase, job.Force)
		}
		if lastErr == nil {
			// Windows helpers run under PowerShell, whose non-stdout records arrive as
			// a CLIXML blob on stderr. Left alone it eats the whole message budget and
			// the one useful line never reaches the console. See sanitizePowerShellOutput.
			out = sanitizePowerShellOutput(out)
			msg := truncateRun(out, 500)
			// Windows helpers (module + legacy script) often report success before the
			// new binary is running — keep pending_verify until agent_version catches up.
			low := strings.ToLower(out)
			needsVerify := strings.Contains(low, "restart scheduled") ||
				strings.Contains(low, "legacy agent update ok") ||
				strings.Contains(low, "rollback to .bak scheduled") ||
				strings.Contains(low, "scheduled")
			if goos == "windows" && !job.Rollback {
				needsVerify = true
			}
			if needsVerify {
				// pending_verify 这一行在操作台上一停就是好几分钟，而它自己什么都不说：
				// 看不出还要等多久，也看不出等完之后系统会不会自己再做点什么。于是读表的人
				// 只能反复刷新去猜"是不是卡死了"——而下一步其实是确定的、写死在代码里的。
				// 把它写进消息里：等待是有期限的，期限到了系统会自己换一条路再试一次。
				s.agentUpdates.setHostResult(hr, "pending_verify", method,
					truncateRun(msg+pendingVerifyNextStep(goos, method, job), 900))
			} else {
				s.agentUpdates.setHostResult(hr, "success", method, msg)
				s.agentUpdates.clearFailStreak(h.ID)
			}
			return
		}
		if attempt < agentUpdateMaxRetries && lastKind.retryable() {
			time.Sleep(3 * time.Second)
			continue
		}
		break
	}
	msg := ""
	if lastErr != nil {
		msg = lastErr.Error()
	}
	if out = sanitizePowerShellOutput(out); out != "" {
		msg = truncateRun(msg+": "+out, 500)
	}
	s.agentUpdates.setHostResult(hr, "failed", method, msg)
	s.noteAgentUpdateFailure(h.ID, hr.FromVer, msg)
}

// shouldLegacyAgentUpdateFallback switches to the install-style script when the
// agent does not understand the module envelope. Do not fall back on explicit
// agent_update failures (checksum, etc.).
func shouldLegacyAgentUpdateFallback(out string, err error) bool {
	combined := out
	if err != nil {
		combined += " " + err.Error()
	}
	if strings.Contains(combined, "未知模块") {
		return true
	}
	low := strings.ToLower(combined)
	// Windows: helper/task failed to spawn — try install-style encoded script.
	for _, needle := range []string{
		"start helper",
		"start update helper",
		"executable file not found",
		"schtasks/breakaway/cmd all failed",
		"write helper",
		"access is denied",
		"拒绝访问",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	if strings.Contains(out, "agent_update:") {
		return moduleFailureIsRescuable(low)
	}
	return strings.Contains(low, "not found") ||
		strings.Contains(low, "不是内部或外部命令") ||
		strings.Contains(low, "command not found") ||
		strings.Contains(low, "__aiops_module__")
}

// moduleFailureIsRescuable decides whether an explicit "agent_update: …" failure
// is worth retrying through the server-generated legacy script.
//
// 这是「Windows 修了很多次还是升不上去」的结构性原因所在。
//
// 整套设计的逃生口是：Agent 侧的助手脚本由 Agent 自己的代码生成，一旦某个已发布版本
// 的助手有缺陷，现网那批 Agent 会一遍遍生成同一段坏脚本，新版本的修复永远送不进去
// ——所以另备了一条**正文由服务端生成**的 legacy 脚本，服务端一升级就能单方面救回所有
// 老 Agent（见 rescueWindowsAgentUpdate）。
//
// 但这条逃生口此前只对两类情况开：模块不认识（"未知模块"）和助手拉不起来。凡是模块
// **自己**报出来的失败——输出里带 "agent_update:" 前缀——一律 `return false` 直接判死。
// 而现网最常见的失败恰恰在这一类里：下载被代理/防火墙掐断、老 Windows 根证书库连不上
// 面板的证书链、暂存目录被 EDR 拦、os.Executable() 在非常规安装下解析不到。
// 这些**每一条 legacy 脚本都有更强的处理**：它用服务端算好的 SHA-256 做 pin，因而允许
// 在证书链断裂时降级重试；它从服务 ImagePath 解析安装路径而不是靠进程自省。
// 于是出现了最糟的组合——主路径失败，唯一能修好它的兜底路径被判定为「不必再试」。
//
// 按失败的**性质**分流，而不是按是谁报的错：
//   - 传输类（下载、解析、寻址）→ 换一条实现完全不同的路重试，有意义。
//   - 完整性/兼容性类（校验和不符、二进制在本机跑不起来、平台不支持）→ legacy 脚本会
//     去下同一个产物、得到同一个结果，重试只是把一次失败变成两次。
//   - 并发类（本机已有一次升级在跑）→ 更不能再叠一次，两个助手抢同一次换版比不升级更糟。
func moduleFailureIsRescuable(low string) bool {
	for _, stop := range []string{
		"sha-256 mismatch", "sha256 mismatch", // integrity: same artifact, same verdict
		"stale artifact",       // the source served an old build; the script would fetch the same one
		"not runnable",         // the staged binary does not start on this host
		"unsupported platform", // no artifact exists for it at all
		"already running",      // a swap is in flight; never launch a second one
	} {
		if strings.Contains(low, stop) {
			return false
		}
	}
	for _, retry := range []string{
		"download failed",      // proxy / firewall / TLS chain / HTTP status
		"missing server url",   // agent could not resolve a base; the script carries one
		"resolve executable",   // script finds the install via the service ImagePath
		"not allowed",          // agent rejected the base we passed (validateUpdateServerURL)
		"disallowed",           //
		"certificate",          // old root stores cannot chain to the panel cert
		"x509",                 //
		"tls",                  //
		"timeout", "timed out", //
		"connection", "refused", //
		"no such host", "dial ", //
	} {
		if strings.Contains(low, retry) {
			return true
		}
	}
	return false
}

func bool01(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

// agentReportedDownloadBase is the URL the agent itself uses (relay or direct).
// Empty means the agent_update module should use its configured report base.
//
// server_url 来自 Agent 上报，而上报只凭机器指纹鉴权——它是**不可信输入**，却会被
// 写进以 root / SYSTEM 执行的升级脚本。所以这里必须过 sanitizeDownloadBaseURL：
// 不合格就当作没上报，调用方回退到 job 基址 / public_url，而不是把它原样交出去。
// 库里可能还留着修复之前存下的脏值，读侧这一道不能省。
func agentReportedDownloadBase(h *Host) string {
	if h == nil {
		return ""
	}
	return sanitizeDownloadBaseURL(h.ServerURL)
}

// agentDownloadBase prefers the agent-reported base; falls back to job/dashboard
// URL for legacy script updates that must embed a concrete /dl URL.
func agentDownloadBase(h *Host, fallback string) string {
	if u := agentReportedDownloadBase(h); u != "" {
		return u
	}
	return sanitizeDownloadBaseURL(fallback)
}

// agentUpdateDownloadBase resolves the /dl base for the SERVER-generated scripts
// (legacy fallback + Windows rescue): agent-reported → job → dashboard public URL.
//
// 修的是一条真实的断链。闸门允许「支持模块的主机」以**空基址**入队——模块跑在 Agent
// 自己进程里，用它已配置的上报地址即可，所以 job.ServerURL 常常是空的。但服务端生成的
// 脚本必须把 /dl 地址写死进正文，于是 rescueWindowsAgentUpdate 拿不到基址就直接判死：
//
//	"helper never completed the swap and no download base is known for the legacy rescue"
//
// 而闸门在**非模块主机**那一支是会回退到 public_url 的，救援这一支却从来不查。结果是：
// 只要 Agent 没上报 server_url，这条专为「Agent 侧助手已损坏」准备的逃生口就永远打不开
// ——而模块路径正是老 Windows Agent 上坏掉的那条。两条路同时失效，主机永久停在旧版本。
func (s *Server) agentUpdateDownloadBase(h *Host, jobURL string) string {
	if u := agentDownloadBase(h, jobURL); u != "" {
		return u
	}
	return sanitizeDownloadBaseURL(s.agentPublicBaseURL())
}

func (s *Server) runLegacyAgentUpdateScriptKind(h *Host, serverURL string, force bool) (string, execKind, error) {
	goos, goarch := hostGOOSArch(h)
	bin, ok := s.agentDistResolveForHost(h)
	if !ok {
		if name, err := agentDistBinaryName(goos, goarch); err == nil {
			bin = name
		} else {
			return "", execExit, err
		}
	}
	// Pin the artifact digest into the script. Without it the script can only get
	// the expected checksum from the same connection that carries the binary,
	// which is both weaker (an on-path attacker swaps the pair) and stricter (a
	// host whose root store cannot chain to the panel's certificate has no safe
	// way to finish the download at all). See agentDistSHA256.
	cmd := buildLegacyAgentUpdateCommand(goos, serverURL, bin, s.agentDistSHA256(bin), force)
	if cmd == "" {
		return "", execExit, fmt.Errorf("no legacy update script for %s", goos)
	}
	out, kind, err := s.execCommandOnHost(h, cmd, agentUpdateTimeoutSec)
	if err != nil {
		return out, kind, err
	}
	if kind != execOK {
		return out, kind, fmt.Errorf("legacy update script failed")
	}
	return out, kind, nil
}

// hostPendingAgentUpdate is true when any in-memory job still has this host
// in pending_verify / running — blocks soft-retry storms overlapping a live swap.
// The second return value describes that job.
//
// 光说「已有升级任务在进行中」是条死胡同：操作台上看到的是一句永远不变的话，分不清它
// 是正常走在那条最长 20 分钟的校验阶梯上（module 换版 → 5 分钟等版本号 → legacy 救援
// → 再 5 分钟），还是有个 job 再也不会结束。把 job 号、主机在这个 job 里的状态与方式、
// 以及**已经卡了多久**一起带出来，这条理由才自己就能回答「到底在等什么」——尤其是
// 「已持续 45m」这种一眼就知道不对的数字。
func (s *Server) hostPendingAgentUpdate(hostID string) (bool, string) {
	if s == nil || s.agentUpdates == nil || hostID == "" {
		return false, ""
	}
	s.agentUpdates.mu.Lock()
	defer s.agentUpdates.mu.Unlock()
	now := time.Now().Unix()
	for _, j := range s.agentUpdates.jobs {
		if j == nil || j.Status == "done" {
			continue
		}
		for _, hr := range j.Hosts {
			if hr == nil || hr.HostID != hostID {
				continue
			}
			switch hr.Status {
			case "pending", "running", "pending_verify":
				since := hr.Updated
				if since <= 0 {
					since = j.CreatedAt
				}
				method := hr.Method
				if method == "" {
					method = "未开始"
				}
				age := "未知"
				if since > 0 && now >= since {
					age = (time.Duration(now-since) * time.Second).String()
				}
				return true, fmt.Sprintf("job=%s 该主机状态=%s 方式=%s 已持续 %s 目标=%s",
					j.ID, hr.Status, method, age, j.TargetVer)
			}
		}
	}
	return false, ""
}

// maybeAutoUpdateHost enqueues a single-host update when policy is enabled.
// Every silent skip is recorded (skip reason + slog) so operators can see
// "为什么没升级" via GET /api/v1/agents/auto-update-status.
func (s *Server) maybeAutoUpdateHost(hostID string) {
	if s == nil || s.cfg == nil || s.agentUpdates == nil || hostID == "" {
		return
	}
	// 总开关关掉时**在这里就返回**，别再往下走。
	//
	// 这个函数挂在每一次 Agent 上报之后（handleReport 里的 go maybeAutoUpdateHost），
	// 是全平台最高频的路径：500 台 × 30 秒一报 ≈ 每秒 17 次。开关关着的时候，下面这串
	// 每次都会白跑一遍 GetHost + decideAutoUpdate + recordSkip("disabled")；而
	// recordSkip 的淘汰上限正好也是 500，于是机群一满，**每一次上报都要 O(500) 扫一遍
	// 整张表**去找最老的一条——为一个没开的功能。
	// 顺带还把「最近未升级的主机与原因」表塞满 500 行"总开关未开启"，真正需要人处理的
	// 原因（缺产物、下载基址没配）反而被挤了出去。
	if !s.cfg.Get().AgentAutoUpdate {
		return
	}
	h, ok := s.store.GetHost(hostID)
	if !ok || h == nil {
		return
	}
	enq, reason, detail := s.decideAutoUpdate(h)
	if !enq {
		if reason != "" {
			s.agentUpdates.recordSkip(h.ID, reason, detail)
			slog.Debug("Agent 自动升级跳过", "host", shortID(h.ID), "hostname", h.Hostname, "reason", reason, "detail", detail)
		} else {
			// 闸门静默放行的唯一出口是「版本已追上」。这里必须把旧的跳过原因清掉：否则一台
			// 早就升到位的主机会永远挂在「最近未升级的主机与原因」表里，写着当初那句
			// pending_job——看上去正是「还没升级」，而真相恰好相反。
			s.agentUpdates.clearSkip(h.ID)
		}
		return
	}
	s.agentUpdates.clearSkip(h.ID)
	base := detail // decideAutoUpdate returns the resolved download base on success
	job := s.createAgentUpdateJob([]*Host{h}, "auto-update", base, false, false)
	if s.store != nil {
		s.store.AddLog(LogEntry{
			Kind: KindOperation, Level: "info", Actor: "auto-update", Host: h.ID,
			Message: fmt.Sprintf("自动入队 Agent 更新：job=%s from=%s target=%s", job.ID, h.AgentVersion, job.TargetVer),
		})
	}
	slog.Info("Agent 自动升级已入队", "host", shortID(h.ID), "hostname", h.Hostname, "from", h.AgentVersion, "target", job.TargetVer, "job", job.ID)
}

// decideAutoUpdate runs the full auto-update gate chain for one host. On pass
// it returns (true, "", base); on skip it returns (false, reason, detail) with
// a human-readable cause. Kept side-effect free (no enqueue) so the periodic
// scanner and report-triggered path share identical semantics.
func (s *Server) decideAutoUpdate(h *Host) (bool, string, string) {
	cfg := s.cfg.Get()
	if !cfg.AgentAutoUpdate {
		return false, "disabled", "自动升级总开关未开启"
	}
	if !isComparableAgentVer(appVersion) {
		return false, "version_not_comparable", fmt.Sprintf("服务端版本 %q 不是可比较的版本号（需 vX.Y.Z 格式，构建时未注入版本号）", appVersion)
	}
	if _, ok := normalizeAgentAutoUpdateWindow(cfg.AgentAutoUpdateWindow); !ok {
		return false, "window_invalid", fmt.Sprintf(
			"维护窗 %q 无法识别（应为 HH:MM-HH:MM，例如 22:00-06:00）：为免在业务时段重启 Agent，"+
				"自动升级已暂停，请在自动更新策略里改正", cfg.AgentAutoUpdateWindow)
	}
	if !agentAutoUpdateWindowOpen(cfg.AgentAutoUpdateWindow) {
		return false, "window_closed", fmt.Sprintf("当前不在维护窗内（%s），下一轮扫描会自动补上", cfg.AgentAutoUpdateWindow)
	}
	for _, id := range cfg.AgentAutoUpdateExemptHosts {
		if id == h.ID {
			return false, "exempt_host", "主机在豁免名单中"
		}
	}
	for _, cat := range cfg.AgentAutoUpdateExemptCategories {
		if cat != "" && (h.Category == cat || strings.EqualFold(h.Category, cat)) {
			return false, "exempt_category", fmt.Sprintf("分类 %q 在豁免名单中", cat)
		}
	}
	if !agentVersionBehind(h.AgentVersion, appVersion) {
		// Version caught up — release any leftover cooldown early.
		s.agentUpdates.clearInFlight(h.ID)
		// 版本追上了，之前那串失败无论因为什么都已经过去：熔断必须自动解除，
		// 否则一台被人工升好的机器会永远挂在「已暂停自动升级」上。
		s.agentUpdates.clearFailStreak(h.ID)
		// 回滚保持同理：主机已经在目标版本上（人工重装/手工推送），它不再有意义。
		s.agentUpdates.clearRollbackHold(h.ID)
		// 「判定为不落后」是这条闸门里**唯一完全静默**的出口：不记跳过原因、不打日志。
		// 正常情况没问题（绝大多数主机本来就是最新的，记下来只会淹没真实原因）。但如果
		// 上报的版本串**和目标不一样**却仍被判成不落后，那要么是版本比较出了偏差，要么是
		// Agent 上报的版本与它实际运行的二进制不符——这台机器会被永久忽略，而屏幕上一个
		// 字都不会有。这正是「没升级、也没报错」的形态，所以只在这种可疑情形下记一条。
		if agentVerSansBuild(h.AgentVersion) != agentVerSansBuild(appVersion) {
			return false, "version_not_behind", fmt.Sprintf(
				"上报版本 %q 与目标 %q 不同，但比较结果判定为「不落后」，因此不会升级；"+
					"请核对该 Agent 实际运行的二进制版本", h.AgentVersion, appVersion)
		}
		return false, "", ""
	}
	// 操作员刚把这台回滚下来：同一个目标版本不再自动推回去。这是人的决定，和豁免名单
	// 一个性质，所以排在「能不能升」那几项之前。
	if held, ok := s.agentUpdates.rollbackHold(h.ID); ok {
		if held == appVersion {
			return false, "rolled_back", fmt.Sprintf(
				"操作员已将该主机从 %s 回滚，自动升级不会再把同一版本推回去；"+
					"确认问题解决后请手动推送一次升级（或等服务端发布新版本）", held)
		}
		s.agentUpdates.clearRollbackHold(h.ID) // 目标版本已变：回滚针对的那个版本不再是要推的版本
	}
	// 先问「这台机器**能不能**升」，再问「现在轮不轮得到升」。两类闸门都会挡住升级，但
	// 只有前者是需要人去处理的：dist 里没有对应二进制、老 agent 没有下载基址——这些不修
	// 就永远升不上去。pending_job / cooldown 则是自愈的，几十分钟后自己就过去了。
	// 顺序放反的代价很实在：一台因为缺包永远升不了的机器，每一轮都恰好撞在「已有升级任务
	// 在进行中」上，屏幕上于是永远显示一条会自愈的理由，真正要修的那条一次都不出现。
	// 这两项检查都是纯读取，提前做没有副作用（有副作用的 remoteGateCheck/冷却仍在后面）。
	goos, goarch := hostGOOSArch(h)
	if _, ok := s.agentDistResolveForHost(h); !ok {
		return false, "no_artifact", fmt.Sprintf("服务端没有 %s/%s 的 Agent 安装包（dist 目录缺失对应二进制）", goos, goarch)
	}
	// 产物在，但它是不是**这一版**的产物？见 agentDistCarriesVersion：dist 落后一格时，
	// 每一轮升级都会"成功"而版本纹丝不动，整支机队进入每半小时停一次服务的无限循环，
	// 且屏幕上永远只有「重启已排程但版本没跟上」。这类故障不修就永远不会自愈，所以它
	// 必须挡在自动升级前面（手工推送不受影响，那是人在明确承担后果）。
	if stale := s.agentDistVersionMismatch(h, appVersion); stale != "" {
		return false, "stale_artifact", fmt.Sprintf(
			"dist/%s 里找不到目标版本号 %s，它多半不是这一版构建出来的产物——"+
				"照常升级只会「成功换版但版本不动」，每轮都白停一次服务。请用与服务端同版本的产物替换它", stale, appVersion)
	}
	// Module-capable hosts can update with an empty job base (agent uses report URL).
	// Legacy script hosts still need a concrete download base.
	base := agentReportedDownloadBase(h)
	if base == "" && !hostSupportsAgentUpdateModule(h) {
		base = s.agentPublicBaseURL()
		if base == "" {
			return false, "no_download_base", "老版 agent 需要公网下载基址：请配置 public_url 或确认 agent 上报的 server_url 可达"
		}
	}
	// 连续同因失败：这台机器已经在同一个坑里摔了好几次，再自动推一次只会得到第六份
	// 一模一样的日志。放在 pending_job / cooldown 这类会自愈的理由**之前**，理由和
	// no_artifact 那几条同理——不修就永远不会好，必须让它出现在屏幕上。
	if blocked, detail := s.agentUpdateFailStreakGate(h.ID); blocked {
		return false, "fail_streak", detail
	}
	// Do not soft-retry while a prior job is still awaiting version ack.
	if busy, detail := s.hostPendingAgentUpdate(h.ID); busy {
		return false, "pending_job", "已有升级任务在进行中（pending/running/pending_verify）：" + detail +
			"；结果见「最近的升级任务」表"
	}
	// Freeze-only for auto path: highRisk=false so default remote gate does not
	// require an approved change outside freeze windows (manual push stays high-risk).
	if ok, why := s.remoteGateCheck(h.ID, "auto-update", false, false); !ok {
		return false, "remote_gate", fmt.Sprintf("变更管控拦截：%s", why)
	}
	// Soft-retry: if still behind after softRetrySec, re-queue (Windows helper
	// historically died with the service Job before swap completed).
	if ok, waitSec := s.agentUpdates.tryMarkInFlightOrSoftRetry(h.ID, true); !ok {
		return false, "cooldown", fmt.Sprintf(
			"上一次升级动作还在生效期内：还要 %s 才会重试（版本仍落后的主机走 %ds 软重试窗，"+
				"升级过程中这个窗口会被持续续期）", (time.Duration(waitSec) * time.Second).String(), agentUpdateSoftRetrySec)
	}
	return true, "", base
}

// startAgentAutoUpdateScanner periodically sweeps online, version-behind hosts
// and feeds them through the same auto-update gate as report-time triggers.
// This covers hosts whose reports arrived while the maintenance window was
// closed, and retries hosts whose earlier enqueue silently failed.
func (s *Server) startAgentAutoUpdateScanner(interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for range t.C {
		s.runAgentAutoUpdateScan()
	}
}

func (s *Server) runAgentAutoUpdateScan() {
	if s == nil || s.store == nil || s.agentUpdates == nil || s.cfg == nil {
		return
	}
	s.agentUpdates.mu.Lock()
	s.agentUpdates.lastScanAt = time.Now().Unix()
	s.agentUpdates.mu.Unlock()
	cfg := s.cfg.Get()
	if !cfg.AgentAutoUpdate {
		return // 总开关关闭时不扫描（状态接口仍能反映开关情况）
	}
	offlineSec := int64(s.cfg.Thresholds().OfflineAfter.Seconds())
	now := time.Now().Unix()
	checked := 0
	for _, h := range s.store.ListHosts() {
		if h == nil {
			continue
		}
		// 只扫在线主机：离线主机无法执行升级命令，徒增错误日志。但「静默跳过」在这里是有
		// 代价的——跳过原因是**上一轮**留下的，主机一旦离线就再没人覆盖它，屏幕上会永远
		// 冻在那句旧理由上（最典型的就是换版后再没回来的 Windows 机器：写着「已有升级任务
		// 在进行中」，而那个 job 早就收摊了）。所以对**确实落后**的离线主机记一条真话；
		// 已经是目标版本的离线机器不记，免得把跳过表灌满噪音。
		if h.LastSeen <= 0 || now-h.LastSeen > offlineSec {
			if agentVersionBehind(h.AgentVersion, appVersion) {
				detail := "主机离线，无法下发升级命令"
				if h.LastSeen > 0 {
					detail += fmt.Sprintf("（最后上报于 %s 前）", (time.Duration(now-h.LastSeen) * time.Second).String())
				} else {
					detail += "（从未上报过）"
				}
				s.agentUpdates.recordSkip(h.ID, "offline", detail)
			}
			continue
		}
		checked++
		// 与上报触发共用同一闸门链；未入队原因由 maybeAutoUpdateHost 记录。
		s.maybeAutoUpdateHost(h.ID)
	}
	if checked > 0 {
		slog.Debug("Agent 自动升级扫描完成", "online_checked", checked)
	}
}

// handleAgentAutoUpdateStatusGet exposes policy + scanner heartbeat + per-host
// skip reasons so the UI can explain why a host has not been upgraded.
func (s *Server) handleAgentAutoUpdateStatusGet(w http.ResponseWriter, r *http.Request) {
	if s.agentUpdates == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent update manager unavailable"})
		return
	}
	cfg := s.cfg.Get()
	s.agentUpdates.mu.Lock()
	lastScan := s.agentUpdates.lastScanAt
	s.agentUpdates.mu.Unlock()
	skips := s.agentUpdates.skipSnapshot(s)
	streaks := s.agentUpdates.failStreakSnapshot(s)
	if can := s.agentUpdateHostFilter(r); can != nil {
		vs := skips[:0]
		for _, v := range skips {
			if can(v.HostID) {
				vs = append(vs, v)
			}
		}
		skips = vs
		fs := streaks[:0]
		for _, v := range streaks {
			if can(v.HostID) {
				fs = append(fs, v)
			}
		}
		streaks = fs
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agent_auto_update":        cfg.AgentAutoUpdate,
		"agent_auto_update_window": cfg.AgentAutoUpdateWindow,
		"target_version":           appVersion,
		"comparable":               isComparableAgentVer(appVersion),
		"last_scan_at":             lastScan,
		"skips":                    skips,
		"fail_streaks":             streaks,
	})
}

// agentAutoUpdateWindowRe is the only accepted window shape after normalisation.
var agentAutoUpdateWindowRe = regexp.MustCompile(`^(\d{1,2}):(\d{2})-(\d{1,2}):(\d{2})$`)

// agentAutoUpdateWindowNormalizer folds the punctuation CJK input methods and
// common habits produce into the canonical ASCII form. Built once: the gate runs
// after every agent report.
var agentAutoUpdateWindowNormalizer = strings.NewReplacer(
	"：", ":", "－", "-", "～", "-", "~", "-", "–", "-", "—", "-", "至", "-",
	" ", "", "\t", "", "　", "",
)

// normalizeAgentAutoUpdateWindow canonicalises a maintenance window to
// "HH:MM-HH:MM". Full-width punctuation from CJK input methods (：－～) and the
// common "~"/en-dash separators are accepted; whitespace is ignored. ok=false
// means the window cannot be understood. Empty input is valid (= any time).
func normalizeAgentAutoUpdateWindow(window string) (string, bool) {
	w := strings.TrimSpace(window)
	if w == "" {
		return "", true
	}
	w = agentAutoUpdateWindowNormalizer.Replace(w)
	m := agentAutoUpdateWindowRe.FindStringSubmatch(w)
	if m == nil {
		return "", false
	}
	var v [4]int
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return "", false
		}
		v[i] = n
	}
	if v[0] > 23 || v[1] > 59 || v[2] > 23 || v[3] > 59 {
		return "", false
	}
	return fmt.Sprintf("%02d:%02d-%02d:%02d", v[0], v[1], v[2], v[3]), true
}

// agentAutoUpdateWindowOpen parses "HH:MM-HH:MM" local time; empty = always open.
//
// 解析不了的窗口按**关闭**处理（fail-safe）：自动升级会重启 Agent、停 Windows 服务，
// 「看不懂就当全天开放」等于把一次笔误变成业务高峰期的全机队重启。decideAutoUpdate
// 会为这种情况单独记一条 window_invalid，让人知道要去改。
func agentAutoUpdateWindowOpen(window string) bool {
	norm, ok := normalizeAgentAutoUpdateWindow(window)
	if !ok {
		return false
	}
	if norm == "" {
		return true
	}
	m := agentAutoUpdateWindowRe.FindStringSubmatch(norm)
	if m == nil {
		return false
	}
	at := func(h, mm string) int {
		hi, _ := strconv.Atoi(h)
		mi, _ := strconv.Atoi(mm)
		return hi*60 + mi
	}
	start, end := at(m[1], m[2]), at(m[3], m[4])
	now := time.Now()
	cur := now.Hour()*60 + now.Minute()
	if start <= end {
		return cur >= start && cur <= end
	}
	return cur >= start || cur <= end
}
