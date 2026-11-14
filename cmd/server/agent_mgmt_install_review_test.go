package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// ---------------------------------------------------------------------------
// Agent-reported server_url must never reach a root/SYSTEM update script raw.
// ---------------------------------------------------------------------------

func TestSanitizeDownloadBaseURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://panel.example.com", "https://panel.example.com"},
		{"https://panel.example.com/", "https://panel.example.com"},
		{"HTTP://Relay_01.lan:9000/aiops/", "http://Relay_01.lan:9000/aiops"},
		{"http://[2001:db8::1]:8529", "http://[2001:db8::1]:8529"},
		{"https://panel.example.com/?x=1#frag", "https://panel.example.com"},
		{"https://panel.example.com/$(touch${IFS}/tmp/p)", ""},
		{"https://panel.example.com/`id`", ""},
		{"https://panel.example.com/a%20b", ""},
		{`https://a"&calc&"b`, ""},
		{"http://x'+(calc)+'", ""},
		{"http://x’+(calc)+’", ""},
		{"https://panel.example.com:99999", ""},
		{"https://user:pw@panel.example.com", ""},
		{"ftp://panel.example.com", ""},
		{"http://[fe80::1%25eth0]:80", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := sanitizeDownloadBaseURL(c.in); got != c.want {
			t.Errorf("sanitizeDownloadBaseURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLegacyUpdateScriptsRefuseInjectedServerURL(t *testing.T) {
	for _, evil := range []string{
		"https://panel.example.com/$(touch${IFS}/tmp/p)",
		"https://panel.example.com/`touch /tmp/p`",
		`https://panel.example.com/"&calc&"`,
		"https://panel.example.com/x';calc;'",
	} {
		for _, goos := range []string{"linux", "darwin", "windows"} {
			if cmd := buildLegacyAgentUpdateCommand(goos, evil, "aiops-agent.exe", testPinSHA, false); cmd != "" {
				t.Errorf("%s: injected server URL %q must yield no script, got %d bytes", goos, evil, len(cmd))
			}
		}
	}
	if cmd := buildLegacyAgentUpdateCommand("linux", "https://panel.example.com", "../../etc/passwd", testPinSHA, false); cmd != "" {
		t.Error("a path-like artifact name must yield no script")
	}
	// The Windows generator guards itself too (its values reach a cmd.exe file).
	if cmd := legacyWindowsAgentUpdateScript(`https://a"&calc&"b`, "aiops-agent.exe", testPinSHA); cmd != "" {
		t.Error("windows bootstrap must refuse cmd metacharacters in the server URL")
	}
	// The unix generator single-quotes its values: even if a caller skipped the
	// validation, $(...) would stay literal.
	sh := legacyUnixAgentUpdateScript("https://h/$(id)", "aiops-agent-linux-amd64", testPinSHA, false)
	if !strings.Contains(sh, "SERVER='https://h/$(id)'") || strings.Contains(sh, `SERVER="`) {
		t.Fatalf("unix script must single-quote SERVER:\n%s", sh[:200])
	}
	if !strings.Contains(sh, "BIN='aiops-agent-linux-amd64'") {
		t.Fatal("unix script must single-quote BIN")
	}
	// A legitimate base still produces a script.
	if cmd := buildLegacyAgentUpdateCommand("linux", "https://gw.example.com:8443/aiops/", "aiops-agent-linux-amd64", testPinSHA, false); !strings.Contains(cmd, "SERVER='https://gw.example.com:8443/aiops'") {
		t.Fatalf("valid base must render, got:\n%.300s", cmd)
	}
}

func TestReportedDownloadBaseFallsBackWhenInvalid(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.cfg.mu.Lock()
	srv.cfg.cfg.PublicURL = "https://panel.example.com"
	srv.cfg.mu.Unlock()
	h := &Host{ID: "h1", ServerURL: "https://panel.example.com/$(touch${IFS}/tmp/p)"}
	if got := agentReportedDownloadBase(h); got != "" {
		t.Fatalf("invalid reported base must read as unset, got %q", got)
	}
	if got := srv.agentUpdateDownloadBase(h, ""); got != "https://panel.example.com" {
		t.Fatalf("download base must fall back to public_url, got %q", got)
	}
	h.ServerURL = "http://relay.lan:9000/"
	if got := srv.agentUpdateDownloadBase(h, ""); got != "http://relay.lan:9000" {
		t.Fatalf("valid reported base must win, got %q", got)
	}
}

func TestReportDoesNotStoreUnsafeServerURL(t *testing.T) {
	store := NewStore()
	const fp = "fp-0123456789abcdef0123456789abcdef"
	store.RegisterHost("h1", "node", fp)
	if _, ok := store.UpsertAuthenticated(shared.Report{HostID: "h1", Hostname: "node", ServerURL: "https://relay.lan:9000/"}, fp); !ok {
		t.Fatal("report rejected")
	}
	if _, ok := store.UpsertAuthenticated(shared.Report{HostID: "h1", Hostname: strings.Repeat("n", 5000), ServerURL: "https://relay.lan:9000/$(id)"}, fp); !ok {
		t.Fatal("report rejected")
	}
	h, _ := store.GetHost("h1")
	if h.ServerURL != "https://relay.lan:9000" {
		t.Fatalf("unsafe server_url must not overwrite the stored base, got %q", h.ServerURL)
	}
	if n := len([]rune(h.Hostname)); n != agentHostnameMaxRunes {
		t.Fatalf("hostname must be capped at %d runes, got %d", agentHostnameMaxRunes, n)
	}
}

// ---------------------------------------------------------------------------
// install.ps1: servers_json / Host must not break out of PowerShell literals.
// ---------------------------------------------------------------------------

func TestSanitizeServerURLRejectsScriptMetacharacters(t *testing.T) {
	for _, in := range []string{
		"http://x'+(calc)+'",
		"http://x$(calc)",
		`http://a"b`,
		"http://a;b",
		"http://x’+(calc)+’",
		"http://x“$(calc)”",
		"http://h:0",
	} {
		if got := sanitizeServerURL(in); got != "" {
			t.Errorf("sanitizeServerURL(%q) = %q, want rejection", in, got)
		}
	}
	if got := sanitizeServerURL("http://aiops_server:8080"); got != "http://aiops_server:8080" {
		t.Errorf("docker-style host with underscore must stay valid, got %q", got)
	}
	if got := sanitizeServersJSON(`[{"server":"http://x'+(calc)+'","token":"t"}]`); got != "" {
		t.Fatalf("servers_json with a quote-breaking host must be dropped, got %s", got)
	}
}

func TestInstallPs1ServersJSONCannotBreakOutOfLiteral(t *testing.T) {
	srv, _ := newTestServer(t)
	payload := `[{"server":"http://x'+(calc)+'","token":"t"},{"server":"http://ok.example.com:8080","token":"t2"}]`
	req := httptest.NewRequest(http.MethodGet, "/install.ps1?servers_json="+url.QueryEscape(payload), nil)
	rr := httptest.NewRecorder()
	srv.handleInstallScript(rr, req)
	body := rr.Body.String()
	if strings.Contains(body, "(calc)") {
		t.Fatal("install.ps1 must not echo the injected host")
	}
	if !strings.Contains(body, `$ServersJson = '[{"server":"http://ok.example.com:8080","token":"t2"}]'`) {
		t.Fatalf("valid entry must survive; got line: %s", grepLine(body, "$ServersJson ="))
	}
	// Defence in depth: even a value that slipped past the sanitizers keeps its
	// quotes doubled inside the single-quoted literal.
	out := renderScript(installPs1Template, "https://p.example.com", "tok", "", "", `[{"server":"http://a'b"}]`, "")
	if !strings.Contains(out, `$ServersJson = '[{"server":"http://a''b"}]'`) {
		t.Fatalf("single quotes must be doubled in PowerShell literals; got: %s", grepLine(out, "$ServersJson ="))
	}
}

func grepLine(s, prefix string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), prefix) {
			return l
		}
	}
	return "(no line " + prefix + ")"
}

// ---------------------------------------------------------------------------
// Host scope on update jobs / auto-update status / platform faults.
// ---------------------------------------------------------------------------

func scopedSession(t *testing.T, srv *Server, name, role string, hostIDs ...string) *http.Cookie {
	t.Helper()
	salt := genToken()[:16]
	srv.cfg.mu.Lock()
	srv.cfg.cfg.Users = append(srv.cfg.cfg.Users, AccountConfig{
		Username: name, Role: role, Salt: salt, Hash: hashPassword("Passw0rd!", salt),
		AllowedHostIDs: hostIDs,
	})
	srv.cfg.mu.Unlock()
	return &http.Cookie{Name: sessionCookie, Value: srv.auth.issueSession(name)}
}

func TestAgentUpdateJobsAndStatusRespectHostScope(t *testing.T) {
	srv, _ := newTestServer(t)
	putTestHost(srv, &Host{ID: "host-a", Hostname: "alpha"})
	putTestHost(srv, &Host{ID: "host-b", Hostname: "beta"})
	srv.agentUpdates.put(&agentUpdateJob{ID: "au-mixed", Status: "done", CreatedAt: 2, Hosts: []*agentUpdateHostResult{
		{HostID: "host-a", Hostname: "alpha", Status: "success"},
		{HostID: "host-b", Hostname: "beta", Status: "failed", Message: "host evidence: secret dir listing"},
	}})
	srv.agentUpdates.put(&agentUpdateJob{ID: "au-b-only", Status: "done", CreatedAt: 1, Hosts: []*agentUpdateHostResult{
		{HostID: "host-b", Hostname: "beta", Status: "failed"},
	}})
	srv.agentUpdates.recordSkip("host-a", "cooldown", "a")
	srv.agentUpdates.recordSkip("host-b", "no_artifact", "b")
	srv.agentUpdates.mu.Lock()
	srv.agentUpdates.failStreaks["host-b"] = agentUpdateFailStreak{Count: 3, LastAt: 1}
	srv.agentUpdates.mu.Unlock()

	viewer := scopedSession(t, srv, "scoped-viewer", RoleViewer, "host-a")
	get := func(h http.HandlerFunc, path, id string, c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if id != "" {
			req.SetPathValue("id", id)
		}
		if c != nil {
			req.AddCookie(c)
		}
		rr := httptest.NewRecorder()
		h(rr, req)
		return rr
	}

	rr := get(srv.handleAgentUpdateJobs, "/api/v1/agents/update/jobs?limit=60", "", viewer)
	var jobs struct {
		Jobs []agentUpdateJob `json:"jobs"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Jobs) != 1 || jobs.Jobs[0].ID != "au-mixed" || len(jobs.Jobs[0].Hosts) != 1 || jobs.Jobs[0].Hosts[0].HostID != "host-a" {
		t.Fatalf("scoped viewer must see only host-a rows, got %s", rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "beta") {
		t.Fatal("out-of-scope host leaked through the jobs list")
	}
	if rr := get(srv.handleAgentUpdateJob, "/api/v1/agents/update/jobs/au-b-only", "au-b-only", viewer); rr.Code != http.StatusNotFound {
		t.Fatalf("job with no visible host must 404 for the scoped viewer, got %d", rr.Code)
	}
	rr = get(srv.handleAgentAutoUpdateStatusGet, "/api/v1/agents/auto-update-status", "", viewer)
	if strings.Contains(rr.Body.String(), "host-b") || !strings.Contains(rr.Body.String(), "host-a") {
		t.Fatalf("status must be scoped to host-a, got %s", rr.Body.String())
	}

	// Unscoped callers keep the whole fleet.
	admin := scopedSession(t, srv, "fleet-admin", RoleAdmin)
	rr = get(srv.handleAgentUpdateJobs, "/api/v1/agents/update/jobs", "", admin)
	if !strings.Contains(rr.Body.String(), "au-b-only") || !strings.Contains(rr.Body.String(), "beta") {
		t.Fatalf("admin must see every job, got %s", rr.Body.String())
	}
	if rr := get(srv.handleAgentUpdateJob, "/x", "au-b-only", admin); rr.Code != http.StatusOK {
		t.Fatalf("admin job read: %d", rr.Code)
	}
}

func TestPlatformFaultsScopedAndEvidenceAdminOnly(t *testing.T) {
	srv, _ := newTestServer(t)
	putTestHost(srv, &Host{ID: "host-a", Hostname: "alpha"})
	putTestHost(srv, &Host{ID: "host-b", Hostname: "beta"})
	srv.faults = newPlatformFaultManager()
	srv.faults.record(PlatformFault{Component: "agent_update", Kind: "fail", Level: "warning", HostID: "host-a", Hostname: "alpha", Message: "a failed", Evidence: "helper log a"})
	srv.faults.record(PlatformFault{Component: "agent_update", Kind: "fail", Level: "warning", HostID: "host-b", Hostname: "beta", Message: "b failed", Evidence: "helper log b"})
	srv.faults.record(PlatformFault{Component: "loop", Kind: "loop_panic", Level: "critical", Message: "panic in loop", Evidence: "goroutine 1 [running]:\nmain.secretPath()"})
	edgeProxyDiagState.reset()
	defer edgeProxyDiagState.reset()
	edgeProxyDiagState.note("host-b", "beta", "upstream_buffered", "buffered")

	call := func(c *http.Cookie) string {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/platform/faults", nil)
		req.AddCookie(c)
		rr := httptest.NewRecorder()
		srv.handlePlatformFaults(rr, req)
		return rr.Body.String()
	}
	body := call(scopedSession(t, srv, "pf-viewer", RoleViewer, "host-a"))
	if strings.Contains(body, "beta") || strings.Contains(body, "host-b") {
		t.Fatalf("scoped viewer must not see host-b faults or edge verdicts: %s", body)
	}
	if !strings.Contains(body, "a failed") || !strings.Contains(body, "panic in loop") {
		t.Fatalf("in-scope and hostless faults must stay visible: %s", body)
	}
	if strings.Contains(body, "goroutine") || strings.Contains(body, "helper log") {
		t.Fatalf("evidence (stacks/helper logs) must be admin-only: %s", body)
	}
	body = call(scopedSession(t, srv, "pf-admin", RoleAdmin))
	for _, want := range []string{"b failed", "goroutine 1", "helper log b", "edge_proxy"} {
		if !strings.Contains(body, want) {
			t.Fatalf("admin view missing %q: %s", want, body)
		}
	}
}

// ---------------------------------------------------------------------------
// Auto-update policy: explicit "off" survives a restart; windows are validated.
// ---------------------------------------------------------------------------

func TestAgentAutoUpdateDisabledSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.json")
	cs, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.SetAgentAutoUpdatePolicy(false, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	cs2, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cs2.Get().AgentAutoUpdate {
		t.Fatal("auto-update was switched off but came back on after a restart")
	}

	// A config written before the field existed still migrates to the default (on)…
	legacy := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(legacy, []byte(`{"alerts_enabled":true,"thresholds":{"offline_after_sec":60}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cs3, err := NewConfigStore(legacy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cs3.Get().AgentAutoUpdate {
		t.Fatal("legacy config without the key must migrate to enabled")
	}
	// …but an old "off" blob that carries a sibling key keeps it off.
	oldOff := filepath.Join(t.TempDir(), "old_off.json")
	if err := os.WriteFile(oldOff, []byte(`{"agent_auto_update_window":"22:00-06:00","thresholds":{"offline_after_sec":60}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cs4, err := NewConfigStore(oldOff, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cs4.Get().AgentAutoUpdate {
		t.Fatal("a config written with auto-update off (sibling key present) must stay off")
	}
}

func TestNormalizeAgentAutoUpdateWindow(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"", "", true},
		{"22:00-06:00", "22:00-06:00", true},
		{" 2:05 - 4:30 ", "02:05-04:30", true},
		{"22：00-06：00", "22:00-06:00", true},
		{"22:00～06:00", "22:00-06:00", true},
		{"22:00~06:00", "22:00-06:00", true},
		{"2200-0600", "", false},
		{"02:00-04:00,22:00-23:00", "", false},
		{"25:00-06:00", "", false},
		{"22:60-06:00", "", false},
		{"nightly", "", false},
	}
	for _, c := range cases {
		got, ok := normalizeAgentAutoUpdateWindow(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("normalizeAgentAutoUpdateWindow(%q) = %q,%v want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
	if agentAutoUpdateWindowOpen("2200-0600") || agentAutoUpdateWindowOpen("02:00-04:00,22:00-23:00") {
		t.Fatal("an unparsable window must be treated as closed, never as always open")
	}
	now := time.Now()
	cur := fmt.Sprintf("%02d：%02d-%02d：%02d", now.Hour(), 0, now.Hour(), 59)
	if !agentAutoUpdateWindowOpen(cur) {
		t.Fatalf("full-width window %q covering the current hour must be open", cur)
	}
}

func TestAutoUpdatePolicyRejectsMalformedWindow(t *testing.T) {
	srv, _ := newTestServer(t)
	post := func(window string) *httptest.ResponseRecorder {
		return postJSON(t, srv.handleAgentAutoUpdatePolicySet, "/api/v1/agents/auto-update-policy",
			map[string]any{"agent_auto_update": true, "agent_auto_update_window": window})
	}
	if rr := post("2200-0600"); rr.Code != http.StatusBadRequest {
		t.Fatalf("malformed window must be rejected, got %d %s", rr.Code, rr.Body.String())
	}
	if rr := post("22：00-06：00"); rr.Code != http.StatusOK {
		t.Fatalf("full-width window must be accepted, got %d %s", rr.Code, rr.Body.String())
	}
	if got := srv.cfg.Get().AgentAutoUpdateWindow; got != "22:00-06:00" {
		t.Fatalf("stored window must be normalised, got %q", got)
	}

	// A malformed window already in the config (written before validation
	// existed) pauses auto-update with its own reason.
	old := appVersion
	appVersion = "v9.9.9"
	defer func() { appVersion = old }()
	if err := srv.cfg.SetAgentAutoUpdatePolicy(true, "2200-0600", nil, nil); err != nil {
		t.Fatal(err)
	}
	h := &Host{ID: "h-win", OS: "linux", Arch: "amd64", AgentVersion: "v1.0.0", LastSeen: time.Now().Unix()}
	putTestHost(srv, h)
	if enq, reason, _ := srv.decideAutoUpdate(h); enq || reason != "window_invalid" {
		t.Fatalf("got enq=%v reason=%q, want window_invalid", enq, reason)
	}
}

// ---------------------------------------------------------------------------
// Rollback must stick while auto-update is on.
// ---------------------------------------------------------------------------

func TestRollbackHoldBlocksAutoUpdate(t *testing.T) {
	srv, _ := newTestServer(t)
	old := appVersion
	appVersion = "v9.9.9"
	defer func() { appVersion = old }()
	if err := srv.cfg.SetAgentAutoUpdatePolicy(true, "", nil, nil); err != nil {
		t.Fatal(err)
	}
	h := &Host{ID: "h-rb", OS: "linux", Arch: "amd64", AgentVersion: "v9.9.8", LastSeen: time.Now().Unix()}
	putTestHost(srv, h)

	job := &agentUpdateJob{ID: "au-rb", Rollback: true, TargetVer: appVersion}
	failed := &agentUpdateHostResult{HostID: h.ID, Status: "failed"}
	srv.noteRollbackOutcome(job, failed)
	if _, held := srv.agentUpdates.rollbackHold(h.ID); held {
		t.Fatal("a failed rollback must not hold the host")
	}
	srv.noteRollbackOutcome(job, &agentUpdateHostResult{HostID: h.ID, Status: "success"})
	if enq, reason, _ := srv.decideAutoUpdate(h); enq || reason != "rolled_back" {
		t.Fatalf("after a rollback: enq=%v reason=%q, want rolled_back", enq, reason)
	}

	// A hold for a different target no longer applies and is dropped.
	srv.agentUpdates.setRollbackHold(h.ID, "v9.9.7")
	if _, reason, _ := srv.decideAutoUpdate(h); reason == "rolled_back" {
		t.Fatal("a hold recorded against another target must not block")
	}
	if _, held := srv.agentUpdates.rollbackHold(h.ID); held {
		t.Fatal("stale hold must be cleared")
	}

	// Once the host is on the target again, the hold is released.
	srv.agentUpdates.setRollbackHold(h.ID, appVersion)
	h.AgentVersion = appVersion
	srv.decideAutoUpdate(h)
	if _, held := srv.agentUpdates.rollbackHold(h.ID); held {
		t.Fatal("hold must be released once the host reports the target version")
	}
}

// ---------------------------------------------------------------------------
// Install token max_uses under concurrency.
// ---------------------------------------------------------------------------

func TestTryConsumeInstallTokenIsAtomic(t *testing.T) {
	cs := newTestConfigStore(t)
	if err := cs.SetInstallTokenPolicy(1, 0); err != nil {
		t.Fatal(err)
	}
	tok := cs.InstallToken()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if cs.TryConsumeInstallToken(tok) {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("max_uses=1 admitted %d registrations", wins.Load())
	}
	if cs.TryConsumeInstallToken("wrong") {
		t.Fatal("wrong token admitted")
	}
}

func TestConcurrentRegistrationsHonourMaxUses(t *testing.T) {
	srv, token := newTestServer(t)
	if err := srv.cfg.SetInstallTokenPolicy(2, 0); err != nil {
		t.Fatal(err)
	}
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rr := postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
				"host_id": fmt.Sprintf("race-%02d", i), "hostname": "n", "token": token,
				"fingerprint": fmt.Sprintf("fp-race-%02d", i),
			})
			if rr.Code == http.StatusOK {
				ok.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 2 {
		t.Fatalf("max_uses=2 but %d concurrent registrations succeeded", ok.Load())
	}
}

// ---------------------------------------------------------------------------
// Registration input bounds.
// ---------------------------------------------------------------------------

func TestRegisterRejectsEmptyOrMalformedHostID(t *testing.T) {
	srv, token := newTestServer(t)
	for _, id := range []string{"", "  ", "a/b", "with space", strings.Repeat("x", 129)} {
		rr := postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
			"host_id": id, "hostname": "n", "token": token, "fingerprint": "fp-" + fmt.Sprint(len(id)) + id,
		})
		if rr.Code != http.StatusBadRequest {
			t.Errorf("host_id %q: got %d, want 400", id, rr.Code)
		}
	}
	if _, ok := srv.store.GetHost(""); ok {
		t.Fatal("an empty host id must never be registered")
	}
	rr := postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
		"host_id": "0123456789abcdef0123456789abcdef", "hostname": strings.Repeat("h", 1000), "token": token, "fingerprint": "fp-good-0001",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("valid registration: %d %s", rr.Code, rr.Body.String())
	}
	if h, _ := srv.store.GetHost("0123456789abcdef0123456789abcdef"); len(h.Hostname) != agentHostnameMaxRunes {
		t.Fatalf("hostname must be capped, got %d bytes", len(h.Hostname))
	}
	// A pre-existing record with an id outside today's whitelist keeps working.
	putTestHost(srv, &Host{ID: "legacy id", Fingerprint: "fp-legacy"})
	rr = postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
		"host_id": "legacy id", "hostname": "old", "fingerprint": "fp-legacy",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("known legacy host must still re-register, got %d %s", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// Elevated relaunch keeps every network-audit option.
// ---------------------------------------------------------------------------

func TestInstallPs1ElevatedRelaunchCarriesAuditOptions(t *testing.T) {
	in := map[string]string{
		"sni_enabled":                      "1",
		"sni_interface":                    "Ethernet0:1",
		"capture_backend":                  "tshark",
		"content_audit":                    "",
		"content_audit_ports":              "9000,9443",
		"content_audit_max_body":           "8192",
		"content_audit_body_mode":          "full",
		"content_audit_include_hosts":      "*.corp.example.com,api.example.com",
		"content_audit_exclude_paths":      "/healthz,/v1/ping?x=1",
		"content_audit_max_events_per_min": "500",
	}
	audit := sanitizeAuditInstallOptions(in)
	out := renderScriptWithAudit(installPs1Template, "https://p.example.com", "tok", "", "", "", "", audit)
	m := regexp.MustCompile(`\$AuditQuery = '([^']*)'`).FindStringSubmatch(out)
	if m == nil {
		t.Fatal("install.ps1 must carry the audit options for the elevated relaunch")
	}
	if !strings.Contains(out, `if ($AuditQuery) { $q += "&" + $AuditQuery }`) {
		t.Fatal("Request-AiopsElevatedInstall must append the audit query")
	}
	q, err := url.ParseQuery(m[1])
	if err != nil {
		t.Fatal(err)
	}
	back := map[string]string{}
	for k := range q {
		back[k] = q.Get(k)
	}
	if got := sanitizeAuditInstallOptions(back); got != audit {
		t.Fatalf("relaunch would install different options:\n got %+v\nwant %+v", got, audit)
	}
	// Defaults produce no query at all.
	def := renderScriptWithAudit(installPs1Template, "https://p.example.com", "tok", "", "", "", "", installAuditOptions{})
	if !strings.Contains(def, `$AuditQuery = ''`) {
		t.Fatalf("default options must not add parameters: %s", grepLine(def, "$AuditQuery ="))
	}
}

// ---------------------------------------------------------------------------
// Fleet-wide concurrency and job ids.
// ---------------------------------------------------------------------------

func TestFleetSlotLimitsConcurrentUpdates(t *testing.T) {
	m := newAgentUpdateManager()
	var releases []func()
	for i := 0; i < agentUpdateGlobalConcurrency; i++ {
		releases = append(releases, m.acquireFleetSlot(nil))
	}
	hr := &agentUpdateHostResult{HostID: "late", Status: "pending"}
	got := make(chan func(), 1)
	go func() { got <- m.acquireFleetSlot(hr) }()
	select {
	case <-got:
		t.Fatal("slot granted beyond the fleet-wide limit")
	case <-time.After(150 * time.Millisecond):
	}
	m.mu.Lock()
	msg := hr.Message
	m.mu.Unlock()
	if !strings.Contains(msg, "queued") {
		t.Fatalf("waiting host must say why it has not started, got %q", msg)
	}
	releases[0]()
	releases[0]() // idempotent
	select {
	case rel := <-got:
		rel()
	case <-time.After(2 * time.Second):
		t.Fatal("released slot was not handed to the waiter")
	}
	for _, r := range releases[1:] {
		r()
	}
	if n := len(m.slots); n != 0 {
		t.Fatalf("slots leaked: %d still held", n)
	}
}

func TestAgentUpdateJobIDsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 5000; i++ {
		id := newAgentUpdateJobID()
		if !strings.HasPrefix(id, "au-") {
			t.Fatalf("job id %q lost the au- prefix", id)
		}
		if seen[id] {
			t.Fatalf("duplicate job id %q after %d ids", id, i)
		}
		seen[id] = true
	}
	m := newAgentUpdateManager()
	a := &agentUpdateJob{ID: "au-same", Status: "running"}
	b := &agentUpdateJob{ID: "au-same", Status: "running"}
	m.put(a)
	m.put(b)
	m.put(a) // re-putting the same job is not a collision
	if m.snapshot("au-same") == nil || b.ID == "au-same" || m.snapshot(b.ID) == nil || len(m.jobs) != 2 {
		t.Fatalf("colliding id must not overwrite a live job: a=%q b=%q jobs=%d", a.ID, b.ID, len(m.jobs))
	}
}

// ---------------------------------------------------------------------------
// Version ordering.
// ---------------------------------------------------------------------------

func TestCompareAgentVerPreReleaseOrdering(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.2.3-rc9", "1.2.3-rc10", -1},
		{"1.2.3-rc.1", "1.2.3", -1},
		{"1.2.3-rc.2", "1.2.3-rc.1", 1},
		{"1.2.3-rc.1", "1.2.3-rc.1.1", -1},
		{"1.2.3-1", "1.2.3-alpha", -1},
		{"1.2.3-alpha", "1.2.3-beta", -1},
		{"1.2.3+build7", "1.2.3", 0},
		{"1.2.3-rc1+meta", "1.2.3", -1},
		{"v1.2.4-rc.1", "1.2.3", 1},
		{"1.0.0", "1.0", 0},
	}
	for _, c := range cases {
		if got := compareAgentVer(c.a, c.b); got != c.want {
			t.Errorf("compareAgentVer(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
		if got := compareAgentVer(c.b, c.a); got != -c.want {
			t.Errorf("compareAgentVer(%q,%q) = %d, want %d (antisymmetry)", c.b, c.a, got, -c.want)
		}
	}
	if !agentVersionBehind("v1.2.3-rc9", "v1.2.3-rc10") {
		t.Error("rc9 must be behind rc10")
	}
	if !agentVersionBehind("v1.2.3-rc.1", "v1.2.3") {
		t.Error("rc.1 must be behind GA")
	}
	if agentVersionBehind("v1.2.3+meta", "v1.2.3") {
		t.Error("build metadata must not make an agent look older than its release")
	}
}

// ---------------------------------------------------------------------------
// PowerShell templates.
// ---------------------------------------------------------------------------

func TestPs1TemplatesNeverExitTheOperatorConsole(t *testing.T) {
	for name, tmpl := range map[string]string{"install.ps1": installPs1Template, "install-relay.ps1": relayInstallPs1Template} {
		if regexp.MustCompile(`(?m)^\s*exit\s+\d`).MatchString(tmpl) {
			t.Errorf("%s uses exit; it runs via irm | iex, so exit closes the console — use throw", name)
		}
	}
}

func TestUninstallPs1OnlyStopsAiopsScriptsAndBoundsCleanup(t *testing.T) {
	u := uninstallPs1Template
	if strings.Contains(u, "Get-Process wscript") {
		t.Error("uninstall.ps1 must not kill every wscript.exe")
	}
	for _, want := range []string{
		`start-agent\.vbs|start-relay\.vbs`,
		`'cmd.exe /c ""' + $bat + '""'`,
		"if %n% geq 60 goto done",
		"$SystemDirs -notcontains",
	} {
		if !strings.Contains(u, want) {
			t.Errorf("uninstall.ps1 missing %q", want)
		}
	}
}
