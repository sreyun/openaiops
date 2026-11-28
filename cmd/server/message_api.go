package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// messageVisibility returns the caller's notification filter (nil = sees all).
//
// The feed carries incident titles / hostnames, AI diagnoses, on-call pages and
// ticket titles; for a host-scoped account it must follow the same scope as
// /incidents and /tickets. A message is matched to a host by its HostID, or — for
// messages written before HostID existed and for sources that only know an id —
// by resolving its deep link: incident-family messages (incident / on-call /
// remediation / AI diagnosis, ref = incident id) through the incident's host,
// ticket messages through the ticket's host bindings, host-view messages through
// the referenced host. Messages that resolve to no host stay visible (platform-level,
// the same rule as host-less incidents and alerts).
func (s *Server) messageVisibility(r *http.Request) func(Message) bool {
	can := s.listHostAccess(r)
	if can == nil {
		return nil
	}
	var incHosts map[int64]string
	if s.incidents != nil {
		incHosts = s.incidents.hostIDsByID()
	}
	incidentHost := func(id int64) (string, bool) {
		h, ok := incHosts[id]
		return h, ok
	}
	return func(m Message) bool {
		if h := strings.TrimSpace(m.HostID); h != "" {
			return can(h)
		}
		ref := strings.TrimSpace(m.Ref)
		if ref == "" {
			return true
		}
		switch {
		case m.Type == "ticket":
			id, _ := strconv.ParseInt(ref, 10, 64)
			if id <= 0 || s.tickets == nil {
				return true
			}
			tk, ok := s.tickets.Get(id)
			if !ok {
				return true
			}
			return allHostsAllowed(can, ticketHostIDsWith(tk, incidentHost))
		case m.View == "hosts":
			return can(ref)
		case m.View == "sre" && (m.Type == "incident" || m.Type == "oncall" || m.Type == "remediation" || m.Type == "ai"):
			id, _ := strconv.ParseInt(ref, 10, 64)
			if h, ok := incidentHost(id); ok && strings.TrimSpace(h) != "" {
				return can(h)
			}
		}
		return true
	}
}

// messageUser is the account whose read state a request reads / writes.
func (s *Server) messageUser(r *http.Request) string {
	if u, ok := s.currentUser(r); ok {
		return u.Username
	}
	return ""
}

// handleListMessages returns the caller's notification feed (newest-first) + the
// caller's unread count.
func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, _ := strconv.Atoi(l); v > 0 {
			limit = v
		}
	}
	msgs, unread := s.messages.listFor(s.messageUser(r), s.messageVisibility(r), limit)
	writeJSON(w, http.StatusOK, map[string]any{
		"messages": msgs,
		"unread":   unread,
	})
}

// handleMarkMessagesRead marks the given message IDs as read for the caller.
func (s *Server) handleMarkMessagesRead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": Tr(r, "common.invalid_json")})
		return
	}
	user := s.messageUser(r)
	visible := s.messageVisibility(r)
	s.messages.markReadFor(user, req.IDs)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unread": s.messages.unreadCountFor(user, visible)})
}

// handleMarkAllMessagesRead clears the caller's unread badge.
func (s *Server) handleMarkAllMessagesRead(w http.ResponseWriter, r *http.Request) {
	s.messages.markAllReadFor(s.messageUser(r), s.messageVisibility(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "unread": 0})
}
