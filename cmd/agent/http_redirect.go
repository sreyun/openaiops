package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// preserveAgentRedirect keeps POST (and other non-GET) methods + bodies across
// reverse-proxy redirects. Go's default Client converts 301/302 into GET and
// drops the body; behind openresty/nginx HTTP→HTTPS that turns
// POST /api/v1/agent/register into GET → "404 page not found", which is exactly
// the install self-test failure operators see when config.server is still http://.
//
// Cross-host redirects are rejected so a token/fingerprint in the body cannot be
// forwarded to an attacker-controlled Location. Same hostname with a scheme/port
// change (http://host → https://host) is allowed.
func preserveAgentRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return fmt.Errorf("stopped after 5 redirects")
	}
	if len(via) == 0 {
		return nil
	}
	orig := via[0]
	if !sameAgentRedirectHost(orig.URL, req.URL) {
		return fmt.Errorf("redirect to different host blocked (%s → %s)", orig.URL.Host, req.URL.Host)
	}
	// Restore the original method if the default client downgraded POST→GET.
	if orig.Method != "" && req.Method != orig.Method {
		req.Method = orig.Method
		if orig.GetBody != nil {
			body, err := orig.GetBody()
			if err != nil {
				return err
			}
			req.Body = body
			req.GetBody = orig.GetBody
			req.ContentLength = orig.ContentLength
		}
		if ct := orig.Header.Get("Content-Type"); ct != "" {
			req.Header.Set("Content-Type", ct)
		}
	}
	return nil
}

func sameAgentRedirectHost(from, to *url.URL) bool {
	if from == nil || to == nil {
		return false
	}
	a := strings.ToLower(from.Hostname())
	b := strings.ToLower(to.Hostname())
	if a == "" || b == "" {
		return false
	}
	return a == b
}

// newAgentHTTPClient returns the shared agent→server client policy: report
// transport pool + POST-preserving redirects.
func newAgentHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     reportTransport,
		CheckRedirect: preserveAgentRedirect,
	}
}

// applyAgentRedirectPolicy attaches POST-preserving redirects to an existing
// client (terminal / log / relay long-polls that share package-level vars).
func applyAgentRedirectPolicy(c *http.Client) {
	if c == nil {
		return
	}
	c.CheckRedirect = preserveAgentRedirect
}

// normalizeServersPreferHTTPS rewrites http://host (implicit :80) to https://host
// when the server issues a same-host HTTPS redirect. Streaming terminal/desktop
// TX uses io.Pipe bodies without GetBody, so POST-preserving redirects cannot
// replay them — the durable fix is to talk HTTPS from the first hop.
//
// This runs on the service start path (before the Windows SCM dispatcher is
// connected), so all targets are probed concurrently and each probe has a hard
// overall budget: a network that silently drops SYNs used to cost ~20s per
// target, enough for the SCM to fail the start with error 1053 and restart the
// service in a loop.
func normalizeServersPreferHTTPS(servers []ServerConfig, cfgPath string) []ServerConfig {
	if len(servers) == 0 {
		return servers
	}
	out := make([]ServerConfig, len(servers))
	copy(out, servers)
	raws := make([]string, len(out))
	ups := make([]string, len(out))
	var wg sync.WaitGroup
	for i := range out {
		raws[i] = strings.TrimRight(strings.TrimSpace(out[i].Server), "/")
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ups[i] = probeUpgradeHTTPToHTTPS(raws[i])
		}(i)
	}
	wg.Wait()
	changed := false
	for i := range out {
		raw, up := raws[i], ups[i]
		if up == "" || up == raw {
			continue
		}
		slog.Info("服务端强制 HTTPS，已改写上报地址", "from", raw, "to", up)
		out[i].Server = up
		changed = true
		if cfgPath != "" {
			upgradeConfigServerURL(cfgPath, raw, up, io.Discard)
		}
	}
	if changed {
		return out
	}
	return servers
}

const (
	// httpsUpgradeProbeBudget caps one target's whole http→https probe (all HEAD
	// requests plus the HTTPS verification), whatever the network does.
	httpsUpgradeProbeBudget = 8 * time.Second
	// httpsUpgradeProbeTimeout caps each individual request inside that budget.
	httpsUpgradeProbeTimeout = 4 * time.Second
)

// upgradeProbeMemo shares one probe per URL between the relay upstream
// resolution and the report-target normalisation, which run concurrently at
// startup against the same configured server.
var upgradeProbeMemo sync.Map // raw URL -> *upgradeProbeResult

type upgradeProbeResult struct {
	once sync.Once
	res  string
}

// probeUpgradeHTTPToHTTPS returns https://host when http://host (port 80/empty)
// redirects to the same hostname over TLS, or when port 80 does not answer at
// all but https://host is verifiably the aiops server. Non-80 ports (lab :8529)
// are left alone.
func probeUpgradeHTTPToHTTPS(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil || !strings.EqualFold(u.Scheme, "http") {
		return raw
	}
	if p := u.Port(); p != "" && p != "80" {
		return raw
	}
	v, _ := upgradeProbeMemo.LoadOrStore(raw, &upgradeProbeResult{})
	m := v.(*upgradeProbeResult)
	m.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), httpsUpgradeProbeBudget)
		defer cancel()
		httpsBase := "https://" + u.Hostname()
		m.res = probeHTTPSUpgrade(ctx, raw, httpsBase, httpsBase)
	})
	return m.res
}

// probeHTTPSUpgrade implements the decision. httpsBase is what the caller
// switches to; verifyBase is where the HTTPS liveness check is sent (the same
// URL in production, separable so the logic can be tested without port 443).
//
// Upgrade only on positive evidence:
//   - an HTTP probe answered with a redirect to https on the same hostname; or
//   - NO HTTP probe got any response (port 80 closed / dropped / reset, e.g.
//     nginx `return 444`) and GET <https>/healthz returns 2xx.
//
// A plain-HTTP server that answers normally is kept as-is: port 443 on the same
// name may be an unrelated TLS vhost, and switching to it (and persisting that
// into config.yaml) would take the host offline.
func probeHTTPSUpgrade(ctx context.Context, raw, httpsBase, verifyBase string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	noFollow := &http.Client{
		Timeout: httpsUpgradeProbeTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	httpAnswered := false
	for _, path := range []string{"/healthz", "/api/v1/agent/register", "/"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(raw, "/")+path, nil)
		if err != nil {
			continue
		}
		resp, err := noFollow.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return raw
			}
			// Transport-level failure: other paths on the same host:port will not
			// answer either, so go straight to the HTTPS check.
			break
		}
		httpAnswered = true
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && loc != "" {
			lu, err := url.Parse(loc)
			if err != nil {
				continue
			}
			if !lu.IsAbs() {
				lu = u.ResolveReference(lu)
			}
			if strings.EqualFold(lu.Scheme, "https") && strings.EqualFold(lu.Hostname(), u.Hostname()) {
				return httpsBase
			}
		}
	}
	if httpAnswered {
		return raw
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(verifyBase, "/")+"/healthz", nil)
	if err != nil {
		return raw
	}
	// Same transport as real reports, so a configured ca_cert / tls_skip_verify
	// and HTTP(S)_PROXY apply to the verification too.
	verify := &http.Client{
		Timeout:   httpsUpgradeProbeTimeout,
		Transport: reportTransport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := verify.Do(req)
	if err != nil {
		return raw
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return httpsBase
	}
	return raw
}
