package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

// wsTestFrame builds one masked client→server frame.
func wsTestFrame(fin bool, opcode byte, payload []byte) []byte {
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	var hdr []byte
	n := len(payload)
	switch {
	case n < 126:
		hdr = []byte{b0, 0x80 | byte(n)}
	case n < 65536:
		hdr = []byte{b0, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		hdr = make([]byte, 10)
		hdr[0], hdr[1] = b0, 0x80|127
		binary.BigEndian.PutUint64(hdr[2:], uint64(n))
	}
	mask := []byte{1, 2, 3, 4}
	out := append(hdr, mask...)
	for i, c := range payload {
		out = append(out, c^mask[i%4])
	}
	return out
}

// pipeWS returns a server-side wsConn and the raw client end. Everything the
// server writes back (pong / close) is drained so writes never block the pipe.
func pipeWS(t *testing.T) (*wsConn, net.Conn) {
	t.Helper()
	srv, cli := net.Pipe()
	t.Cleanup(func() { srv.Close(); cli.Close() })
	return &wsConn{conn: srv, br: bufio.NewReader(srv)}, cli
}

func readMessageAsync(c *wsConn) chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := c.ReadMessage()
		ch <- err
	}()
	return ch
}

// 分片消息必须有累计上限：以前只限单帧 8MiB，客户端可以无限发送 FIN=0 的续帧，
// 把服务端内存一路撑爆。
func TestWSReadMessageCapsFragmentedTotal(t *testing.T) {
	c, cli := pipeWS(t)
	errCh := readMessageAsync(c)
	go func() { _, _ = io.Copy(io.Discard, cli) }()
	chunk := make([]byte, 1<<20)
	writeErr := make(chan error, 1)
	go func() {
		if _, err := cli.Write(wsTestFrame(false, wsOpBinary, chunk)); err != nil {
			writeErr <- err
			return
		}
		for i := 0; i < 16; i++ {
			if _, err := cli.Write(wsTestFrame(false, 0x0, chunk)); err != nil {
				writeErr <- err
				return
			}
		}
		writeErr <- nil
	}()
	select {
	case err := <-errCh:
		if !errors.Is(err, errWSMessageTooBig) {
			t.Fatalf("want errWSMessageTooBig, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ReadMessage kept accumulating fragments past the message cap")
	}
}

// RFC 6455 §5.4：续帧必须跟在未结束的消息后面，消息未结束时也不能开始新的数据帧。
func TestWSReadMessageRejectsBadFragmentation(t *testing.T) {
	t.Run("orphan continuation", func(t *testing.T) {
		c, cli := pipeWS(t)
		errCh := readMessageAsync(c)
		go func() { _, _ = io.Copy(io.Discard, cli) }()
		go func() { _, _ = cli.Write(wsTestFrame(true, 0x0, []byte("x"))) }()
		select {
		case err := <-errCh:
			if !errors.Is(err, errWSProtocol) {
				t.Fatalf("want errWSProtocol, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout")
		}
	})
	t.Run("new data frame inside fragmented message", func(t *testing.T) {
		c, cli := pipeWS(t)
		errCh := readMessageAsync(c)
		go func() { _, _ = io.Copy(io.Discard, cli) }()
		go func() {
			_, _ = cli.Write(wsTestFrame(false, wsOpText, []byte("a")))
			_, _ = cli.Write(wsTestFrame(true, wsOpText, []byte("b")))
		}()
		select {
		case err := <-errCh:
			if !errors.Is(err, errWSProtocol) {
				t.Fatalf("want errWSProtocol, got %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timeout")
		}
	})
	t.Run("valid fragments with interleaved ping", func(t *testing.T) {
		c, cli := pipeWS(t)
		go func() { _, _ = io.Copy(io.Discard, cli) }()
		go func() {
			_, _ = cli.Write(wsTestFrame(false, wsOpText, []byte("he")))
			_, _ = cli.Write(wsTestFrame(true, wsOpPing, nil))
			_, _ = cli.Write(wsTestFrame(false, 0x0, []byte("ll")))
			_, _ = cli.Write(wsTestFrame(true, 0x0, []byte("o")))
		}()
		msg, err := c.ReadMessage()
		if err != nil || string(msg) != "hello" {
			t.Fatalf("want hello, got %q err=%v", msg, err)
		}
	})
}

// WebSocket 握手是 GET，csrfOriginMiddleware 不管；同站的其他来源页面能带着 Lax 会话
// Cookie 打开终端 / 桌面 / 推送连接。握手前必须校验 Origin。
func TestWSUpgradeRejectsForeignOrigin(t *testing.T) {
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, store: NewStore(), auth: NewAuth(cfg), push: newPushHub()}
	tok := s.auth.issueSession("admin")
	call := func(origin string) int {
		req := httptest.NewRequest(http.MethodGet, "http://panel.example.com/ws/push", nil)
		req.Host = "panel.example.com"
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rr := httptest.NewRecorder()
		s.handlePushWS(rr, req)
		return rr.Code
	}
	if code := call("https://evil.example.com"); code != http.StatusForbidden {
		t.Fatalf("foreign origin: want 403, got %d", code)
	}
	if code := call("null"); code != http.StatusForbidden {
		t.Fatalf("opaque origin: want 403, got %d", code)
	}
	// 同源（以及不带 Origin 的非浏览器客户端）放行到握手阶段；httptest 的 Recorder
	// 不支持 Hijack，握手会失败，但不应是 403。
	if code := call("http://panel.example.com"); code == http.StatusForbidden {
		t.Fatal("same-origin upgrade must not be rejected")
	}
	if code := call(""); code == http.StatusForbidden {
		t.Fatal("no-Origin client must not be rejected")
	}
}
