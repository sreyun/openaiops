package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// newForwardTestServer builds a Server with a forward manager, two registered
// hosts and a scoped operator limited to host-a. It returns the server and
// session tokens for admin and the scoped operator.
func newForwardTestServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), forward: newForwardManager(cfg)}
	for _, h := range []struct{ id, name, fp string }{
		{"host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"host-b", "beta", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	} {
		_ = store.RegisterHost(h.id, h.name, h.fp)
		_, _ = store.UpsertAuthenticated(shared.Report{HostID: h.id, Hostname: h.name, Fingerprint: h.fp}, h.fp)
	}
	salt := genToken()[:16]
	cfg.cfg.Users = append(cfg.cfg.Users, AccountConfig{
		Username: "scoped", DisplayName: "Scoped", Role: RoleOperator,
		Salt: salt, Hash: hashPassword("Passw0rd!", salt),
		AllowedHostIDs: []string{"host-a"},
	})
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	return s, s.auth.issueSession("admin"), s.auth.issueSession("scoped")
}

func forwardCall(t *testing.T, tok, method, body string, pathVals map[string]string, h func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/forward/x", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	h(rr, req)
	return rr
}

// injectLegacyRule puts a rule straight into the manager the way restoreRules
// leaves a refused legacy rule: non-loopback, no whitelist, disabled, unbound.
func injectLegacyRule(s *Server, id, gid string) *forwardRule {
	r := &forwardRule{
		id: id, hostID: "host-a", hostname: "alpha", targetPort: 3306,
		localPort: 0, listenAddr: "0.0.0.0:0", protocol: "tcp", groupID: gid,
		enabled: false, createdAt: time.Now().Unix(),
	}
	r.setWhitelist(false, nil)
	s.forward.mu.Lock()
	s.forward.rules[id] = r
	s.forward.mu.Unlock()
	return r
}

// 整组启用曾绕过白名单闸门：restoreRules 拒绝恢复、单条启停也拒绝的 0.0.0.0 无白名单
// 规则，经整组启用就会被绑定成一条无鉴权的裸隧道。
func TestForwardGroupToggleEnforcesWhitelistGate(t *testing.T) {
	s, admin, _ := newForwardTestServer(t)
	legacy := injectLegacyRule(s, "legacy01", "grp-legacy")
	t.Cleanup(func() { s.forward.removeRule(legacy.id) })

	rr := forwardCall(t, admin, http.MethodPut, `{"enabled":true}`, map[string]string{"gid": "grp-legacy"}, s.handleForwardGroupToggle)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400 when every rule is refused, got %d body=%s", rr.Code, rr.Body.String())
	}
	if s.forward.ruleBound(legacy) {
		t.Fatal("a non-loopback rule without whitelist was bound by the group toggle")
	}
	s.forward.mu.Lock()
	enabled := legacy.enabled
	s.forward.mu.Unlock()
	if enabled {
		t.Fatal("refused rule must be rolled back to disabled")
	}

	// 单条启停走同一个闸门。
	rr = forwardCall(t, admin, http.MethodPut, `{"enabled":true}`, map[string]string{"id": legacy.id}, s.handleForwardToggle)
	if rr.Code != http.StatusBadRequest || s.forward.ruleBound(legacy) {
		t.Fatalf("single toggle must refuse too: code=%d bound=%v", rr.Code, s.forward.ruleBound(legacy))
	}
}

// HTTP 转发的启停 / 复制此前没有主机范围校验（删除、编辑有）。
func TestHTTPProxyToggleCopyRespectHostScope(t *testing.T) {
	s, _, scoped := newForwardTestServer(t)
	if err := s.cfg.AddHTTPProxy(HTTPProxyConfig{ID: "hpB", HostID: "host-b", Hostname: "beta", TargetPort: 8080, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.AddHTTPProxy(HTTPProxyConfig{ID: "hpA", HostID: "host-a", Hostname: "alpha", TargetPort: 8081, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if rr := forwardCall(t, scoped, http.MethodPut, `{"enabled":true}`, map[string]string{"id": "hpB"}, s.handleHTTPProxyToggle); rr.Code != http.StatusForbidden {
		t.Fatalf("toggle foreign proxy: want 403, got %d", rr.Code)
	}
	for _, p := range s.cfg.ListHTTPProxies() {
		if p.ID == "hpB" && p.Enabled {
			t.Fatal("foreign proxy was re-enabled")
		}
	}
	n := len(s.cfg.ListHTTPProxies())
	rr := forwardCall(t, scoped, http.MethodPost, ``, map[string]string{"id": "hpB"}, s.handleHTTPProxyCopy)
	if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "beta") {
		t.Fatalf("copy foreign proxy: want 403 without its details, got %d %s", rr.Code, rr.Body.String())
	}
	if len(s.cfg.ListHTTPProxies()) != n {
		t.Fatal("foreign proxy was copied")
	}
	// 自己范围内的照常可用。
	if rr := forwardCall(t, scoped, http.MethodPut, `{"enabled":true}`, map[string]string{"id": "hpA"}, s.handleHTTPProxyToggle); rr.Code != http.StatusOK {
		t.Fatalf("toggle own proxy: want 200, got %d", rr.Code)
	}
	if rr := forwardCall(t, scoped, http.MethodPost, ``, map[string]string{"id": "hpA"}, s.handleHTTPProxyCopy); rr.Code != http.StatusOK {
		t.Fatalf("copy own proxy: want 200, got %d", rr.Code)
	}
}

// 待接单队列：会话结束要从队列里清掉，Agent 取单时跳过已结束的会话；
// Agent 明显没在轮询时 notifyAgent 返回 false（让 agentOfflineReason 生效）。
func TestForwardPendingQueueLifecycle(t *testing.T) {
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := newForwardManager(cfg)
	s1, _ := m.createSession("", "h1", "host", 80, "http", "op")
	s2, _ := m.createSession("", "h1", "host", 80, "http", "op")
	if !m.notifyAgent("h1", forwardWaitInfo{sessionID: s1.id}) || !m.notifyAgent("h1", forwardWaitInfo{sessionID: s2.id}) {
		t.Fatal("within the startup grace window sessions must queue")
	}
	m.removeSession(s1.id)
	m.mu.Lock()
	q := append([]forwardWaitInfo(nil), m.pendingSessions["h1"]...)
	m.mu.Unlock()
	if len(q) != 1 || q[0].sessionID != s2.id {
		t.Fatalf("ended session must be purged from the pending queue, got %+v", q)
	}
	// 队列里残留一个已不存在的会话（例如直接从 sessions 删除）：取单时跳过。
	m.mu.Lock()
	m.pendingSessions["h1"] = append([]forwardWaitInfo{{sessionID: "gone"}}, m.pendingSessions["h1"]...)
	m.mu.Unlock()
	if info, ok := m.takePending("h1"); !ok || info.sessionID != s2.id {
		t.Fatalf("takePending must skip dead entries, got %+v ok=%v", info, ok)
	}
	if _, ok := m.takePending("h1"); ok {
		t.Fatal("queue should now be empty")
	}

	// 队列有上限。
	for i := 0; i < forwardPendingCap+20; i++ {
		m.notifyAgent("h2", forwardWaitInfo{sessionID: "x"})
	}
	m.mu.Lock()
	n := len(m.pendingSessions["h2"])
	m.mu.Unlock()
	if n > forwardPendingCap {
		t.Fatalf("pending queue exceeded cap: %d", n)
	}

	// Agent 很久没轮询：立即失败，不入队。
	m.mu.Lock()
	m.startedAt = time.Now().Add(-2 * forwardAgentPollStale)
	m.lastWaitAt["h3"] = time.Now().Add(-2 * forwardAgentPollStale)
	m.mu.Unlock()
	if m.notifyAgent("h3", forwardWaitInfo{sessionID: "y"}) {
		t.Fatal("notifyAgent must report a non-polling agent")
	}
	if m.notifyAgent("h4", forwardWaitInfo{sessionID: "z"}) {
		t.Fatal("a host that never polled (past the startup grace) is not polling")
	}
	m.mu.Lock()
	_, queued := m.pendingSessions["h3"]
	m.mu.Unlock()
	if queued {
		t.Fatal("must not queue for a non-polling agent")
	}
	// 刚轮询过：入队。
	ch := m.registerWaiter("h3")
	m.unregisterWaiter("h3", ch)
	if !m.notifyAgent("h3", forwardWaitInfo{sessionID: "y"}) {
		t.Fatal("recently polling agent must get the session queued")
	}
}

// 编辑先校验后落地：白名单非法时返回 400，规则的端口与监听都不能被动过。
func TestForwardEditValidatesBeforeApplying(t *testing.T) {
	s, admin, _ := newForwardTestServer(t)
	rule, err := s.forward.createRule("host-a", "alpha", 3306, 0, "127.0.0.1", "tcp", "", "op", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	go s.serveRule(rule)
	t.Cleanup(func() { s.forward.removeRule(rule.id) })
	oldPort := rule.localPort
	body := `{"target_port":3306,"local_port":` + itoa(oldPort+1) + `,"whitelist_enabled":true,"whitelist":["not-an-ip"]}`
	rr := forwardCall(t, admin, http.MethodPut, body, map[string]string{"id": rule.id}, s.handleForwardEdit)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for an invalid whitelist, got %d %s", rr.Code, rr.Body.String())
	}
	s.forward.mu.Lock()
	gotPort, bound := rule.localPort, rule.listener != nil
	s.forward.mu.Unlock()
	if gotPort != oldPort || !bound {
		t.Fatalf("rejected edit changed the rule: port %d→%d, bound=%v", oldPort, gotPort, bound)
	}
	for _, pr := range s.cfg.ListForwardRules() {
		if pr.ID == rule.id && pr.LocalPort != oldPort {
			t.Fatalf("rejected edit was persisted: %+v", pr)
		}
	}
}

// 整组编辑：跳板目标必须保留；有任何一条无法重建时整组不动（以前先删光再重建，
// 失败的规则直接消失）。
func TestForwardGroupEditPreservesAndValidates(t *testing.T) {
	s, admin, _ := newForwardTestServer(t)
	for _, p := range []int{3306, 3307} {
		r, err := s.forward.createRule("host-a", "alpha", p, 0, "127.0.0.1", "tcp", "grpRT", "op", "10.0.0.5:3306", false, nil)
		if err != nil {
			t.Fatal(err)
		}
		go s.serveRule(r)
	}
	t.Cleanup(func() {
		for _, id := range s.forward.groupRuleIDs("grpRT") {
			s.forward.removeRule(id)
		}
	})
	// 先停用整组，编辑后应保持停用。
	if rr := forwardCall(t, admin, http.MethodPut, `{"enabled":false}`, map[string]string{"gid": "grpRT"}, s.handleForwardGroupToggle); rr.Code != http.StatusOK {
		t.Fatalf("group disable: %d %s", rr.Code, rr.Body.String())
	}
	rr := forwardCall(t, admin, http.MethodPut, `{"target_port":13306}`, map[string]string{"gid": "grpRT"}, s.handleForwardGroupEdit)
	if rr.Code != http.StatusOK {
		t.Fatalf("group edit: %d %s", rr.Code, rr.Body.String())
	}
	got := s.forward.groupRuleIDs("grpRT")
	if len(got) != 2 {
		t.Fatalf("group should still have 2 rules, got %d", len(got))
	}
	for _, id := range got {
		r := s.forward.getRule(id)
		s.forward.mu.Lock()
		rt, en, tp := r.remoteTarget, r.enabled, r.targetPort
		s.forward.mu.Unlock()
		if rt != "10.0.0.5:3306" {
			t.Fatalf("group edit dropped remote_target: %q", rt)
		}
		if en || s.forward.ruleBound(r) {
			t.Fatalf("disabled group must stay disabled after edit (enabled=%v)", en)
		}
		if tp != 13306 && tp != 13307 {
			t.Fatalf("target port not shifted: %d", tp)
		}
	}

	// 预检失败（含一条非本机无白名单的遗留规则）：400，组内规则一条不少。
	legacy := injectLegacyRule(s, "legacy02", "grpLegacy")
	t.Cleanup(func() { s.forward.removeRule(legacy.id) })
	s.cfg.mu.Lock()
	s.cfg.cfg.ForwardListen = "0.0.0.0"
	s.cfg.mu.Unlock()
	rr = forwardCall(t, admin, http.MethodPut, `{"target_port":4406}`, map[string]string{"gid": "grpLegacy"}, s.handleForwardGroupEdit)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400 when a rule cannot be recreated, got %d %s", rr.Code, rr.Body.String())
	}
	if s.forward.getRule(legacy.id) == nil {
		t.Fatal("group edit deleted a rule it could not recreate")
	}
	// 端口平移越界同样整组拒绝。
	s.cfg.mu.Lock()
	s.cfg.cfg.ForwardListen = ""
	s.cfg.mu.Unlock()
	rr = forwardCall(t, admin, http.MethodPut, `{"target_port":65535}`, map[string]string{"gid": "grpRT"}, s.handleForwardGroupEdit)
	if rr.Code != http.StatusBadRequest || len(s.forward.groupRuleIDs("grpRT")) != 2 {
		t.Fatalf("out-of-range shift must be refused without touching the group: %d, %d rules", rr.Code, len(s.forward.groupRuleIDs("grpRT")))
	}
}

// 启停 / 编辑的配置保存（可能是一次 PG 全量写）不能在持有 forwardManager.mu 时进行，
// 否则慢存储会卡住所有转发（新连接 createSession、Agent rx/tx 查会话）。
func TestForwardToggleSavesOutsideManagerLock(t *testing.T) {
	s, _, _ := newForwardTestServer(t)
	rule, err := s.forward.createRule("host-a", "alpha", 3306, 0, "127.0.0.1", "tcp", "", "op", "", false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.forward.removeRule(rule.id) })

	s.cfg.mu.Lock() // 模拟一次很慢的配置保存
	toggled := make(chan struct{})
	go func() {
		_, _ = s.forward.toggleRule(rule.id, false)
		close(toggled)
	}()
	time.Sleep(100 * time.Millisecond)
	listed := make(chan struct{})
	go func() {
		_ = s.forward.listRules()
		close(listed)
	}()
	select {
	case <-listed:
	case <-time.After(3 * time.Second):
		s.cfg.mu.Unlock()
		t.Fatal("forwardManager.mu is held while the config is being saved")
	}
	s.cfg.mu.Unlock()
	select {
	case <-toggled:
	case <-time.After(5 * time.Second):
		t.Fatal("toggle did not finish after the save unblocked")
	}
	for _, pr := range s.cfg.ListForwardRules() {
		if pr.ID == rule.id && pr.Enabled {
			t.Fatal("toggle was not persisted")
		}
	}
}
