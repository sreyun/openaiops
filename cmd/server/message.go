package main

import (
	"sort"
	"strings"
	"sync"
	"time"
)

// ============================================================================
// Message hub — the unified notification center.
//
// A "message" is a user-facing notification that aggregates notable happenings
// across the platform: SRE incidents (raised / recovered), AI inspection
// findings and auto-diagnoses, remediation runs needing approval, SLO breaches,
// and system operations. Each message carries a deep-link (view + ref) so the
// bell/inbox in the topbar can navigate straight to the originating module —
// this is what "打通 SRE 并关联相关模块" means in practice.
//
// Persisted to PostgreSQL via the kv_state "messages" blob (like alert states
// and sessions), so the inbox + read state survive a restart.
// ============================================================================

// Message is one entry in the notification center.
type Message struct {
	ID    int64  `json:"id"`
	Ts    int64  `json:"ts"`
	Type  string `json:"type"`  // incident|alert|slo|remediation|ai|ticket|system
	Level string `json:"level"` // critical|warning|info|success
	Title string `json:"title"`
	Body  string `json:"body,omitempty"`
	View  string `json:"view,omitempty"` // frontend view to open on click (sre/alerts/logs/...)
	Ref   string `json:"ref,omitempty"`  // optional id within the view (e.g. incident id)
	// HostID binds the message to one host, so host-scoped accounts only see their
	// own hosts' notifications (empty = platform-level, visible to everyone).
	HostID string `json:"host_id,omitempty"`
	// Read is the caller's read state in API responses. Stored, it only marks
	// messages read before per-account tracking existed (read for everyone).
	Read bool `json:"read"`
	// ReadBy lists the (lower-cased) accounts that marked the message read. Read
	// state is per account: one operator's "mark all read" used to clear every other
	// account's unread badge. Persisted with the hub; never sent to clients.
	ReadBy []string `json:"read_by,omitempty"`
}

const messageCap = 500 // ring buffer: oldest messages beyond this are dropped

type messageHub struct {
	mu     sync.Mutex
	msgs   []Message
	nextID int64
}

func newMessageHub() *messageHub { return &messageHub{nextID: 0} }

// push appends a platform-level message (newest kept at the tail; list() returns
// newest-first), capping history. Safe to call from any module — it only takes the
// hub's own lock, never a caller's, so it can be invoked inside other managers'
// callbacks.
func (h *messageHub) push(typ, level, title, body, view, ref string) {
	h.pushHost("", typ, level, title, body, view, ref)
}

// pushHost is push for a message about one host (see Message.HostID).
func (h *messageHub) pushHost(hostID, typ, level, title, body, view, ref string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	h.msgs = append(h.msgs, Message{
		ID: h.nextID, Ts: time.Now().Unix(), Type: typ, Level: level,
		Title: title, Body: body, View: view, Ref: ref, HostID: hostID,
	})
	if len(h.msgs) > messageCap {
		h.msgs = h.msgs[len(h.msgs)-messageCap:]
	}
}

// list returns messages newest-first (optionally capped to limit), unfiltered and
// with the stored read flags (internal use; API responses go through listFor).
func (h *messageHub) list(limit int) []Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Message, len(h.msgs))
	copy(out, h.msgs)
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// messageReader normalizes an account name for ReadBy.
func messageReader(user string) string { return strings.ToLower(strings.TrimSpace(user)) }

// readBy reports whether user has read m (or m predates per-account state).
func (m *Message) readBy(user string) bool {
	if m.Read {
		return true
	}
	for _, u := range m.ReadBy {
		if u == user {
			return true
		}
	}
	return false
}

func (m *Message) markReadBy(user string) {
	if user == "" || m.readBy(user) {
		return
	}
	m.ReadBy = append(m.ReadBy, user)
}

// snapshot copies the ring (ReadBy slices are shared read-only: markReadBy only
// appends under h.mu, never rewrites existing elements).
func (h *messageHub) snapshot() []Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Message, len(h.msgs))
	copy(out, h.msgs)
	return out
}

// listFor returns the messages visible to user (visible nil = all), newest-first and
// capped to limit (<= 0 = all), with Read computed for that account and ReadBy
// stripped, plus the account's unread count over every visible message.
//
// visible runs on a snapshot, outside h.mu: it consults other managers (tickets,
// host store), and push() is called from inside their callbacks.
func (h *messageHub) listFor(user string, visible func(Message) bool, limit int) ([]Message, int) {
	user = messageReader(user)
	msgs := h.snapshot()
	capHint := len(msgs)
	if limit > 0 && limit < capHint {
		capHint = limit
	}
	out := make([]Message, 0, capHint)
	unread := 0
	for i := len(msgs) - 1; i >= 0; i-- { // msgs are kept in ID order
		m := msgs[i]
		if visible != nil && !visible(m) {
			continue
		}
		read := m.readBy(user)
		if !read {
			unread++
		}
		if limit <= 0 || len(out) < limit {
			m.Read = read
			m.ReadBy = nil
			out = append(out, m)
		}
	}
	return out, unread
}

// unreadCountFor is the account's unread count over the messages visible to it.
func (h *messageHub) unreadCountFor(user string, visible func(Message) bool) int {
	_, n := h.listFor(user, visible, 1)
	return n
}

// markReadFor marks the given messages read for one account.
func (h *messageHub) markReadFor(user string, ids []int64) {
	user = messageReader(user)
	if len(ids) == 0 || user == "" {
		return
	}
	set := make(map[int64]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := range h.msgs {
		if set[h.msgs[i].ID] {
			h.msgs[i].markReadBy(user)
		}
	}
}

// markAllReadFor marks every message visible to the account (visible nil = all)
// read for it. Visibility is evaluated outside h.mu (see listFor).
func (h *messageHub) markAllReadFor(user string, visible func(Message) bool) {
	if messageReader(user) == "" {
		return
	}
	var ids []int64
	for _, m := range h.snapshot() {
		if visible == nil || visible(m) {
			ids = append(ids, m.ID)
		}
	}
	h.markReadFor(user, ids)
}

// export / importMsgs bridge the hub to PostgreSQL (kv_state "messages").
func (h *messageHub) export() []Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Message, len(h.msgs))
	for i, m := range h.msgs {
		m.ReadBy = append([]string(nil), m.ReadBy...)
		out[i] = m
	}
	return out
}

func (h *messageHub) importMsgs(list []Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.msgs = make([]Message, len(list))
	copy(h.msgs, list)
	// listFor walks the slice backwards as newest-first: keep it in ID order.
	sort.SliceStable(h.msgs, func(i, j int) bool { return h.msgs[i].ID < h.msgs[j].ID })
	var maxID int64
	for _, m := range h.msgs {
		if m.ID > maxID {
			maxID = m.ID
		}
	}
	h.nextID = maxID
}
