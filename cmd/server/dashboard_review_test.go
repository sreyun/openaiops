package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// ---------------------------------------------------------------------------
// 测试夹具
// ---------------------------------------------------------------------------

// fakeVMCall 记录一次打到假 VictoriaMetrics 的读请求。
type fakeVMCall struct {
	Path         string
	Query        string
	ExtraFilters []string
}

type fakeVM struct {
	mu    sync.Mutex
	calls []fakeVMCall
	srv   *httptest.Server
}

func newFakeVM(t *testing.T) *fakeVM {
	t.Helper()
	f := &fakeVM{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.calls = append(f.calls, fakeVMCall{Path: r.URL.Path, Query: r.Form.Get("query"), ExtraFilters: r.Form["extra_filters[]"]})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/query_range":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[` +
				`{"metric":{"host":"host-a"},"values":[[1700000000,"1"],[1700000060,"NaN"],[1700000120,"+Inf"],[1700000180,"-Inf"],[1700000240,"2"]]}]}}`))
		case r.URL.Path == "/api/v1/query":
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[` +
				`{"metric":{"host":"host-a"},"value":[1700000000,"3"]},` +
				`{"metric":{"host":"host-a","x":"nan"},"value":[1700000000,"NaN"]},` +
				`{"metric":{"host":"host-a","x":"inf"},"value":[1700000000,"+Inf"]}]}}`))
		case strings.HasPrefix(r.URL.Path, "/api/v1/label/"):
			_, _ = w.Write([]byte(`{"status":"success","data":["alpha"]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeVM) snapshot() []fakeVMCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeVMCall(nil), f.calls...)
}

func (f *fakeVM) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

type dashTestEnv struct {
	s     *Server
	cfg   *ConfigStore
	vm    *fakeVM
	dir   string
	token map[string]string // 用户名 → 会话 token
}

// newDashTestEnv 构造一个带真实 ConfigStore / Auth / 假 VM 的 Server，并注册：
// host-a / host-b 两台主机；scoped（operator，仅 host-a）、scopedviewer（viewer，仅 host-a）、
// boss（admin）三个账号。
func newDashTestEnv(t *testing.T) *dashTestEnv {
	t.Helper()
	dir := t.TempDir()
	cfg, err := NewConfigStore(filepath.Join(dir, "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	for _, h := range []struct{ id, name, fp string }{
		{"host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"host-b", "beta", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	} {
		_ = store.RegisterHost(h.id, h.name, h.fp)
		_, _ = store.UpsertAuthenticated(shared.Report{HostID: h.id, Hostname: h.name, Fingerprint: h.fp}, h.fp)
	}
	vm := newFakeVM(t)
	cfg.cfg.VM = VMConfig{Enabled: true, URL: vm.srv.URL}
	for _, u := range []struct {
		name, role string
		hosts      []string
	}{
		{"scoped", RoleOperator, []string{"host-a"}},
		{"scopedviewer", RoleViewer, []string{"host-a"}},
		{"boss", RoleAdmin, nil},
	} {
		salt := genToken()[:16]
		cfg.cfg.Users = append(cfg.cfg.Users, AccountConfig{
			Username: u.name, DisplayName: u.name, Role: u.role,
			Salt: salt, Hash: hashPassword("Passw0rd!", salt), AllowedHostIDs: u.hosts,
		})
	}
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), vm: newVMWriter(cfg), incidents: newIncidentManager()}
	env := &dashTestEnv{s: s, cfg: cfg, vm: vm, dir: dir, token: map[string]string{}}
	for _, n := range []string{"scoped", "scopedviewer", "boss"} {
		env.token[n] = s.auth.issueSession(n)
	}
	return env
}

func (e *dashTestEnv) call(t *testing.T, user, method, path string, body any, h http.HandlerFunc, pathVals ...string) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		raw, _ := json.Marshal(b)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	if tok := e.token[user]; tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	for i := 0; i+1 < len(pathVals); i += 2 {
		req.SetPathValue(pathVals[i], pathVals[i+1])
	}
	rr := httptest.NewRecorder()
	h(rr, req)
	return rr
}

func dashJSONString(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func richDashboard() Dashboard {
	f := func(v float64) *float64 { return &v }
	i := func(v int) *int { return &v }
	return Dashboard{
		Name: "rich", Source: "grafana:1", Tags: []string{"b", "a"},
		Vars: []DashVar{{Name: "instance", Type: "custom", Options: []string{"x", "y"}, IncludeAll: true}},
		Panels: []DashPanel{
			{ID: 3, Title: "C", Type: "timeseries", Grid: DashGrid{X: 0, Y: 20, W: 24, H: 8}, Min: f(0), Max: f(100),
				Targets: []DashTarget{{Expr: `up{instance="$instance"}`, Legend: "{{host}} {{instance}}"}},
				Options: DashPanelOptions{Decimals: i(2), Colors: []string{"#fff"}, LineWidth: f(1), FillOpacity: f(10), PointSize: f(2),
					Thresholds: []DashThreshold{{Value: 0, Color: "#00ff00"}, {Value: 75, Color: "#ffff00"}, {Value: 90, Color: "#ff0000"}},
					Mappings:   []DashValueMapping{{Type: "range", From: f(0), To: f(1), Text: "low"}},
					Overrides:  []DashFieldOverride{{MatcherID: "byName", MatcherOptions: "x", Decimals: i(1), Min: f(0), Max: f(1), Options: DashPanelOptions{Colors: []string{"#000"}}}}}},
			{ID: 1, Title: "A", Type: "stat", Grid: DashGrid{X: 0, Y: 0, W: 6, H: 9}, Targets: []DashTarget{{Expr: "up"}}},
			{ID: 2, Title: "B", Type: "gauge", Grid: DashGrid{X: 6, Y: 0, W: 6, H: 9}, Targets: []DashTarget{{Expr: "up"}}},
		},
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-1：GET 的 heal 不得改写存储中的共享配置
// ---------------------------------------------------------------------------

func TestDashboardByIDReturnsDeepCopy(t *testing.T) {
	cs := newTestConfigStore(t)
	saved, err := cs.UpsertDashboard(richDashboard())
	if err != nil {
		t.Fatal(err)
	}
	before := dashJSONString(t, cs.cfg.Dashboards)
	d, ok := cs.DashboardByID(saved.ID)
	if !ok {
		t.Fatal("dashboard missing")
	}
	// 逐层改写拷贝里的每一个切片与指针
	d.Tags[0] = "MUT"
	d.Vars[0].Options[0] = "MUT"
	p := &d.Panels[0]
	p.Targets[0].Expr = "MUT"
	*p.Min, *p.Max = -1, -2
	*p.Options.Decimals = 9
	p.Options.Colors[0] = "#123"
	*p.Options.LineWidth, *p.Options.FillOpacity, *p.Options.PointSize = 9, 9, 9
	p.Options.Thresholds[0].Value = 42
	*p.Options.Mappings[0].From = 42
	*p.Options.Mappings[0].To = 43
	ov := &p.Options.Overrides[0]
	*ov.Decimals, *ov.Min, *ov.Max = 9, 9, 9
	ov.Options.Colors[0] = "#999"
	d.Panels[0], d.Panels[1] = d.Panels[1], d.Panels[0]
	if after := dashJSONString(t, cs.cfg.Dashboards); after != before {
		t.Fatalf("修改 DashboardByID 的返回值改到了存储：\nbefore=%s\nafter=%s", before, after)
	}
}

func TestGetDashboardHealDoesNotMutateStore(t *testing.T) {
	env := newDashTestEnv(t)
	d := richDashboard()
	d.Source = "ai" // AI 看板：会触发重排 / 阈值剥离 / 表达式纠偏
	d.Panels[0].Targets[0].Expr = `rate(node_network_receive_bytes_total{instance="$instance"}[5m])`
	saved, err := env.cfg.UpsertDashboard(d)
	if err != nil {
		t.Fatal(err)
	}
	before := dashJSONString(t, env.cfg.cfg.Dashboards)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := env.call(t, "boss", http.MethodGet, "/api/v1/dashboards/"+saved.ID, nil, env.s.handleGetDashboard, "id", saved.ID)
			if rr.Code != http.StatusOK {
				t.Errorf("GET status=%d", rr.Code)
			}
		}()
	}
	wg.Wait()
	if after := dashJSONString(t, env.cfg.cfg.Dashboards); after != before {
		t.Fatalf("GET 的惰性 heal 改写了存储中的看板：\nbefore=%s\nafter=%s", before, after)
	}
	// heal 结果仍应体现在响应里（只是不落到存储）
	rr := env.call(t, "boss", http.MethodGet, "/api/v1/dashboards/"+saved.ID, nil, env.s.handleGetDashboard, "id", saved.ID)
	var got Dashboard
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range got.Panels {
		if p.Title == "C" && strings.Contains(p.Targets[0].Expr, "aiops_net_recv_rate") {
			found = true
		}
	}
	if !found {
		t.Fatalf("响应中应包含 heal 后的表达式: %+v", got.Panels)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-16：写时复制，不原地改写被 save() 锁外序列化的数组
// ---------------------------------------------------------------------------

func TestUpsertAndDeleteDashboardCopyOnWrite(t *testing.T) {
	cs := newTestConfigStore(t)
	a, err := cs.UpsertDashboard(Dashboard{Name: "a", Panels: []DashPanel{}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := cs.UpsertDashboard(Dashboard{Name: "b", Panels: []DashPanel{}})
	if err != nil {
		t.Fatal(err)
	}
	snap := cs.cfg.Dashboards // 模拟 save() 在 RLock 下拿到的浅拷贝
	upd := a
	upd.Name = "a2"
	if _, err := cs.UpsertDashboardIfRevision(upd, a.Revision); err != nil {
		t.Fatal(err)
	}
	if snap[0].Name != "a" {
		t.Fatalf("更新原地改写了快照数组: %q", snap[0].Name)
	}
	snap2 := cs.cfg.Dashboards
	if err := cs.DeleteDashboard(a.ID); err != nil {
		t.Fatal(err)
	}
	if snap2[0].ID != a.ID || snap2[1].ID != b.ID {
		t.Fatalf("删除原地压缩了快照数组: %+v", snap2)
	}
	if len(cs.cfg.Dashboards) != 1 || cs.cfg.Dashboards[0].ID != b.ID {
		t.Fatalf("删除结果错误: %+v", cs.cfg.Dashboards)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-13：带 revision 保存已删除的看板 → 不得静默复活
// ---------------------------------------------------------------------------

func TestUpsertDeletedDashboardWithRevisionIsGone(t *testing.T) {
	env := newDashTestEnv(t)
	saved, err := env.cfg.UpsertDashboard(Dashboard{Name: "x", Panels: []DashPanel{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.cfg.DeleteDashboard(saved.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.cfg.UpsertDashboardIfRevision(saved, saved.Revision); err != errDashboardGone {
		t.Fatalf("want errDashboardGone, got %v", err)
	}
	rr := env.call(t, "boss", http.MethodPost, "/api/v1/dashboards", saved, env.s.handleUpsertDashboard)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("保存已删除看板应 404，got %d %s", rr.Code, rr.Body.String())
	}
	if _, ok := env.cfg.DashboardByID(saved.ID); ok {
		t.Fatal("已删除的看板被复活")
	}
	// expected<0 的旧调用仍可按 ID 创建
	if _, err := env.cfg.UpsertDashboard(saved); err != nil {
		t.Fatalf("legacy create-with-id: %v", err)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-2：看板查询按主机范围授权过滤
// ---------------------------------------------------------------------------

func TestDashboardQueriesApplyHostScope(t *testing.T) {
	env := newDashTestEnv(t)
	wantFilter := `{host=~"(?:host-a)?"}`
	checkScoped := func(name string, want string) {
		t.Helper()
		calls := env.vm.snapshot()
		if len(calls) == 0 {
			t.Fatalf("%s: VM 未被调用", name)
		}
		for _, c := range calls {
			got := strings.Join(c.ExtraFilters, ";")
			if got != want {
				t.Fatalf("%s: %s extra_filters=%q want %q", name, c.Path, got, want)
			}
		}
		env.vm.reset()
	}
	q := map[string]any{"expr": `aiops_cpu_percent{host="host-b"}`}
	for _, tc := range []struct {
		name string
		path string
		h    http.HandlerFunc
		body any
	}{
		{"range", "/api/v1/dashboards/query", env.s.handleDashboardQuery, q},
		{"instant", "/api/v1/dashboards/query-instant", env.s.handleDashboardQueryInstant, q},
		{"forecast", "/api/v1/dashboards/query-forecast", env.s.handleDashboardQueryForecast, map[string]any{"expr": "aiops_cpu_percent", "mode": "pop"}},
		{"var-values", "/api/v1/dashboards/var-values", env.s.handleDashboardVarValues, map[string]any{"name": "instance", "type": "query", "query": "label_values(aiops_cpu_percent, instance)"}},
	} {
		rr := env.call(t, "scoped", http.MethodPost, tc.path, tc.body, tc.h)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", tc.name, rr.Code, rr.Body.String())
		}
		checkScoped(tc.name+"/scoped", wantFilter)
		rr = env.call(t, "boss", http.MethodPost, tc.path, tc.body, tc.h)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s admin: status=%d", tc.name, rr.Code)
		}
		checkScoped(tc.name+"/admin", "")
	}

	// digest（GET）同样受限
	saved, err := env.cfg.UpsertDashboard(Dashboard{Name: "d", Panels: []DashPanel{
		{Title: "cpu", Type: "stat", Grid: DashGrid{W: 6, H: 4}, Targets: []DashTarget{{Expr: "aiops_cpu_percent"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	rr := env.call(t, "scoped", http.MethodGet, "/api/v1/dashboards/x/digest", nil, env.s.handleDashboardDigest, "id", saved.ID)
	if rr.Code != http.StatusOK {
		t.Fatalf("digest status=%d", rr.Code)
	}
	checkScoped("digest", wantFilter)

	// 外部 Prometheus / Loki：受限账号拒绝，且不向任何后端发请求
	ext := newFakeVM(t)
	env.cfg.cfg.DataSources = append(env.cfg.cfg.DataSources,
		DataSource{ID: "ext", Name: "ext", Type: "prometheus", URL: ext.srv.URL, Enabled: true},
		DataSource{ID: "lk", Name: "lk", Type: "loki", URL: ext.srv.URL, Enabled: true})
	rr = env.call(t, "scoped", http.MethodPost, "/api/v1/dashboards/query", map[string]any{"expr": "up", "datasource": "ext"}, env.s.handleDashboardQuery)
	if !strings.Contains(rr.Body.String(), `"available":false`) {
		t.Fatalf("受限账号查询外部 Prometheus 应不可用: %s", rr.Body.String())
	}
	rr = env.call(t, "scoped", http.MethodPost, "/api/v1/dashboards/query-logs", map[string]any{"expr": `{job="x"}`, "datasource": "lk"}, env.s.handleDashboardQueryLogs)
	if !strings.Contains(rr.Body.String(), `"available":false`) {
		t.Fatalf("受限账号查询 Loki 应不可用: %s", rr.Body.String())
	}
	if n := len(ext.snapshot()); n != 0 {
		t.Fatalf("受限账号不应触达外部数据源，实际 %d 次", n)
	}
	// 管理员仍可查询外部数据源
	rr = env.call(t, "boss", http.MethodPost, "/api/v1/dashboards/query", map[string]any{"expr": "up", "datasource": "ext"}, env.s.handleDashboardQuery)
	if strings.Contains(rr.Body.String(), `"available":false`) || len(ext.snapshot()) == 0 {
		t.Fatalf("管理员查询外部 Prometheus 应放行: %s", rr.Body.String())
	}
	// 带过滤的分发层调用命中外部数据源时失败关闭
	if _, ok := env.s.dashRangeSeries("ext", "up", 1, 2, 1, wantFilter); ok {
		t.Fatal("带主机过滤却命中外部数据源时必须失败关闭")
	}
}

func TestDashHostScopeFilterEscaping(t *testing.T) {
	got := dashHostScopeFilter([]string{"a.b", `q"x`})
	want := `{host=~"(?:a\\.b|q\"x)?"}`
	if got != want {
		t.Fatalf("filter=%s want %s", got, want)
	}
	if got := dashHostScopeFilter(nil); got != `{host=~"(?:)?"}` {
		t.Fatalf("empty filter=%s", got)
	}
}

func TestVMReadRequestUsesPOSTForLongQueries(t *testing.T) {
	short, err := newVMReadRequest("http://vm:8428/", "/api/v1/query", map[string][]string{"query": {"up"}})
	if err != nil || short.Method != http.MethodGet || !strings.Contains(short.URL.RawQuery, "query=up") {
		t.Fatalf("短查询应 GET: %v %+v", err, short)
	}
	long, err := newVMReadRequest("http://vm:8428", "/api/v1/query", map[string][]string{"query": {strings.Repeat("x", vmQueryGETLimit+1)}})
	if err != nil || long.Method != http.MethodPost || long.URL.RawQuery != "" {
		t.Fatalf("长查询应 POST 表单: %v %+v", err, long)
	}
	if ct := long.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Fatalf("content-type=%q", ct)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-5：viewer 可用只读 POST 查询，写操作仍需 operator+
// ---------------------------------------------------------------------------

func TestRouteAllowedDashboardReadOnlyPOST(t *testing.T) {
	s := &Server{}
	for _, p := range []string{
		"/api/v1/dashboards/query", "/api/v1/dashboards/query-instant", "/api/v1/dashboards/query-forecast",
		"/api/v1/dashboards/query-logs", "/api/v1/dashboards/query-sql", "/api/v1/dashboards/var-values",
	} {
		if !s.routeAllowed(httptest.NewRequest(http.MethodPost, p, nil), RoleViewer) {
			t.Errorf("viewer 应可 POST %s", p)
		}
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/dashboards"},
		{http.MethodPost, "/api/v1/dashboards/import-grafana"},
		{http.MethodPost, "/api/v1/dashboards/ai-create"},
		{http.MethodPost, "/api/v1/dashboards/ai-from-incident"},
		{http.MethodPost, "/api/v1/dashboards/d1/ai-apply"},
		{http.MethodPost, "/api/v1/dashboards/d1/ai-ticket"},
		{http.MethodPost, "/api/v1/dashboards/d1/assets"},
		{http.MethodDelete, "/api/v1/dashboards/d1"},
		{http.MethodPut, "/api/v1/dashboards/query"},
	} {
		if s.routeAllowed(httptest.NewRequest(tc.method, tc.path, nil), RoleViewer) {
			t.Errorf("viewer 不应可 %s %s", tc.method, tc.path)
		}
		if !s.routeAllowed(httptest.NewRequest(tc.method, tc.path, nil), RoleOperator) {
			t.Errorf("operator 应可 %s %s", tc.method, tc.path)
		}
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-6：SQL 面板的变量替换不套用 PromQL 语义
// ---------------------------------------------------------------------------

func TestSubstituteSQLVars(t *testing.T) {
	cases := []struct {
		name, sql string
		vars      map[string]string
		mysql     bool
		want      string
	}{
		{"single quoted", `SELECT * FROM t WHERE env = '$env'`, map[string]string{"env": "prod"}, false, `SELECT * FROM t WHERE env = 'prod'`},
		{"braced", `WHERE env = '${env}'`, map[string]string{"env": "prod"}, false, `WHERE env = 'prod'`},
		{"escape quote", `WHERE n = '$n'`, map[string]string{"n": "o'neil"}, false, `WHERE n = 'o''neil'`},
		{"mysql backslash", `WHERE n = '$n'`, map[string]string{"n": `a\`}, true, `WHERE n = 'a\\'`},
		{"pg backslash literal", `WHERE n = '$n'`, map[string]string{"n": `a\`}, false, `WHERE n = 'a\'`},
		{"multi quoted", `WHERE env IN ('$env')`, map[string]string{"env": "a, b"}, false, `WHERE env IN ('a','b')`},
		{"multi bare", `WHERE env IN ($env)`, map[string]string{"env": "a,b"}, false, `WHERE env IN ('a','b')`},
		{"multi double quoted", `WHERE env="$env"`, map[string]string{"env": "a,b"}, true, `WHERE env="a","b"`},
		{"double quoted single", `WHERE env="$env"`, map[string]string{"env": "prod"}, true, `WHERE env="prod"`},
		{"all quoted", `WHERE ('$env' = '' OR env = '$env')`, map[string]string{"env": "$__all"}, false, `WHERE ('' = '' OR env = '')`},
		{"empty", `WHERE env = '$env'`, map[string]string{"env": ""}, false, `WHERE env = ''`},
		{"bare number", `LIMIT $n`, map[string]string{"n": "10"}, false, `LIMIT 10`},
		{"unknown kept", `WHERE id = $1 AND x = '$nope'`, map[string]string{"env": "a"}, false, `WHERE id = $1 AND x = '$nope'`},
		{"builtin", `WHERE ts > now() - interval '$__range'`, nil, false, `WHERE ts > now() - interval '1h'`},
	}
	for _, c := range cases {
		if got := substituteSQLVars(c.sql, c.vars, 60, 3600, c.mysql); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
		if strings.Contains(c.want, "=~") {
			t.Fatalf("%s: SQL 中不应出现 =~", c.name)
		}
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-7：AI heal 只作用于内置 VM 上的 PromQL 面板
// ---------------------------------------------------------------------------

func TestAIDashboardHealRespectsPanelDatasource(t *testing.T) {
	sqlText := `SELECT node_name, cpu FROM node_stats WHERE env="$instance"`
	extExpr := `rate(node_network_receive_bytes_total{instance="$instance"}[5m])`
	mk := func() Dashboard {
		return Dashboard{
			Source: "ai", Vars: []DashVar{{Name: "instance", Type: "query"}},
			Panels: []DashPanel{
				{ID: 1, Title: "主机 CPU 明细", Type: "table", DataSource: "mysql1", Grid: DashGrid{W: 24, H: 8}, Targets: []DashTarget{{Expr: sqlText}}},
				{ID: 2, Title: "网络吞吐", Type: "timeseries", DataSource: "prom1", Grid: DashGrid{Y: 8, W: 24, H: 8}, Targets: []DashTarget{{Expr: extExpr}}},
				{ID: 3, Title: "CPU", Type: "timeseries", Grid: DashGrid{Y: 16, W: 24, H: 8}, Targets: []DashTarget{{Expr: extExpr}}},
			},
		}
	}
	dsType := func(ref string) string {
		switch ref {
		case "mysql1":
			return "mysql"
		case "prom1":
			return "prometheus"
		}
		return ""
	}
	d := mk()
	healDashboard(&d, dashHealOpts{presentation: true, dsType: dsType})
	by := map[int]DashPanel{}
	for _, p := range d.Panels {
		by[p.ID] = p
	}
	if got := by[1].Targets[0].Expr; got != sqlText {
		t.Fatalf("SQL 面板被改写: %q", got)
	}
	if got := by[2].Targets[0].Expr; got != `rate(node_network_receive_bytes_total{instance=~"$instance"}[5m])` {
		t.Fatalf("外部 Prometheus 面板只应做 =~ 提升，不应 node_* 纠偏: %q", got)
	}
	if got := by[3].Targets[0].Expr; !strings.HasPrefix(got, "aiops_net_recv_rate") {
		t.Fatalf("内置 VM 面板仍应纠偏: %q", got)
	}
	// 无解析器（导入路径）：SQL 文本按特征识别，非内置引用不纠偏
	d2 := mk()
	healImportedDashboard(&d2)
	for _, p := range d2.Panels {
		if p.ID == 1 && p.Targets[0].Expr != sqlText {
			t.Fatalf("无解析器时 SQL 面板被改写: %q", p.Targets[0].Expr)
		}
		if p.ID == 2 && strings.Contains(p.Targets[0].Expr, "aiops_") {
			t.Fatalf("无解析器时外部数据源面板被纠偏: %q", p.Targets[0].Expr)
		}
	}
	// sanitizeAIDashFor：看板默认数据源是外部 Prometheus 时不纠偏
	spec := aiDashSpec{Panels: []aiDashPanel{{Title: "网络吞吐", Type: "timeseries", Targets: []aiDashTarget{{Expr: extExpr}}}}}
	out, _ := sanitizeAIDashFor(spec, "x", "ai", "prom1", dsType)
	if got := out.Panels[0].Targets[0].Expr; got != extExpr {
		t.Fatalf("默认外部数据源的 AI 面板不应纠偏: %q", got)
	}
	out, _ = sanitizeAIDashFor(spec, "x", "ai", "", dsType)
	if got := out.Panels[0].Targets[0].Expr; !strings.HasPrefix(got, "aiops_net_recv_rate") {
		t.Fatalf("内置 VM 的 AI 面板应纠偏: %q", got)
	}
}

func TestLooksLikeSQLQuery(t *testing.T) {
	for _, s := range []string{"SELECT 1", "  select * from t", "WITH x AS (select 1) select * from x", "show tables", "EXPLAIN SELECT 1"} {
		if !looksLikeSQLQuery(s) {
			t.Errorf("应识别为 SQL: %q", s)
		}
	}
	for _, s := range []string{"up", "sum(rate(x[5m]))", `WITH (f = {job="a"}) up{f}`, "select_total", "with_errors_total", `{job="x"} |= "select"`} {
		if looksLikeSQLQuery(s) {
			t.Errorf("不应识别为 SQL: %q", s)
		}
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-8：NaN/Inf 样本被剔除，面板响应可正常编码
// ---------------------------------------------------------------------------

func TestPromParsersSkipNaNAndInf(t *testing.T) {
	m, ok := parsePromMatrixBody([]byte(`{"status":"success","data":{"result":[{"metric":{"a":"b"},"values":[[1,"1"],[2,"NaN"],[3,"+Inf"],[4,"-Inf"],[5,"2"]]}]}}`))
	if !ok || len(m) != 1 || len(m[0].Points) != 2 {
		t.Fatalf("matrix: ok=%v %+v", ok, m)
	}
	v, ok := parsePromVectorBody([]byte(`{"status":"success","data":{"result":[{"metric":{},"value":[1,"NaN"]},{"metric":{},"value":[1,"+Inf"]},{"metric":{},"value":[1,"7"]}]}}`))
	if !ok || len(v) != 1 || v[0].Value != 7 {
		t.Fatalf("vector: ok=%v %+v", ok, v)
	}
	env := newDashTestEnv(t)
	for _, tc := range []struct {
		path string
		h    http.HandlerFunc
	}{
		{"/api/v1/dashboards/query", env.s.handleDashboardQuery},
		{"/api/v1/dashboards/query-instant", env.s.handleDashboardQueryInstant},
		{"/api/v1/dashboards/query-forecast", env.s.handleDashboardQueryForecast},
	} {
		rr := env.call(t, "boss", http.MethodPost, tc.path, map[string]any{"expr": "x"}, tc.h)
		var out map[string]any
		if rr.Body.Len() == 0 || json.Unmarshal(rr.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: 响应体为空或非 JSON（NaN/Inf 未剔除）: %q", tc.path, rr.Body.String())
		}
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-9：外观资产只在保存成功后回收
// ---------------------------------------------------------------------------

func uploadDashAsset(t *testing.T, env *dashTestEnv, dashID, kind string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("kind", kind)
	fw, _ := mw.CreateFormFile("file", "x.png")
	_, _ = fw.Write(tinyPNG(t))
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/dashboards/"+dashID+"/assets", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: env.token["boss"]})
	req.SetPathValue("id", dashID)
	rr := httptest.NewRecorder()
	env.s.handleUploadDashboardAsset(rr, req)
	return rr
}

func TestDashboardAssetsReclaimedOnlyAfterSave(t *testing.T) {
	env := newDashTestEnv(t)
	saved, err := env.cfg.UpsertDashboard(Dashboard{Name: "appear", Panels: []DashPanel{}})
	if err != nil {
		t.Fatal(err)
	}
	urlOf := func(rr *httptest.ResponseRecorder) string {
		var up struct{ URL string }
		_ = json.Unmarshal(rr.Body.Bytes(), &up)
		if up.URL == "" {
			t.Fatalf("upload failed: %d %s", rr.Code, rr.Body.String())
		}
		return up.URL
	}
	diskOf := func(u string) string {
		id, name, _ := parseDashAssetURL(u)
		return filepath.Join(env.dir, "dashboard-assets", id, name)
	}
	save := func(logo string, rev int64) Dashboard {
		cur, _ := env.cfg.DashboardByID(saved.ID)
		cur.Appearance.LogoURL = logo
		cur.Revision = rev
		rr := env.call(t, "boss", http.MethodPost, "/api/v1/dashboards", cur, env.s.handleUpsertDashboard)
		if rr.Code != http.StatusOK {
			t.Fatalf("save: %d %s", rr.Code, rr.Body.String())
		}
		d, _ := env.cfg.DashboardByID(saved.ID)
		return d
	}
	logo1 := urlOf(uploadDashAsset(t, env, saved.ID, "logo"))
	cur := save(logo1, saved.Revision)
	// 上传新 Logo 但不保存：已保存的 logo1 仍须存在
	logo2 := urlOf(uploadDashAsset(t, env, saved.ID, "logo"))
	if _, err := os.Stat(diskOf(logo1)); err != nil {
		t.Fatalf("上传时不应删除已保存外观引用的文件: %v", err)
	}
	// 保存新 Logo：被替换的 logo1 回收，logo2 保留
	cur = save(logo2, cur.Revision)
	if _, err := os.Stat(diskOf(logo1)); !os.IsNotExist(err) {
		t.Fatalf("被替换的旧 Logo 应在保存后回收, err=%v", err)
	}
	if _, err := os.Stat(diskOf(logo2)); err != nil {
		t.Fatalf("当前 Logo 不应被删除: %v", err)
	}
	// 上传后放弃：新文件在保留期内不被回收，过期后由下一次保存回收
	orphan := urlOf(uploadDashAsset(t, env, saved.ID, "background"))
	cur = save(logo2, cur.Revision)
	if _, err := os.Stat(diskOf(orphan)); err != nil {
		t.Fatalf("保留期内的待保存文件不应被回收: %v", err)
	}
	old := time.Now().Add(-2 * dashAssetOrphanGrace)
	_ = os.Chtimes(diskOf(orphan), old, old)
	cur = save(logo2, cur.Revision)
	if _, err := os.Stat(diskOf(orphan)); !os.IsNotExist(err) {
		t.Fatalf("过期孤儿文件应被回收, err=%v", err)
	}
	// 清除 Logo 并保存：文件回收
	save("", cur.Revision)
	if _, err := os.Stat(diskOf(logo2)); !os.IsNotExist(err) {
		t.Fatalf("清除 Logo 后文件应回收, err=%v", err)
	}
}

func TestDashboardAssetUploadCapsPendingFiles(t *testing.T) {
	env := newDashTestEnv(t)
	saved, err := env.cfg.UpsertDashboard(Dashboard{Name: "cap", Panels: []DashPanel{}})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < dashAssetMaxFilesPerDash; i++ {
		if rr := uploadDashAsset(t, env, saved.ID, "logo"); rr.Code != http.StatusOK {
			t.Fatalf("upload %d: %d %s", i, rr.Code, rr.Body.String())
		}
	}
	if rr := uploadDashAsset(t, env, saved.ID, "logo"); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("超过待保存文件上限应 429，got %d", rr.Code)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-10 / r1-12：事件分析看板用加锁拷贝 + 并发/去重闸门
// ---------------------------------------------------------------------------

func TestAIDashboardFromIncidentScopeAndGates(t *testing.T) {
	env := newDashTestEnv(t)
	idB, _ := env.s.incidents.raise("k-b", "beta down", "critical", "test", "host-b", "beta", "host_down")
	idA, _ := env.s.incidents.raise("k-a", "alpha down", "critical", "test", "host-a", "alpha", "host_down")
	h := env.s.handleAIDashboardFromIncident
	if rr := env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"incident_id": 99999}, h); rr.Code != http.StatusNotFound {
		t.Fatalf("不存在的事件应 404, got %d", rr.Code)
	}
	if rr := env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"incident_id": idB}, h); rr.Code != http.StatusForbidden {
		t.Fatalf("范围外事件应 403, got %d", rr.Code)
	}
	env.cfg.cfg.AI = AIConfig{Enabled: true, Endpoint: "http://127.0.0.1:9", Model: "m"}
	// 同一事件正在生成 → 409（不发起 LLM 调用）
	dashboardAIIncidentInflight.Lock()
	dashboardAIIncidentInflight.ids[idA] = true
	dashboardAIIncidentInflight.Unlock()
	rr := env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"incident_id": idA}, h)
	dashboardAIIncidentInflight.Lock()
	delete(dashboardAIIncidentInflight.ids, idA)
	dashboardAIIncidentInflight.Unlock()
	if rr.Code != http.StatusConflict {
		t.Fatalf("同事件重复生成应 409, got %d %s", rr.Code, rr.Body.String())
	}
	// 并发额度用尽 → 429（非阻塞占满，只归还自己占的份额）
	held := 0
fill:
	for {
		select {
		case dashboardAIJobSem <- struct{}{}:
			held++
		default:
			break fill
		}
	}
	rr = env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"incident_id": idA}, h)
	for i := 0; i < held; i++ {
		<-dashboardAIJobSem
	}
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("并发已满应 429, got %d %s", rr.Code, rr.Body.String())
	}
	dashboardAIIncidentInflight.Lock()
	stale := dashboardAIIncidentInflight.ids[idA]
	dashboardAIIncidentInflight.Unlock()
	if stale {
		t.Fatal("被拒绝的请求不应留下 in-flight 标记")
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-11：GET 不再改写用户亲手设置的展示层
// ---------------------------------------------------------------------------

func TestGetDashboardPreservesUserLayout(t *testing.T) {
	env := newDashTestEnv(t)
	statH := func(source string, userSaves int) int {
		t.Helper()
		d := Dashboard{Name: "l-" + source, Source: source, Panels: []DashPanel{
			{Title: "kpi", Type: "stat", Grid: DashGrid{X: 0, Y: 0, W: 12, H: 8}, Targets: []DashTarget{{Expr: "up"}}},
			{Title: "g", Type: "gauge", Grid: DashGrid{X: 12, Y: 0, W: 12, H: 8}, Targets: []DashTarget{{Expr: "up"}}},
		}}
		saved, err := env.cfg.UpsertDashboard(d)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < userSaves; i++ {
			if saved, err = env.cfg.UpsertDashboardIfRevision(saved, saved.Revision); err != nil {
				t.Fatal(err)
			}
		}
		rr := env.call(t, "boss", http.MethodGet, "/x", nil, env.s.handleGetDashboard, "id", saved.ID)
		var got Dashboard
		_ = json.Unmarshal(rr.Body.Bytes(), &got)
		for _, p := range got.Panels {
			if p.Type == "stat" {
				return p.Grid.H
			}
		}
		t.Fatal("stat panel missing")
		return 0
	}
	if h := statH("", 0); h != 8 {
		t.Fatalf("手工看板的 stat 高度应原样保留，got %d", h)
	}
	if h := statH("grafana:1860", 1); h != 8 {
		t.Fatalf("人工保存过的导入看板应保留用户高度，got %d", h)
	}
	if h := statH("ai", 1); h != 8 {
		t.Fatalf("人工保存过的 AI 看板不应被重排/钳制，got %d", h)
	}
	if h := statH("grafana:1860", 0); h != 4 {
		t.Fatalf("从未人工保存的导入看板仍应惰性修复，got %d", h)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-4：promoteTemplateVarEq 单正则实现与旧实现等价；导入先查上限
// ---------------------------------------------------------------------------

func promoteTemplateVarEqLegacy(expr string, varNames []string) string {
	if expr == "" {
		return expr
	}
	names := varNames
	if len(names) == 0 {
		names = []string{"instance", "host", "job", "node", "ident", "category", "device", "ifname"}
	}
	out := expr
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || strings.HasPrefix(name, "__") {
			continue
		}
		re := regexp.MustCompile(`\b([a-zA-Z_][a-zA-Z0-9_]*)\s*=\s*"(\$\{` + regexp.QuoteMeta(name) + `\}|\$` + regexp.QuoteMeta(name) + `)"`)
		out = re.ReplaceAllString(out, `${1}=~"${2}"`)
	}
	return out
}

func TestPromoteTemplateVarEqMatchesLegacy(t *testing.T) {
	exprs := []string{
		`up{job="$job",instance="${instance}"}`,
		`up{instance=~"$instance"}`,
		`up{job != "$job", env = "$env", x="$instance_x", y="${host}"}`,
		`sum(rate(x{node = "$node",ifname="$ifname"}[5m])) / on() y{category="$category"}`,
		`a{b="$__all"} + c{d="$cust"}`,
		`no vars here`,
		`label_values(up{job="$job"}, instance)`,
	}
	nameSets := [][]string{nil, {"job", "instance"}, {"env", "cust", "__x", " "}, {"node", "ifname", "category", "host"}}
	for _, e := range exprs {
		for _, ns := range nameSets {
			if got, want := promoteTemplateVarEq(e, ns), promoteTemplateVarEqLegacy(e, ns); got != want {
				t.Errorf("expr=%q names=%v\n got=%q\nwant=%q", e, ns, got, want)
			}
		}
	}
}

func TestImportRejectsOversizedDashboardsBeforeHeal(t *testing.T) {
	var panels []string
	for i := 0; i < maxDashboardPanels+1; i++ {
		panels = append(panels, fmt.Sprintf(`{"id":%d,"type":"stat","title":"p","gridPos":{"x":0,"y":%d,"w":6,"h":4},"targets":[{"expr":"up"}]}`, i+1, i*4))
	}
	raw := `{"title":"big","panels":[` + strings.Join(panels, ",") + `]}`
	if _, err := mapGrafanaDashboard([]byte(raw), "", "import"); err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("超量面板应在映射阶段被拒绝: %v", err)
	}
	var vars []string
	for i := 0; i < maxDashboardVars+1; i++ {
		vars = append(vars, fmt.Sprintf(`{"name":"v%d","type":"custom","query":"a,b"}`, i))
	}
	raw = `{"title":"vars","templating":{"list":[` + strings.Join(vars, ",") + `]},"panels":[{"id":1,"type":"stat","title":"p","gridPos":{"w":6,"h":4},"targets":[{"expr":"up"}]}]}`
	if _, err := mapGrafanaDashboard([]byte(raw), "", "import"); err == nil || !strings.Contains(err.Error(), "模板变量") {
		t.Fatalf("超量变量应在映射阶段被拒绝: %v", err)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-3：ai-apply 载荷上限、线性 JSON 抽取、干跑查询数封顶
// ---------------------------------------------------------------------------

func TestExtractObjectContainingKeyIsBounded(t *testing.T) {
	evil := strings.Repeat(`{"panels":`, 40000) // ≈400 KB，旧实现约 20 秒
	start := time.Now()
	_ = extractObjectContainingKey(evil, `"panels"`)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("病态输入耗时 %v，应为线性", d)
	}
	// 正常回复仍能抽取
	ok := "说明 {不是 JSON} 然后 ```\n" + `{"name":"x","panels":[{"title":"a","targets":[{"expr":"up"}]}]}` + "\n```"
	if got := extractJSONObject(ok); !strings.Contains(got, `"panels"`) {
		t.Fatalf("应抽取到看板 JSON: %q", got)
	}
}

func TestApplyDashOptimizeLimits(t *testing.T) {
	env := newDashTestEnv(t)
	saved, err := env.cfg.UpsertDashboard(Dashboard{Name: "opt", Panels: []DashPanel{
		{Title: "a", Type: "stat", Grid: DashGrid{W: 6, H: 4}, Targets: []DashTarget{{Expr: "up"}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	h := env.s.handleApplyDashOptimize
	big := map[string]any{"json": strings.Repeat("x", maxAIDashSpecBytes+1), "preview_only": true}
	if rr := env.call(t, "scoped", http.MethodPost, "/x", big, h, "id", saved.ID); rr.Code != http.StatusBadRequest {
		t.Fatalf("超大载荷应 400, got %d", rr.Code)
	}
	if _, ok := decodeAIDashSpec(strings.Repeat(" ", maxAIDashSpecBytes+1)); ok {
		t.Fatal("decodeAIDashSpec 应拒绝超大输入")
	}
	// 100 个指标面板：干跑最多 40 次即时查询
	var ps []string
	for i := 0; i < 100; i++ {
		ps = append(ps, fmt.Sprintf(`{"title":"p%d","type":"stat","targets":[{"expr":"aiops_cpu_percent"}]}`, i))
	}
	spec := `{"name":"opt","panels":[` + strings.Join(ps, ",") + `]}`
	env.vm.reset()
	rr := env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"json": spec, "preview_only": true}, h, "id", saved.ID)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	calls := env.vm.snapshot()
	if len(calls) == 0 || len(calls) > dashApplyDryRunMaxPanels {
		t.Fatalf("干跑查询数应在 1..%d，实际 %d", dashApplyDryRunMaxPanels, len(calls))
	}
	for _, c := range calls {
		if strings.Join(c.ExtraFilters, ";") != `{host=~"(?:host-a)?"}` {
			t.Fatalf("受限账号的干跑必须带主机过滤: %+v", c)
		}
	}
	// 确认应用：审计记录到账号而非 IP
	rr = env.call(t, "scoped", http.MethodPost, "/x", map[string]any{"json": spec, "expected_revision": saved.Revision}, h, "id", saved.ID)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("apply: %d %s", rr.Code, rr.Body.String())
	}
	found := false
	for _, e := range env.s.store.RecentActivity() {
		if strings.HasPrefix(e.Message, "应用 AI 看板优化") {
			found = true
			if e.Username != "scoped" || e.Actor != "scoped" {
				t.Fatalf("审计应记录账号: %+v", e)
			}
		}
	}
	if !found {
		t.Fatal("缺少应用优化的审计记录")
	}
	// 预览后被删除 → 不复活
	cur, _ := env.cfg.DashboardByID(saved.ID)
	_ = env.cfg.DeleteDashboard(saved.ID)
	_, err = env.cfg.UpsertDashboardIfRevision(cur, cur.Revision)
	if err != errDashboardGone {
		t.Fatalf("want errDashboardGone, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// S06-dashboard-r1-14：一个坏的 LLM 字段不让整张看板校验失败
// ---------------------------------------------------------------------------

func TestSanitizeAIDashClampsHardRejectedFields(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	var opts []string
	for i := 0; i < 600; i++ {
		opts = append(opts, fmt.Sprintf("o%d", i))
	}
	spec := aiDashSpec{
		Name: "clamp",
		Vars: []aiDashVar{
			{Name: "1h", Type: "custom", Options: []string{"a"}},
			{Name: strings.Repeat("v", 80), Type: "custom", Options: opts},
		},
	}
	spec.Panels = append(spec.Panels, aiDashPanel{
		Title: strings.Repeat("标", 200), Type: "gauge", Min: f(100), Max: f(0),
		Options: DashPanelOptions{Sort: "descending"},
		Targets: []aiDashTarget{{Expr: "aiops_cpu_percent", Legend: strings.Repeat("l", 300)}},
	})
	for i := 0; i < maxDashboardPanels+5; i++ {
		spec.Panels = append(spec.Panels, aiDashPanel{Title: "p", Type: "stat", Targets: []aiDashTarget{{Expr: "up"}}})
	}
	d, warns := sanitizeAIDash(spec, "", "ai")
	if err := normalizeDashboard(&d); err != nil {
		t.Fatalf("钳制后应能通过校验: %v", err)
	}
	if len(d.Panels) != maxDashboardPanels {
		t.Fatalf("面板应截到 %d，实为 %d", maxDashboardPanels, len(d.Panels))
	}
	p := d.Panels[0]
	for _, q := range d.Panels {
		if q.Type == "gauge" {
			p = q
		}
	}
	if p.Min != nil || p.Max != nil {
		t.Fatalf("min>=max 应被丢弃: %v %v", p.Min, p.Max)
	}
	if len(warns) == 0 {
		t.Fatal("应给出钳制提示")
	}
	names := map[string]bool{}
	for _, v := range d.Vars {
		names[v.Name] = true
		if len(v.Options) > 500 {
			t.Fatalf("候选值应截到 500: %d", len(v.Options))
		}
	}
	if !names["_1h"] || !names[strings.Repeat("v", 64)] {
		t.Fatalf("非法变量名应被修正: %v", names)
	}
}
