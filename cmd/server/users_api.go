package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"
)

// ---- user management (admin-only; enforced by routeAllowed) ----

// userView is the browser-safe projection of an account (no salt/hash/secret).
// Non-admin callers get email/phone masked.
func userView(u AccountConfig, maskPII bool) map[string]any {
	email, phone := u.Email, u.Phone
	if maskPII {
		email = maskEmail(email)
		phone = maskPhone(phone)
	}
	return map[string]any{
		"username": u.Username, "display_name": u.DisplayName,
		"email": email, "phone": phone, "role": u.Role, "mfa_enabled": u.MFAEnabled,
		"allowed_folder_ids": u.AllowedFolderIDs,
		"allowed_host_ids":   u.AllowedHostIDs,
		"allowed_tags":       u.AllowedTags,
	}
}

func (s *Server) handleListUsers(w http.ResponseWriter, r *http.Request) {
	mask := true
	if u, ok := s.currentUser(r); ok && s.cfg.RoleOf(u.Username) == RoleAdmin {
		mask = false
	}
	users := s.cfg.UsersList()
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		out = append(out, userView(u, mask))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDirectoryUsers 返回可指派的轻量用户列表（viewer+ 可读，不含邮箱手机等敏感字段）。
func (s *Server) handleDirectoryUsers(w http.ResponseWriter, r *http.Request) {
	users := s.cfg.UsersList()
	out := make([]map[string]any, 0, len(users))
	for _, u := range users {
		label := strings.TrimSpace(u.DisplayName)
		if label == "" {
			label = u.Username
		} else if label != u.Username {
			label = label + " (" + u.Username + ")"
		}
		out = append(out, map[string]any{
			"username":     u.Username,
			"display_name": u.DisplayName,
			"role":         u.Role,
			"label":        label,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username    string `json:"username"`
		Password    string `json:"password"`
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
		Role        string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	uname := sanitizeUsername(req.Username)
	if uname == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.invalid_username_format")})
		return
	}
	if !validatePasswordStrength(req.Password) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "auth.password_policy")})
		return
	}
	if !validRole(req.Role) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.invalid_role")})
		return
	}
	email := strings.TrimSpace(req.Email)
	if email != "" && !validEmail(email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.invalid_email")})
		return
	}
	display := strings.TrimSpace(req.DisplayName)
	if utf8.RuneCountInString(display) > maxProfileDisplayNameRunes {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.display_name_too_long", maxProfileDisplayNameRunes)})
		return
	}
	if s.cfg.emailUsedByOther(email, uname) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": Tr(r, "user.email_in_use")})
		return
	}
	if err := s.cfg.CreateUser(uname, req.Password, display, email, req.Role); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: Tz("log.create_user", uname, req.Role)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	username := r.PathValue("username")
	var req struct {
		DisplayName      string   `json:"display_name"`
		Email            string   `json:"email"`
		Role             string   `json:"role"`
		AllowedFolderIDs []string `json:"allowed_folder_ids"`
		AllowedHostIDs   []string `json:"allowed_host_ids"`
		AllowedTags      []string `json:"allowed_tags"`
		ScopeSet         bool     `json:"scope_set"` // true when client intends to update host scope
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if !validRole(req.Role) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.invalid_role")})
		return
	}
	email := strings.TrimSpace(req.Email)
	if email != "" && !validEmail(email) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.invalid_email")})
		return
	}
	display := strings.TrimSpace(req.DisplayName)
	cur, _ := s.cfg.UserByName(username)
	// Length cap for new values only, so an older over-long name does not block
	// an unrelated role / scope edit.
	if utf8.RuneCountInString(display) > maxProfileDisplayNameRunes && display != strings.TrimSpace(cur.DisplayName) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.display_name_too_long", maxProfileDisplayNameRunes)})
		return
	}
	if !strings.EqualFold(email, strings.TrimSpace(cur.Email)) && s.cfg.emailUsedByOther(email, username) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": Tr(r, "user.email_in_use")})
		return
	}
	if err := s.cfg.UpdateUserMeta(username, display, email, req.Role); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if req.ScopeSet || len(req.AllowedFolderIDs) > 0 || len(req.AllowedHostIDs) > 0 || len(req.AllowedTags) > 0 {
		_ = s.cfg.UpdateUserHostScope(username, req.AllowedFolderIDs, req.AllowedHostIDs, req.AllowedTags)
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: Tz("log.update_user", username, req.Role)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	username := r.PathValue("username")
	if cur, ok := s.currentUser(r); ok && cur.Username == username {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "user.cannot_delete_self")})
		return
	}
	if err := s.cfg.DeleteUser(username); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.auth.clearUserSessions(username) // kick the removed user out
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: Tz("log.delete_user", username)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleResetUserPassword(w http.ResponseWriter, r *http.Request) {
	username := r.PathValue("username")
	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	if !validatePasswordStrength(req.Password) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "auth.password_policy")})
		return
	}
	if err := s.cfg.SetUserPassword(username, req.Password); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.auth.clearUserSessions(username) // force re-login with the new password
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: Tz("log.reset_user_password", username)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleResetUserMFA(w http.ResponseWriter, r *http.Request) {
	username := r.PathValue("username")
	if err := s.cfg.SetUserMFA(username, false, ""); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.store.AddLog(LogEntry{Kind: KindOperation, Level: "warning", Actor: s.actorName(r), IP: s.clientIP(r), Message: Tz("log.admin_reset_mfa", username)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
