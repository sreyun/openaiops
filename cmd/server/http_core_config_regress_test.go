package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// ---------------------------------------------------------------------------
// Config store: snapshot / marshal must not race with in-place map writers.
// ---------------------------------------------------------------------------

// Folder / category / note writers mutate the config maps in place under the
// write lock. save() and the GET /api/v1/config snapshot used to JSON-encode a
// shallow copy after releasing the lock: a concurrent map write during that
// encode is a fatal runtime error ("concurrent map iteration and map write")
// that kills the whole test binary — and, in production, the whole server.
func TestConfigSnapshotDoesNotRaceMapWriters(t *testing.T) {
	cs := newTestConfigStore(t)
	srv := &Server{cfg: cs}
	cs.mu.Lock()
	cs.cfg.HostFolderAssign = map[string]string{}
	cs.cfg.ResourceNotes = map[string]ResourceNote{}
	for i := 0; i < 300; i++ {
		id := fmt.Sprintf("host-%03d", i)
		cs.cfg.Categories[id] = "cat"
		cs.cfg.HostFolderAssign[id] = HostFolderUngroupedID
	}
	cs.mu.Unlock()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 2; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("host-%03d", (i*7+w)%300)
				cs.mu.Lock() // exactly what assignHostFolder / SetResourceNote do
				cs.cfg.HostFolderAssign[id] = fmt.Sprintf("f-%d", i%5)
				cs.cfg.Categories[id] = fmt.Sprintf("c-%d", i%5)
				cs.cfg.ResourceNotes[id] = ResourceNote{Alias: id}
				if i%3 == 0 {
					delete(cs.cfg.ResourceNotes, id)
				}
				cs.mu.Unlock()
			}
		}(w)
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := cs.save(); err != nil {
			t.Fatalf("save: %v", err)
		}
		if _, err := json.Marshal(srv.sanitizedConfig()); err != nil {
			t.Fatalf("marshal sanitized config: %v", err)
		}
	}
	close(stop)
	wg.Wait()
}

// cloneForRead must hand out maps that are not shared with the live config.
func TestCloneForReadIsDeep(t *testing.T) {
	cs := newTestConfigStore(t)
	cs.mu.Lock()
	cs.cfg.Categories["h1"] = "db"
	cs.mu.Unlock()
	c := cs.cloneForRead()
	c.Categories["h1"] = "changed"
	if got, _ := cs.CategoryOverride("h1"); got != "db" {
		t.Fatalf("clone shares the live Categories map: live value became %q", got)
	}
}

// ---------------------------------------------------------------------------
// GET /api/v1/config masking + settings round trip.
// ---------------------------------------------------------------------------

func seedConfigSecrets(cs *ConfigStore) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.cfg.Backup.Remote = BackupRemoteConfig{Enabled: true, AccessKey: "S3ACCESSKEYSECRET01", SecretKey: "S3SECRETKEYSECRET012"}
	cs.cfg.AI.SpeechAPIKey = "SPEECHKEYSECRET01234"
	cs.cfg.AI.MCPScopedTokensJSON = `[{"name":"m","token":"MCPSCOPEDSECRET0123","scopes":["metrics"]}]`
	cs.cfg.StatusPage.PublicToken = "STATUSPAGETOKEN01234"
	cs.cfg.AuditExport.WebhookURL = "https://hooks.example.com/AUDITHOOKSECRET0123"
	cs.cfg.VM.URL = "http://vmuser:VMPASSSECRET0123@vm.local:8428"
	cs.cfg.SecurityFeeds.ProxyURL = "http://proxyuser:PROXYPASSSECRET01@proxy.local:3128"
	cs.cfg.WebSecurity.Targets = []WebScanTarget{{
		ID: "w1", BaseURL: "https://app.example.com", AuthType: "basic",
		AuthPass: "WEBBASICPASSSECRET1", AuthHeader: "Authorization: Bearer WEBBEARERSECRET0123",
		AuthBody: `{"password":"WEBLOGINBODYSECRET1"}`,
	}}
	cs.cfg.CICDConnections = []CICDConnection{{ID: "c1", Name: "gl", Provider: "gitlab", Project: "g/r", Token: "CICDTOKENSECRET01234"}}
	cs.cfg.K8sClusters = []K8sClusterConfig{{ID: "k1", Name: "k8s", Token: "K8STOKENSECRET012345", KubeconfigYAML: "KUBECONFIGSECRETYAML"}}
	cs.cfg.MySQLConnections = []MySQLConnection{{ID: "m1", Name: "db", Host: "127.0.0.1", Password: "MYSQLPASSSECRET0123", Enabled: true}}
	cs.cfg.DataSources = []DataSource{{ID: "d1", Name: "prom", Type: "prometheus", URL: "http://p:9090", AuthUser: "u", AuthPass: "DSPASSSECRET0123456"}}
	cs.cfg.PrevInstallToken = "0123456789abcdef0123456789abcdef"
	cs.cfg.PrevTokenExpiresAt = time.Now().Add(time.Hour).Unix()
}

var seededSecrets = []string{
	"S3ACCESSKEYSECRET01", "S3SECRETKEYSECRET012", "SPEECHKEYSECRET01234", "MCPSCOPEDSECRET0123",
	"STATUSPAGETOKEN01234", "AUDITHOOKSECRET0123", "VMPASSSECRET0123", "PROXYPASSSECRET01",
	"WEBBASICPASSSECRET1", "WEBBEARERSECRET0123", "WEBLOGINBODYSECRET1", "CICDTOKENSECRET01234",
	"K8STOKENSECRET012345", "KUBECONFIGSECRETYAML", "MYSQLPASSSECRET0123", "DSPASSSECRET0123456",
	"0123456789abcdef0123456789abcdef",
}

func TestGetConfigMasksEverySecretSection(t *testing.T) {
	cs := newTestConfigStore(t)
	seedConfigSecrets(cs)
	srv := &Server{cfg: cs}
	rr := httptest.NewRecorder()
	srv.handleGetConfig(rr, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	body := rr.Body.String()
	for _, s := range seededSecrets {
		if strings.Contains(body, s) {
			t.Errorf("secret %q leaked unmasked in GET /api/v1/config", s)
		}
	}
	// The masked previous token must not be served at all (it used to be
	// echoed back by a settings save and become a viewer-readable token).
	var got map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &got)
	if v, _ := got["prev_install_token"].(string); v != "" {
		t.Errorf("prev_install_token must be omitted, got %q", v)
	}
	if !strings.Contains(body, "vm.local:8428") {
		t.Errorf("VM URL host should survive redaction: %s", body)
	}
}

// The settings / thresholds / content-audit pages save by GETting the masked
// config and POSTing it back whole. That round trip must not overwrite any
// stored credential with its mask, nor turn the masked previous install token
// into a usable token.
func TestSettingsRoundTripKeepsStoredSecrets(t *testing.T) {
	srv, _ := newTestServer(t)
	cs := srv.cfg
	seedConfigSecrets(cs)
	before := cs.Get()

	// 1. browser: GET full config
	rr := httptest.NewRecorder()
	srv.handleGetConfig(rr, httptest.NewRequest(http.MethodGet, "/api/v1/config", nil))
	var full map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	// 2. edit one section (as saveThresholds does) — and simulate an older
	// panel that still echoes a masked previous token.
	th := full["thresholds"].(map[string]any)
	th["cpu_warn"] = 77.0
	full["prev_install_token"] = maskSecret(before.PrevInstallToken)
	raw, _ := json.Marshal(full)
	// 3. POST it back
	rr = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/config", bytes.NewReader(raw))
	srv.handleSetConfig(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/config = %d %s", rr.Code, rr.Body.String())
	}

	after := cs.Get()
	if after.Thresholds.CPUWarn != 77 {
		t.Fatalf("threshold edit not applied: %v", after.Thresholds.CPUWarn)
	}
	if after.K8sClusters[0].Token != "K8STOKENSECRET012345" || after.K8sClusters[0].KubeconfigYAML != "KUBECONFIGSECRETYAML" {
		t.Errorf("K8s credentials overwritten by the settings save: %+v", after.K8sClusters[0])
	}
	if after.MySQLConnections[0].Password != "MYSQLPASSSECRET0123" {
		t.Errorf("MySQL password overwritten: %q", after.MySQLConnections[0].Password)
	}
	if after.CICDConnections[0].Token != "CICDTOKENSECRET01234" {
		t.Errorf("CI/CD token overwritten: %q", after.CICDConnections[0].Token)
	}
	if after.DataSources[0].AuthPass != "DSPASSSECRET0123456" {
		t.Errorf("data source password overwritten: %q", after.DataSources[0].AuthPass)
	}
	if after.Backup.Remote.SecretKey != "S3SECRETKEYSECRET012" || after.AI.SpeechAPIKey != "SPEECHKEYSECRET01234" ||
		after.StatusPage.PublicToken != "STATUSPAGETOKEN01234" || after.WebSecurity.Targets[0].AuthPass != "WEBBASICPASSSECRET1" {
		t.Errorf("a separately managed secret was overwritten by the settings save")
	}
	if after.PrevInstallToken != before.PrevInstallToken || after.PrevTokenExpiresAt != before.PrevTokenExpiresAt {
		t.Errorf("previous install token changed by settings save: %q", after.PrevInstallToken)
	}
	if cs.ValidInstallToken(maskSecret(before.PrevInstallToken)) {
		t.Fatal("the masked previous token (readable by every viewer) must never authenticate")
	}
	if !cs.ValidInstallToken(before.PrevInstallToken) {
		t.Fatal("the real previous token must stay valid during its grace window")
	}
}

// ---------------------------------------------------------------------------
// Install token: validate + consume is one atomic step.
// ---------------------------------------------------------------------------

func TestTryConsumeInstallTokenHonorsMaxUsesUnderConcurrency(t *testing.T) {
	cs := newTestConfigStore(t)
	tok := cs.InstallToken()
	cs.mu.Lock()
	cs.cfg.InstallTokenMaxUses = 1
	cs.cfg.InstallTokenUseCount = 0
	cs.mu.Unlock()

	var ok atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if cs.TryConsumeInstallToken(tok) {
				ok.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if n := ok.Load(); n != 1 {
		t.Fatalf("max_uses=1 token admitted %d concurrent registrations", n)
	}
	if cs.TryConsumeInstallToken(tok) {
		t.Fatal("exhausted token must be refused")
	}
}

// End to end through the register handler: N concurrent NEW agents against a
// one-time token → exactly one host is admitted.
func TestRegisterOneTimeTokenConcurrentNewHosts(t *testing.T) {
	srv, tok := newTestServer(t)
	srv.cfg.mu.Lock()
	srv.cfg.cfg.InstallTokenMaxUses = 1
	srv.cfg.cfg.InstallTokenUseCount = 0
	srv.cfg.mu.Unlock()

	var admitted atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rr := postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
				"host_id": fmt.Sprintf("new-host-%02d", i), "hostname": fmt.Sprintf("n%02d", i),
				"token": tok, "fingerprint": fmt.Sprintf("fp-%02d-xxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", i),
			})
			if rr.Code == http.StatusOK {
				admitted.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if n := admitted.Load(); n != 1 {
		t.Fatalf("one-time install token admitted %d new hosts", n)
	}
}

// ---------------------------------------------------------------------------
// PG lifecycle (retention, backups, SLA watcher, key rotation) starts on bind.
// ---------------------------------------------------------------------------

func TestBindPGStartsPGLifecycleOnce(t *testing.T) {
	var calls atomic.Int32
	orig := pgLifecycleStart
	pgLifecycleStart = func(*Server) { calls.Add(1) }
	defer func() { pgLifecycleStart = orig }()

	srv, _ := newTestServer(t) // NewServer runs before any PG is bound
	if n := calls.Load(); n != 0 {
		t.Fatalf("lifecycle started from NewServer without PG (%d)", n)
	}
	p, _ := mockPgStore(t)
	srv.bindPG(p)
	if n := calls.Load(); n != 1 {
		t.Fatalf("bindPG must start the PG lifecycle exactly once, got %d", n)
	}
	srv.startPGLifecycle()
	if n := calls.Load(); n != 1 {
		t.Fatalf("lifecycle must not start twice, got %d", n)
	}
}

// ---------------------------------------------------------------------------
// Load path keeps undecryptable ciphertext instead of wiping it.
// ---------------------------------------------------------------------------

func TestResetWithWrongKeyKeepsEncryptedSecrets(t *testing.T) {
	t.Setenv("AIOPS_SECRET_KEYS_PREV", "")
	t.Setenv("AIOPS_SECRET_KEY", "correct-key-A")
	path := filepath.Join(t.TempDir(), "cfg.json")
	cs, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs.mu.Lock()
	cs.cfg.SMTP.Password = "smtp-secret-123"
	cs.cfg.Users[0].MFASecret = "SEEDBASE32SEED"
	cs.cfg.K8sClusters = []K8sClusterConfig{{ID: "k1", Name: "k", Token: "k8s-token-abc"}}
	cs.mu.Unlock()
	if err := cs.save(); err != nil {
		t.Fatal(err)
	}

	// A recovery command runs with a stale / different key.
	t.Setenv("AIOPS_SECRET_KEY", "stale-key-B")
	cs2, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := cs2.ResetAdminPassword(); err != nil {
		t.Fatal(err)
	}

	// With the right key the secrets are all still there.
	t.Setenv("AIOPS_SECRET_KEY", "correct-key-A")
	cs3, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := cs3.Get()
	if got.SMTP.Password != "smtp-secret-123" {
		t.Errorf("SMTP password wiped by a reset under the wrong key: %q", got.SMTP.Password)
	}
	if got.Users[0].MFASecret != "SEEDBASE32SEED" {
		t.Errorf("MFA seed wiped: %q", got.Users[0].MFASecret)
	}
	if len(got.K8sClusters) != 1 || got.K8sClusters[0].Token != "k8s-token-abc" {
		t.Errorf("K8s token wiped: %+v", got.K8sClusters)
	}
}

// ---------------------------------------------------------------------------
// Activity / events RBAC and redaction.
// ---------------------------------------------------------------------------

func newScopedServer(t *testing.T) (*Server, func(user, role string, hosts []string) string) {
	t.Helper()
	s, _ := newTestServer(t)
	cfg, store := s.cfg, s.store
	store.RegisterHost("host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	store.RegisterHost("host-b", "beta", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	mk := func(user, role string, hosts []string) string {
		salt := genToken()[:16]
		cfg.mu.Lock()
		cfg.cfg.Users = append(cfg.cfg.Users, AccountConfig{
			Username: user, DisplayName: user, Role: role,
			Salt: salt, Hash: hashPassword("Passw0rd!", salt), AllowedHostIDs: hosts,
		})
		cfg.mu.Unlock()
		if err := cfg.save(); err != nil {
			t.Fatal(err)
		}
		return s.auth.issueSession(user)
	}
	return s, mk
}

func getAs(s *Server, h http.HandlerFunc, path, tok string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	h(rr, req)
	return rr
}

func TestActivityHidesTerminalCommandsAndOutOfScopeHosts(t *testing.T) {
	s, mk := newScopedServer(t)
	viewer := mk("viewer1", RoleViewer, nil)
	scoped := mk("scoped1", RoleOperator, []string{"host-a"})
	admin := mk("admin2", RoleAdmin, nil)
	s.store.AddLog(LogEntry{Kind: KindTerminal, Level: "info", Actor: "op", Host: "alpha", Message: "alpha$ mysql -pTERMSECRET-A"})
	s.store.AddLog(LogEntry{Kind: KindTerminal, Level: "info", Actor: "op", Host: "beta", Message: "beta$ export TOKEN=TERMSECRET-B"})
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "info", Actor: "op", Host: "beta", Message: "restart on beta OPBETA"})
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "info", Actor: "op", Message: "global setting changed GLOBALOP"})

	body := getAs(s, s.handleActivity, "/api/v1/activity", viewer).Body.String()
	if strings.Contains(body, "TERMSECRET") {
		t.Errorf("viewer can read terminal commands via /api/v1/activity: %s", body)
	}
	if !strings.Contains(body, "GLOBALOP") || !strings.Contains(body, "OPBETA") {
		t.Errorf("unscoped viewer should still see operations: %s", body)
	}

	body = getAs(s, s.handleActivity, "/api/v1/activity", scoped).Body.String()
	if !strings.Contains(body, "TERMSECRET-A") {
		t.Errorf("scoped operator should see in-scope terminal commands: %s", body)
	}
	if strings.Contains(body, "TERMSECRET-B") || strings.Contains(body, "OPBETA") {
		t.Errorf("scoped operator sees out-of-scope host activity: %s", body)
	}
	if !strings.Contains(body, "GLOBALOP") {
		t.Errorf("host-less entries must stay visible: %s", body)
	}

	body = getAs(s, s.handleActivity, "/api/v1/activity", admin).Body.String()
	if !strings.Contains(body, "TERMSECRET-A") || !strings.Contains(body, "TERMSECRET-B") {
		t.Errorf("admin should see everything: %s", body)
	}
	// The batch redactor enriches a bare hostname into the display label.
	var entries []LogEntry
	_ = json.Unmarshal([]byte(body), &entries)
	h, _ := s.store.GetHost("host-a")
	want := hostDisplayLabelFromHost(h)
	found := false
	for _, e := range entries {
		if strings.Contains(e.Message, "TERMSECRET-A") && e.Host == want {
			found = true
		}
	}
	if !found {
		t.Errorf("bare hostname not enriched to label %q: %+v", want, entries)
	}
}

func TestEventsRespectHostScope(t *testing.T) {
	s, mk := newScopedServer(t)
	scoped := mk("scoped2", RoleViewer, []string{"host-a"})
	s.store.mu.Lock()
	s.store.events = append(s.store.events,
		storedEvent{HostID: "host-a", Hostname: "alpha"},
		storedEvent{HostID: "host-b", Hostname: "beta"},
	)
	s.store.mu.Unlock()
	var evs []storedEvent
	if err := json.Unmarshal(getAs(s, s.handleEvents, "/api/v1/events", scoped).Body.Bytes(), &evs); err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].HostID != "host-a" {
		t.Fatalf("scoped user must only see in-scope plugin events, got %+v", evs)
	}
}

// ---------------------------------------------------------------------------
// Host delete forgets the host instead of writing an "ungrouped" marker.
// ---------------------------------------------------------------------------

func TestDeleteHostForgetsFolderAndCategory(t *testing.T) {
	s, mk := newScopedServer(t)
	admin := mk("admin3", RoleAdmin, nil)
	if err := s.cfg.SetCategory("host-a", "db"); err != nil {
		t.Fatal(err)
	}
	del := func(id string) int {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/hosts/"+id, nil)
		req.SetPathValue("id", id)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: admin})
		s.handleDeleteHost(rr, req)
		return rr.Code
	}
	if code := del("host-a"); code != http.StatusOK {
		t.Fatalf("delete = %d", code)
	}
	if code := del("never-existed"); code != http.StatusNotFound {
		t.Fatalf("delete unknown = %d", code)
	}
	cfg := s.cfg.Get()
	for _, id := range []string{"host-a", "never-existed"} {
		if _, ok := cfg.HostFolderAssign[id]; ok {
			t.Errorf("HostFolderAssign still holds %s: %v", id, cfg.HostFolderAssign[id])
		}
		if _, ok := cfg.Categories[id]; ok {
			t.Errorf("Categories still holds %s", id)
		}
	}
}

// ---------------------------------------------------------------------------
// Alert list fills the group chip again.
// ---------------------------------------------------------------------------

func TestAlertsListCarriesGroup(t *testing.T) {
	srv, _ := newTestServer(t)
	srv.store.RegisterHost("h-grp", "dbnode", "fp-gggggggggggggggggggggggggggggggg")
	srv.store.mu.Lock()
	if h := srv.store.hosts["h-grp"]; h != nil {
		h.LastSeen = time.Now().Add(-time.Hour).Unix() // offline → one alert
	}
	srv.store.mu.Unlock()
	if err := srv.cfg.SetCategory("h-grp", "数据库"); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	srv.handleAlerts(rr, httptest.NewRequest(http.MethodGet, "/api/v1/alerts", nil))
	var alerts []Alert
	if err := json.Unmarshal(rr.Body.Bytes(), &alerts); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, a := range alerts {
		if a.HostID == "h-grp" {
			found = true
			if a.Group == "" {
				t.Errorf("alert for a host in a folder has no group: %+v", a)
			}
		}
	}
	if !found {
		t.Fatalf("expected an offline alert for h-grp, got %+v", alerts)
	}
}

// ---------------------------------------------------------------------------
// Routes: license card endpoints and the stamped Service Worker.
// ---------------------------------------------------------------------------

func TestLicenseRoutesRegistered(t *testing.T) {
	srv, _ := newTestServer(t)
	mux := srv.Routes()
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/license", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/license = %d %s", rr.Code, rr.Body.String())
	}
	var st licenseStatusResult
	if err := json.Unmarshal(rr.Body.Bytes(), &st); err != nil || st.State == "" {
		t.Fatalf("license payload: %v %s", err, rr.Body.String())
	}
	rrPost := httptest.NewRecorder()
	mux.ServeHTTP(rrPost, httptest.NewRequest(http.MethodPost, "/api/v1/admin/license", strings.NewReader(`{}`)))
	if rrPost.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/admin/license = %d, want 400", rrPost.Code)
	}
	rrDel := httptest.NewRecorder()
	mux.ServeHTTP(rrDel, httptest.NewRequest(http.MethodDelete, "/api/v1/admin/license", nil))
	if rrDel.Code != http.StatusOK {
		t.Fatalf("DELETE /api/v1/admin/license = %d, want 200", rrDel.Code)
	}
}

func TestServiceWorkerIsVersionStamped(t *testing.T) {
	old := appVersion
	appVersion = "v9.9.9"
	defer func() { appVersion = old }()
	srv, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	srv.Routes().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/sw.js", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("/sw.js = %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, swVersionPlaceholder) {
		t.Fatal("/sw.js still contains the version placeholder")
	}
	if !strings.Contains(body, `"aiops-classic-v9.9.9"`) {
		t.Fatal("/sw.js cache name must carry the release version")
	}
}

func TestSWCacheVersionSanitizes(t *testing.T) {
	old := appVersion
	defer func() { appVersion = old }()
	for _, c := range []struct{ in, want string }{
		{"v1.1.75", "v1.1.75"}, {"", "dev"}, {"feature/branch build", "feature-branch-build"},
	} {
		appVersion = c.in
		if got := swCacheVersion(); got != c.want {
			t.Fatalf("swCacheVersion(%q)=%q want %q", c.in, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// /dl/<file>.sha256 is memoized by file identity.
// ---------------------------------------------------------------------------

type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestDistChecksumIsCached(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "aiops-agent-linux-amd64")
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), 1<<16), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	var read atomic.Int64
	open := func() io.Reader {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return countingReader{f, &read}
	}
	a, err := distFileSHA256(p, fi, open())
	if err != nil {
		t.Fatal(err)
	}
	first := read.Load()
	b, _ := distFileSHA256(p, fi, open())
	if a != b || read.Load() != first {
		t.Fatalf("second checksum request re-read the file (%d → %d bytes)", first, read.Load())
	}
	// A replaced binary (different size) is re-hashed.
	if err := os.WriteFile(p, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi2, _ := os.Stat(p)
	c, _ := distFileSHA256(p, fi2, open())
	if c == a {
		t.Fatal("checksum not refreshed after the file changed")
	}

	// Through the handler: correct digest line.
	srv := &Server{distDir: dir}
	rr := httptest.NewRecorder()
	srv.handleDownload(rr, httptest.NewRequest(http.MethodGet, "/dl/aiops-agent-linux-amd64.sha256", nil))
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Body.String(), c+"  aiops-agent-linux-amd64") {
		t.Fatalf("checksum handler = %d %q", rr.Code, rr.Body.String())
	}
}

// ---------------------------------------------------------------------------
// clientIP: forged CF-Connecting-IP / leftmost X-Forwarded-For are not trusted.
// ---------------------------------------------------------------------------

func TestClientIPResistsSpoofedProxyHeaders(t *testing.T) {
	srv := &Server{cfg: &ConfigStore{cfg: ServerConfig{TrustProxy: true}}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Header.Set("CF-Connecting-IP", "1.2.3.4") // client-supplied, passed through by nginx
	req.Header.Set("X-Real-IP", "203.0.113.50")   // set by nginx from $remote_addr
	if got := srv.clientIP(req); got != "203.0.113.50" {
		t.Fatalf("forged CF-Connecting-IP must be ignored by default, got %q", got)
	}

	// Proxy that only appends X-Forwarded-For: the client's own prefix is not trusted.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "127.0.0.1:5000"
	req2.Header.Set("X-Forwarded-For", "9.9.9.9, 203.0.113.77")
	if got := srv.clientIP(req2); got != "203.0.113.77" {
		t.Fatalf("leftmost XFF entry is client-controlled; want rightmost public hop, got %q", got)
	}

	// Explicit Cloudflare opt-in restores CF-Connecting-IP.
	srvCF := &Server{cfg: &ConfigStore{cfg: ServerConfig{TrustProxy: true, TrustCFConnectingIP: true}}}
	if got := srvCF.clientIP(req); got != "1.2.3.4" {
		t.Fatalf("trust_cf_connecting_ip should honor CF-Connecting-IP, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// Web scan SSRF guard.
// ---------------------------------------------------------------------------

func TestWebScanBlocksMetadataAndCGNAT(t *testing.T) {
	for _, u := range []string{
		"http://100.100.100.200/latest/meta-data/", // Alibaba Cloud metadata
		"http://169.254.169.254/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		if err := assertURLAllowed(u, false); err == nil {
			t.Errorf("%s must be refused with allow_private=false", u)
		}
		if err := assertURLAllowed(u, true); err == nil {
			t.Errorf("%s must be refused even with allow_private=true", u)
		}
	}
	if err := assertURLAllowed("http://100.64.1.1/", false); err == nil {
		t.Error("CGNAT 100.64.0.0/10 must be refused with allow_private=false")
	}
	if err := assertURLAllowed("http://10.1.2.3/", true); err != nil {
		t.Errorf("allow_private=true must still permit RFC1918 targets: %v", err)
	}
}

// The scanner must re-check the address it actually connects to: a name that
// passed the pre-check but now resolves to a private address (DNS rebinding)
// is refused at connect time.
func TestWebScanClientRechecksDialedAddress(t *testing.T) {
	hit := false
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer ts.Close()

	b := newBuiltinScanContext(WebScanTarget{BaseURL: ts.URL}, false, nil)
	// Bypass assertURLAllowed on purpose (that is what rebinding achieves).
	resp, err := b.client.Get(ts.URL)
	if err == nil {
		resp.Body.Close()
		t.Fatal("connect-time guard did not refuse a loopback peer with allow_private=false")
	}
	if hit {
		t.Fatal("request reached the private target")
	}
	// allow_private=true keeps intranet scanning working.
	b2 := newBuiltinScanContext(WebScanTarget{BaseURL: ts.URL}, true, nil)
	resp, err = b2.client.Get(ts.URL)
	if err != nil {
		t.Fatalf("allow_private=true must reach loopback: %v", err)
	}
	resp.Body.Close()
}

// ---------------------------------------------------------------------------
// Reset-admin local API.
// ---------------------------------------------------------------------------

func TestResetAdminAPIHardening(t *testing.T) {
	now := time.Now()
	st := &resetAPIState{token: "tok-0123456789abcdef", issuedAt: now, ttl: time.Minute, now: func() time.Time { return now }}
	resets := 0
	h := newResetAdminAPIHandler(st, "9999", func() (string, string, error) {
		resets++
		return "admin", "NewPass-123", nil
	}, nil)
	do := func(method, path, host, ctype, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Host = host
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		h.ServeHTTP(rr, req)
		return rr
	}
	good := `{"token":"tok-0123456789abcdef","username":"admin"}`

	// The token is never handed out over HTTP.
	if rr := do(http.MethodGet, "/reset-token", "127.0.0.1:9999", "", ""); strings.Contains(rr.Body.String(), st.token) {
		t.Fatalf("/reset-token leaked the one-time token: %s", rr.Body.String())
	}
	// DNS-rebinding Host is refused.
	if rr := do(http.MethodPost, "/reset-password", "evil.example:9999", "application/json", good); rr.Code != http.StatusForbidden {
		t.Fatalf("foreign Host accepted: %d", rr.Code)
	}
	// Form posts (no JSON content type) are refused.
	if rr := do(http.MethodPost, "/reset-password", "127.0.0.1:9999", "text/plain", good); rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("non-JSON content type accepted: %d", rr.Code)
	}
	if resets != 0 {
		t.Fatal("password reset ran for a rejected request")
	}
	// Valid request works exactly once.
	if rr := do(http.MethodPost, "/reset-password", "localhost:9999", "application/json; charset=utf-8", good); rr.Code != http.StatusOK {
		t.Fatalf("valid reset = %d %s", rr.Code, rr.Body.String())
	}
	if rr := do(http.MethodPost, "/reset-password", "127.0.0.1:9999", "application/json", good); rr.Code != http.StatusForbidden {
		t.Fatalf("token reuse accepted: %d", rr.Code)
	}

	// TTL is enforced.
	st2 := &resetAPIState{token: "tok-expired-000000000", issuedAt: now.Add(-10 * time.Minute), ttl: 5 * time.Minute, now: time.Now}
	h2 := newResetAdminAPIHandler(st2, "9999", func() (string, string, error) { return "a", "b", nil }, nil)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/reset-password", strings.NewReader(`{"token":"tok-expired-000000000","username":"admin"}`))
	req.Host = "127.0.0.1:9999"
	req.Header.Set("Content-Type", "application/json")
	h2.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expired token accepted: %d", rr.Code)
	}
}

// ---------------------------------------------------------------------------
// Support bundle: PG calls are bounded.
// ---------------------------------------------------------------------------

func TestSupportConnectivityTimesOutOnStalledPG(t *testing.T) {
	old := supportPGTimeout
	supportPGTimeout = 150 * time.Millisecond
	defer func() { supportPGTimeout = old }()

	db, mock, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectPing().WillDelayFor(3 * time.Second)
	srv := &Server{cfg: newTestConfigStore(t), pg: &pgStore{db: db}}

	start := time.Now()
	out := srv.supportConnectivity()
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("supportConnectivity blocked %v on a stalled PG", el)
	}
	pg, _ := out["postgres"].(map[string]any)
	if pg == nil || pg["reachable"] != false || pg["error"] == nil {
		t.Fatalf("stalled PG must be reported as unreachable with an error: %+v", out["postgres"])
	}
}
