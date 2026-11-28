package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- GET /config 不得泄漏作用域 MCP 令牌 ----

func TestSanitizedConfigMasksMCPScopedTokens(t *testing.T) {
	s := newMCPTestServer(t, AIConfig{
		MCPEnabled:          true,
		MCPToken:            "primary-token-value",
		MCPScopedTokensJSON: `[{"name":"all","token":"scoped-super-secret-token","scopes":[]}]`,
	})
	b, _ := json.Marshal(s.sanitizedConfig())
	if strings.Contains(string(b), "scoped-super-secret-token") {
		t.Fatal("GET /config 返回了作用域 MCP 令牌明文")
	}
	if s.sanitizedConfig().AI.MCPScopedTokensJSON != "****" {
		t.Fatalf("scoped tokens = %q, want ****", s.sanitizedConfig().AI.MCPScopedTokensJSON)
	}
	// 回传脱敏值保存不得覆盖真实令牌
	in := s.sanitizedConfig()
	if err := s.cfg.Set(in); err != nil {
		t.Fatal(err)
	}
	if got := s.cfg.AIConfig().MCPScopedTokensJSON; !strings.Contains(got, "scoped-super-secret-token") {
		t.Fatalf("真实作用域令牌被覆盖: %q", got)
	}
}

// ---- MCP resources/* 必须遵守令牌作用域 ----

func TestHandleMCPResourcesRespectScopes(t *testing.T) {
	s := newMCPTestServer(t, AIConfig{
		MCPEnabled: true,
		MCPToken:   "primary-token",
		MCPScopedTokensJSON: `[{"name":"logs","token":"logs-only-token","scopes":["logs"]},` +
			`{"name":"metrics","token":"metrics-token","scopes":["metrics"]}]`,
	})
	s.store = NewStore() // 资源读取会真正执行 list_hosts / get_duty_context
	rpcErr := func(rr *httptest.ResponseRecorder) map[string]any {
		var env map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &env)
		e, _ := env["error"].(map[string]any)
		return e
	}
	for _, uri := range []string{"aiops://overview", "aiops://duty"} {
		rr := mcpPOST(t, s, "logs-only-token",
			`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"`+uri+`"}}`, "")
		if rpcErr(rr) == nil {
			t.Fatalf("logs 作用域令牌不应能读取 %s: %s", uri, rr.Body.String())
		}
	}
	rr := mcpPOST(t, s, "logs-only-token", `{"jsonrpc":"2.0","id":2,"method":"resources/list"}`, "")
	if strings.Contains(rr.Body.String(), "aiops://") {
		t.Fatalf("resources/list 不应向 logs 令牌列出越权资源: %s", rr.Body.String())
	}
	// metrics 作用域含 list_hosts → overview 可读，duty 不可读
	rr = mcpPOST(t, s, "metrics-token", `{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"aiops://overview"}}`, "")
	if rpcErr(rr) != nil {
		t.Fatalf("metrics 令牌应能读取 overview: %s", rr.Body.String())
	}
	rr = mcpPOST(t, s, "metrics-token", `{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"aiops://duty"}}`, "")
	if rpcErr(rr) == nil {
		t.Fatalf("metrics 令牌不应能读取 duty: %s", rr.Body.String())
	}
	rr = mcpPOST(t, s, "primary-token", `{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"aiops://duty"}}`, "")
	if rpcErr(rr) != nil {
		t.Fatalf("主令牌应能读取 duty: %s", rr.Body.String())
	}
}

// ---- MCP 鉴权失败限流 + SSE 并发上限 ----

func TestHandleMCPFailedAuthIsThrottled(t *testing.T) {
	s := newMCPTestServer(t, AIConfig{MCPEnabled: true, MCPToken: "the-real-token"})
	for i := 0; i < mcpAuthMaxFailures; i++ {
		if rr := mcpPOST(t, s, fmt.Sprintf("guess-%d", i), `{"jsonrpc":"2.0","id":1,"method":"ping"}`, ""); rr.Code != http.StatusUnauthorized {
			t.Fatalf("guess %d: want 401 got %d", i, rr.Code)
		}
	}
	if rr := mcpPOST(t, s, "guess-x", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, ""); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("超过失败阈值后应 429，got %d", rr.Code)
	}
	// 封禁期内正确令牌也返回 429，不给猜测者留判定口子
	if rr := mcpPOST(t, s, "the-real-token", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, ""); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("封禁期内应一律 429，got %d", rr.Code)
	}
	// 其它 IP 不受影响
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.RemoteAddr = "198.51.100.7:4444"
	req.Header.Set("Authorization", "Bearer the-real-token")
	rr := httptest.NewRecorder()
	s.handleMCP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("其它来源 IP 不应被封禁，got %d", rr.Code)
	}
}

func TestHandleMCPGetSSEConcurrencyCapped(t *testing.T) {
	s := newMCPTestServer(t, AIConfig{MCPEnabled: true, MCPToken: "sse-cap-token", MCPRateLimitPerMin: 1000})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	recs := make([]*lockedRecorder, mcpMaxSSEPerToken)
	for i := 0; i < mcpMaxSSEPerToken; i++ {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/mcp", nil)
		req.Header.Set("Authorization", "Bearer sse-cap-token")
		recs[i] = &lockedRecorder{rec: httptest.NewRecorder()}
		wg.Add(1)
		go func(lw *lockedRecorder, r *http.Request) {
			defer wg.Done()
			s.handleMCP(lw, r)
		}(recs[i], req)
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, lw := range recs {
		for !strings.Contains(lw.body(), "event: endpoint") && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mcp", nil)
	req.Header.Set("Authorization", "Bearer sse-cap-token")
	rr := httptest.NewRecorder()
	s.handleMCP(rr, req) // 第 5 条应立即被拒绝（不会阻塞）
	if rr.Code != http.StatusTooManyRequests {
		cancel()
		wg.Wait()
		t.Fatalf("超过每令牌 SSE 并发上限应 429，got %d", rr.Code)
	}
	cancel()
	wg.Wait()
	// 连接关闭后名额全部释放
	g := s.mcpAccess()
	g.mu.Lock()
	open := len(g.streams)
	g.mu.Unlock()
	if open != 0 {
		t.Fatalf("流关闭后 SSE 名额未释放: %d", open)
	}
}

// ---- MCP Client：有状态服务端（会话 + 过期）与 SSE 通知 ----

func newStatefulMCPMock(t *testing.T) (*httptest.Server, *struct {
	mu        sync.Mutex
	inits     int
	sessions  map[string]bool
	expireNow bool
}) {
	t.Helper()
	st := &struct {
		mu        sync.Mutex
		inits     int
		sessions  map[string]bool
		expireNow bool
	}{sessions: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string          `json:"method"`
			ID     json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		st.mu.Lock()
		defer st.mu.Unlock()
		if req.Method == "initialize" {
			st.inits++
			sid := fmt.Sprintf("sess-%d", st.inits)
			st.sessions[sid] = true
			w.Header().Set("Mcp-Session-Id", sid)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcpClientProtocolVersion, "capabilities": map[string]any{}}})
			return
		}
		sid := r.Header.Get("Mcp-Session-Id")
		if sid == "" {
			http.Error(w, "Bad Request: No valid session ID provided", http.StatusBadRequest)
			return
		}
		if st.expireNow {
			delete(st.sessions, sid)
			st.expireNow = false
		}
		if !st.sessions[sid] {
			http.Error(w, "Session not found", http.StatusNotFound)
			return
		}
		switch req.Method {
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{"name": "echo", "inputSchema": map[string]any{"type": "object"}}}}})
		case "tools/call":
			// 先推一条进度通知，再给真正的响应（SSE）
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", `{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`)
			resp, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "hello-" + sid}}}})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", resp)
		default:
			http.Error(w, "unknown", http.StatusBadRequest)
		}
	}))
	return srv, st
}

func TestMCPClientInitializesWithSyncedToolsAndRecoversExpiredSession(t *testing.T) {
	srv, st := newStatefulMCPMock(t)
	defer srv.Close()
	cfg := MCPClientConfig{ID: "stateful", Name: "stateful", Enabled: true, URL: srv.URL, TimeoutSec: 5,
		SyncedTools: []MCPSyncedTool{{Name: "echo"}}}
	mgr := newMCPClientManager()
	if err := mgr.Reload(encodeMCPClientsJSON([]MCPClientConfig{cfg})); err != nil {
		t.Fatal(err)
	}
	out, err := mgr.Call(context.Background(), "stateful", "echo", nil)
	if err != nil {
		t.Fatalf("已同步工具缓存时仍须先握手: %v", err)
	}
	if !strings.Contains(out, "hello-sess-1") {
		t.Fatalf("call result = %q（SSE 通知被误当成响应？）", out)
	}
	st.mu.Lock()
	st.expireNow = true
	st.mu.Unlock()
	out, err = mgr.Call(context.Background(), "stateful", "echo", nil)
	if err != nil {
		t.Fatalf("会话过期后应自动重新握手并重试: %v", err)
	}
	if !strings.Contains(out, "hello-sess-2") {
		t.Fatalf("重试应使用新会话: %q", out)
	}
	st.mu.Lock()
	inits := st.inits
	st.mu.Unlock()
	if inits != 2 {
		t.Fatalf("initialize 次数 = %d, want 2", inits)
	}
}

func TestMCPClientConcurrentCallsAndListing(t *testing.T) {
	srv, _ := newStatefulMCPMock(t)
	defer srv.Close()
	cfg := MCPClientConfig{ID: "conc", Name: "conc", Enabled: true, URL: srv.URL, TimeoutSec: 5}
	mgr := newMCPClientManager()
	if err := mgr.Reload(encodeMCPClientsJSON([]MCPClientConfig{cfg})); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if _, err := mgr.Call(context.Background(), "conc", "echo", nil); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			_ = mgr.ListBridgedTools()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发调用失败: %v", err)
	}
	if n := len(mgr.ListBridgedTools()); n != 1 {
		t.Fatalf("工具缓存 = %d, want 1", n)
	}
}

func TestExtractJSONFromSSESkipsNotifications(t *testing.T) {
	body := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":6,\"result\":{\"x\":1}}\n\n" +
		"event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"x\":2}}\n\n"
	got, err := extractJSONFromSSE([]byte(body), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"x":2`) {
		t.Fatalf("应返回 id=7 的响应: %s", got)
	}
	if _, err := extractJSONFromSSE([]byte("data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"), 1); err == nil {
		t.Fatal("只有通知没有响应时应报错")
	}
}

// ---- MCP Client 配置脱敏 ----

func TestMaskMCPClientsJSONForAPIURLAndHeaders(t *testing.T) {
	raw := `[{"id":"a1","name":"A","url":"https://u:pw@mcp.example.com/mcp/sk1234567890abcdefXYZ/sse?api_key=topsecret&mode=ro",` +
		`"headers":{"Cookie":"sid=abc","Proxy-Authorization":"Basic zzz","X-Auth":"aaa","X-Debug":"1"},` +
		`"last_sync_error":"Post \"https://u:pw@mcp.example.com/mcp/sk1234567890abcdefXYZ/sse?api_key=topsecret&mode=ro\": dial tcp: refused"}]`
	masked := maskMCPClientsJSONForAPI(raw)
	for _, leak := range []string{"topsecret", "sk1234567890abcdefXYZ", "sid=abc", "Basic zzz", ":pw@", `"aaa"`} {
		if strings.Contains(masked, leak) {
			t.Errorf("脱敏结果泄漏 %q: %s", leak, masked)
		}
	}
	list, err := parseMCPClientsJSON(masked)
	if err != nil || len(list) != 1 {
		t.Fatalf("parse: %v", err)
	}
	if list[0].Headers["X-Debug"] != "1" {
		t.Errorf("非敏感 header 被改动: %v", list[0].Headers)
	}
	if !strings.HasPrefix(list[0].URL, "https://****@mcp.example.com/mcp/****/sse?") {
		t.Errorf("URL 脱敏格式: %q", list[0].URL)
	}
	// 原样回传 → 合并还原
	merged := mergeMCPClientsJSON(masked, raw)
	ml, _ := parseMCPClientsJSON(merged)
	if len(ml) != 1 || ml[0].URL != "https://u:pw@mcp.example.com/mcp/sk1234567890abcdefXYZ/sse?api_key=topsecret&mode=ro" {
		t.Fatalf("回传脱敏 URL 未还原: %+v", ml)
	}
	if ml[0].Headers["Cookie"] != "sid=abc" {
		t.Fatalf("回传脱敏 Cookie 未还原: %v", ml[0].Headers)
	}
}

func TestRestoreMaskedMCPURLKeepsEdits(t *testing.T) {
	saved := "https://mcp.example.com/mcp/sk1234567890abcdefXYZ/sse?api_key=topsecret&mode=ro"
	in := "https://mcp2.example.com/mcp/****/sse?api_key=****&mode=rw"
	want := "https://mcp2.example.com/mcp/sk1234567890abcdefXYZ/sse?api_key=topsecret&mode=rw"
	if got := restoreMaskedMCPURL(in, saved); got != want {
		t.Fatalf("restore = %q, want %q", got, want)
	}
	if got := restoreMaskedMCPURL("https://x.example.com/mcp", saved); got != "https://x.example.com/mcp" {
		t.Fatalf("未打码的新 URL 应原样保留: %q", got)
	}
	if got := maskMCPURLForAPI("https://mcp.example.com/v1/mcp"); got != "https://mcp.example.com/v1/mcp" {
		t.Fatalf("无凭据的 URL 不应被改动: %q", got)
	}
}

func TestMergeOneMCPClientRestoresMaskedURL(t *testing.T) {
	saved := `[{"id":"a1","name":"A","enabled":true,"url":"https://mcp.example.com/sse?token=abc123","headers":{}}]`
	c := MCPClientConfig{ID: "a1", Name: "A", URL: "https://mcp.example.com/sse?token=****"}
	got := mergeOneMCPClientWithSaved(c, saved)
	if got.URL != "https://mcp.example.com/sse?token=abc123" {
		t.Fatalf("测试/同步前未还原 URL: %q", got.URL)
	}
}

func TestMCPURLOrigin(t *testing.T) {
	if got := mcpURLOrigin("https://u:p@h.example.com:8443/mcp/secret?k=v"); got != "https://h.example.com:8443" {
		t.Fatalf("origin = %q", got)
	}
}

// ---- 安全发现处置：主机范围 ----

func TestSecurityFindingUpdateRejectsForeignKeyWithInScopeHostID(t *testing.T) {
	s, tok := scopedOperatorServer(t)
	key := hostFindingKey("host-b", HostFinding{ID: "cve-1", Category: "cve", Title: "x", Detail: "d"})
	body := `{"key":"` + key + `","host_id":"host-a","scope":"host","status":"resolved"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/security/findings/status", strings.NewReader(body))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleUpdateSecurityFindingState(rr, req)
	if rr.Code != http.StatusBadRequest && rr.Code != http.StatusForbidden {
		t.Fatalf("范围内 host_id + 范围外 key：want 400/403 got %d body=%s", rr.Code, rr.Body.String())
	}
	if _, ok := s.secFindings.get(key); ok {
		t.Fatal("范围外主机的处置状态被写入")
	}
	// 非 host:/web: 前缀的 key 直接拒绝
	req = httptest.NewRequest(http.MethodPost, "/api/v1/security/findings/status",
		strings.NewReader(`{"key":"weird:host-b:x","status":"resolved"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr = httptest.NewRecorder()
	s.handleUpdateSecurityFindingState(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("非法 key 前缀 want 400 got %d", rr.Code)
	}
	// 范围内的 key（带或不带 host_id）照常可写
	okKey := hostFindingKey("host-a", HostFinding{ID: "cve-2", Category: "cve", Title: "y", Detail: "d"})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/security/findings/status",
		strings.NewReader(`{"key":"`+okKey+`","host_id":"host-a","status":"ack"}`))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr = httptest.NewRecorder()
	s.handleUpdateSecurityFindingState(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("范围内 key 应可写: %d %s", rr.Code, rr.Body.String())
	}
	if st, ok := s.secFindings.get(okKey); !ok || st.Scope != "host" {
		t.Fatalf("状态未写入或 scope 未按 key 归一: %+v", st)
	}
}

func TestListSecurityFindingStatesFiltersHostScope(t *testing.T) {
	s, tok := scopedOperatorServer(t)
	keyA := hostFindingKey("host-a", HostFinding{ID: "cve-a", Category: "cve", Title: "a"})
	keyB := hostFindingKey("host-b", HostFinding{ID: "cve-b", Category: "cve", Title: "b"})
	webKey := webFindingKey("t1", "tpl", "https://x/", "")
	for _, k := range []string{keyA, keyB, webKey} {
		if _, err := s.secFindings.upsert(k, "host", "ack", "note", "admin"); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/security/findings/status", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleListSecurityFindingStates(rr, req)
	if strings.Contains(rr.Body.String(), "host-b") {
		t.Fatalf("受限账号看到了范围外主机的处置记录: %s", rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "host-a") || !strings.Contains(rr.Body.String(), "web:t1") {
		t.Fatalf("范围内记录 / web 记录应保留: %s", rr.Body.String())
	}
}

// ---- 安全总览：主机范围 + 已删除主机/目标 ----

func TestSecurityOverviewScopedAndSkipsDeleted(t *testing.T) {
	s, tok := scopedOperatorServer(t)
	dir := t.TempDir()
	s.hostSec = newHostSecurityManager(filepath.Join(dir, "hs"))
	s.webSec = newWebScanManager(filepath.Join(dir, "ws"), 1)
	crit := func(n int) []HostFinding {
		out := make([]HostFinding, n)
		for i := range out {
			out[i] = HostFinding{Level: "critical", Category: "cve", ID: fmt.Sprintf("c%d", i), Title: "t"}
		}
		return out
	}
	now := time.Now().Unix()
	s.hostSec.mu.Lock()
	for _, sc := range []*HostScanResult{
		{ID: "hs-a", HostID: "host-a", Status: "completed", FinishedAt: now, Findings: crit(1)},
		{ID: "hs-b", HostID: "host-b", Status: "completed", FinishedAt: now, Findings: crit(2)},
		{ID: "hs-gone", HostID: "host-gone", Status: "completed", FinishedAt: now, Findings: crit(5)},
	} {
		s.hostSec.lastByHost[sc.HostID] = sc
		s.hostSec.scans = append(s.hostSec.scans, sc)
	}
	s.hostSec.scans = append(s.hostSec.scans, &HostScanResult{ID: "hs-run", HostID: "host-b", Status: "running", StartedAt: now})
	s.hostSec.mu.Unlock()

	s.cfg.mu.Lock()
	s.cfg.cfg.WebSecurity.Targets = []WebScanTarget{{ID: "t1", Name: "t1", BaseURL: "https://t1.example.com"}}
	s.cfg.mu.Unlock()
	s.webSec.mu.Lock()
	s.webSec.scans = append(s.webSec.scans,
		&WebScanResult{ID: "w1", TargetID: "t1", Status: "completed", FinishedAt: now, Findings: []WebFinding{{Severity: "high", TemplateID: "x"}}},
		&WebScanResult{ID: "w2", TargetID: "t-deleted", Status: "completed", FinishedAt: now, Findings: []WebFinding{{Severity: "critical", TemplateID: "y"}}},
	)
	s.webSec.mu.Unlock()

	get := func(withSession bool) map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/security/overview", nil)
		if withSession {
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		}
		rr := httptest.NewRecorder()
		s.handleSecurityOverview(rr, req)
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v %s", err, rr.Body.String())
		}
		return out
	}
	scoped := get(true)
	if scoped["host_open_critical"].(float64) != 1 {
		t.Fatalf("受限账号的主机危急数应只含 host-a: %v", scoped["host_open_critical"])
	}
	if scans := scoped["scans"].(map[string]any); scans["host_running"].(float64) != 0 {
		t.Fatalf("受限账号不应看到范围外主机的运行中扫描: %v", scans)
	}
	all := get(false)
	if all["host_open_critical"].(float64) != 3 {
		t.Fatalf("已删除主机不应计入: host_open_critical=%v", all["host_open_critical"])
	}
	if all["web_open_critical"].(float64) != 0 || all["web_open_high"].(float64) != 1 {
		t.Fatalf("已删除 Web 目标不应计入: crit=%v high=%v", all["web_open_critical"], all["web_open_high"])
	}
}

// ---- 合规汇总按读取时的处置状态重算 ----

func TestHostScanGetRecomputesComplianceFromDispositions(t *testing.T) {
	s, tok := scopedOperatorServer(t)
	s.hostSec = newHostSecurityManager(filepath.Join(t.TempDir(), "hs"))
	findings := annotateCompliance([]HostFinding{
		{ID: "acct_empty_password", Category: "account", Level: "high", Title: "empty pw"},
		{ID: "win_smb1", Category: "windows", Level: "medium", Title: "smb1"},
	})
	scan := &HostScanResult{ID: "hs-c", HostID: "host-a", Status: "completed", FinishedAt: time.Now().Unix(),
		Findings: findings, Compliance: summarizeCompliance(findings)}
	before := scan.Compliance["PCI-DSS"]
	if before < 2 {
		t.Fatalf("fixture: PCI-DSS = %d", before)
	}
	s.hostSec.mu.Lock()
	s.hostSec.scans = append(s.hostSec.scans, scan)
	s.hostSec.lastByHost["host-a"] = scan
	s.hostSec.mu.Unlock()
	if _, err := s.secFindings.upsert(hostFindingKey("host-a", findings[1]), "host", "false_positive", "", "op"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.secFindings.upsert(hostFindingKey("host-a", findings[0]), "host", "ack", "", "op"); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/security/host/scans/hs-c", nil)
	req.SetPathValue("id", "hs-c")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleHostSecurityScanGet(rr, req)
	var got HostScanResult
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v %s", err, rr.Body.String())
	}
	if got.Compliance["PCI-DSS"] != 0 {
		t.Fatalf("误报/已确认后合规计数应下降为 0，got %v", got.Compliance)
	}
}

// ---- 安全告警事件单：按主体稳定去重，扫描干净后自动恢复 ----

func newAlertBridgeTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := newTestConfigStore(t)
	cfg.mu.Lock()
	cfg.cfg.AlertsEnabled = true
	cfg.mu.Unlock()
	store := NewStore()
	return &Server{cfg: cfg, store: store, notifier: NewNotifier(store, cfg), incidents: newIncidentManager()}
}

func openIncidentsWithKey(s *Server, key string) int {
	n := 0
	for _, inc := range s.incidents.List() {
		if inc.Key == key && inc.Status != "resolved" {
			n++
		}
	}
	return n
}

func TestHostSecurityIncidentStablePerHostAndResolves(t *testing.T) {
	s := newAlertBridgeTestServer(t)
	host := "host-inc-" + t.Name()
	critScan := func(id string) *HostScanResult {
		return &HostScanResult{ID: id, HostID: host, Status: "completed",
			Findings: []HostFinding{{Level: "critical", Category: "cve", ID: "CVE-1", Title: "rce"}}}
	}
	s.notifyHostSecurityScanCompleted(critScan("scan-1"))
	secAlertMu.Lock()
	delete(secAlertSeen, "host_security|"+host+"|critical") // 模拟 30 分钟后再次扫描
	secAlertMu.Unlock()
	s.notifyHostSecurityScanCompleted(critScan("scan-2"))
	key := securityIncidentKey(host, "host_security")
	if n := openIncidentsWithKey(s, key); n != 1 {
		t.Fatalf("持续存在的危急项应复用同一事件单，open=%d", n)
	}
	total := 0
	for _, inc := range s.incidents.List() {
		if inc.HostID == host {
			total++
		}
	}
	if total != 1 {
		t.Fatalf("每次扫描都新开了事件单: %d", total)
	}
	s.notifyHostSecurityScanCompleted(&HostScanResult{ID: "scan-3", HostID: host, Status: "completed"})
	if n := openIncidentsWithKey(s, key); n != 0 {
		t.Fatalf("扫描已无危急项时事件单应自动恢复，open=%d", n)
	}
}

func TestSlowSQLIncidentStableAndResolves(t *testing.T) {
	s := newAlertBridgeTestServer(t)
	c := MySQLConnection{ID: "db-" + t.Name(), Name: "db"}
	critRep := func(id string) *SlowSQLReport {
		return &SlowSQLReport{ID: id, Status: "completed", Items: []SlowSQLItem{{AvgLatencyMs: 5000, SumLatencyMs: 90000, Schema: "s"}}}
	}
	s.notifySlowSQLReport(c, critRep("r1"))
	secAlertMu.Lock()
	delete(secAlertSeen, "slow_sql|"+c.ID+"|critical")
	secAlertMu.Unlock()
	s.notifySlowSQLReport(c, critRep("r2"))
	key := securityIncidentKey("mysql:"+c.ID, "slow_sql")
	if n := openIncidentsWithKey(s, key); n != 1 {
		t.Fatalf("慢 SQL 事件单应按数据源复用，open=%d", n)
	}
	s.notifySlowSQLReport(c, &SlowSQLReport{ID: "r3", Status: "completed"})
	if n := openIncidentsWithKey(s, key); n != 0 {
		t.Fatalf("报告无危急项时事件单应恢复，open=%d", n)
	}
}

// Web 扫描在 30 分钟告警去重窗口内复扫时，风险上升趋势预警仍须评估。
func TestWebBaselineWarningNotSuppressedByDedupe(t *testing.T) {
	s := newAlertBridgeTestServer(t)
	target := "t-trend-" + t.Name()
	shouldAlertSecurity("web_security|"+target+"|warning", time.Now().Unix()) // 窗口内已告警过
	s.notifyWebSecurityScanCompleted(&WebScanResult{ID: "w-2", TargetID: target, TargetName: "site", Status: "completed",
		Findings:     []WebFinding{{Severity: "high", TemplateID: "x", Name: "x"}},
		BaselineDiff: &ScanBaselineDiff{Added: 3}})
	found := 0
	for _, inc := range s.incidents.List() {
		if inc.Key == "sec_trend:web_security:"+target {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("去重窗口内的复扫应仍评估趋势预警，found=%d", found)
	}
}

// ---- CSRF：OIDC 管理配置写接口不得豁免 Origin 校验 ----

func TestCSRFOriginCheckCoversOIDCConfigWrite(t *testing.T) {
	s := &Server{cfg: newTestConfigStore(t)}
	h := s.csrfOriginMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/oidc/config", strings.NewReader(`{"issuer":"https://evil"}`))
	req.Host = "panel.example.com"
	req.Header.Set("Origin", "https://evil.example.com")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("跨站 POST OIDC 配置应 403，got %d", rr.Code)
	}
	// 公开的 OIDC 回调是 GET，照常放行
	req = httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=x", nil)
	req.Host = "panel.example.com"
	req.Header.Set("Origin", "https://idp.example.org")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("OIDC 回调 GET 应放行，got %d", rr.Code)
	}
}

// ---- WebSocket 探测：IPv6 字面量补默认端口 ----

func TestWSDialAddrIPv6(t *testing.T) {
	cases := map[string]string{
		"ws://[2001:db8::1]/path": "[2001:db8::1]:80",
		"wss://[::1]/x":           "[::1]:443",
		"wss://[::1]:8443/x":      "[::1]:8443",
		"ws://example.com/ws":     "example.com:80",
		"wss://example.com:9443/": "example.com:9443",
	}
	for raw, want := range cases {
		u, _ := url.Parse(raw)
		if got := wsDialAddr(u); got != want {
			t.Errorf("wsDialAddr(%s) = %q, want %q", raw, got, want)
		}
	}
}
