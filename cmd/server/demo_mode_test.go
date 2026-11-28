package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDemoModeAccountAndLoginInfo(t *testing.T) {
	t.Setenv("AIOPS_DEMO_USER", "demo")
	t.Setenv("AIOPS_DEMO_PASSWORD", "Demo@2026")
	t.Setenv("AIOPS_DEMO_SEED", "0")
	t.Setenv("AIOPS_DEMO_ROLE", "")
	srv, _ := newTestServer(t)
	dir := t.TempDir()
	srv.setupDemoMode(dir)

	u, ok := srv.cfg.UserByName("demo")
	if !ok || u.Role != RoleOperator || u.MustChangePassword || !verifyPassword("Demo@2026", u.Salt, u.Hash) {
		t.Fatalf("demo account not provisioned correctly: ok=%v role=%q must=%v", ok, u.Role, u.MustChangePassword)
	}

	// The factory admin/admin password is replaced and written to the data dir.
	admin, _ := srv.cfg.UserByName("admin")
	if verifyPassword("admin", admin.Salt, admin.Hash) {
		t.Fatal("factory admin password still valid in demo mode")
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".admin_initial_password"))
	if err != nil {
		t.Fatalf("admin password file: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || lines[0] != "admin" || !verifyPassword(lines[1], admin.Salt, admin.Hash) {
		t.Fatalf("admin password file content does not match the stored hash")
	}

	// Login page payload carries the demo credentials.
	rr := httptest.NewRecorder()
	srv.handleSSOLoginInfo(rr, httptest.NewRequest(http.MethodGet, "/api/v1/auth/sso/info", nil))
	var body struct {
		Demo map[string]string `json:"demo"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	if body.Demo["username"] != "demo" || body.Demo["password"] != "Demo@2026" {
		t.Fatalf("login info demo = %v", body.Demo)
	}

	// A restart resets whatever a visitor changed.
	if err := srv.cfg.SetUserPassword("demo", "Other#Pass1"); err != nil {
		t.Fatal(err)
	}
	srv.setupDemoMode(dir)
	u, _ = srv.cfg.UserByName("demo")
	if !verifyPassword("Demo@2026", u.Salt, u.Hash) {
		t.Fatal("demo password not reset on restart")
	}
}

func TestDemoAccountSelfServiceLocked(t *testing.T) {
	t.Setenv("AIOPS_DEMO_USER", "demo")
	t.Setenv("AIOPS_DEMO_PASSWORD", "Demo@2026")
	t.Setenv("AIOPS_DEMO_SEED", "0")
	srv, _ := newTestServer(t)
	srv.setupDemoMode(t.TempDir())
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := srv.authMiddleware(ok)

	call := func(user, method, path string) int {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: srv.auth.issueSession(user)})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	for _, p := range []string{"/api/v1/password", "/api/v1/profile", "/api/v1/mfa/setup", "/api/v1/mfa/enable", "/api/user/terminal-password/set", "/api/v1/auth/sso/identities/oidc"} {
		method := http.MethodPost
		if strings.HasPrefix(p, "/api/v1/auth/sso/identities/") {
			method = http.MethodDelete
		}
		if code := call("demo", method, p); code != http.StatusForbidden {
			t.Errorf("demo %s %s = %d, want 403", method, p, code)
		}
	}
	if code := call("demo", http.MethodGet, "/api/v1/me"); code != http.StatusOK {
		t.Errorf("demo GET /api/v1/me = %d, want 200", code)
	}
	if err := srv.cfg.CreateUser("alice", "Alice#Pass1", "", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	if code := call("alice", http.MethodPost, "/api/v1/password"); code != http.StatusOK {
		t.Errorf("non-demo POST /api/v1/password = %d, want 200 (passes the middleware)", code)
	}
}

func TestDemoModeOffByDefault(t *testing.T) {
	t.Setenv("AIOPS_DEMO_USER", "")
	t.Setenv("AIOPS_DEMO_PASSWORD", "")
	srv, _ := newTestServer(t)
	srv.setupDemoMode(t.TempDir())
	if srv.demo != nil || srv.demoLoginInfo() != nil {
		t.Fatal("demo mode should be off without env")
	}
	admin, _ := srv.cfg.UserByName("admin")
	if !verifyPassword("admin", admin.Salt, admin.Hash) {
		t.Fatal("factory admin password must stay unchanged outside demo mode")
	}
}

func TestDemoAccountNotLockedByFailedLogins(t *testing.T) {
	t.Setenv("AIOPS_DEMO_USER", "demo")
	t.Setenv("AIOPS_DEMO_PASSWORD", "Demo@2026")
	t.Setenv("AIOPS_DEMO_SEED", "0")
	srv, _ := newTestServer(t)
	srv.setupDemoMode(t.TempDir())
	if err := srv.cfg.CreateUser("bob", "Bob#Pass12345", "", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	login := func(user, pass string, n int) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/login",
			strings.NewReader(`{"username":"`+user+`","password":"`+pass+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "203.0.113." + strconv.Itoa(n%250+1) + ":40000"
		rr := httptest.NewRecorder()
		srv.handleLogin(rr, req)
		return rr.Code
	}
	// Wrong passwords from rotating addresses (stays under the per-IP limit).
	for i := 0; i < 30; i++ {
		login("demo", "wrong-"+strconv.Itoa(i), i)
		login("bob", "wrong-"+strconv.Itoa(i), i)
	}
	if code := login("demo", "Demo@2026", 240); code != http.StatusOK {
		t.Fatalf("demo login after failed attempts = %d, want 200 (no per-account lockout)", code)
	}
	if code := login("bob", "Bob#Pass12345", 241); code != http.StatusTooManyRequests {
		t.Fatalf("non-demo account login after failed attempts = %d, want 429 (lockout kept)", code)
	}
}
