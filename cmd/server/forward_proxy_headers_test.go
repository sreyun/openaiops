package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// fakeForwardAgent plays the agent side of one HTTP proxy session: it picks the
// session up, captures the raw request the server tunnels down (rx) and answers
// with upstreamResp on tx.
func fakeForwardAgent(t *testing.T, base, hostID, fp, upstreamResp string) <-chan []byte {
	t.Helper()
	got := make(chan []byte, 1)
	go func() {
		defer close(got)
		get := func(path string) (*http.Response, error) {
			req, _ := http.NewRequest(http.MethodGet, base+path, nil)
			req.Header.Set("X-Agent-Fingerprint", fp)
			return http.DefaultClient.Do(req)
		}
		var info struct {
			Session string `json:"session"`
		}
		for deadline := time.Now().Add(10 * time.Second); info.Session == "" && time.Now().Before(deadline); {
			resp, err := get("/api/v1/agent/forward/wait?host=" + url.QueryEscape(hostID))
			if err != nil {
				return
			}
			_ = json.NewDecoder(resp.Body).Decode(&info)
			resp.Body.Close()
		}
		if info.Session == "" {
			return
		}
		pr, pw := io.Pipe()
		txDone := make(chan struct{})
		go func() {
			defer close(txDone)
			req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/agent/forward/tx?session="+info.Session, pr)
			req.Header.Set("X-Agent-Fingerprint", fp)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		rx, err := get("/api/v1/agent/forward/rx?session=" + info.Session)
		if err != nil {
			pw.Close()
			return
		}
		var reqBytes []byte
		var hdr [3]byte
		for {
			if _, err := io.ReadFull(rx.Body, hdr[:]); err != nil {
				break
			}
			n := int(binary.BigEndian.Uint16(hdr[1:]))
			p := make([]byte, n)
			if _, err := io.ReadFull(rx.Body, p); err != nil {
				break
			}
			if hdr[0] == 'c' {
				break
			}
			reqBytes = append(reqBytes, p...)
		}
		rx.Body.Close()
		got <- reqBytes
		_, _ = pw.Write([]byte(upstreamResp))
		pw.Close()
		<-txDone
	}()
	return got
}

// /proxy 隧道曾把浏览器带来的所有请求头原样转给上游，包括平台自己的 aiops_session /
// proxy_token Cookie（无 IP 绑定的 bearer 会话），上游的 Set-Cookie 也原样回写到面板源上。
func TestHTTPProxyStripsPlatformCredentials(t *testing.T) {
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	s := &Server{cfg: cfg, store: store, auth: NewAuth(cfg), forward: newForwardManager(cfg)}
	const fp = "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_ = store.RegisterHost("host-a", "alpha", fp)
	_, _ = store.UpsertAuthenticated(shared.Report{HostID: "host-a", Hostname: "alpha", Fingerprint: fp}, fp)
	tok := s.auth.issueSession("admin")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /proxy/{hostID}/{port}/{path...}", s.handleHTTPProxy)
	mux.HandleFunc("GET /api/v1/agent/forward/wait", s.handleAgentForwardWait)
	mux.HandleFunc("GET /api/v1/agent/forward/rx", s.handleAgentForwardRx)
	mux.HandleFunc("POST /api/v1/agent/forward/tx", s.handleAgentForwardTx)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	upstream := "HTTP/1.1 200 OK\r\n" +
		"Content-Type: text/plain\r\n" +
		"Set-Cookie: aiops_session=attacker-fixed; Path=/\r\n" +
		"Set-Cookie: proxy_token=x; Path=/\r\n" +
		"Set-Cookie: app_sid=keep; Path=/\r\n" +
		"Content-Length: 2\r\n\r\nok"
	captured := fakeForwardAgent(t, ts.URL, "host-a", fp, upstream)

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/proxy/host-a/8080/index", nil)
	req.Header.Set("Cookie", sessionCookie+"="+tok+"; app_sid=abc; proxy_token=ptok123")
	req.Header.Set("X-Relay-Secret", "relay-s3cret")
	req.Header.Set("Authorization", "Basic dXNlcjpwYXNz") // upstream's own auth must survive
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	reqBytes := <-captured
	up := string(reqBytes)
	if up == "" {
		t.Fatalf("fake agent captured no request (status %d body %q)", resp.StatusCode, body)
	}
	for _, leak := range []string{tok, "ptok123", "relay-s3cret", sessionCookie + "=", "proxy_token="} {
		if strings.Contains(up, leak) {
			t.Fatalf("upstream request leaked %q:\n%s", leak, up)
		}
	}
	if !strings.Contains(up, "app_sid=abc") {
		t.Fatalf("non-platform cookies must still be forwarded:\n%s", up)
	}
	if !strings.Contains(up, "Authorization: Basic dXNlcjpwYXNz") {
		t.Fatalf("upstream Authorization header must still be forwarded:\n%s", up)
	}

	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("proxy response: %d %q", resp.StatusCode, body)
	}
	cookies := resp.Header.Values("Set-Cookie")
	if len(cookies) != 1 || !strings.HasPrefix(cookies[0], "app_sid=keep") {
		t.Fatalf("only the upstream's own cookie may be relayed, got %q", cookies)
	}
}

func TestStripPlatformCookies(t *testing.T) {
	got := stripPlatformCookies([]string{"a=1; aiops_session=s; b=2", "proxy_token=p;c=3"})
	if got != "a=1; b=2; c=3" {
		t.Fatalf("got %q", got)
	}
	if got := stripPlatformCookies([]string{"aiops_session=s"}); got != "" {
		t.Fatalf("only-platform cookie header must be dropped entirely, got %q", got)
	}
}

// WebSocket 隧道的握手响应头同样不能替面板设置平台 Cookie；头之后的字节原样透传。
func TestUpstreamHeadFilterDropsPlatformSetCookie(t *testing.T) {
	var f upstreamHeadFilter
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n" +
		"Set-Cookie: aiops_session=evil; Path=/\r\nset-cookie:  proxy_token=x\r\nSet-Cookie: app=1\r\n\r\n"
	frame := []byte{0x81, 0x02, 'h', 'i'}
	var out []byte
	// 分几段喂入，模拟 tx 分片到达。
	for _, part := range [][]byte{[]byte(resp[:20]), []byte(resp[20:]), frame} {
		b, err := f.feed(part)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b...)
	}
	s := string(out)
	if strings.Contains(s, "aiops_session") || strings.Contains(s, "proxy_token") {
		t.Fatalf("platform Set-Cookie relayed:\n%q", s)
	}
	if !strings.Contains(s, "Set-Cookie: app=1\r\n") || !strings.Contains(s, "Upgrade: websocket\r\n") {
		t.Fatalf("other headers must be kept:\n%q", s)
	}
	if !bytes.HasSuffix(out, append([]byte("\r\n\r\n"), frame...)) {
		t.Fatalf("head terminator / body bytes altered:\n%q", s)
	}
	// 超长且始终没有头结束标记：拒绝继续缓冲。
	var g upstreamHeadFilter
	if _, err := g.feed(bytes.Repeat([]byte("a"), maxUpstreamHead+1)); err == nil {
		t.Fatal("unbounded head buffering must be refused")
	}
}
