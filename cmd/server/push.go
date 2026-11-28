package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// pushClient represents a connected browser WebSocket client receiving push updates.
type pushClient struct {
	ws            *wsConn
	done          chan struct{}
	closed        bool
	lastRosterSig string // last pushed host-id roster; empty until first hosts_changed
}

// pushHub manages connected WebSocket clients and broadcasts data to them.
type pushHub struct {
	mu      sync.Mutex
	clients map[*pushClient]bool
}

func newPushHub() *pushHub {
	return &pushHub{clients: make(map[*pushClient]bool)}
}

const (
	pushInterval = 3 * time.Second
	// pushWriteTimeout bounds one round of frames to a client: a stalled peer (full
	// TCP window, dead NAT mapping) must not pin the handler goroutine forever.
	// Hijacked connections get no server Read/WriteTimeout.
	pushWriteTimeout = 10 * time.Second
)

// handlePushWS upgrades an HTTP request to a WebSocket and streams periodic
// push updates (summary + alerts) to the connected browser. The browser falls
// back to REST polling when this endpoint is unavailable.
//
// Lifecycle: a reader goroutine consumes client frames (the browser sends none
// except pong / close) and unregisters the client on close or any read error;
// a failed or timed-out write ends the loop too. The handler used to exit only
// via c.done, which nothing but its own deferred Unregister ever closed, so every
// closed tab leaked a goroutine, a ticker and a hijacked socket for the life of
// the process.
//
// Scope: every frame is built for the connected account. Admins and unscoped
// accounts share one cached payload; host-scoped accounts get alerts, host totals
// and the roster signature narrowed to their hosts — the same filtering as REST
// /alerts and /summary (the push channel used to send every host's alerts to
// everyone). The session and the account's role / scope are re-checked on every
// tick, so a logout, expiry, deletion or scope change takes effect within one
// interval.
func (s *Server) handlePushWS(w http.ResponseWriter, r *http.Request) {
	// Require authentication (same session cookie as the REST API)
	if _, ok := s.currentUser(r); !ok {
		http.Error(w, Tr(r, "auth.unauthorized"), http.StatusUnauthorized)
		return
	}
	if !s.wsOriginAllowed(w, r) {
		return
	}
	ws, err := wsAccept(w, r)
	if err != nil {
		return
	}
	defer ws.Close()

	c := &pushClient{ws: ws, done: make(chan struct{})}
	s.push.Register(c)
	defer s.push.Unregister(c)

	go func() {
		defer s.push.Unregister(c)
		drainPushClientFrames(ws)
	}()

	if s.pushTick(c, r) != nil {
		return
	}
	ticker := time.NewTicker(pushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if s.pushTick(c, r) != nil {
				return
			}
		case <-c.done:
			return
		}
	}
}

// drainPushClientFrames reads and discards client frames until the peer closes
// or the connection fails. Frames are read one at a time (not via ReadMessage,
// which reassembles continuation frames without a total cap).
func drainPushClientFrames(ws *wsConn) {
	for {
		_, op, payload, err := ws.readFrame()
		if err != nil {
			return
		}
		switch op {
		case wsOpPing:
			_ = ws.writeFrame(wsOpPong, payload)
		case wsOpClose:
			_ = ws.writeFrame(wsOpClose, nil)
			return
		}
	}
}

// pushSessionError ends a push connection whose session is no longer valid.
type pushSessionError struct{}

func (pushSessionError) Error() string { return "push: session no longer valid" }

// pushTick re-validates the caller and sends one round of frames.
func (s *Server) pushTick(c *pushClient, r *http.Request) error {
	u, ok := s.pushSessionUser(r)
	if !ok {
		return pushSessionError{}
	}
	var can func(string) bool
	if u.hostScopeRestricted() && roleRank(u.Role) < roleRank(RoleAdmin) {
		can = memoHostAccess(s.hostAccessFor(u))
	}
	return s.pushPush(c, can)
}

// pushSessionUser resolves the WebSocket's account WITHOUT sliding the session's
// idle window: an open console tab must not keep a session alive by itself.
func (s *Server) pushSessionUser(r *http.Request) (AccountConfig, bool) {
	name := ""
	if s.auth != nil {
		name = s.auth.peekUserForRequest(r)
	}
	if name == "" {
		if v, ok := r.Context().Value(ctxKeyProxyUser{}).(string); ok {
			name = v
		}
	}
	if name == "" || s.cfg == nil {
		return AccountConfig{}, false
	}
	return s.cfg.UserByName(name)
}

// peekUserForRequest is userForRequest without touching the session's lastSeen.
func (a *Auth) peekUserForRequest(r *http.Request) string {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	sess, ok := a.liveSessionLocked(sessionKey(c.Value), time.Now(), false)
	if !ok {
		return ""
	}
	return sess.user
}

// pushSnapshot 是一轮推送的共享产物：不受主机范围限制的账号直接复用其中的 JSON 字节；
// 受限账号按自己的范围从原始数据（主机名册、两套告警）现裁一份。
//
// 它在所有 WebSocket 客户端之间**共享**。原来 pushPush 对每个连接各算一遍：
// ListHosts（复制全部主机）+ Evaluate（遍历全部主机）+ 四个附加评估器 + 名册签名排序，
// 每 3 秒一次——10 个打开的控制台就是十倍的工作量，5000 台时每个控制台每 3 秒都要
// 让服务端复制 5000 台主机再评估一遍。现在同一秒内的所有客户端拿同一份快照。
type pushSnapshot struct {
	at    time.Time
	owner *Server // the cache is package-level; never serve another Server's data

	// Unrestricted payload (admins / unscoped accounts).
	totalHosts  int
	onlineHosts int
	summaryJSON []byte
	alertsJSON  []byte
	rosterSig   string

	// Raw inputs for host-scoped payloads.
	hosts         []pushHostRow
	summaryAlerts []Alert // the population /summary counts
	listAlerts    []Alert // the /alerts list (collectAlertsWith, unrestricted)
	summaryBase   map[string]any
}

type pushHostRow struct {
	id     string
	online bool
}

// 状态是包级变量而不是 Server 字段：往 handlers.go 的 Server 结构体加字段会打断
// 开源镜像仓的发版构建（见 CLAUDE.md）。
var (
	pushSnapMu   sync.Mutex
	pushSnapLast *pushSnapshot
)

// pushSnapshotTTL 略小于推送周期（3 s），让同一轮 tick 上的客户端复用一份快照，
// 同时保证任何客户端拿到的数据都不超过一个周期的陈旧度。
const pushSnapshotTTL = 2 * time.Second

func (s *Server) currentPushSnapshot() *pushSnapshot {
	pushSnapMu.Lock()
	defer pushSnapMu.Unlock()
	if pushSnapLast != nil && pushSnapLast.owner == s && time.Since(pushSnapLast.at) < pushSnapshotTTL {
		return pushSnapLast
	}
	snap := s.buildPushSnapshot()
	pushSnapLast = snap
	return snap
}

func (s *Server) buildPushSnapshot() *pushSnapshot {
	hosts := s.store.ListHosts()
	now := time.Now().Unix()
	th := s.cfg.Thresholds()
	offlineSec := int64(th.OfflineAfter.Seconds())

	snap := &pushSnapshot{at: time.Now(), owner: s, hosts: make([]pushHostRow, 0, len(hosts))}
	ids := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if h == nil {
			continue
		}
		on := now-h.LastSeen <= offlineSec
		if on {
			snap.onlineHosts++
		}
		snap.hosts = append(snap.hosts, pushHostRow{id: h.ID, online: on})
		if h.ID != "" {
			ids = append(ids, h.ID)
		}
	}
	snap.totalHosts = len(snap.hosts)
	snap.rosterSig = hostRosterSigIDs(ids)

	// Same populations as the REST endpoints (see summaryAlertSet / collectAlertsWith).
	snap.summaryAlerts = s.summaryAlertSet(hosts, th)
	snap.listAlerts = s.collectAlertsFrom(hosts, nil, false)

	events := s.store.EventCount()
	if events > eventsPerAPI {
		events = eventsPerAPI // REST /summary reports len(RecentEvents()), capped
	}
	snap.summaryBase = map[string]any{
		"plugin_events":    events,
		"server_time_unix": now,
		"version":          appVersion,
		"terminal_enabled": s.cfg.TerminalEnabled(),
		"desktop_enabled":  s.cfg.TerminalEnabled(),
	}
	crit, warn := countAlertLevels(snap.summaryAlerts)
	snap.summaryJSON = snap.summaryFrame(snap.totalHosts, snap.onlineHosts, crit, warn)
	snap.alertsJSON, _ = json.Marshal(map[string]any{"type": "alerts", "data": snap.listAlerts})
	return snap
}

// summaryFrame renders a "summary" frame with the given host / alert counts.
func (snap *pushSnapshot) summaryFrame(total, online, crit, warn int) []byte {
	data := make(map[string]any, len(snap.summaryBase)+5)
	for k, v := range snap.summaryBase {
		data[k] = v
	}
	data["total_hosts"] = total
	data["online_hosts"] = online
	data["offline_hosts"] = total - online
	data["critical_alerts"] = crit
	data["warning_alerts"] = warn
	b, _ := json.Marshal(map[string]any{"type": "summary", "data": data})
	return b
}

// pushFrames is one client's payload for one tick.
type pushFrames struct {
	summary, alerts []byte
	total, online   int
	rosterSig       string
}

// framesFor narrows the snapshot to a host predicate (nil = unrestricted).
func (snap *pushSnapshot) framesFor(can func(string) bool) pushFrames {
	if can == nil {
		return pushFrames{summary: snap.summaryJSON, alerts: snap.alertsJSON,
			total: snap.totalHosts, online: snap.onlineHosts, rosterSig: snap.rosterSig}
	}
	var f pushFrames
	ids := make([]string, 0, len(snap.hosts))
	for _, h := range snap.hosts {
		if !can(h.id) {
			continue
		}
		f.total++
		if h.online {
			f.online++
		}
		if h.id != "" {
			ids = append(ids, h.id)
		}
	}
	f.rosterSig = hostRosterSigIDs(ids)
	crit, warn := countAlertLevels(filterAlertsByHost(snap.summaryAlerts, can))
	f.summary = snap.summaryFrame(f.total, f.online, crit, warn)
	list := filterAlertsByHost(snap.listAlerts, can)
	if list == nil {
		list = []Alert{}
	}
	f.alerts, _ = json.Marshal(map[string]any{"type": "alerts", "data": list})
	return f
}

// pushPush sends the current summary + alerts to a single client, narrowed to can
// (nil = unrestricted). A write error (or timeout) is returned so the caller drops
// the connection.
func (s *Server) pushPush(c *pushClient, can func(string) bool) error {
	f := s.currentPushSnapshot().framesFor(can)
	if c.ws.conn != nil {
		_ = c.ws.conn.SetWriteDeadline(time.Now().Add(pushWriteTimeout))
	}
	if len(f.summary) > 0 {
		if err := c.ws.WriteText(f.summary); err != nil {
			return err
		}
	}
	if len(f.alerts) > 0 {
		if err := c.ws.WriteText(f.alerts); err != nil {
			return err
		}
	}
	// Notify browsers when the host roster changes so host/type trees refresh
	// without waiting for the manual tree refresh button or the next REST poll.
	sig := f.rosterSig
	if c.lastRosterSig == "" {
		c.lastRosterSig = sig // seed; avoid a redundant fetch right after connect
	} else if sig != c.lastRosterSig {
		c.lastRosterSig = sig
		chg := map[string]any{
			"type": "hosts_changed",
			"data": map[string]any{
				"total_hosts":  f.total,
				"online_hosts": f.online,
				"sig":          sig,
			},
		}
		if data, err := json.Marshal(chg); err == nil {
			if err := c.ws.WriteText(data); err != nil {
				return err
			}
		}
	}
	return nil
}

// hostRosterSig is a stable fingerprint of enrolled host IDs (join/leave only).
func hostRosterSig(hosts []*Host) string {
	ids := make([]string, 0, len(hosts))
	for _, h := range hosts {
		if h != nil && h.ID != "" {
			ids = append(ids, h.ID)
		}
	}
	return hostRosterSigIDs(ids)
}

// hostRosterSigIDs fingerprints a set of host IDs (order-independent; "" for an
// empty set). It is a digest, not the joined list: the "sig" field used to carry
// every host ID in the fleet to every console on each roster change.
func hostRosterSigIDs(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, ",")))
	return hex.EncodeToString(sum[:12])
}

// Register adds a client to the hub.
func (h *pushHub) Register(c *pushClient) {
	h.mu.Lock()
	h.clients[c] = true
	h.mu.Unlock()
}

// Unregister removes a client from the hub and signals the handler to exit.
func (h *pushHub) Unregister(c *pushClient) {
	h.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.done)
	}
	delete(h.clients, c)
	h.mu.Unlock()
}

// BroadcastCount returns the number of connected push clients (for monitoring).
func (h *pushHub) BroadcastCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}
