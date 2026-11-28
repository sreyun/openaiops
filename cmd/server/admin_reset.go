package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// v5.4.0: Admin password reset — CLI subcommand + local HTTP API
//
// Two recovery paths for a forgotten admin password:
//   1. CLI:  aiops-server -reset-admin
//   2. API:  aiops-server -reset-admin-api=:PORT
//       → the one-time token is printed to the console that started the API
//         (it is never returned over HTTP)
//       → POST /reset-password  {"token":"...", "username":"admin"}  resets
//
// Both paths:
//   - Reset the first admin user's password to a random 16-char value
//   - Set MustChangePassword = true → force change on next login
//   - Print the new password PLAINTEXT to console (single-use, ephemeral)
//   - The server process exits immediately after the reset
//
// The running aiops-server keeps its own in-memory copy of the config and
// writes it back on its next save, so it must be stopped before a reset and
// started again afterwards — the banners say so.
// ============================================================================

const (
	resetTokenTTL = 5 * time.Minute // one-time token validity window
)

// printStopServerNotice tells the operator the reset only sticks when the
// panel server is not running at the same time (see the package note above).
func printStopServerNotice() {
	fmt.Println("  NOTE: stop aiops-server BEFORE running this and start it")
	fmt.Println("  again afterwards — a running server keeps its in-memory")
	fmt.Println("  config and overwrites this reset on its next save.")
}

// openConfigStoreForCLI loads the config for the offline recovery commands with
// the SAME key material as the server: the rotated-key store must be applied to
// the environment before NewConfigStore decrypts. These commands used to return
// from main() before initSecretKeyStoreFromEnv ran, so after any key rotation
// they decrypted nothing and their save wrote the config back without its
// secrets.
func openConfigStoreForCLI(cfgPath string) (*ConfigStore, error) {
	initSecretKeyStoreFromEnv()
	return NewConfigStore(cfgPath, pgFromEnv())
}

// runResetAdmin is called from main() when -reset-admin is set.
// It reads the server config, resets the first admin's password, prints the
// new password to stdout, and exits the process.
func runResetAdmin(cfgPath string) {
	cfg, err := openConfigStoreForCLI(cfgPath)
	if err != nil {
		log.Fatalf("Failed to load config %q: %v", cfgPath, err)
	}

	username, newPass, err := cfg.ResetAdminPassword()
	if err != nil {
		log.Fatalf("Admin password reset failed: %v", err)
	}

	fmt.Println()
	fmt.Println("==============================================")
	fmt.Println("  Admin password has been reset")
	fmt.Println("==============================================")
	fmt.Printf("  User:     %s\n", username)
	fmt.Printf("  Password: %s\n", newPass)
	fmt.Println("==============================================")
	fmt.Println("  IMPORTANT: You will be forced to change this")
	fmt.Println("  password on your next login.")
	printStopServerNotice()
	fmt.Println("==============================================")
	fmt.Println()
}

// runResetAdminMFA clears MFA/TOTP for the first admin (or -reset-mfa-user) so
// operators locked out by a lost/desynced authenticator can sign in with
// password only, then re-enroll 2FA from the profile page.
func runResetAdminMFA(cfgPath, username string) {
	cfg, err := openConfigStoreForCLI(cfgPath)
	if err != nil {
		log.Fatalf("Failed to load config %q: %v", cfgPath, err)
	}
	name, err := cfg.ResetAdminMFA(username)
	if err != nil {
		log.Fatalf("Admin MFA reset failed: %v", err)
	}
	fmt.Println()
	fmt.Println("==============================================")
	fmt.Println("  MFA (TOTP) has been cleared")
	fmt.Println("==============================================")
	fmt.Printf("  User: %s\n", name)
	fmt.Println("  MFAEnabled=false, MFASecret cleared")
	fmt.Println("==============================================")
	fmt.Println("  Next: restart aiops-server, login with password,")
	fmt.Println("  then re-enable 2FA under Profile → MFA.")
	fmt.Println("==============================================")
	fmt.Println()
}

// resetAPIState is the one-time token of a -reset-admin-api run. All access
// goes through mu: handlers run concurrently, and the token must be consumed
// exactly once.
type resetAPIState struct {
	mu       sync.Mutex
	token    string
	issuedAt time.Time
	ttl      time.Duration
	now      func() time.Time
}

// consume reports whether got is the live token and, if so, burns it.
func (st *resetAPIState) consume(got string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.token == "" || st.now().Sub(st.issuedAt) > st.ttl {
		return false
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(st.token)) != 1 {
		return false
	}
	st.token = ""
	return true
}

// resetAPIHostAllowed accepts only the loopback names of the listener itself.
// The listener is bound to 127.0.0.1, but a page in the admin's browser can
// still reach it by DNS-rebinding an attacker domain to 127.0.0.1; such
// requests carry the attacker's Host header and are refused.
func resetAPIHostAllowed(host, port string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, ok := range []string{"127.0.0.1", "localhost"} {
		if h == net.JoinHostPort(ok, port) {
			return true
		}
	}
	return false
}

// newResetAdminAPIHandler builds the local recovery API. reset performs the
// actual password reset; done runs after a successful reset response.
func newResetAdminAPIHandler(st *resetAPIState, port string,
	reset func() (string, string, error), done func()) http.Handler {
	mux := http.NewServeMux()
	guard := func(w http.ResponseWriter, r *http.Request) bool {
		if !resetAPIHostAllowed(r.Host, port) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "host not allowed"})
			return false
		}
		return true
	}
	// Kept for compatibility with the old two-step instructions, but it no
	// longer hands out the token: any local process or rebinding web page could
	// have fetched it, which made the token meaningless.
	mux.HandleFunc("/reset-token", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w, r) {
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"hint": "The one-time token is printed on the console that started -reset-admin-api. " +
				"POST /reset-password with {\"token\":\"...\", \"username\":\"admin\"}",
		})
	})
	mux.HandleFunc("/reset-password", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST required"})
			return
		}
		// A simple cross-site form post cannot send application/json.
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "Content-Type must be application/json"})
			return
		}
		var req struct {
			Token    string `json:"token"`
			Username string `json:"username"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		if req.Token == "" || req.Username == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "token and username are required"})
			return
		}
		if !st.consume(req.Token) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid or expired token"})
			return
		}
		username, newPass, err := reset()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"username": username,
			"password": newPass,
			"warning":  "Password must be changed on next login",
		})
		// Also print to console for the administrator
		fmt.Printf("\nAdmin password reset via API:\n  User: %s\n  Password: %s\n\n", username, newPass)
		if done != nil {
			done()
		}
	})
	return mux
}

// runResetAdminAPI starts a temporary HTTP server on 127.0.0.1 only, serving
// a one-step admin password reset authenticated by a one-time token that is
// printed to this console only.
func runResetAdminAPI(cfgPath, listenAddr string) {
	// SECURITY: this recovery API mints a fresh admin password and returns it in
	// the HTTP body, so it must never be reachable off-host. Force the bind to
	// loopback regardless of what the operator passed (":9999" or "0.0.0.0:9999"
	// → "127.0.0.1:9999"), matching the console banner's localhost claim.
	port := "9999"
	if _, p, err := net.SplitHostPort(listenAddr); err == nil && p != "" {
		port = p
	}
	listenAddr = net.JoinHostPort("127.0.0.1", port)
	cfg, err := openConfigStoreForCLI(cfgPath)
	if err != nil {
		log.Fatalf("Failed to load config %q: %v", cfgPath, err)
	}

	st := &resetAPIState{token: genToken(), issuedAt: time.Now(), ttl: resetTokenTTL, now: time.Now}
	handler := newResetAdminAPIHandler(st, port, cfg.ResetAdminPassword, func() {
		// Exit after a brief delay so the response can be sent
		go func() { time.Sleep(500 * time.Millisecond); os.Exit(0) }()
	})

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	base := "http://" + listenAddr
	fmt.Println()
	fmt.Println("==============================================")
	fmt.Println("  Admin Password Reset — Local HTTP API")
	fmt.Println("==============================================")
	fmt.Printf("  Listening on: %s\n", base)
	fmt.Printf("  One-time token (valid %s): %s\n", resetTokenTTL, st.token)
	printStopServerNotice()
	fmt.Println("==============================================")
	fmt.Println()
	fmt.Println("  Reset the admin password:")
	fmt.Printf("    curl -X POST %s/reset-password \\\n", base)
	fmt.Println("      -H \"Content-Type: application/json\" \\")
	fmt.Printf("      -d \"{\\\"token\\\":\\\"%s\\\",\\\"username\\\":\\\"admin\\\"}\"\n", st.token)
	fmt.Println()
	fmt.Println("  The server will exit automatically after a successful reset.")
	fmt.Println("==============================================")
	fmt.Println()

	slog.Info("Reset API server started", "addr", listenAddr)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}
