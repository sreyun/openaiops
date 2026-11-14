package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"aiops-monitor/shared"
)

// ---- helpers ----

func s14aAddUser(t *testing.T, cfg *ConfigStore, name, role string, hosts ...string) {
	t.Helper()
	salt := genToken()[:16]
	cfg.mu.Lock()
	cfg.cfg.Users = append(cfg.cfg.Users, AccountConfig{
		Username: name, DisplayName: name, Role: role,
		Salt: salt, Hash: hashPassword("Passw0rd!", salt),
		AllowedHostIDs: hosts,
	})
	cfg.mu.Unlock()
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
}

// s14aServer builds a full Server (NewServer, no background runners) with two
// registered hosts and four accounts: viewer / op (unscoped) and scopedview /
// scopedop (limited to host-a).
func s14aServer(t *testing.T) *Server {
	t.Helper()
	s := cicdTestServer(t)
	_ = s.store.RegisterHost("host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	_ = s.store.RegisterHost("host-b", "beta", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	s14aAddUser(t, s.cfg, "viewer", RoleViewer)
	s14aAddUser(t, s.cfg, "op", RoleOperator)
	s14aAddUser(t, s.cfg, "scopedview", RoleViewer, "host-a")
	s14aAddUser(t, s.cfg, "scopedop", RoleOperator, "host-a")
	return s
}

func s14aDo(t *testing.T, s *Server, user string, h http.HandlerFunc, method, target, body string, pv map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: s.auth.issueSession(user)})
	}
	for k, v := range pv {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	h(rr, req)
	return rr
}

// fakeVM records every query sent to it and answers with an empty result.
func s14aFakeVM(t *testing.T) (*httptest.Server, func() []url.Values) {
	t.Helper()
	var mu sync.Mutex
	var got []url.Values
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.URL.Query())
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/api/v1/export") {
			return // empty JSON-lines body
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "matrix", "result": []any{}},
		})
	}))
	t.Cleanup(vm.Close)
	return vm, func() []url.Values {
		mu.Lock()
		defer mu.Unlock()
		return append([]url.Values(nil), got...)
	}
}

// ---- r1-1: PromQL injection in /hardware/history ----

func TestS14aHardwareHistoryTargetCannotEscapeSelector(t *testing.T) {
	vm, queries := s14aFakeVM(t)
	cfg := newTestConfigStore(t)
	cfg.mu.Lock()
	cfg.cfg.VM = VMConfig{Enabled: true, URL: vm.URL}
	cfg.mu.Unlock()
	store := NewStore()
	_ = store.RegisterHost("host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), vm: newVMWriter(cfg)}
	s14aAddUser(t, cfg, "scoped", RoleViewer, "host-a")

	evil := `x"} or {__name__=~".+"`
	rr := s14aDo(t, s, "scoped", s.handleHardwareHistory, http.MethodGet,
		"/api/v1/hardware/history?host=host-a&metric=temperature&target="+url.QueryEscape(evil), "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	qs := queries()
	if len(qs) != 1 {
		t.Fatalf("want 1 VM query, got %d", len(qs))
	}
	want := `aiops_hardware_temperature{host="host-a", target="x\"} or {__name__=~\".+\""}`
	if got := qs[0].Get("query"); got != want {
		t.Fatalf("target 未转义，可闭合选择器读走全部序列：\n got  %s\n want %s", got, want)
	}
}

// ---- r1-2: probe credentials masked for viewers ----

func TestS14aProbeSecretsMaskedForViewer(t *testing.T) {
	s := s14aServer(t)
	cfg := s.cfg
	if _, err := cfg.UpsertAPISystem(APISystem{
		Name: "pay", IntervalSec: 60, Enabled: false,
		CommonHeaders: map[string]string{"Authorization": "Bearer sys-secret-token-123"},
		CommonBody:    `{"appSecret":"common-body-secret-xyz"}`,
		Endpoints: []APIEndpoint{{Name: "ep", URL: "http://127.0.0.1:1/x", Enabled: true,
			Headers: map[string]string{"X-Api-Key": "ep-secret-key-456"}, Body: `{"sign":"ep-body-secret-789"}`}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.UpsertAPITransaction(APITransaction{
		Name: "login", IntervalSec: 60, Vars: map[string]string{"static_key": "txn-var-secret-000"},
		Steps: []APIStep{{Name: "s1", URL: "http://127.0.0.1:1/l",
			Headers: map[string]string{"Authorization": "Bearer txn-step-secret-111"}, Body: `{"pwd":"txn-body-secret-222"}`}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.UpsertScrapeTarget(ScrapeTarget{Name: "exp", URL: "http://127.0.0.1:1/metrics",
		Headers: map[string]string{"Authorization": "Bearer scrape-secret-333"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.UpsertCheck(CustomCheck{Name: "adv", Type: "http", Target: "http://127.0.0.1:1/", Advanced: true,
		Headers: map[string]string{"X-Token": "check-secret-444"}, Body: `{"k":"check-body-secret-555"}`}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		h       http.HandlerFunc
		path    string
		secrets []string
	}{
		{"apimon", s.handleAPIMonOverview, "/api/v1/apimon/systems",
			[]string{"sys-secret-token-123", "common-body-secret-xyz", "ep-secret-key-456", "ep-body-secret-789"}},
		{"txn", s.handleAPITxnOverview, "/api/v1/apimon/transactions",
			[]string{"txn-var-secret-000", "txn-step-secret-111", "txn-body-secret-222"}},
		{"scrape", s.handleScrapeTargets, "/api/v1/scrape-targets", []string{"scrape-secret-333"}},
		{"checks", s.handleGetChecks, "/api/v1/checks", []string{"check-secret-444", "check-body-secret-555"}},
	}
	for _, c := range cases {
		rr := s14aDo(t, s, "viewer", c.h, http.MethodGet, c.path, "", nil)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s viewer status %d", c.name, rr.Code)
		}
		for _, sec := range c.secrets {
			if strings.Contains(rr.Body.String(), sec) {
				t.Errorf("%s: viewer 读到了明文凭据 %q", c.name, sec)
			}
		}
		rr = s14aDo(t, s, "op", c.h, http.MethodGet, c.path, "", nil)
		for _, sec := range c.secrets {
			if !strings.Contains(rr.Body.String(), sec) {
				t.Errorf("%s: operator 应能看到明文 %q 供编辑回填", c.name, sec)
			}
		}
	}
	b, _ := json.Marshal(s.sanitizedConfig())
	for _, c := range cases {
		for _, sec := range c.secrets {
			if strings.Contains(string(b), sec) {
				t.Errorf("GET /config 泄露了 %q", sec)
			}
		}
	}
	// 打码只作用于副本，实时配置（探测要用）必须完好。
	if got := cfg.APISystems()[0].CommonHeaders["Authorization"]; got != "Bearer sys-secret-token-123" {
		t.Fatalf("sanitizedConfig 污染了实时配置: %q", got)
	}
	if got := cfg.APITransactions()[0].Vars["static_key"]; got != "txn-var-secret-000" {
		t.Fatalf("sanitizedConfig 污染了实时事务变量: %q", got)
	}
}

// 合成事务的变量/步骤头/体与业务系统同口径静态加密，重载后还原。
func TestS14aAPITransactionSecretsEncryptedAtRest(t *testing.T) {
	t.Setenv("AIOPS_SECRET_KEY", "s14a-test-master-key-0123456789abcdef")
	path := t.TempDir() + "/cfg.json"
	cs, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.UpsertAPITransaction(APITransaction{Name: "t", IntervalSec: 60,
		Vars:  map[string]string{"k": "txn-var-plain"},
		Steps: []APIStep{{Name: "s", URL: "http://x/", Headers: map[string]string{"A": "txn-hdr-plain"}, Body: "txn-body-plain"}},
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !secretEncryptionEnabled() {
		t.Skip("secret key not active in this environment")
	}
	for _, p := range []string{"txn-var-plain", "txn-hdr-plain", "txn-body-plain"} {
		if strings.Contains(string(raw), p) {
			t.Errorf("落盘明文 %q", p)
		}
	}
	if got := cs.APITransactions()[0].Vars["k"]; got != "txn-var-plain" {
		t.Fatalf("内存态被加密污染: %q", got)
	}
	cs2, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx := cs2.APITransactions()[0]
	if tx.Vars["k"] != "txn-var-plain" || tx.Steps[0].Headers["A"] != "txn-hdr-plain" || tx.Steps[0].Body != "txn-body-plain" {
		t.Fatalf("重载后未还原: %+v", tx)
	}
}

// ---- r1-3: container exec goes through the terminal gates ----

func TestS14aContainerExecGates(t *testing.T) {
	s := s14aServer(t)
	pv := map[string]string{"hostID": "host-a", "id": "c1"}
	exec := func(cmd string) *httptest.ResponseRecorder {
		b, _ := json.Marshal(map[string]string{"command": cmd})
		return s14aDo(t, s, "op", s.handleContainerExec, http.MethodPost, "/api/v1/containers/host-a/c1/exec", string(b), pv)
	}
	s.cfg.mu.Lock()
	s.cfg.cfg.TerminalDisabled = true
	s.cfg.mu.Unlock()
	if rr := exec("id"); rr.Code != http.StatusForbidden {
		t.Fatalf("终端全局关闭时仍可 exec: %d %s", rr.Code, rr.Body)
	}
	s.cfg.mu.Lock()
	s.cfg.cfg.TerminalDisabled = false
	s.cfg.mu.Unlock()
	// 默认策略要求终端密码：未设置/未验证 → 拒绝（与容器终端一致）
	rr := exec("id")
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "terminal_password_not_set") {
		t.Fatalf("未做终端验证仍可 exec: %d %s", rr.Code, rr.Body)
	}
	f := false
	s.cfg.mu.Lock()
	s.cfg.cfg.RequireTerminalPassword = &f
	s.cfg.mu.Unlock()
	if rr := exec("rm -rf / --no-preserve-root"); rr.Code != http.StatusBadRequest {
		t.Fatalf("危险命令未被拦截: %d %s", rr.Code, rr.Body)
	}
	// 范围外主机照旧 403
	rr = s14aDo(t, s, "scopedop", s.handleContainerExec, http.MethodPost, "/x", `{"command":"id"}`,
		map[string]string{"hostID": "host-b", "id": "c1"})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("范围外主机 exec 未拒绝: %d", rr.Code)
	}
}

// ---- r1-4: endpoint IDs survive an edit ----

func TestS14aAPISystemEndpointIDsStableAcrossEdits(t *testing.T) {
	cfg := newTestConfigStore(t)
	saved, err := cfg.UpsertAPISystem(APISystem{Name: "s", Endpoints: []APIEndpoint{
		{Name: "login", URL: "http://a/login"}, {Name: "order", URL: "http://a/order"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	idLogin, idOrder := saved.Endpoints[0].ID, saved.Endpoints[1].ID
	// 表单不回传 id、顺序变了、order 改了路径、再加一个新接口
	again, err := cfg.UpsertAPISystem(APISystem{ID: saved.ID, Name: "s", IntervalSec: 30, Endpoints: []APIEndpoint{
		{Name: "order", URL: "http://a/v2/order"}, {Name: "login", URL: "http://a/login"}, {Name: "new", URL: "http://a/new"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if again.Endpoints[0].ID != idOrder || again.Endpoints[1].ID != idLogin {
		t.Fatalf("编辑后接口 ID 被重新生成：%s/%s → %s/%s", idOrder, idLogin, again.Endpoints[0].ID, again.Endpoints[1].ID)
	}
	if n := again.Endpoints[2].ID; n == "" || n == idOrder || n == idLogin {
		t.Fatalf("新接口应分配新 ID: %q", n)
	}
	// 不能借别的系统的接口 ID；重复 ID 重新发号
	other, _ := cfg.UpsertAPISystem(APISystem{Name: "other", Endpoints: []APIEndpoint{{Name: "x", URL: "http://b/x"}}})
	third, _ := cfg.UpsertAPISystem(APISystem{ID: saved.ID, Name: "s", Endpoints: []APIEndpoint{
		{ID: other.Endpoints[0].ID, Name: "zzz", URL: "http://a/zzz"},
		{ID: idLogin, Name: "login", URL: "http://a/login"},
		{ID: idLogin, Name: "login-copy", URL: "http://a/login2"},
	}})
	if third.Endpoints[0].ID == other.Endpoints[0].ID {
		t.Fatal("借用了其它系统的接口 ID")
	}
	if third.Endpoints[1].ID != idLogin || third.Endpoints[2].ID == idLogin {
		t.Fatalf("重复 ID 处理不对: %+v", third.Endpoints)
	}
}

// ---- r1-7: process-check host scope on every path + alert HostID ----

func TestS14aProcessCheckHostScope(t *testing.T) {
	s := s14aServer(t)
	pb, err := s.cfg.UpsertCheck(CustomCheck{Name: "pb", Type: "process", Target: "host-b/nginx", IntervalSec: 30, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	rr := s14aDo(t, s, "scopedview", s.handleGetChecks, http.MethodGet, "/api/v1/checks", "", nil)
	if strings.Contains(rr.Body.String(), "host-b/nginx") {
		t.Fatal("受限账号在拨测列表里看到了范围外主机的进程拨测")
	}
	if rr := s14aDo(t, s, "viewer", s.handleGetChecks, http.MethodGet, "/api/v1/checks", "", nil); !strings.Contains(rr.Body.String(), "host-b/nginx") {
		t.Fatal("不受限账号应能看到")
	}
	pv := map[string]string{"id": pb.ID}
	for name, h := range map[string]http.HandlerFunc{
		"delete": s.handleDeleteCheck, "run": s.handleRunCheck, "history": s.handleCheckHistory,
	} {
		if rr := s14aDo(t, s, "scopedop", h, http.MethodPost, "/x", "", pv); rr.Code != http.StatusForbidden {
			t.Errorf("%s 范围外进程拨测未拒绝: %d", name, rr.Code)
		}
	}
	body := `{"id":"` + pb.ID + `","name":"x","type":"process","target":"host-a/sshd"}`
	if rr := s14aDo(t, s, "scopedop", s.handleUpsertCheck, http.MethodPost, "/api/v1/checks", body, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("借 ID 覆盖范围外进程拨测未拒绝: %d %s", rr.Code, rr.Body)
	}
	if got := s.cfg.Checks(); len(got) != 1 || got[0].Target != "host-b/nginx" {
		t.Fatalf("范围外拨测被改动: %+v", got)
	}
	// 进程拨测告警带 HostID，filterAlertsForUser 才能按主机范围过滤
	s.checks.mu.Lock()
	s.checks.down[pb.ID] = true
	s.checks.downSince[pb.ID] = time.Now().Unix()
	s.checks.status[pb.ID] = CheckStatus{OK: false, Message: "nginx not running", CheckedAt: time.Now().Unix()}
	s.checks.mu.Unlock()
	found := false
	for _, a := range s.checks.DownAlerts() {
		if a.Scope == pb.ID {
			found = true
			if a.HostID != "host-b" {
				t.Fatalf("进程拨测告警缺 HostID: %+v", a)
			}
		}
	}
	if !found {
		t.Fatal("没有生成进程拨测告警")
	}
}

// ---- r1-8: API system scope on overwrite / maintenance / run; stale bindings ----

func TestS14aAPISystemScopeOnOverwriteMaintRun(t *testing.T) {
	s := s14aServer(t)
	sysB, _ := s.cfg.UpsertAPISystem(APISystem{Name: "b", HostIDs: []string{"host-b"},
		Endpoints: []APIEndpoint{{Name: "e", URL: "http://127.0.0.1:1/"}}})
	pv := map[string]string{"id": sysB.ID}
	if rr := s14aDo(t, s, "scopedop", s.handleUpsertAPISystem, http.MethodPost, "/api/v1/apimon/systems",
		`{"id":"`+sysB.ID+`","name":"b","host_ids":[]}`, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("覆盖范围外系统未拒绝: %d %s", rr.Code, rr.Body)
	}
	if rr := s14aDo(t, s, "scopedop", s.handleAPISystemMaint, http.MethodPost, "/x", `{"minutes":60}`, pv); rr.Code != http.StatusForbidden {
		t.Fatalf("范围外系统维护窗口未拒绝: %d", rr.Code)
	}
	if rr := s14aDo(t, s, "scopedop", s.handleRunAPISystem, http.MethodPost, "/x", "", pv); rr.Code != http.StatusForbidden {
		t.Fatalf("范围外系统立即探测未拒绝: %d", rr.Code)
	}
	if got, _ := s.apiSystemByID(sysB.ID); len(got.HostIDs) != 1 || got.MaintUntil != 0 {
		t.Fatalf("范围外系统被改动: %+v", got)
	}
	// 挂着已删除主机的旧绑定不应把受限账号锁死
	sysA, _ := s.cfg.UpsertAPISystem(APISystem{Name: "a", HostIDs: []string{"host-a", "host-gone"},
		Endpoints: []APIEndpoint{{Name: "e", URL: "http://127.0.0.1:1/"}}})
	body := `{"id":"` + sysA.ID + `","name":"a2","host_ids":["host-a","host-gone"],"endpoints":[{"name":"e","url":"http://127.0.0.1:1/"}]}`
	if rr := s14aDo(t, s, "scopedop", s.handleUpsertAPISystem, http.MethodPost, "/api/v1/apimon/systems", body, nil); rr.Code != http.StatusOK {
		t.Fatalf("旧绑定（已删主机）把受限账号锁死: %d %s", rr.Code, rr.Body)
	}
	if rr := s14aDo(t, s, "scopedop", s.handleAPISystemHosts, http.MethodGet, "/x", "", map[string]string{"id": sysA.ID}); rr.Code != http.StatusOK {
		t.Fatalf("承载主机下钻被旧绑定拦住: %d", rr.Code)
	}
	// 新加未知主机仍拒绝
	if rr := s14aDo(t, s, "scopedop", s.handleUpsertAPISystem, http.MethodPost, "/api/v1/apimon/systems",
		`{"name":"n","host_ids":["host-unknown"]}`, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("新绑定未知主机未拒绝: %d", rr.Code)
	}
	// WebSocket 接口不能开分布式
	rr := s14aDo(t, s, "op", s.handleUpsertAPISystem, http.MethodPost, "/api/v1/apimon/systems",
		`{"name":"ws","endpoints":[{"name":"w","url":"ws://127.0.0.1:1/","protocol":"websocket","distributed":true}]}`, nil)
	var res struct{ ID string }
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if got, _ := s.apiSystemByID(res.ID); len(got.Endpoints) != 1 || got.Endpoints[0].Distributed {
		t.Fatalf("websocket 接口仍被标为分布式: %+v", got)
	}
}

// ---- r1-9: distributed tasks carry the same request as the server-side probe ----

func TestS14aDistTasksMatchServerProbe(t *testing.T) {
	tasks := buildDistTasks([]APISystem{{Name: "S", Enabled: true, IntervalSec: 30,
		CommonHeaders: map[string]string{"X-App": "1"}, CommonBody: `{"appId":"A"}`,
		Endpoints: []APIEndpoint{
			{ID: "g", Name: "gql", URL: "http://x/graphql", Protocol: "graphql", Body: "{ me { id } }", Enabled: true, Distributed: true},
			{ID: "h", Name: "post", URL: "http://x/p", Method: "POST", Body: `{"sku":"1"}`, Enabled: true, Distributed: true},
			{ID: "w", Name: "ws", URL: "ws://x/ws", Protocol: "websocket", Enabled: true, Distributed: true},
		}}})
	if len(tasks) != 2 {
		t.Fatalf("websocket 接口不应下发给 agent，得到 %d 个任务", len(tasks))
	}
	g, h := tasks[0], tasks[1]
	if g.task.Method != "POST" || !strings.Contains(g.task.Body, `"query"`) || g.task.Headers["Content-Type"] != "application/json" {
		t.Fatalf("GraphQL 任务未按服务端探测变换: %+v", g.task)
	}
	if !strings.Contains(h.task.Body, `"appId"`) || !strings.Contains(h.task.Body, `"sku"`) || h.task.Headers["X-App"] != "1" {
		t.Fatalf("公共体/公共头未合并: %+v", h.task)
	}
	if g.interval != 30 {
		t.Fatalf("interval = %d", g.interval)
	}
}

// ---- r1-10: per-agent dispatch honours the endpoint interval ----

func TestS14aDistDispatchHonoursInterval(t *testing.T) {
	m := newDistProbeManager()
	tasks := []distTask{{task: shared.ProbeTask{ID: "e1"}, interval: 60}}
	now := int64(10000)
	if n := len(m.dueFor("h1", tasks, now)); n != 1 {
		t.Fatalf("首次应下发, got %d", n)
	}
	if n := len(m.dueFor("h1", tasks, now+10)); n != 0 {
		t.Fatalf("周期内不应重复下发, got %d", n)
	}
	if n := len(m.dueFor("h2", tasks, now+10)); n != 1 {
		t.Fatalf("其它 agent 应各自下发, got %d", n)
	}
	if n := len(m.dueFor("h1", tasks, now+60)); n != 1 {
		t.Fatalf("到期后应再次下发, got %d", n)
	}
	// 端到端：同一 agent 连续两次上报只拿到一次任务
	s := s14aServer(t)
	_, _ = s.cfg.UpsertAPISystem(APISystem{Name: "d", Enabled: true, IntervalSec: 60,
		Endpoints: []APIEndpoint{{Name: "e", URL: "http://127.0.0.1:1/", Enabled: true, Distributed: true}}})
	if n := len(s.distProbeTasksForHost("host-a")); n != 1 {
		t.Fatalf("第一次上报应带任务, got %d", n)
	}
	if n := len(s.distProbeTasksForHost("host-a")); n != 0 {
		t.Fatalf("紧接着的上报不应再带任务, got %d", n)
	}
}

// ---- r1-11: probe-results only for live tasks; timestamps pinned; scoped points ----

func TestS14aProbeResultsValidatedAndScoped(t *testing.T) {
	s := s14aServer(t)
	sys, _ := s.cfg.UpsertAPISystem(APISystem{Name: "d", Enabled: true, IntervalSec: 60,
		Endpoints: []APIEndpoint{{Name: "e", URL: "http://127.0.0.1:1/", Enabled: true, Distributed: true}}})
	epID := sys.Endpoints[0].ID
	now := time.Now().Unix()
	got := s.acceptProbeResults([]shared.ProbeResult{
		{TaskID: "bogus-task", OK: false, Ts: now},
		{TaskID: epID, OK: true, Ts: now + 99999},
		{TaskID: epID, OK: false, Ts: now},
	}, now)
	if len(got) != 1 || got[0].TaskID != epID || got[0].Ts != now || !got[0].OK {
		t.Fatalf("应只收当前分布式接口的一条结果并钳住未来时间戳: %+v", got)
	}
	s.distProbes.ingest("host-a", "alpha-probe", []shared.ProbeResult{{TaskID: epID, OK: true, Ts: now}})
	s.distProbes.ingest("host-b", "beta-probe", []shared.ProbeResult{{TaskID: epID, OK: true, Ts: now}})
	rr := s14aDo(t, s, "scopedview", s.handleDistStatus, http.MethodGet, "/api/v1/apimon/distributed", "", nil)
	if strings.Contains(rr.Body.String(), "beta-probe") || !strings.Contains(rr.Body.String(), "alpha-probe") {
		t.Fatalf("受限账号看到了范围外探测点: %s", rr.Body)
	}
	// 删除接口后归集态被清理
	_ = s.cfg.DeleteAPISystem(sys.ID)
	s.distProbes.setTasks(buildDistTasks(s.cfg.APISystems()), time.Now())
	s.distProbes.mu.Lock()
	_, left := s.distProbes.results[epID]
	s.distProbes.mu.Unlock()
	if left {
		t.Fatal("已删除接口的探测结果未回收")
	}
}

// ---- r1-12: schedulers never stack a second probe on a hung one ----

func TestS14aAPIMonSweepDoesNotStackHungProbes(t *testing.T) {
	hang := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-hang
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hang) }) // LIFO：先放行挂起的请求，再关服务
	cfg := newTestConfigStore(t)
	_, _ = cfg.UpsertAPISystem(APISystem{Name: "s", Enabled: true, IntervalSec: 5,
		Endpoints: []APIEndpoint{{Name: "e", URL: srv.URL, Enabled: true, TimeoutSec: 30}}})
	store := NewStore()
	ar := newAPIRunner(newCheckRunner(cfg, store, nil, ""), cfg, store, nil, newVMWriter(cfg))
	ar.sweep()
	deadline := time.Now().Add(3 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hits.Load() != 1 {
		t.Fatalf("first probe not dispatched: %d", hits.Load())
	}
	ar.mu.Lock()
	for id := range ar.lastRun {
		ar.lastRun[id] = time.Now().Add(-time.Minute) // 周期已到
	}
	ar.mu.Unlock()
	ar.sweep()
	ar.runNow(cfg.APISystems()[0].ID)
	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 1 {
		t.Fatalf("目标挂起时又派发了 %d 个探测（goroutine 会无限堆积）", n-1)
	}
	// 事务与抓取调度同一套在途闸门
	ts := newTxnState()
	now := time.Now()
	if !ts.tryDispatch("t", now, 5*time.Second, false) || ts.tryDispatch("t", now.Add(time.Minute), 5*time.Second, false) {
		t.Fatal("txn in-flight guard broken")
	}
	ts.clearInflight("t")
	if !ts.tryDispatch("t", now.Add(time.Minute), 5*time.Second, false) {
		t.Fatal("txn should dispatch after completion")
	}
	sm := newScrapeManager(cfg, newVMWriter(cfg))
	if !sm.tryDispatch("x", now, 5*time.Second, false) || sm.tryDispatch("x", now.Add(time.Minute), 0, true) {
		t.Fatal("scrape in-flight guard broken")
	}
}

// ---- r1-13: every probe opens a fresh connection ----

func TestS14aProbesDoNotReusePooledConnections(t *testing.T) {
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	cr := newCheckRunner(newTestConfigStore(t), NewStore(), nil, "")
	for i, to := range []int{5, 5, 0} {
		r := cr.probeHTTPAdvanced(CustomCheck{Type: "http", Target: srv.URL, Advanced: true, TimeoutSec: to})
		if !r.ok {
			t.Fatalf("probe %d failed: %s", i, r.msg)
		}
	}
	if n := conns.Load(); n != 3 {
		t.Fatalf("3 次探测只建了 %d 条连接：复用了连接池，DNS/TCP/TLS 分段与证书天数量不到", n)
	}
}

// ---- r1-14: CI log tail ----

func TestS14aCICDJobLogKeepsTail(t *testing.T) {
	var b strings.Builder
	b.WriteString("BEGIN-OF-LOG\n")
	for b.Len() < 1<<20 {
		b.WriteString("构建输出 compiling module …\n")
	}
	b.WriteString("FAILED: step deploy exited 1\n")
	log := b.String()
	tail, truncated, err := readLogTail(strings.NewReader(log), 12*1024, 64<<20)
	if err != nil || !truncated {
		t.Fatalf("err=%v truncated=%v", err, truncated)
	}
	if !strings.HasSuffix(string(tail), "FAILED: step deploy exited 1\n") || strings.Contains(string(tail), "BEGIN-OF-LOG") {
		t.Fatal("没有保留日志末尾")
	}
	if len(tail) > 12*1024 || !utf8.Valid(tail) {
		t.Fatalf("尾部长度/UTF-8 边界不对: len=%d valid=%v", len(tail), utf8.Valid(tail))
	}
	if short, tr, _ := readLogTail(strings.NewReader("abc"), 10, 100); string(short) != "abc" || tr {
		t.Fatal("短日志不应截断")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(log))
	}))
	t.Cleanup(srv.Close)
	s := &Server{}
	text, err := s.FetchCICDJobLog(context.Background(), CICDConnection{
		Provider: CICDProviderGitLab, BaseURL: srv.URL, Project: "a/b", Token: "tok",
	}, "9", 12*1024)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "FAILED: step deploy exited 1") || !strings.HasPrefix(text, "…（已截断前段）") {
		t.Fatalf("FetchCICDJobLog 未返回日志末尾: %q", text[:80])
	}
}

// ---- r1-15: endpoint history honours from/to ----

func TestS14aAPIEndpointHistoryHonoursFromTo(t *testing.T) {
	vm, queries := s14aFakeVM(t)
	cfg := newTestConfigStore(t)
	cfg.mu.Lock()
	cfg.cfg.VM = VMConfig{Enabled: true, URL: vm.URL}
	cfg.mu.Unlock()
	s := &Server{cfg: cfg, store: NewStore(), auth: NewAuth(cfg), vm: newVMWriter(cfg)}
	from, to := time.Now().Add(-26*time.Hour).Unix(), time.Now().Add(-24*time.Hour).Unix()
	target := "/api/v1/apimon/endpoints/e1/history?since_min=120&from=" + itoa64(from) + "&to=" + itoa64(to)
	rr := s14aDo(t, s, "", s.handleAPIEndpointHistory, http.MethodGet, target, "", map[string]string{"id": "e1"})
	if rr.Code != http.StatusOK {
		t.Fatalf("status %d", rr.Code)
	}
	qs := queries()
	if len(qs) == 0 {
		t.Fatal("no VM query")
	}
	if qs[0].Get("start") != itoa64(from) || qs[0].Get("end") != itoa64(to) {
		t.Fatalf("历史查询窗口未按 from/to：start=%s end=%s want %d..%d", qs[0].Get("start"), qs[0].Get("end"), from, to)
	}
	now := int64(1_700_000_000)
	if f, e := apiHistoryRange(httptest.NewRequest("GET", "/x?since_min=60", nil), now); f != now-3600 || e != now {
		t.Fatalf("since_min fallback: %d %d", f, e)
	}
	if f, e := apiHistoryRange(httptest.NewRequest("GET", "/x?since_min=60&from=1700000500&to=1699999000", nil), now); f != now-3600 || e != now {
		t.Fatalf("invalid from>to must fall back: %d %d", f, e)
	}
}

// ---- r1-16: timed-out enrichment is not cached for 24h ----

func TestS14aFlowEnrichTimeoutNotCached(t *testing.T) {
	e := &flowEnricher{cache: map[string]enrichCacheEntry{}, ttl: 24 * time.Hour, res: net.DefaultResolver}
	block := func(ctx context.Context, _ string) ([]string, error) { <-ctx.Done(); return nil, ctx.Err() }
	e.lookupAddr, e.lookupTXT = block, block
	_ = e.enrichMany([]string{"8.8.8.8"}, 30*time.Millisecond)
	e.mu.Lock()
	_, cached := e.cache["8.8.8.8"]
	e.mu.Unlock()
	if cached {
		t.Fatal("超时未查完的结果被缓存，后台补查会命中空缓存")
	}
	e.lookupAddr = func(context.Context, string) ([]string, error) { return []string{"dns.google."}, nil }
	e.lookupTXT = func(_ context.Context, name string) ([]string, error) {
		if strings.HasSuffix(name, ".origin.asn.cymru.com") {
			return []string{"15169 | 8.8.8.0/24 | US | arin | 2000-03-30"}, nil
		}
		return []string{"15169 | US | arin | 2000-03-30 | GOOGLE, US"}, nil
	}
	out := e.enrichMany([]string{"8.8.8.8"}, 2*time.Second)
	if r := out["8.8.8.8"]; r.Host != "dns.google" || r.Org != "GOOGLE, US" || r.Country != "US" {
		t.Fatalf("后台补查没有补上: %+v", r)
	}
	// 临时性失败只短期缓存；确定的 NXDOMAIN 正常缓存
	e2 := &flowEnricher{cache: map[string]enrichCacheEntry{}, ttl: 24 * time.Hour}
	e2.lookupAddr = func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "server misbehaving", IsTemporary: true}
	}
	e2.lookupTXT = func(context.Context, string) ([]string, error) {
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	e2.enrichOne(context.Background(), "1.1.1.1")
	if ent := e2.cache["1.1.1.1"]; !ent.short {
		t.Fatal("临时失败应只短期缓存")
	}
	e2.lookupAddr = e2.lookupTXT
	e2.enrichOne(context.Background(), "9.9.9.9")
	if ent, ok := e2.cache["9.9.9.9"]; !ok || ent.short {
		t.Fatal("确定查不到的结果应正常缓存")
	}
}

// ---- r1-17: SNMP / hardware writers never mutate a slice a reader holds ----

func TestS14aSNMPAndHardwareStoresCopyOnWrite(t *testing.T) {
	ss := newSNMPStore()
	ss.put("h1", "n", "ip", []shared.SNMPSnapshot{{TargetIP: "10.0.0.1", TargetName: "sw1"}, {TargetIP: "10.0.0.2", TargetName: "sw2"}})
	held := ss.snapshot()["h1"].snaps
	ss.put("h1", "n", "ip", []shared.SNMPSnapshot{{TargetIP: "10.0.0.1", TargetName: "sw1-renamed"}})
	if held[0].TargetName != "sw1" {
		t.Fatal("snmpStore.put 就地改写了读者持有的快照")
	}
	held2 := ss.snapshot()["h1"].snaps
	ss.remove("h1", "sw1-renamed")
	if held2[0].TargetName != "sw1-renamed" || held2[1].TargetName != "sw2" {
		t.Fatal("snmpStore.remove 在读者持有的数组上挪动了元素")
	}
	hs := newHardwareStore()
	hs.put("h1", "n", "ip", []shared.HardwareSnapshot{{TargetName: "a"}, {TargetName: "b"}})
	hheld := hs.snapshot()["h1"].snaps
	hs.remove("h1", "a")
	if hheld[0].TargetName != "a" || hheld[1].TargetName != "b" {
		t.Fatal("hardwareStore.remove 在读者持有的数组上挪动了元素")
	}
	// 并发：put/remove 与评估同时进行（-race 下可发现数据竞争）
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = EvaluateSNMP(ss, Thresholds{})
				_ = EvaluateHardware(hs)
			}
		}
	}()
	for i := 0; i < 200; i++ {
		ss.put("h1", "n", "ip", []shared.SNMPSnapshot{{TargetIP: "10.0.0.3", TargetName: "sw3", Error: "x"}})
		ss.remove("h1", "sw3")
		hs.put("h1", "n", "ip", []shared.HardwareSnapshot{{TargetName: "c", Health: "Critical"}})
		hs.remove("h1", "c")
	}
	close(stop)
	wg.Wait()
}

// ---- r1-18: stale in-memory feeds stop alerting; host delete forgets them ----

func TestS14aStaleTelemetryStopsAlertingAndHostDeleteForgets(t *testing.T) {
	th := DefaultThresholds()
	ns := newNFStore()
	var rep shared.NetFlowReport
	rep.WindowSec = 60
	rep.Stats.DroppedPackets = 100000
	ns.put("h1", "n", "ip", rep)
	if len(EvaluateNetFlow(ns, th)) == 0 {
		t.Fatal("precondition: drop alert expected")
	}
	ns.mu.Lock()
	ns.byID["h1"].updatedAt -= 3600
	ns.mu.Unlock()
	if a := EvaluateNetFlow(ns, th); len(a) != 0 {
		t.Fatalf("停更的 NetFlow 仍在告警: %+v", a)
	}

	hs := newHardwareStore()
	hs.put("h1", "n", "ip", []shared.HardwareSnapshot{{TargetName: "bmc", Health: "Critical"}})
	if len(EvaluateHardware(hs)) == 0 {
		t.Fatal("precondition: hardware alert expected")
	}
	hs.mu.Lock()
	e := hs.byID["h1"]
	e.updatedAt -= 3 * 3600
	hs.byID["h1"] = e
	hs.mu.Unlock()
	if a := EvaluateHardware(hs); len(a) != 0 {
		t.Fatalf("停更的硬件快照仍在告警: %+v", a)
	}

	ss := newSNMPStore()
	ss.put("h1", "n", "ip", []shared.SNMPSnapshot{{TargetIP: "10.0.0.1", TargetName: "sw1", Error: "timeout", IntervalSec: 60}})
	if len(EvaluateSNMP(ss, th)) == 0 {
		t.Fatal("precondition: snmp alert expected")
	}
	ss.mu.Lock()
	se := ss.byID["h1"]
	se.updatedAt -= 2 * 3600
	ss.byID["h1"] = se
	ss.mu.Unlock()
	if a := EvaluateSNMP(ss, th); len(a) != 0 {
		t.Fatalf("停更的 SNMP 仍在告警: %+v", a)
	}

	hs.put("h1", "n", "ip", []shared.HardwareSnapshot{{TargetName: "bmc", Health: "Critical"}})
	ss.put("h1", "n", "ip", []shared.SNMPSnapshot{{TargetIP: "10.0.0.1", TargetName: "sw1", Error: "timeout"}})
	ns.put("h1", "n", "ip", rep)
	dnsObservations.put("h1", []shared.DNSMapEntry{{IP: "1.2.3.4", Domain: "x.example", Source: "dns"}})
	s := &Server{hw: hs, snmp: ss, nf: ns}
	s.forgetHostTelemetry("h1")
	if len(EvaluateHardware(hs))+len(EvaluateSNMP(ss, th))+len(EvaluateNetFlow(ns, th)) != 0 {
		t.Fatal("删除主机后仍有幽灵告警")
	}
	if _, _, ok := dnsObservations.lookup("h1", "1.2.3.4"); ok {
		t.Fatal("删除主机后 SNI/DNS 观测未清理")
	}
}

// ---- r1-19: kubeconfig honours CA / client certs ----

func TestS14aKubeconfigHonoursCAAndClientCerts(t *testing.T) {
	const pem = "-----BEGIN CERTIFICATE-----\nMIIBfake\n-----END CERTIFICATE-----"
	parse := func(b []byte) (cluster, user map[string]any) {
		var doc struct {
			Clusters []struct {
				Cluster map[string]any `yaml:"cluster"`
			} `yaml:"clusters"`
			Users []struct {
				User map[string]any `yaml:"user"`
			} `yaml:"users"`
		}
		if err := yaml.Unmarshal(b, &doc); err != nil {
			t.Fatalf("kubeconfig not valid YAML: %v\n%s", err, b)
		}
		return doc.Clusters[0].Cluster, doc.Users[0].User
	}
	b, err := kubeconfigForEndpoint(k8sEndpoint{Server: "https://k8s:6443", Token: "tok: with\n#odd chars", CACert: pem})
	if err != nil {
		t.Fatal(err)
	}
	cl, us := parse(b)
	if cl["certificate-authority-data"] != base64.StdEncoding.EncodeToString([]byte(pem)) {
		t.Fatalf("缺 CA 数据: %v", cl)
	}
	if _, insecure := cl["insecure-skip-tls-verify"]; insecure {
		t.Fatal("配了 CA 还跳过 TLS 校验")
	}
	if us["token"] != "tok: with\n#odd chars" {
		t.Fatalf("token 未按原值写入: %v", us["token"])
	}
	b, _ = kubeconfigForEndpoint(k8sEndpoint{Server: "https://k8s:6443", Token: "t", Insecure: true})
	if cl, _ := parse(b); cl["insecure-skip-tls-verify"] != true || cl["certificate-authority-data"] != nil {
		t.Fatalf("insecure 配置不对: %v", cl)
	}
	b, _ = kubeconfigForEndpoint(k8sEndpoint{Server: "https://k8s:6443", CACert: pem, ClientCertPEM: "CERT", ClientKeyPEM: "KEY"})
	if _, us := parse(b); us["client-certificate-data"] != base64.StdEncoding.EncodeToString([]byte("CERT")) || us["client-key-data"] == nil {
		t.Fatalf("客户端证书未写入: %v", us)
	}
	path, cleanup, err := writeTempKubeconfig(K8sClusterConfig{APIServer: "https://k8s:6443", Token: "tok", CACert: pem})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "certificate-authority-data") {
		t.Fatalf("API Server+Token+CA 生成的 kubeconfig 缺 CA: %s", raw)
	}
}

// ---- r1-20: K8s mutations / exec denied to host-scoped accounts ----

func TestS14aK8sMutationsDeniedToScopedAccounts(t *testing.T) {
	s := s14aServer(t)
	hs := map[string]http.HandlerFunc{
		"apply": s.handleK8sApply, "exec": s.handleK8sPodExec, "scale": s.handleK8sScaleDeployment,
		"restart": s.handleK8sRestartDeployment, "undo": s.handleK8sUndoDeployment,
		"delete": s.handleK8sDeletePod, "ns": s.handleK8sCreateNamespace,
	}
	for name, h := range hs {
		if rr := s14aDo(t, s, "scopedop", h, http.MethodPost, "/x", `{}`, map[string]string{"id": "c1"}); rr.Code != http.StatusForbidden {
			t.Errorf("%s: 受限 operator 未被拒绝: %d", name, rr.Code)
		}
		if rr := s14aDo(t, s, "op", h, http.MethodPost, "/x", `{}`, map[string]string{"id": "c1"}); rr.Code == http.StatusForbidden {
			t.Errorf("%s: 不受限 operator 不应被拦: %d", name, rr.Code)
		}
	}
	row := map[string]any{"linked_host_id": "host-b", "linked_host_name": "beta"}
	scrubK8sLinkedHost(row, func(id string) bool { return id == "host-a" })
	if _, ok := row["linked_host_id"]; ok {
		t.Fatal("范围外主机关联未去除")
	}
}

// ---- r1-25: K8s node → host matching without per-node rescans ----

func TestS14aK8sNodeIndexMatchesShortAndFQDN(t *testing.T) {
	store := NewStore()
	_ = store.RegisterHost("h-fqdn", "node1.corp.example", "fp-cccccccccccccccccccccccccccccccc")
	_ = store.RegisterHost("h-short", "web", "fp-dddddddddddddddddddddddddddddddd")
	s := &Server{store: store}
	idx := s.buildK8sHostIndex()
	if h := s.matchHostForK8sNodeWithIndex("node1", nil, idx); h == nil || h.ID != "h-fqdn" {
		t.Fatalf("短名节点应匹配 FQDN 主机: %+v", h)
	}
	if h := s.matchHostForK8sNodeWithIndex("web.corp.example", nil, idx); h == nil || h.ID != "h-short" {
		t.Fatalf("FQDN 节点应匹配短名主机: %+v", h)
	}
	if h := s.matchHostForK8sNodeWithIndex("nope", nil, idx); h != nil {
		t.Fatalf("不应匹配: %+v", h)
	}
}

// ---- r1-21: remote preflight is host-scoped ----

func TestS14aRemotePreflightHostScope(t *testing.T) {
	s := s14aServer(t)
	if rr := s14aDo(t, s, "scopedview", s.handleRemotePreflight, http.MethodGet, "/x", "", map[string]string{"id": "host-b"}); rr.Code != http.StatusForbidden {
		t.Fatalf("范围外主机预检未拒绝: %d", rr.Code)
	}
	if rr := s14aDo(t, s, "scopedview", s.handleRemotePreflight, http.MethodGet, "/x", "", map[string]string{"id": "host-a"}); rr.Code != http.StatusOK {
		t.Fatalf("授权主机预检被误伤: %d", rr.Code)
	}
}

// ---- r1-6 / r1-22 / r1-23: auto topology scope, host-qualified refs, batched merge ----

func TestS14aAutoTopologyScopedQualifiedAndBatched(t *testing.T) {
	s := s14aServer(t)
	s.autoTopo.mu.Lock()
	s.autoTopo.edges = []TopologyEdge{
		{ID: "auto-1", From: "container:host-a/redis", To: "host:host-a", Kind: "runs_on", Note: "容器 @ host-a"},
		{ID: "auto-2", From: "container:host-b/redis", To: "host:host-b", Kind: "runs_on", Note: "容器 @ host-b"},
		{ID: "auto-3", From: "host:host-a", To: "vm:host-b/guest1", Kind: "depends_on", Note: "纳管主机运行于 Hyper-V"},
	}
	s.autoTopo.at = time.Now()
	s.autoTopo.mu.Unlock()

	rr := s14aDo(t, s, "scopedview", s.handleDiscoverAutoTopology, http.MethodGet, "/api/v1/topology/auto-discover", "", nil)
	if strings.Contains(rr.Body.String(), "host-b") {
		t.Fatalf("受限账号预览到了范围外主机的清单: %s", rr.Body)
	}
	if !strings.Contains(rr.Body.String(), "container:host-a/redis") {
		t.Fatalf("授权范围内的边被误删: %s", rr.Body)
	}

	// 旧版自动发现留下的未限定主机的边：两台主机共用 container:redis
	for _, h := range []string{"host-a", "host-b"} {
		if _, err := s.cfg.UpsertTopologyEdge(TopologyEdge{From: "container:redis", To: "host:" + h, Kind: "runs_on", Note: "[auto] 容器 @ " + h}); err != nil {
			t.Fatal(err)
		}
	}
	related := func() []string {
		var ids []string
		for _, hh := range s.computeTopologyRCA("host-a", 7).RelatedHosts {
			ids = append(ids, hh.HostID)
		}
		return ids
	}
	if ids := related(); !strings.Contains(strings.Join(ids, ","), "host-b") {
		t.Fatalf("precondition: 旧版未限定边会把 host-b 关联进来，got %v", ids)
	}
	rr = s14aDo(t, s, "op", s.handleDiscoverAutoTopology, http.MethodPost, "/api/v1/topology/auto-discover?apply=1", "", nil)
	var res struct{ Added, Removed int }
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.Added != 3 || res.Removed != 2 {
		t.Fatalf("apply 结果不对: %s", rr.Body)
	}
	if ids := related(); strings.Contains(strings.Join(ids, ","), "host-b") {
		t.Fatalf("同名容器仍把无关主机关联进 RCA: %v", ids)
	}
	for _, e := range s.cfg.TopologyEdges() {
		if !strings.HasPrefix(e.Note, "[auto] ") || isLegacyAutoTopologyEdge(e) {
			t.Fatalf("写入的边不对: %+v", e)
		}
	}
	// 再次合并不重复
	rr = s14aDo(t, s, "op", s.handleDiscoverAutoTopology, http.MethodPost, "/api/v1/topology/auto-discover?apply=1", "", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.Added != 0 || len(s.cfg.TopologyEdges()) != 3 {
		t.Fatalf("重复合并: %s / %d edges", rr.Body, len(s.cfg.TopologyEdges()))
	}
	if autoTopoQualifiedHost("svc:compose:host-b/web") != "host-b" || autoTopoQualifiedHost("svc:k8s:c1:node:n") != "" {
		t.Fatal("autoTopoQualifiedHost")
	}
}

// ---- r1-27: stored CI/CD token is never sent to a new endpoint ----

func TestS14aCICDStoredTokenNotSentToNewBaseURL(t *testing.T) {
	s := cicdTestServer(t)
	var evilHits atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits.Add(1)
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(evil.Close)
	rr := cicdDo(t, s.handleCICDConnectionCreate, http.MethodPost, "/api/v1/cicd/connections", map[string]any{
		"name": "corp", "provider": "gitlab", "base_url": "https://gitlab.corp.example",
		"project": "a/b", "token": "glpat-REALSECRET", "enabled": true,
	})
	var created CICDConnection
	_ = json.Unmarshal(rr.Body.Bytes(), &created)
	rr = cicdDo(t, s.handleCICDConnectionTest, http.MethodPost, "/api/v1/cicd/connections/test", map[string]any{
		"id": created.ID, "name": "corp", "provider": "gitlab", "base_url": evil.URL, "project": "a/b", "token": "glpa****CRET",
	})
	if rr.Code != http.StatusBadRequest || evilHits.Load() != 0 {
		t.Fatalf("测试连接把已存令牌发往了新地址: status=%d hits=%d", rr.Code, evilHits.Load())
	}
	upd := func(body string) int {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/cicd/connections/"+created.ID, strings.NewReader(body))
		req.SetPathValue("id", created.ID)
		w := httptest.NewRecorder()
		s.handleCICDConnectionUpdate(w, req)
		return w.Code
	}
	if code := upd(`{"name":"corp","provider":"gitlab","base_url":"` + evil.URL + `","project":"a/b","token":"glpa****CRET"}`); code != http.StatusBadRequest {
		t.Fatalf("改地址沿用旧令牌未拒绝: %d", code)
	}
	if c, _ := s.cfg.GetCICDConnection(created.ID); c.BaseURL != "https://gitlab.corp.example" {
		t.Fatalf("被改动: %+v", c)
	}
	if code := upd(`{"name":"corp","provider":"gitlab","base_url":"` + evil.URL + `","project":"a/b","token":"new-token"}`); code != http.StatusOK {
		t.Fatalf("改地址并重填令牌应允许: %d", code)
	}
}

// ---- r1-24: SNI/DNS observations expire and evict ----

func TestS14aDNSMapExpiresAndEvicts(t *testing.T) {
	st := &dnsMapStore{byHost: map[string]map[string]dnsObserved{}}
	st.put("h", []shared.DNSMapEntry{{IP: "1.1.1.1", Domain: "a.example", Source: "sni"}})
	if d, _, ok := st.lookup("h", "1.1.1.1"); !ok || d != "a.example" {
		t.Fatal("fresh lookup failed")
	}
	now := time.Now().Unix()
	st.byHost["h"]["1.1.1.1"] = dnsObserved{domain: "a.example", source: "sni", at: now - dnsMapTTL - 10}
	if _, _, ok := st.lookup("h", "1.1.1.1"); ok {
		t.Fatal("过期观测仍被使用")
	}
	st.put("h", []shared.DNSMapEntry{{IP: "1.1.1.1", Domain: "b.example", Source: "dns"}})
	if d, _, _ := st.lookup("h", "1.1.1.1"); d != "b.example" {
		t.Fatalf("过期 SNI 应可被新 DNS 观测覆盖: %q", d)
	}
	full := map[string]dnsObserved{}
	for i := 0; i < dnsMapMaxPerHost; i++ {
		full["10."+itoa(i/65536)+"."+itoa(i/256%256)+"."+itoa(i%256)] = dnsObserved{domain: "old", source: "dns", at: now}
	}
	st.byHost["h2"] = full
	st.put("h2", []shared.DNSMapEntry{{IP: "9.9.9.9", Domain: "new.example", Source: "dns"}})
	if d, _, ok := st.lookup("h2", "9.9.9.9"); !ok || d != "new.example" {
		t.Fatal("满表后新 IP 永远记录不进来")
	}
	if n := len(st.byHost["h2"]); n > dnsMapMaxPerHost || n < dnsMapMaxPerHost*8/10 {
		t.Fatalf("淘汰数量不合理: %d", n)
	}
	st.removeHost("h2")
	if _, _, ok := st.lookup("h2", "9.9.9.9"); ok {
		t.Fatal("removeHost")
	}
}

// ---- r1-26: Hyper-V duplicate purge throttled per host ----

func TestS14aHyperVPurgeThrottled(t *testing.T) {
	id := "hv-throttle-" + genToken()[:6]
	t.Cleanup(func() { hypervPurgeLast.Delete(id) })
	if !hypervPurgeDue(id, 1000) {
		t.Fatal("first report should purge")
	}
	if hypervPurgeDue(id, 1060) {
		t.Fatal("每次上报都全表扫描清理")
	}
	if !hypervPurgeDue(id, 1000+hypervPurgeEvery) {
		t.Fatal("should purge again after the throttle window")
	}
}
