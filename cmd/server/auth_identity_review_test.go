package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// Regression tests for the S01 auth / identity review (SSO binding, secret
// handling, recovery, profile and MFA self-service).

// isolateSecretEnv clears every env var the secret-key code reads and makes the
// test restore them (t.Setenv also undoes os.Setenv done by code under test).
func isolateSecretEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"AIOPS_SECRET_KEY", "AIOPS_SECRET_KEY_ID", "AIOPS_SECRET_KEYS_PREV", "AIOPS_SECRET_KEY_STORE", "AIOPS_DATA_DIR"} {
		t.Setenv(k, "")
	}
}

func sessionReq(method, path string, body []byte, tok string) *http.Request {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	return req
}

func ssoErrorFromLocation(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	loc := rr.Header().Get("Location")
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("bad Location %q: %v", loc, err)
	}
	return u.Query().Get("sso_error")
}

// r1-1: an unbound IdP subject whose username hint equals an existing local
// account (nickname "admin", or admin@anything) must never log into it.
func TestProvisionSSOUserNeverBindsExistingAccountByName(t *testing.T) {
	s := newSSOTestServer(t)
	before, _ := s.cfg.UserByName("admin")

	for _, req := range []ssoProvisionReq{
		{Provider: ssoProviderWechat, Subject: "wx-attacker", UsernameHint: "admin", Role: RoleViewer},
		{Provider: ssoProviderOIDC, Subject: "oidc-attacker", Email: "admin@evil.example", Role: RoleViewer},
	} {
		// auto_create off: no account to link → refused, nothing bound.
		if u, err := s.provisionSSOUser(req); err == nil {
			t.Fatalf("hint %q/%q must not resolve to an existing account, got %q", req.UsernameHint, req.Email, u)
		}
		// auto_create on: a NEW suffixed account, never "admin".
		req.AutoCreate = true
		u, err := s.provisionSSOUser(req)
		if err != nil {
			t.Fatalf("auto-create: %v", err)
		}
		if u == "admin" {
			t.Fatal("SSO login with hint 'admin' was mapped onto the local admin account")
		}
		if got, _ := s.cfg.UserByIdentity(req.Provider, req.Subject); got.Username != u {
			t.Fatalf("identity should be bound to the new account %q, got %q", u, got.Username)
		}
	}
	after, _ := s.cfg.UserByName("admin")
	if len(after.Identities) != 0 || after.Role != before.Role || after.Email != before.Email {
		t.Fatalf("local admin account was modified: %+v", after)
	}
}

// r1-2: secrets that cannot be decrypted with the loaded key must survive a
// save and decrypt again once the right key is back.
func TestUndecryptableConfigSecretsSurviveSave(t *testing.T) {
	isolateSecretEnv(t)
	t.Setenv("AIOPS_SECRET_KEY", "key-A-correct")
	path := filepath.Join(t.TempDir(), "cfg.json")
	cs, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs.mu.Lock()
	cs.cfg.SMTP.Password = "smtp-pass-123"
	cs.cfg.SMS.SecretKey = "sms-sk-456"
	cs.mu.Unlock()
	if err := cs.SetUserMFA("admin", true, "JBSWY3DPEHPK3PXP"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("smtp-pass-123")) || bytes.Contains(raw, []byte("sms-sk-456")) || bytes.Contains(raw, []byte("JBSWY3DPEHPK3PXP")) {
		t.Fatal("secrets must be encrypted at rest")
	}

	// Wrong key (typo / lost key store): load + save must not destroy anything.
	t.Setenv("AIOPS_SECRET_KEY", "key-B-wrong")
	cs2, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cs2.Get().SMTP.Password; got == "" || got == "smtp-pass-123" {
		t.Fatalf("undecryptable secret should stay as ciphertext in memory, got %q", got)
	}
	if err := cs2.SetMFARequired(false); err != nil { // any write → save()
		t.Fatal(err)
	}

	t.Setenv("AIOPS_SECRET_KEY", "key-A-correct")
	cs3, err := NewConfigStore(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := cs3.Get()
	if c.SMTP.Password != "smtp-pass-123" || c.SMS.SecretKey != "sms-sk-456" {
		t.Fatalf("secrets lost after a save under the wrong key: smtp=%q sms=%q", c.SMTP.Password, c.SMS.SecretKey)
	}
	if u, _ := cs3.UserByName("admin"); u.MFASecret != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("MFA seed lost: %q", u.MFASecret)
	}
}

// r1-16: SMS / voice-call secret keys and the speech API key are sealed at rest.
func TestEncryptConfigSecretsCoversSMSVoiceSpeech(t *testing.T) {
	isolateSecretEnv(t)
	t.Setenv("AIOPS_SECRET_KEY", "k")
	var c ServerConfig
	c.SMS.SecretKey, c.VoiceCall.SecretKey, c.AI.SpeechAPIKey = "a", "b", "c"
	encryptConfigSecrets(&c)
	if !isEncryptedSecret(c.SMS.SecretKey) || !isEncryptedSecret(c.VoiceCall.SecretKey) || !isEncryptedSecret(c.AI.SpeechAPIKey) {
		t.Fatalf("not encrypted: %+v %+v %q", c.SMS.SecretKey, c.VoiceCall.SecretKey, c.AI.SpeechAPIKey)
	}
	if n := decryptConfigSecrets(&c); n != 0 {
		t.Fatalf("decrypt failures: %d", n)
	}
	if c.SMS.SecretKey != "a" || c.VoiceCall.SecretKey != "b" || c.AI.SpeechAPIKey != "c" {
		t.Fatal("round trip failed")
	}
}

// r1-3: the key store defaults next to the config (persistent volume), not cwd.
func TestSecretKeyStorePathDefaultsToConfigDir(t *testing.T) {
	isolateSecretEnv(t)
	dir := t.TempDir()
	setSecretKeyStoreDir(dir)
	defer setSecretKeyStoreDir("")
	if _, err := os.Stat(filepath.Join(".", secretKeyStoreFileName)); err == nil {
		t.Skip("a legacy ./secret_keys.json exists in the package dir")
	}
	if got, want := secretKeyStorePath(), filepath.Join(dir, secretKeyStoreFileName); got != want {
		t.Fatalf("store path = %q, want %q", got, want)
	}
	t.Setenv("AIOPS_SECRET_KEY_STORE", filepath.Join(dir, "x.json"))
	if got := secretKeyStorePath(); got != filepath.Join(dir, "x.json") {
		t.Fatalf("explicit store path ignored: %q", got)
	}
}

// r1-3: a failed key-store write must not switch the process to the new key.
func TestRotateSecretKeyStoreWriteFailureKeepsEnv(t *testing.T) {
	isolateSecretEnv(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AIOPS_SECRET_KEY", "key-before-rotation")
	t.Setenv("AIOPS_SECRET_KEY_STORE", filepath.Join(blocker, "sub", "secret_keys.json"))
	s := newSSOTestServer(t)
	if _, err := s.rotateConfigSecretKey("test", 0); err == nil {
		t.Fatal("rotation must fail when the key store cannot be written")
	}
	if got := os.Getenv("AIOPS_SECRET_KEY"); got != "key-before-rotation" {
		t.Fatalf("env switched to an unpersisted key: %q", got)
	}
}

// r1-5: rotation re-wraps CI/CD tokens and never reuses a key id.
func TestRotateSecretKeyRewrapsCICDTokensAndUniqueIDs(t *testing.T) {
	isolateSecretEnv(t)
	dir := t.TempDir()
	t.Setenv("AIOPS_SECRET_KEY", "key-original")
	t.Setenv("AIOPS_SECRET_KEY_ID", "orig")
	t.Setenv("AIOPS_SECRET_KEY_STORE", filepath.Join(dir, "secret_keys.json"))
	s := newSSOTestServer(t)
	conn, err := s.cfg.AddCICDConnection(CICDConnection{Name: "gl", Provider: "gitlab", BaseURL: "https://gitlab.example", Token: "glpat-secret"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(conn.Token, secretEncPrefixV2+"orig:") {
		t.Fatalf("token not sealed under the original key: %q", conn.Token)
	}
	var ids []string
	for i := 0; i < 3; i++ { // three rotations on the same day
		out, err := s.rotateConfigSecretKey("test", 0)
		if err != nil {
			t.Fatalf("rotate %d: %v", i, err)
		}
		ids = append(ids, fmt.Sprint(out["primary_id"]))
	}
	if ids[0] == ids[1] || ids[1] == ids[2] || ids[0] == ids[2] {
		t.Fatalf("key ids must be unique: %v", ids)
	}
	got, _ := s.cfg.GetCICDConnection(conn.ID)
	if !strings.HasPrefix(got.Token, secretEncPrefixV2+ids[2]+":") {
		t.Fatalf("CI/CD token not re-wrapped under the new primary key %s: %q", ids[2], got.Token)
	}
	// Only the current key is needed now.
	t.Setenv("AIOPS_SECRET_KEYS_PREV", "")
	if decryptSecret(got.Token) != "glpat-secret" {
		t.Fatal("re-wrapped token does not decrypt with the current key alone")
	}
	st, err := loadSecretKeyStore()
	if err != nil || st.IntervalDay != 0 {
		t.Fatalf("manual rotation without interval must not enable auto-rotation: %+v %v", st, err)
	}
}

// r1-4: after a master-key rotation, logs sealed with the key handed out at
// registration (previous master) are still accepted.
func TestAgentLogsDecryptWithPreviousMasterKey(t *testing.T) {
	isolateSecretEnv(t)
	t.Setenv("AIOPS_SECRET_KEY", "master-old")
	srv, token := newTestServer(t)
	const hostID, fp = "h-rot", "fp-rot-0001"
	rr := postJSON(t, srv.handleRegister, "/api/v1/agent/register", map[string]string{
		"host_id": hostID, "hostname": "n", "token": token, "fingerprint": fp,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rr.Code, rr.Body)
	}
	var reg struct {
		LogKey string `json:"log_key"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &reg)
	key, _ := base64.StdEncoding.DecodeString(reg.LogKey)

	// Rotate: new primary, old one kept for decryption.
	t.Setenv("AIOPS_SECRET_KEY", "master-new")
	t.Setenv("AIOPS_SECRET_KEY_ID", "v2")
	t.Setenv("AIOPS_SECRET_KEYS_PREV", "v1:master-old")

	plain, _ := json.Marshal(shared.LogBatch{HostID: hostID, Lines: []shared.LogLine{{Ts: time.Now().Unix(), Source: "/x", Level: "info", Message: "m"}}})
	sealed, err := sealLog(key, plain)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/logs", bytes.NewReader(sealed))
	req.Header.Set("X-Log-Enc", "aesgcm-gzip")
	req.Header.Set("X-Agent-Fingerprint", fp)
	rr2 := httptest.NewRecorder()
	srv.handleAgentLogs(rr2, req)
	if rr2.Code != http.StatusOK {
		t.Fatalf("logs sealed with the pre-rotation key were rejected: %d %s", rr2.Code, rr2.Body)
	}
}

// r1-6: the OAuth state is bound to the initiating browser via a cookie.
func TestSSOStateBoundToBrowserCookie(t *testing.T) {
	s := newSSOTestServer(t)
	if err := s.cfg.SetSSOConfig(SSOConfig{Feishu: SSOProviderConfig{Enabled: true, AppID: "cli_x", AppSecret: "sec", DefaultRole: RoleViewer}}); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.handleSSOLogin(rr, httptest.NewRequest(http.MethodGet, "/api/v1/auth/feishu/login", nil))
	if rr.Code != http.StatusFound {
		t.Fatalf("login: %d", rr.Code)
	}
	loc, _ := url.Parse(rr.Header().Get("Location"))
	state := loc.Query().Get("state")
	var cookie *http.Cookie
	for _, c := range rr.Result().Cookies() {
		if c.Name == oauthStateCookie {
			cookie = c
		}
	}
	if state == "" || cookie == nil || cookie.Value != state || !cookie.HttpOnly {
		t.Fatalf("login must set an HttpOnly state cookie equal to the state: state=%q cookie=%+v", state, cookie)
	}

	// Callback in a browser WITHOUT that cookie (attacker-supplied URL) → rejected.
	rr = httptest.NewRecorder()
	s.handleSSOCallback(rr, httptest.NewRequest(http.MethodGet, "/api/v1/auth/feishu/callback?code=c&state="+url.QueryEscape(state), nil))
	if got := ssoErrorFromLocation(t, rr); got != "state" {
		t.Fatalf("callback without state cookie: sso_error=%q, want state", got)
	}

	// Bind flow: state cookie present but the session is not the binding user.
	ssoStatesMu.Lock()
	ssoStates["bind-state"] = ssoStateEntry{Provider: ssoProviderFeishu, BindUser: "admin", ExpiresAt: time.Now().Add(time.Minute).Unix()}
	ssoStatesMu.Unlock()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/feishu/callback?code=c&state=bind-state", nil)
	req.AddCookie(&http.Cookie{Name: oauthStateCookie, Value: "bind-state"})
	rr = httptest.NewRecorder()
	s.handleSSOCallback(rr, req)
	if got := ssoErrorFromLocation(t, rr); got != "bind_auth" {
		t.Fatalf("bind callback without the binding user's session: sso_error=%q, want bind_auth", got)
	}
}

// r1-6: OIDC callback checks the cookie before any IdP traffic.
func TestOIDCCallbackRequiresStateCookie(t *testing.T) {
	s := newSSOTestServer(t)
	if err := s.cfg.SetOIDCConfig(OIDCConfig{Enabled: true, Issuer: "http://127.0.0.1:1", ClientID: "c", DefaultRole: RoleViewer}); err != nil {
		t.Fatal(err)
	}
	oidcStatesMu.Lock()
	oidcStates["oidc-st"] = oidcStateEntry{Nonce: "n", ExpiresAt: time.Now().Add(time.Minute).Unix()}
	oidcStatesMu.Unlock()
	rr := httptest.NewRecorder()
	s.handleOIDCCallback(rr, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=c&state=oidc-st", nil))
	if got := ssoErrorFromLocation(t, rr); got != "state" {
		t.Fatalf("sso_error=%q, want state", got)
	}
}

// r1-14: SSO login honours forced password change / global MFA enrollment, and
// a restricted session cannot start a bind.
func TestSSOLoginHonoursPostAuthPolicy(t *testing.T) {
	s := newSSOTestServer(t)
	if err := s.cfg.CreateUser("ops1", "Password1!", "Ops", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	sessionKind := func(rr *httptest.ResponseRecorder) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, c := range rr.Result().Cookies() {
			if c.Name == sessionCookie {
				req.AddCookie(c)
			}
		}
		return req
	}

	s.cfg.SetMustChangePassword("ops1")
	rr := httptest.NewRecorder()
	s.finishSSOLogin(rr, httptest.NewRequest(http.MethodGet, "/cb", nil), "ops1", ssoProviderFeishu)
	if !s.auth.isPasswordChangeOnly(sessionKind(rr)) {
		t.Fatal("MustChangePassword account got a full session through SSO")
	}

	s.cfg.ClearMustChangePassword("ops1")
	if err := s.cfg.SetMFARequired(true); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	s.finishSSOLogin(rr, httptest.NewRequest(http.MethodGet, "/cb", nil), "ops1", ssoProviderFeishu)
	if !s.auth.isRestricted(sessionKind(rr)) {
		t.Fatal("global MFA enforcement bypassed through SSO login")
	}

	// A restricted session must not be able to start a bind.
	if err := s.cfg.SetSSOConfig(SSOConfig{Feishu: SSOProviderConfig{Enabled: true, AppID: "cli_x", AppSecret: "sec", DefaultRole: RoleViewer}}); err != nil {
		t.Fatal(err)
	}
	tok := s.auth.issueRestrictedSession("ops1")
	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/feishu/login?bind=1", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr = httptest.NewRecorder()
	s.handleSSOLogin(rr, req)
	if got := ssoErrorFromLocation(t, rr); got != "bind_auth" {
		t.Fatalf("restricted session started a bind: sso_error=%q", got)
	}
}

// r1-7 / r1-20: public recovery endpoints cap the body; a policy failure does
// not burn the one-time reset token; the stored string is what is validated.
func TestResetPasswordBodyCapAndTokenOrder(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "ops1@example.com", RoleOperator); err != nil {
		t.Fatal(err)
	}
	big := `{"reset_token":"x","new_password":"` + strings.Repeat("A", maxAuthBodyBytes+10) + `"}`
	rr := httptest.NewRecorder()
	srv.handleResetPassword(rr, httptest.NewRequest(http.MethodPost, "/api/v1/account/reset-password", strings.NewReader(big)))
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), Tr(httptest.NewRequest("GET", "/", nil), "common.invalid_json")) {
		t.Fatalf("oversized body should be rejected as invalid JSON: %d %s", rr.Code, rr.Body)
	}

	tok := srv.emailMgr.issueResetToken("ops1", "ops1@example.com")
	rr = postJSON(t, srv.handleResetPassword, "/api/v1/account/reset-password", map[string]string{"reset_token": tok, "new_password": "weak"})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("weak password: %d", rr.Code)
	}
	// Token must still be valid; "Password1 " (space = special char) is accepted
	// exactly like the browser-side pwPolicyOK accepts it.
	rr = postJSON(t, srv.handleResetPassword, "/api/v1/account/reset-password", map[string]string{"reset_token": tok, "new_password": "Password1 "})
	if rr.Code != http.StatusOK {
		t.Fatalf("reset token was consumed by the failed attempt or policy mismatch: %d %s", rr.Code, rr.Body)
	}
	if _, ok := srv.auth.CheckPassword("ops1", "Password1 "); !ok {
		t.Fatal("new password not stored verbatim")
	}
	if validatePasswordStrength("Aa1!" + strings.Repeat("x", maxPasswordBytes)) {
		t.Fatal("over-long password must be rejected")
	}
}

// r1-8: alert e-mails follow host-scope RBAC.
func TestAlertEmailsFollowHostScope(t *testing.T) {
	cfg := newTestConfigStore(t)
	store := NewStore()
	n := NewNotifier(store, cfg)
	if err := cfg.CreateUser("scoped", "Password1!", "S", "scoped@example.com", RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := cfg.CreateUser("wide", "Password1!", "W", "wide@example.com", RoleViewer); err != nil {
		t.Fatal(err)
	}
	if err := cfg.UpdateUserHostScope("scoped", nil, []string{"h1"}, nil); err != nil {
		t.Fatal(err)
	}
	has := func(list []string, e string) bool {
		for _, x := range list {
			if x == e {
				return true
			}
		}
		return false
	}
	if got := n.alertEmailsForHost("h2"); has(got, "scoped@example.com") || !has(got, "wide@example.com") {
		t.Fatalf("out-of-scope alert recipients: %v", got)
	}
	if got := n.alertEmailsForHost("h1"); !has(got, "scoped@example.com") {
		t.Fatalf("in-scope alert should reach the scoped user: %v", got)
	}
	if got := n.broadcastEmails(); has(got, "scoped@example.com") || !has(got, "wide@example.com") {
		t.Fatalf("broadcast recipients: %v", got)
	}
}

// r1-9 / r1-18: e-mail / phone changes need the current password, must be
// unique and well-formed; field sizes are capped.
func TestSetProfileContactChangeRequiresReauth(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "ops1@example.com", RoleOperator); err != nil {
		t.Fatal(err)
	}
	if err := srv.cfg.CreateUser("ops2", "Password1!", "Ops2", "ops2@example.com", RoleOperator); err != nil {
		t.Fatal(err)
	}
	tok := srv.auth.issueSession("ops1")
	post := func(body map[string]string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handleSetProfile(rr, sessionReq(http.MethodPost, "/api/v1/profile", mustJSON(body), tok))
		return rr
	}
	if rr := post(map[string]string{"display_name": "New", "email": "evil@attacker.example"}); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "reauth_required") {
		t.Fatalf("email change without password: %d %s", rr.Code, rr.Body)
	}
	if rr := post(map[string]string{"email": "evil@attacker.example", "current_password": "nope"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("email change with wrong password: %d", rr.Code)
	}
	if u, _ := srv.cfg.UserByName("ops1"); u.Email != "ops1@example.com" {
		t.Fatalf("email changed without re-authentication: %q", u.Email)
	}
	if rr := post(map[string]string{"email": "OPS2@example.com", "current_password": "Password1!"}); rr.Code != http.StatusConflict {
		t.Fatalf("duplicate email: %d %s", rr.Code, rr.Body)
	}
	if rr := post(map[string]string{"email": "ops1@example.com", "phone": "1380013800x", "current_password": "Password1!"}); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid phone: %d", rr.Code)
	}
	if rr := post(map[string]string{"email": "ops1@example.com", "display_name": strings.Repeat("名", maxProfileDisplayNameRunes+1)}); rr.Code != http.StatusBadRequest {
		t.Fatalf("over-long display name: %d", rr.Code)
	}
	// Display-name-only change needs no password.
	if rr := post(map[string]string{"email": "ops1@example.com", "display_name": "Renamed"}); rr.Code != http.StatusOK {
		t.Fatalf("display name change: %d %s", rr.Code, rr.Body)
	}
	if rr := post(map[string]string{"email": "new@example.com", "phone": "13800138000", "current_password": "Password1!"}); rr.Code != http.StatusOK {
		t.Fatalf("authorized change: %d %s", rr.Code, rr.Body)
	}
	if u, _ := srv.cfg.UserByName("ops1"); u.Email != "new@example.com" || u.Phone != "13800138000" {
		t.Fatalf("authorized change not applied: %+v", u)
	}
	// Oversized body is rejected outright.
	rr := httptest.NewRecorder()
	srv.handleSetProfile(rr, sessionReq(http.MethodPost, "/api/v1/profile", []byte(`{"display_name":"`+strings.Repeat("a", maxProfileBodyBytes)+`"}`), tok))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("oversized profile body: %d", rr.Code)
	}
}

// r1-10: an enabled TOTP factor cannot be swapped via /mfa/enable.
func TestMFAEnableRefusesToReplaceActiveFactor(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	orig := genTOTPSecret()
	if err := srv.cfg.SetUserMFA("ops1", true, orig); err != nil {
		t.Fatal(err)
	}
	attacker := genTOTPSecret()
	tok := srv.auth.issueSession("ops1")
	rr := httptest.NewRecorder()
	srv.handleMFAEnable(rr, sessionReq(http.MethodPost, "/api/v1/mfa/enable", mustJSON(map[string]string{"secret": attacker, "code": totpAt(attacker, time.Now().Unix())}), tok))
	if rr.Code != http.StatusConflict {
		t.Fatalf("replacing an active factor: %d %s", rr.Code, rr.Body)
	}
	if u, _ := srv.cfg.UserByName("ops1"); u.MFASecret != orig {
		t.Fatal("active TOTP secret was replaced")
	}
}

// r1-11: failed recovery-code checks are throttled per address across reissues,
// and re-verifying the email code does not reset the TOTP-step budget.
func TestRecoverVerifyThrottledAcrossReissues(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "ops1@example.com", RoleOperator); err != nil {
		t.Fatal(err)
	}
	verify := func(code string, i int) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/account/recover-verify",
			bytes.NewReader(mustJSON(map[string]string{"email": "ops1@example.com", "code": code, "purpose": "recover_password"})))
		req.RemoteAddr = fmt.Sprintf("10.9.%d.%d:4000", i/200, i%200+1) // rotate source IPs
		rr := httptest.NewRecorder()
		srv.handleRecoverVerify(rr, req)
		return rr
	}
	for i := 0; i < loginAccountMaxFail; i++ {
		// A fresh code before every guess (what an attacker gets once a minute).
		srv.emailMgr.mu.Lock()
		delete(srv.emailMgr.lastSent, "ops1@example.com")
		srv.emailMgr.mu.Unlock()
		code, err := srv.emailMgr.issueCode("ops1@example.com", "recover_password")
		if err != nil {
			t.Fatal(err)
		}
		wrong := "000000"
		if code == wrong {
			wrong = "111111"
		}
		if rr := verify(wrong, i); rr.Code != http.StatusBadRequest {
			t.Fatalf("guess %d: %d %s", i, rr.Code, rr.Body)
		}
	}
	srv.emailMgr.mu.Lock()
	delete(srv.emailMgr.lastSent, "ops1@example.com")
	srv.emailMgr.mu.Unlock()
	code, _ := srv.emailMgr.issueCode("ops1@example.com", "recover_password")
	if rr := verify(code, 999); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("per-address throttle must survive code reissue: %d %s", rr.Code, rr.Body)
	}

	em := newEmailManager()
	c, _ := em.issueCode("u@example.com", "recover_password")
	if em.markCodeVerified("u@example.com", "recover_password", c) == "" {
		t.Fatal("verify")
	}
	for i := 0; i < 4; i++ {
		em.recordSecondFactorFailure("u@example.com", "recover_password")
	}
	if em.markCodeVerified("u@example.com", "recover_password", c) == "" { // re-submit the known code
		t.Fatal("re-verify")
	}
	em.recordSecondFactorFailure("u@example.com", "recover_password")
	if em.consumeVerifiedCode("u@example.com", "recover_password", c) != "" {
		t.Fatal("re-verifying the email code reset the TOTP failure budget")
	}
}

// r1-12: password re-verification on a session is throttled per account.
func TestPasswordReverificationThrottled(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < loginAccountMaxFail; i++ {
		srv.auth.loginAccountFailed(reauthKey("ops1"))
	}
	tok := srv.auth.issueSession("ops1")
	rr := httptest.NewRecorder()
	srv.handleSetPassword(rr, sessionReq(http.MethodPost, "/api/v1/password", mustJSON(map[string]string{"old": "Password1!", "new": "Password2!"}), tok))
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("/password not throttled: %d %s", rr.Code, rr.Body)
	}
	rr = httptest.NewRecorder()
	srv.handleMFADisable(rr, sessionReq(http.MethodPost, "/api/v1/mfa/disable", mustJSON(map[string]string{"password": "Password1!"}), tok))
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("/mfa/disable not throttled: %d %s", rr.Code, rr.Body)
	}
}

// r1-13: a server that accepts TCP but never speaks SMTP cannot hang sendEmail.
func TestSendEmailTimesOutOnSilentServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			defer c.Close() // hold open, never write a greeting
		}
	}()
	oldDial, oldSess := smtpDialTimeout, smtpSessionTimeout
	smtpDialTimeout, smtpSessionTimeout = time.Second, 300*time.Millisecond
	defer func() { smtpDialTimeout, smtpSessionTimeout = oldDial, oldSess }()
	port := ln.Addr().(*net.TCPAddr).Port
	done := make(chan error, 1)
	go func() {
		done <- sendEmail(SMTPConfig{Enabled: true, Host: "127.0.0.1", Port: port, Username: "u", Password: "p"}, "a@example.com", "s", "b")
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected a timeout error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sendEmail hung on a silent SMTP server")
	}
}

// r1-15: self rename carries change-record authorship, so SoD still holds.
func TestSelfRenameKeepsChangeSoD(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("op1", "Password1!", "Op", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	rec, err := srv.changes.Upsert(ChangeRecord{Title: "risky", Risk: "high", Author: "op1"}, "op1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.changes.TransitionSoD(rec.ID, "submit", "op1", false, false); err != nil {
		t.Fatal(err)
	}
	tok := srv.auth.issueSession("op1")
	rr := httptest.NewRecorder()
	srv.handleSetProfile(rr, sessionReq(http.MethodPost, "/api/v1/profile", mustJSON(map[string]string{"username": "op1x"}), tok))
	if rr.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rr.Code, rr.Body)
	}
	if _, err := srv.changes.TransitionSoD(rec.ID, "approve", "op1x", false, false); err == nil {
		t.Fatal("renamed author approved their own change")
	}
}

// r1-17: groups present only in the signed ID token drive the role mapping.
func TestMergeOIDCClaimsUsesIDTokenGroups(t *testing.T) {
	c := OIDCConfig{GroupClaim: "roles", GroupRoleMap: map[string]string{"ops-admins": RoleAdmin}, DefaultRole: RoleViewer}
	claims := oidcIDClaims{Sub: "u1", Raw: map[string]any{"roles": []any{"ops-admins"}}}
	info := mergeOIDCClaims(map[string]any{}, claims, c)
	if got := mapOIDCGroupsToRole(info, c); got != RoleAdmin {
		t.Fatalf("role from id_token groups = %q, want admin", got)
	}
	// Userinfo for a different subject is ignored entirely.
	info = mergeOIDCClaims(map[string]any{"sub": "other", "email": "x@evil.example"}, claims, c)
	if strClaim(info, "email") != "" || strClaim(info, "sub") != "u1" {
		t.Fatalf("mismatched userinfo used: %v", info)
	}
}

// r1-19: an unknown kid forces one JWKS refetch; an empty kid tries every key.
func TestOIDCJWKSRefetchOnUnknownKid(t *testing.T) {
	k1, _ := rsa.GenerateKey(rand.Reader, 2048)
	k2, _ := rsa.GenerateKey(rand.Reader, 2048)
	jwk := func(kid string, k *rsa.PrivateKey) string {
		return fmt.Sprintf(`{"kty":"RSA","kid":%q,"n":%q,"e":"AQAB"}`, kid, base64.RawURLEncoding.EncodeToString(k.N.Bytes()))
	}
	var phase atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if phase.Load() == 0 {
			_, _ = w.Write([]byte(`{"keys":[` + jwk("k1", k1) + `]}`))
			return
		}
		_, _ = w.Write([]byte(`{"keys":[` + jwk("k1", k1) + `,` + jwk("k2", k2) + `]}`))
	}))
	defer srv.Close()
	jwksCacheMu.Lock()
	delete(jwksCache, srv.URL)
	jwksCacheMu.Unlock()

	sign := func(k *rsa.PrivateKey, kid string) string {
		now := time.Now().Unix()
		payload, _ := json.Marshal(map[string]any{"iss": "https://idp", "sub": "s", "aud": "c", "exp": now + 300, "iat": now})
		h := `{"alg":"RS256"}`
		if kid != "" {
			h = fmt.Sprintf(`{"alg":"RS256","kid":%q}`, kid)
		}
		hdr := base64.RawURLEncoding.EncodeToString([]byte(h))
		body := base64.RawURLEncoding.EncodeToString(payload)
		sum := sha256.Sum256([]byte(hdr + "." + body))
		sig, _ := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
		return hdr + "." + body + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	if _, err := validateOIDCIDToken(sign(k1, "k1"), "https://idp", "c", "", srv.URL); err != nil {
		t.Fatalf("prime: %v", err)
	}
	// IdP rotates in k2; age the cache entry past the refetch rate limit.
	phase.Store(1)
	jwksCacheMu.Lock()
	e := jwksCache[srv.URL]
	e.fetchedAt -= 2 * oidcJWKSMinRefetchSec
	jwksCache[srv.URL] = e
	jwksCacheMu.Unlock()
	if _, err := validateOIDCIDToken(sign(k2, "k2"), "https://idp", "c", "", srv.URL); err != nil {
		t.Fatalf("token signed with a newly rotated key: %v", err)
	}
	// No kid: every key is tried (k2 is not "the first" deterministically).
	for i := 0; i < 5; i++ {
		if _, err := validateOIDCIDToken(sign(k2, ""), "https://idp", "c", "", srv.URL); err != nil {
			t.Fatalf("kid-less token: %v", err)
		}
	}
}

// r1-21: /login/sms-code answers identically for registered numbers when
// rate-limited or when the provider fails.
func TestLoginSMSCodeNoEnumerationOracle(t *testing.T) {
	srv, _ := newTestServer(t)
	if err := srv.cfg.CreateUser("ops1", "Password1!", "Ops", "", RoleOperator); err != nil {
		t.Fatal(err)
	}
	if err := srv.cfg.SetUserProfile("ops1", "Ops", "", "13900000001"); err != nil {
		t.Fatal(err)
	}
	c := srv.cfg.Get()
	c.SMS.Enabled = true
	c.SMS.Provider = "nonexistent-provider" // send always fails, no network
	srv.cfg.mu.Lock()
	srv.cfg.cfg.SMS = c.SMS
	srv.cfg.mu.Unlock()
	for _, phone := range []string{"13900000001", "13900000001", "13900000002", "13900000002"} {
		rr := postJSON(t, srv.handleLoginSMSCode, "/api/v1/login/sms-code", map[string]string{"phone": phone})
		if rr.Code != http.StatusOK {
			t.Fatalf("phone %s: status %d (%s) reveals registration state", phone, rr.Code, rr.Body)
		}
	}
}

// r1-22: OAuth state maps evict oldest-first and cap entries per client.
func TestOAuthStateEvictionOldestFirstAndPerClient(t *testing.T) {
	now := time.Now().Unix()
	m := map[string]int64{"old": now + 10, "mid": now + 20, "new": now + 30}
	pruneExpiredUnixMap(m, now, 2, func(v int64) int64 { return v })
	if _, ok := m["old"]; ok || len(m) != 2 {
		t.Fatalf("oldest entry should be evicted first: %v", m)
	}
	type st struct {
		ip  string
		exp int64
	}
	states := map[string]st{"victim": {"1.1.1.1", now + 5}}
	for i := 0; i < 50; i++ {
		capUnixMapPerClient(states, "6.6.6.6", 4, func(s st) string { return s.ip }, func(s st) int64 { return s.exp })
		states[fmt.Sprint("a", i)] = st{"6.6.6.6", now + int64(100+i)}
	}
	if _, ok := states["victim"]; !ok {
		t.Fatal("another client's state was evicted")
	}
	if len(states) != 5 {
		t.Fatalf("per-client cap not applied: %d entries", len(states))
	}
}
