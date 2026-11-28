package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// ============================================================================
// MCP Client —— 本平台作为 Client 连接外部 MCP Server（Streamable HTTP）。
// 将外部 tools/list 桥接为 SreyunTool，供 Hermes 对话 / 看板 / 诊断调用。
// ============================================================================

const (
	mcpClientProtocolVersion = "2025-06-18"
	mcpClientMaxBodyBytes    = 4 << 20 // 4 MiB
	mcpClientDefaultTimeout  = 30
)

// MCPClientConfig is one external MCP Server entry stored in AIConfig.MCPClientsJSON.
type MCPClientConfig struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Enabled       bool              `json:"enabled"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers,omitempty"`
	TimeoutSec    int               `json:"timeout_sec,omitempty"`
	ToolAllowlist []string          `json:"tool_allowlist,omitempty"`
	ToolBlocklist []string          `json:"tool_blocklist,omitempty"`
	SyncedTools   []MCPSyncedTool   `json:"synced_tools,omitempty"`
	LastSyncUnix  int64             `json:"last_sync_unix,omitempty"`
	LastSyncError string            `json:"last_sync_error,omitempty"`
}

// MCPSyncedTool is a cached tools/list entry for UI preview.
type MCPSyncedTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Blocked     bool   `json:"blocked,omitempty"`
}

var reDangerousMCPTool = regexp.MustCompile(`(?i)(write|delete|drop|exec|execute|shell|bash|rm\b|kill|truncate|update|insert|create|apply|deploy|mutate|grant|revoke)`)

func parseMCPClientsJSON(raw string) ([]MCPClientConfig, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var list []MCPClientConfig
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("mcp_clients_json 非法: %w", err)
	}
	for i := range list {
		normalizeMCPClient(&list[i])
	}
	return list, nil
}

func normalizeMCPClient(c *MCPClientConfig) {
	if c == nil {
		return
	}
	c.ID = sanitizeMCPClientID(c.ID)
	c.Name = strings.TrimSpace(c.Name)
	c.URL = strings.TrimSpace(c.URL)
	if c.TimeoutSec <= 0 {
		c.TimeoutSec = mcpClientDefaultTimeout
	}
	if c.TimeoutSec > 300 {
		c.TimeoutSec = 300
	}
	if c.Headers == nil {
		c.Headers = map[string]string{}
	}
	if c.ID == "" {
		c.ID = genMCPClientID(c.Name, c.URL)
	}
	if c.Name == "" {
		c.Name = c.ID
	}
}

func sanitizeMCPClientID(id string) string {
	id = strings.TrimSpace(strings.ToLower(id))
	var b strings.Builder
	for _, r := range id {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func genMCPClientID(name, url string) string {
	_ = url
	base := sanitizeMCPClientID(name)
	if base == "" {
		base = "mcp"
	}
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return base + "_" + hex.EncodeToString(buf[:])
}

func encodeMCPClientsJSON(list []MCPClientConfig) string {
	if len(list) == 0 {
		return ""
	}
	b, err := json.Marshal(list)
	if err != nil {
		return ""
	}
	return string(b)
}

// maskMCPClientsJSONForAPI redacts secrets for browser GET (viewer+ can read the
// AI config and /config): token-like header values, and credentials embedded in
// the server URL (userinfo, query values, secret-looking path segments — many
// hosted MCP servers authenticate with https://host/mcp/<key>/sse or ?api_key=).
func maskMCPClientsJSONForAPI(raw string) string {
	list, err := parseMCPClientsJSON(raw)
	if err != nil || len(list) == 0 {
		if strings.TrimSpace(raw) != "" {
			return "****"
		}
		return ""
	}
	for i := range list {
		list[i] = maskOneMCPClient(list[i])
	}
	return encodeMCPClientsJSON(list)
}

// maskOneMCPClient returns a copy of c that is safe to send to the browser.
func maskOneMCPClient(c MCPClientConfig) MCPClientConfig {
	out := c
	out.Headers = make(map[string]string, len(c.Headers))
	for k, v := range c.Headers {
		if v != "" && (headerLooksSecret(k) || strings.Contains(v, "****")) {
			out.Headers[k] = "****"
		} else {
			out.Headers[k] = v
		}
	}
	out.URL = maskMCPURLForAPI(c.URL)
	if out.URL != c.URL && out.LastSyncError != "" {
		// Transport errors quote the request URL (password-stripped by net/http).
		out.LastSyncError = strings.ReplaceAll(out.LastSyncError, c.URL, out.URL)
		if u, err := url.Parse(c.URL); err == nil {
			out.LastSyncError = strings.ReplaceAll(out.LastSyncError, u.Redacted(), out.URL)
		}
	}
	return out
}

func headerLooksSecret(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	if low == "" {
		return false
	}
	for _, kw := range []string{"auth", "token", "secret", "password", "passwd", "key", "cookie", "session", "credential", "signature"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

const mcpURLMask = "****"

// mcpPathSegmentLooksSecret flags path segments that look like embedded keys
// (long, mixing letters and digits, e.g. UUIDs or sk-… style tokens).
func mcpPathSegmentLooksSecret(seg string) bool {
	if len(seg) < 16 {
		return false
	}
	hasLetter, hasDigit := false, false
	for _, r := range seg {
		switch {
		case r >= '0' && r <= '9':
			hasDigit = true
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
			hasLetter = true
		case r == '-' || r == '_' || r == '.' || r == '~':
		default:
			return false
		}
	}
	return hasLetter && hasDigit
}

// maskMCPURLForAPI redacts credentials carried in an MCP server URL. The
// result keeps scheme/host/route so the UI stays readable; restoreMaskedMCPURL
// puts the saved values back when the browser submits it unchanged.
func maskMCPURLForAPI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return mcpURLMask
	}
	var b strings.Builder
	if u.Scheme != "" {
		b.WriteString(u.Scheme)
		b.WriteString("://")
	}
	if u.User != nil {
		b.WriteString(mcpURLMask)
		b.WriteByte('@')
	}
	b.WriteString(u.Host)
	path := u.EscapedPath()
	if path != "" {
		segs := strings.Split(path, "/")
		for i, seg := range segs {
			if mcpPathSegmentLooksSecret(seg) {
				segs[i] = mcpURLMask
			}
		}
		b.WriteString(strings.Join(segs, "/"))
	}
	if u.RawQuery != "" {
		pairs := strings.Split(u.RawQuery, "&")
		for i, p := range pairs {
			if k, _, ok := strings.Cut(p, "="); ok {
				pairs[i] = k + "=" + mcpURLMask
			}
		}
		b.WriteByte('?')
		b.WriteString(strings.Join(pairs, "&"))
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(u.EscapedFragment())
	}
	return b.String()
}

// restoreMaskedMCPURL undoes maskMCPURLForAPI against the saved URL: masked
// userinfo, path segments (same position) and query values (same key) take the
// saved value, while anything the admin actually edited is kept.
func restoreMaskedMCPURL(in, saved string) string {
	in = strings.TrimSpace(in)
	saved = strings.TrimSpace(saved)
	if !strings.Contains(in, mcpURLMask) || saved == "" {
		return in
	}
	if in == maskMCPURLForAPI(saved) {
		return saved
	}
	iu, err1 := url.Parse(in)
	su, err2 := url.Parse(saved)
	if err1 != nil || err2 != nil {
		return saved
	}
	var b strings.Builder
	if iu.Scheme != "" {
		b.WriteString(iu.Scheme)
		b.WriteString("://")
	}
	if iu.User != nil {
		// Username() is unescaped; String() would render the mask as %2A%2A%2A%2A.
		if iu.User.Username() == mcpURLMask && su.User != nil {
			b.WriteString(su.User.String())
		} else {
			b.WriteString(iu.User.String())
		}
		b.WriteByte('@')
	}
	b.WriteString(iu.Host)
	if p := iu.EscapedPath(); p != "" {
		inSegs := strings.Split(p, "/")
		savedSegs := strings.Split(su.EscapedPath(), "/")
		for i, seg := range inSegs {
			if seg == mcpURLMask && i < len(savedSegs) {
				inSegs[i] = savedSegs[i]
			}
		}
		b.WriteString(strings.Join(inSegs, "/"))
	}
	if iu.RawQuery != "" {
		savedQ := map[string]string{}
		for _, p := range strings.Split(su.RawQuery, "&") {
			if k, v, ok := strings.Cut(p, "="); ok {
				if _, dup := savedQ[k]; !dup {
					savedQ[k] = v
				}
			}
		}
		pairs := strings.Split(iu.RawQuery, "&")
		for i, p := range pairs {
			if k, v, ok := strings.Cut(p, "="); ok && v == mcpURLMask {
				if sv, has := savedQ[k]; has {
					pairs[i] = k + "=" + sv
				}
			}
		}
		b.WriteByte('?')
		b.WriteString(strings.Join(pairs, "&"))
	}
	if iu.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(iu.EscapedFragment())
	}
	return b.String()
}

// mcpURLOrigin returns scheme://host for display in places (LLM prompts,
// inventories) that only need to identify the server, never its credentials.
func mcpURLOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return mcpURLMask
	}
	return u.Scheme + "://" + u.Host
}

// mergeMCPClientsJSON merges inbound (possibly masked) clients with saved secrets.
func mergeMCPClientsJSON(incoming, saved string) string {
	incoming = strings.TrimSpace(incoming)
	if incoming == "" {
		return ""
	}
	if strings.Contains(incoming, "****") && !strings.HasPrefix(strings.TrimSpace(incoming), "[") {
		return saved
	}
	inList, err := parseMCPClientsJSON(incoming)
	if err != nil {
		if strings.TrimSpace(saved) != "" {
			return saved
		}
		return incoming
	}
	savedList, _ := parseMCPClientsJSON(saved)
	savedByID := map[string]MCPClientConfig{}
	for _, c := range savedList {
		savedByID[c.ID] = c
	}
	for i := range inList {
		old, ok := savedByID[inList[i].ID]
		if !ok {
			continue
		}
		if inList[i].Headers == nil {
			inList[i].Headers = map[string]string{}
		}
		for k, v := range inList[i].Headers {
			if v == "" || strings.Contains(v, "****") {
				if ov, ok2 := old.Headers[k]; ok2 && ov != "" {
					inList[i].Headers[k] = ov
				}
			}
		}
		// GET 返回的 URL 已脱敏（userinfo / 查询参数值 / 疑似密钥的路径段）。
		inList[i].URL = restoreMaskedMCPURL(inList[i].URL, old.URL)
		if len(inList[i].SyncedTools) == 0 && len(old.SyncedTools) > 0 {
			inList[i].SyncedTools = old.SyncedTools
			inList[i].LastSyncUnix = old.LastSyncUnix
			inList[i].LastSyncError = old.LastSyncError
		}
	}
	return encodeMCPClientsJSON(inList)
}

func mcpToolAllowedByClientPolicy(toolName string, c MCPClientConfig) bool {
	name := strings.TrimSpace(toolName)
	if name == "" {
		return false
	}
	low := strings.ToLower(name)
	for _, b := range c.ToolBlocklist {
		if strings.EqualFold(strings.TrimSpace(b), name) {
			return false
		}
	}
	if len(c.ToolAllowlist) > 0 {
		for _, a := range c.ToolAllowlist {
			if strings.EqualFold(strings.TrimSpace(a), name) {
				return true
			}
		}
		return false
	}
	if reDangerousMCPTool.MatchString(low) {
		return false
	}
	return true
}

func externalMCPToolName(serverID, toolName string) string {
	sid := sanitizeMCPClientID(serverID)
	tn := sanitizeMCPClientID(toolName)
	if sid == "" {
		sid = "ext"
	}
	if tn == "" {
		tn = "tool"
	}
	return "ext_" + sid + "_" + tn
}

// ---- HTTP JSON-RPC client ----

// mcpHTTPClient is shared by every caller of one external MCP server (all AI
// sessions bridging to it), so its session state is guarded.
type mcpHTTPClient struct {
	cfg        MCPClientConfig
	httpClient *http.Client
	nextID     atomic.Int64 // JSON-RPC ids: small integers (JS servers parse ids as float64)

	mu          sync.Mutex // guards sessionID / initialized
	sessionID   string
	initialized bool
	initMu      sync.Mutex // serialises the initialize handshake
}

// mcpCallStatus describes how one HTTP round trip ended, for the session
// recovery logic in call.
type mcpCallStatus struct {
	code    int    // HTTP status (0 = transport error)
	session string // Mcp-Session-Id the request carried
}

func newMCPHTTPClient(c MCPClientConfig) *mcpHTTPClient {
	to := time.Duration(c.TimeoutSec) * time.Second
	if to <= 0 {
		to = mcpClientDefaultTimeout * time.Second
	}
	return &mcpHTTPClient{
		cfg: c,
		// 必须用 guarded 客户端：这条出站的目标 URL 由用户在「AI 设置 → MCP 客户端」里
		// 填写，而 /ai/mcp-clients/test 会把响应回显给调用方——裸客户端在这里就是一个
		// SSRF 读取原语，可以探内网、可以读云元数据（169.254.169.254）。
		// docs/ci-gate.md 的硬性规定：「AI / Embed / Models / WeKnora 一律走
		// newGuardedHTTPClient」。同仓的飞书/钉钉 webhook（同样用户可配）一直是走
		// guarded 的，唯独这条漏了。
		httpClient: newGuardedHTTPClient(to + 5*time.Second),
	}
}

// call sends one JSON-RPC request. Stateful Streamable-HTTP servers (the
// default in the official SDKs) answer 404 once they expire our session and
// 400 when a request arrives without one; either way the client re-runs the
// initialize handshake once and retries, instead of reusing a dead session
// until the next config reload.
func (c *mcpHTTPClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	res, st, err := c.callOnce(ctx, method, params)
	if err == nil || method == "initialize" || strings.HasPrefix(method, "notifications/") {
		return res, err
	}
	expired := st.code == http.StatusNotFound && st.session != ""
	missing := st.code == http.StatusBadRequest && st.session == ""
	if !expired && !missing {
		return res, err
	}
	c.invalidateSession(st.session)
	if ierr := c.ensureInitialized(ctx); ierr != nil {
		return nil, err
	}
	res, _, err = c.callOnce(ctx, method, params)
	return res, err
}

func (c *mcpHTTPClient) currentSession() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sessionID
}

// invalidateSession forgets the session a failed request used (unless another
// caller already replaced it) so the next ensureInitialized re-handshakes.
func (c *mcpHTTPClient) invalidateSession(used string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessionID == used {
		c.sessionID = ""
		c.initialized = false
	}
}

// ensureInitialized runs the initialize handshake once per session. Synced tool
// caches let callers skip tools/list, but never the handshake: a stateful
// server rejects tools/call without an initialized session.
func (c *mcpHTTPClient) ensureInitialized(ctx context.Context) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()
	c.mu.Lock()
	done := c.initialized
	c.mu.Unlock()
	if done {
		return nil
	}
	return c.initialize(ctx)
}

func (c *mcpHTTPClient) callOnce(ctx context.Context, method string, params any) (json.RawMessage, mcpCallStatus, error) {
	var st mcpCallStatus
	isNotify := strings.HasPrefix(method, "notifications/")
	id := c.nextID.Add(1)
	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
	}
	if !isNotify {
		reqBody["id"] = id
	}
	if params != nil {
		reqBody["params"] = params
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return nil, st, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.URL, bytes.NewReader(raw))
	if err != nil {
		return nil, st, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json, text/event-stream")
	httpReq.Header.Set("MCP-Protocol-Version", mcpClientProtocolVersion)
	if method != "initialize" { // initialize 由服务端分配新会话，不能带旧会话 ID
		st.session = c.currentSession()
	}
	if st.session != "" {
		httpReq.Header.Set("Mcp-Session-Id", st.session)
	}
	for k, v := range c.cfg.Headers {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}
	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, st, err
	}
	defer resp.Body.Close()
	st.code = resp.StatusCode
	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}
	limited := io.LimitReader(resp.Body, mcpClientMaxBodyBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, st, err
	}
	if len(body) > mcpClientMaxBodyBytes {
		return nil, st, fmt.Errorf("MCP 响应过大（>%d bytes）", mcpClientMaxBodyBytes)
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, st, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, st, fmt.Errorf("MCP HTTP %d: %s", resp.StatusCode, truncateUTF8Plain(strings.TrimSpace(string(body)), 240))
	}
	if isNotify || len(bytes.TrimSpace(body)) == 0 {
		return nil, st, nil
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var payload []byte
	if strings.Contains(ct, "text/event-stream") {
		payload, err = extractJSONFromSSE(body, id)
		if err != nil {
			return nil, st, err
		}
	} else {
		payload = bytes.TrimSpace(body)
	}
	var rpc struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(payload, &rpc); err != nil {
		return nil, st, fmt.Errorf("解析 MCP 响应失败: %w", err)
	}
	if rpc.Error != nil {
		return nil, st, fmt.Errorf("MCP error %d: %s", rpc.Error.Code, rpc.Error.Message)
	}
	return rpc.Result, st, nil
}

// truncateUTF8Plain cuts s to at most max bytes without splitting a rune and
// appends "…" when something was dropped.
func truncateUTF8Plain(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return utf8Prefix(s, max) + "…"
}

// extractJSONFromSSE picks the JSON-RPC response to request wantID out of an
// SSE body. Servers may push notifications (progress, logging) or their own
// requests on the same stream before the response, so every event is parsed
// and only a message without "method" that carries this id with a result or
// error is accepted.
func extractJSONFromSSE(body []byte, wantID int64) ([]byte, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 64*1024), mcpClientMaxBodyBytes+1)
	var events [][]byte
	var data []string
	flush := func() {
		if len(data) > 0 {
			events = append(events, []byte(strings.Join(data, "\n")))
			data = nil
		}
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	flush()
	if len(events) == 0 {
		if err := sc.Err(); err != nil {
			return nil, err
		}
		trim := bytes.TrimSpace(body)
		if len(trim) > 0 && trim[0] == '{' {
			return trim, nil
		}
		return nil, fmt.Errorf("SSE 响应中无 data 帧")
	}
	for _, ev := range events {
		if mcpIsResponseFor(ev, wantID) {
			return ev, nil
		}
	}
	return nil, fmt.Errorf("SSE 响应中没有与请求 id=%d 对应的 JSON-RPC 响应（共 %d 个事件）", wantID, len(events))
}

// mcpIsResponseFor reports whether raw is the JSON-RPC response to wantID.
func mcpIsResponseFor(raw []byte, wantID int64) bool {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Method != "" {
		return false // not JSON, or a notification / server-initiated request
	}
	if len(msg.Result) == 0 && len(msg.Error) == 0 {
		return false
	}
	id := strings.TrimSpace(string(msg.ID))
	want := strconv.FormatInt(wantID, 10)
	if id == want || id == `"`+want+`"` {
		return true
	}
	// An error answer to a request the server could not parse carries id null.
	return (id == "" || id == "null") && len(msg.Error) > 0
}

func (c *mcpHTTPClient) initialize(ctx context.Context) error {
	_, _, err := c.callOnce(ctx, "initialize", map[string]any{
		"protocolVersion": mcpClientProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			"name":    "aiops-monitor",
			"version": "1.0",
		},
	})
	if err != nil {
		return err
	}
	_, _, _ = c.callOnce(ctx, "notifications/initialized", map[string]any{})
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

type mcpToolDesc struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func (c *mcpHTTPClient) listTools(ctx context.Context) ([]mcpToolDesc, error) {
	res, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Tools []mcpToolDesc `json:"tools"`
	}
	if err := json.Unmarshal(res, &parsed); err != nil {
		return nil, fmt.Errorf("tools/list 解析失败: %w", err)
	}
	return parsed.Tools, nil
}

func (c *mcpHTTPClient) callTool(ctx context.Context, name string, arguments map[string]any) (string, error) {
	if arguments == nil {
		arguments = map[string]any{}
	}
	res, err := c.call(ctx, "tools/call", map[string]any{
		"name":      name,
		"arguments": arguments,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError           bool `json:"isError"`
		StructuredContent any  `json:"structuredContent"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return string(res), nil
	}
	var texts []string
	for _, ctn := range out.Content {
		if ctn.Text != "" {
			texts = append(texts, ctn.Text)
		}
	}
	text := strings.Join(texts, "\n")
	if text == "" && out.StructuredContent != nil {
		b, _ := json.MarshalIndent(out.StructuredContent, "", "  ")
		text = string(b)
	}
	if text == "" {
		text = string(res)
	}
	if out.IsError {
		return "", fmt.Errorf("%s", text)
	}
	return text, nil
}

// TestAndListTools connects, initializes, and returns tools (does not persist).
func TestAndListTools(ctx context.Context, c MCPClientConfig) ([]MCPSyncedTool, error) {
	normalizeMCPClient(&c)
	if c.URL == "" {
		return nil, fmt.Errorf("请填写 MCP Server URL")
	}
	cli := newMCPHTTPClient(c)
	if err := cli.initialize(ctx); err != nil {
		return nil, err
	}
	tools, err := cli.listTools(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]MCPSyncedTool, 0, len(tools))
	for _, t := range tools {
		out = append(out, MCPSyncedTool{
			Name:        t.Name,
			Description: t.Description,
			Blocked:     !mcpToolAllowedByClientPolicy(t.Name, c),
		})
	}
	return out, nil
}

// SyncMCPClient refreshes tools/list for one client config and returns updated config.
func SyncMCPClient(ctx context.Context, c MCPClientConfig) (MCPClientConfig, error) {
	normalizeMCPClient(&c)
	tools, err := TestAndListTools(ctx, c)
	c.LastSyncUnix = time.Now().Unix()
	if err != nil {
		c.LastSyncError = err.Error()
		return c, err
	}
	c.LastSyncError = ""
	c.SyncedTools = tools
	return c, nil
}

// ---- Manager + Sreyun bridge ----

type mcpClientRuntime struct {
	cfg MCPClientConfig
	cli *mcpHTTPClient

	mu    sync.RWMutex // guards tools: ensureTools fills it while ListBridgedTools reads
	tools []mcpToolDesc
}

// toolsSnapshot returns the cached tool list. The slice is replaced wholesale,
// never mutated in place, so the returned header is safe to range over.
func (rt *mcpClientRuntime) toolsSnapshot() []mcpToolDesc {
	rt.mu.RLock()
	defer rt.mu.RUnlock()
	return rt.tools
}

// MCPClientManager holds enabled external MCP clients and their tool caches.
type MCPClientManager struct {
	mu   sync.RWMutex
	list []*mcpClientRuntime
}

func newMCPClientManager() *MCPClientManager {
	return &MCPClientManager{}
}

func (m *MCPClientManager) Reload(rawJSON string) error {
	cfgs, err := parseMCPClientsJSON(rawJSON)
	if err != nil {
		return err
	}
	var runtimes []*mcpClientRuntime
	for _, c := range cfgs {
		if !c.Enabled || strings.TrimSpace(c.URL) == "" {
			continue
		}
		rt := &mcpClientRuntime{cfg: c, cli: newMCPHTTPClient(c)}
		for _, st := range c.SyncedTools {
			if st.Blocked || !mcpToolAllowedByClientPolicy(st.Name, c) {
				continue
			}
			rt.tools = append(rt.tools, mcpToolDesc{Name: st.Name, Description: st.Description})
		}
		runtimes = append(runtimes, rt)
	}
	m.mu.Lock()
	m.list = runtimes
	m.mu.Unlock()
	return nil
}

func (m *MCPClientManager) EnabledCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.list)
}

type mcpBridgedTool struct {
	ServerID   string
	ServerName string
	Tool       mcpToolDesc
	BridgeName string
}

func (m *MCPClientManager) ListBridgedTools() []mcpBridgedTool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []mcpBridgedTool
	for _, rt := range m.list {
		for _, t := range rt.toolsSnapshot() {
			if !mcpToolAllowedByClientPolicy(t.Name, rt.cfg) {
				continue
			}
			out = append(out, mcpBridgedTool{
				ServerID: rt.cfg.ID, ServerName: rt.cfg.Name, Tool: t,
				BridgeName: externalMCPToolName(rt.cfg.ID, t.Name),
			})
		}
	}
	return out
}

// ensureTools fills the runtime's tool cache from tools/list when it is empty
// (no synced tools). The network calls run without holding rt.mu.
func (m *MCPClientManager) ensureTools(ctx context.Context, rt *mcpClientRuntime) error {
	if len(rt.toolsSnapshot()) > 0 {
		return nil
	}
	if err := rt.cli.ensureInitialized(ctx); err != nil {
		return err
	}
	tools, err := rt.cli.listTools(ctx)
	if err != nil {
		return err
	}
	filtered := make([]mcpToolDesc, 0, len(tools))
	for _, t := range tools {
		if mcpToolAllowedByClientPolicy(t.Name, rt.cfg) {
			if t.InputSchema == nil {
				t.InputSchema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			filtered = append(filtered, t)
		}
	}
	rt.mu.Lock()
	rt.tools = filtered
	rt.mu.Unlock()
	return nil
}

func (m *MCPClientManager) Call(ctx context.Context, serverID, toolName string, args map[string]any) (string, error) {
	m.mu.RLock()
	var rt *mcpClientRuntime
	for _, x := range m.list {
		if x.cfg.ID == serverID {
			rt = x
			break
		}
	}
	m.mu.RUnlock()
	if rt == nil {
		return "", fmt.Errorf("未找到已启用的 MCP Client: %s", serverID)
	}
	if !mcpToolAllowedByClientPolicy(toolName, rt.cfg) {
		return "", fmt.Errorf("工具 %s 被策略拦截（危险名默认拒绝，请加入 allowlist）", toolName)
	}
	// 握手与工具缓存分开：Reload 从 SyncedTools 预填了工具列表，但新的运行时从未与
	// 服务端握手，有状态的 Streamable HTTP 服务端会直接拒绝未初始化会话的 tools/call。
	if err := rt.cli.ensureInitialized(ctx); err != nil {
		return "", err
	}
	if err := m.ensureTools(ctx, rt); err != nil {
		return "", err
	}
	return rt.cli.callTool(ctx, toolName, args)
}

func (m *MCPClientManager) HasEnabled() bool {
	return m != nil && m.EnabledCount() > 0
}
