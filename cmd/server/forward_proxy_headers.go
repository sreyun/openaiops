package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// Header hygiene for the HTTP / WebSocket reverse proxy (/proxy/{host}/{port}/…).
//
// The panel's own cookies are scoped to the panel origin with Path=/, so the
// browser attaches them to every /proxy/... request as well. Sessions are bearer
// tokens without IP binding: relaying them would hand the operator's (often an
// admin's) session to whatever service sits behind the tunnel — or to anything
// that logs its request headers. In the other direction an upstream Set-Cookie
// for one of those names would overwrite / fix the operator's platform session.

// platformCookieNames are the monitor's own credential cookies.
var platformCookieNames = map[string]bool{
	sessionCookie: true, // aiops_session
	"proxy_token": true, // one-shot proxy token (handleProxyToken)
}

// proxyDropRequestHeaders carry platform secrets and are never forwarded upstream.
var proxyDropRequestHeaders = map[string]bool{
	"X-Relay-Secret": true, // relay ⇄ server shared secret (authMiddleware)
}

// stripPlatformCookies rebuilds Cookie header values without the platform's own
// cookies, keeping every other cookie (and its order) intact.
func stripPlatformCookies(values []string) string {
	var kept []string
	for _, v := range values {
		for _, part := range strings.Split(v, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name := p
			if i := strings.IndexByte(p, '='); i >= 0 {
				name = strings.TrimSpace(p[:i])
			}
			if platformCookieNames[name] {
				continue
			}
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "; ")
}

// isPlatformSetCookie reports whether a Set-Cookie value would set one of the
// platform's own cookies on the panel origin.
func isPlatformSetCookie(v string) bool {
	name := v
	if i := strings.IndexByte(v, '='); i >= 0 {
		name = v[:i]
	}
	return platformCookieNames[strings.TrimSpace(name)]
}

// writeProxyRequestHeaders writes the client's request headers into a raw
// upstream request, minus skip(k), platform secrets and platform cookies.
func writeProxyRequestHeaders(buf *bytes.Buffer, h http.Header, skip func(string) bool) {
	for k, vs := range h {
		if skip != nil && skip(k) {
			continue
		}
		ck := http.CanonicalHeaderKey(k)
		if proxyDropRequestHeaders[ck] {
			continue
		}
		if ck == "Cookie" {
			if c := stripPlatformCookies(vs); c != "" {
				fmt.Fprintf(buf, "Cookie: %s\r\n", c)
			}
			continue
		}
		for _, v := range vs {
			fmt.Fprintf(buf, "%s: %s\r\n", k, v)
		}
	}
}

// copyProxyResponseHeaders copies upstream response headers onto dst, minus
// skip(k), and never relays a Set-Cookie that targets a platform cookie.
func copyProxyResponseHeaders(dst, src http.Header, skip func(string) bool) {
	for k, vs := range src {
		if skip != nil && skip(k) {
			continue
		}
		setCookie := http.CanonicalHeaderKey(k) == "Set-Cookie"
		for _, v := range vs {
			if setCookie && isPlatformSetCookie(v) {
				continue
			}
			dst.Add(k, v)
		}
	}
}

// maxUpstreamHead bounds how much of a raw tunnel's response is buffered while
// looking for the end of the upstream's HTTP response head.
const maxUpstreamHead = 64 << 10

var errUpstreamHeadTooLarge = errors.New("upstream response head too large")

// upstreamHeadFilter sits on the agent→browser side of a raw (WebSocket) tunnel.
// It buffers the upstream's HTTP response head, drops Set-Cookie lines for
// platform cookies, then passes every later byte through untouched.
type upstreamHeadFilter struct {
	buf  []byte
	done bool
}

// feed returns the bytes that may be written to the client now (possibly none
// while the head is still incomplete).
func (f *upstreamHeadFilter) feed(b []byte) ([]byte, error) {
	if f.done {
		return b, nil
	}
	f.buf = append(f.buf, b...)
	end := headTerminator(f.buf)
	if end < 0 {
		if len(f.buf) > maxUpstreamHead {
			return nil, errUpstreamHeadTooLarge
		}
		return nil, nil
	}
	f.done = true
	head, rest := f.buf[:end], f.buf[end:]
	var out bytes.Buffer
	out.Grow(len(f.buf))
	for _, line := range bytes.SplitAfter(head, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if k, v, ok := bytes.Cut(line, []byte(":")); ok &&
			strings.EqualFold(strings.TrimSpace(string(k)), "Set-Cookie") &&
			isPlatformSetCookie(strings.TrimSpace(string(v))) {
			continue
		}
		out.Write(line)
	}
	out.Write(rest)
	f.buf = nil
	return out.Bytes(), nil
}

// headTerminator returns the offset just past the blank line ending an HTTP
// head ("\r\n\r\n", tolerating bare "\n" line endings), or -1 if not seen yet.
func headTerminator(b []byte) int {
	for i := 0; i < len(b); i++ {
		if b[i] != '\n' {
			continue
		}
		j := i + 1
		if j < len(b) && b[j] == '\r' {
			j++
		}
		if j < len(b) && b[j] == '\n' {
			return j + 1
		}
	}
	return -1
}
