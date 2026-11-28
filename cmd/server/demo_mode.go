package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Demo mode: a public demo deployment publishes one shared account on the
// login page.
//
//	AIOPS_DEMO_USER      demo account username (demo mode is off when empty)
//	AIOPS_DEMO_PASSWORD  demo account password (shown on the login page)
//	AIOPS_DEMO_ROLE      admin | operator | viewer (default operator)
//
// On every start the account is (re)created with that password, no MFA and no
// forced password change, so whatever a visitor did to it is undone by a
// restart. While logged in as the demo account, the self-service endpoints
// that would lock other visitors out (password / profile / MFA / SSO binding /
// terminal password) are refused.
//
// Because the demo credentials are public, a built-in admin that still uses
// the factory password admin/admin is given a random password at startup and
// the password is written to <data dir>/.admin_initial_password (0600).

type demoAccount struct {
	Username string
	Password string
	Role     string
}

// demoAccountFromEnv reads the demo account settings; ok is false when demo
// mode is off.
func demoAccountFromEnv() (demoAccount, bool) {
	user := strings.TrimSpace(os.Getenv("AIOPS_DEMO_USER"))
	pass := os.Getenv("AIOPS_DEMO_PASSWORD")
	if user == "" || pass == "" {
		return demoAccount{}, false
	}
	role := strings.ToLower(strings.TrimSpace(os.Getenv("AIOPS_DEMO_ROLE")))
	switch role {
	case RoleAdmin, RoleOperator, RoleViewer:
	default:
		role = RoleOperator
	}
	return demoAccount{Username: user, Password: pass, Role: role}, true
}

// isDemoUser reports whether name is the demo account (demo mode on).
func (s *Server) isDemoUser(name string) bool {
	return s != nil && s.demo != nil && name != "" && strings.EqualFold(name, s.demo.Username)
}

// demoLockedPath reports whether the demo account may not call this endpoint:
// anything that changes its credentials or second factors would lock out the
// other visitors sharing it.
func demoLockedPath(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return false
	}
	p := r.URL.Path
	switch p {
	case "/api/v1/profile", "/api/v1/password", "/api/v1/account/init",
		"/api/v1/mfa/setup", "/api/v1/mfa/enable", "/api/v1/mfa/disable", "/api/v1/mfa/unbind-via-email",
		"/api/user/terminal-password/set":
		return true
	}
	return strings.HasPrefix(p, "/api/v1/auth/sso/identities/")
}

// ensureDemoAccount creates or resets the demo account. An existing account of
// that name keeps its admin role when it is the last admin.
func (cs *ConfigStore) ensureDemoAccount(d demoAccount) error {
	cs.mu.Lock()
	salt := genToken()[:16]
	i := cs.findLocked(d.Username)
	if i < 0 {
		cs.cfg.Users = append(cs.cfg.Users, AccountConfig{
			Username: d.Username, DisplayName: "Demo",
			Salt: salt, Hash: hashPassword(d.Password, salt), Role: d.Role,
		})
	} else {
		u := &cs.cfg.Users[i]
		u.Salt = salt
		u.Hash = hashPassword(d.Password, salt)
		u.MustChangePassword = false
		u.MFAEnabled = false
		u.MFASecret = ""
		u.TerminalPasswordHash = ""
		u.TerminalPasswordSalt = ""
		u.Identities = nil
		if !(u.Role == RoleAdmin && d.Role != RoleAdmin && cs.adminCountLocked() <= 1) {
			u.Role = d.Role
		}
	}
	cs.mu.Unlock()
	return cs.save()
}

// secureFactoryAdmin replaces the factory admin/admin password of any admin
// account with a random one (keeping the forced change on first login) and
// returns the affected username and new password ("" when nothing changed).
func (cs *ConfigStore) secureFactoryAdmin() (string, string, error) {
	cs.mu.Lock()
	idx := -1
	for i := range cs.cfg.Users {
		u := cs.cfg.Users[i]
		if u.Role == RoleAdmin && u.MustChangePassword && verifyPassword("admin", u.Salt, u.Hash) {
			idx = i
			break
		}
	}
	if idx < 0 {
		cs.mu.Unlock()
		return "", "", nil
	}
	pass := generateRandomPassword()
	salt := genToken()[:16]
	cs.cfg.Users[idx].Salt = salt
	cs.cfg.Users[idx].Hash = hashPassword(pass, salt)
	name := cs.cfg.Users[idx].Username
	cs.mu.Unlock()
	if err := cs.save(); err != nil {
		return "", "", err
	}
	return name, pass, nil
}

// setupDemoMode applies the demo settings at startup (no-op when demo mode is
// off). dataDir is where the replaced admin password is written.
func (s *Server) setupDemoMode(dataDir string) {
	d, ok := demoAccountFromEnv()
	if !ok || s.cfg == nil {
		return
	}
	if name, pass, err := s.cfg.secureFactoryAdmin(); err != nil {
		slog.Error("demo mode: securing the factory admin password failed", "err", err)
	} else if name != "" {
		f := filepath.Join(dataDir, ".admin_initial_password")
		if werr := os.WriteFile(f, []byte(fmt.Sprintf("%s\n%s\n", name, pass)), 0o600); werr != nil {
			slog.Error("demo mode: writing the admin password file failed", "path", f, "err", werr)
		} else {
			slog.Warn("demo mode: factory admin password replaced", "user", name, "password_file", f)
		}
	}
	if err := s.cfg.ensureDemoAccount(d); err != nil {
		slog.Error("demo mode: creating the demo account failed", "user", d.Username, "err", err)
		return
	}
	s.demo = &d
	slog.Info("demo mode enabled", "user", d.Username, "role", d.Role)
	s.startDemoSeed(dataDir)
}

// demoLoginInfo is the login-page payload (nil when demo mode is off).
func (s *Server) demoLoginInfo() map[string]string {
	if s == nil || s.demo == nil {
		return nil
	}
	return map[string]string{"username": s.demo.Username, "password": s.demo.Password}
}
