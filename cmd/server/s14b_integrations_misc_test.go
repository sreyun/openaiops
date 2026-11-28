package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// s14bServer is newScopedAITestServer plus an unscoped operator "op" and a viewer
// "viewer"; returns (server, scoped token, op token).
func s14bServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	srv, tok := newScopedAITestServer(t)
	salt := genToken()[:16]
	srv.cfg.mu.Lock()
	srv.cfg.cfg.Users = append(srv.cfg.cfg.Users,
		AccountConfig{Username: "op", DisplayName: "Op", Role: RoleOperator, Salt: salt, Hash: hashPassword("Passw0rd!", salt)},
		AccountConfig{Username: "viewer", DisplayName: "Viewer", Role: RoleViewer, Salt: salt, Hash: hashPassword("Passw0rd!", salt)},
	)
	srv.cfg.mu.Unlock()
	return srv, tok, srv.auth.issueSession("op")
}

func s14bDo(t *testing.T, h http.HandlerFunc, method, path, tok, body string, pathVals map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	for k, v := range pathVals {
		req.SetPathValue(k, v)
	}
	rr := httptest.NewRecorder()
	h(rr, req)
	return rr
}

// ---- r1-2: /changes/{id}/impact and /blast-radius gate the full record ----

func TestS14bChangeImpactRequiresChangeAccess(t *testing.T) {
	srv, tok, _ := s14bServer(t)
	foreign, _ := srv.changes.Upsert(ChangeRecord{Title: "foreign", HostIDs: []string{"host-b"}, Plan: "FOREIGN-RUNBOOK"}, "admin")
	mine, _ := srv.changes.Upsert(ChangeRecord{Title: "mine", HostIDs: []string{"host-a"}}, "scoped")
	_, _ = srv.cfg.UpsertBusinessService(BusinessService{Name: "svc-b", HostIDs: []string{"host-b"}})
	_, _ = srv.cfg.UpsertBusinessService(BusinessService{Name: "svc-a", HostIDs: []string{"host-a"}})

	rr := s14bDo(t, srv.handleChangeImpact, http.MethodGet, "/api/v1/changes/x/impact", tok, "", map[string]string{"id": strconv.FormatInt(foreign.ID, 10)})
	if rr.Code != http.StatusForbidden || strings.Contains(rr.Body.String(), "FOREIGN-RUNBOOK") {
		t.Fatalf("foreign impact: %d %s", rr.Code, rr.Body.String())
	}
	rr = s14bDo(t, srv.handleChangeImpact, http.MethodGet, "/api/v1/changes/x/impact", tok, "", map[string]string{"id": strconv.FormatInt(mine.ID, 10)})
	if rr.Code != http.StatusOK {
		t.Fatalf("own impact: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "svc-b") {
		t.Fatalf("impact listed a service bound to a foreign host: %s", rr.Body.String())
	}
}

// ---- r1-8: host bindings can be removed; live changes cannot gain hosts ----

func TestS14bChangeEditUnbindsHosts(t *testing.T) {
	srv, _, op := s14bServer(t)
	post := func(body string) (*httptest.ResponseRecorder, ChangeRecord) {
		rr := s14bDo(t, srv.handleUpsertChange, http.MethodPost, "/api/v1/changes", op, body, nil)
		var rec ChangeRecord
		_ = json.Unmarshal(rr.Body.Bytes(), &rec)
		return rr, rec
	}
	rr, rec := post(`{"title":"c","host_ids":["host-a","host-b"]}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	hostsOf := func(id int64) []string {
		got, _ := srv.changes.Get(id)
		return changeRecordHostIDs(got)
	}
	if h := hostsOf(rec.ID); len(h) != 2 {
		t.Fatalf("create bound %v", h)
	}
	// Editor save with host-b removed.
	if rr, _ := post(fmt.Sprintf(`{"id":%d,"title":"c","host_ids":["host-a"]}`, rec.ID)); rr.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
	}
	if h := hostsOf(rec.ID); len(h) != 1 || h[0] != "host-a" {
		t.Fatalf("host-b still bound after removal: %v", h)
	}
	// A save without host_ids keeps the binding.
	if rr, _ := post(fmt.Sprintf(`{"id":%d,"title":"renamed"}`, rec.ID)); rr.Code != http.StatusOK {
		t.Fatalf("partial edit: %d", rr.Code)
	}
	if h := hostsOf(rec.ID); len(h) != 1 || h[0] != "host-a" {
		t.Fatalf("partial edit changed binding: %v", h)
	}
	// Explicit [] clears it.
	if rr, _ := post(fmt.Sprintf(`{"id":%d,"title":"renamed","host_ids":[]}`, rec.ID)); rr.Code != http.StatusOK {
		t.Fatalf("clear: %d", rr.Code)
	}
	if h := hostsOf(rec.ID); len(h) != 0 {
		t.Fatalf("hosts not cleared: %v", h)
	}
	// /link remove of a host sticks too.
	if _, err := srv.changes.Link(rec.ID, []OpsLink{{Type: "host", ID: "host-b", Role: "affects"}}, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.changes.Link(rec.ID, nil, "host", "host-b", ""); err != nil {
		t.Fatal(err)
	}
	if h := hostsOf(rec.ID); len(h) != 0 {
		t.Fatalf("/link remove did not unbind: %v", h)
	}
}

func TestS14bApprovedChangeCannotGainHosts(t *testing.T) {
	srv, _, op := s14bServer(t)
	rec, _ := srv.changes.Upsert(ChangeRecord{Title: "approved", HostIDs: []string{"host-a"}, Status: ChangeApproved, Author: "someone"}, "someone")
	rr := s14bDo(t, srv.handleUpsertChange, http.MethodPost, "/api/v1/changes", op, fmt.Sprintf(`{"id":%d,"title":"approved","host_ids":["host-a","host-b"]}`, rec.ID), nil)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("edit adding a host to an approved change: %d %s", rr.Code, rr.Body.String())
	}
	rr = s14bDo(t, srv.handleChangeLink, http.MethodPost, "/api/v1/changes/x/link", op, `{"add":[{"type":"host","id":"host-b"}]}`, map[string]string{"id": strconv.FormatInt(rec.ID, 10)})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("/link adding a host to an approved change: %d %s", rr.Code, rr.Body.String())
	}
	if got, _ := srv.changes.Get(rec.ID); len(changeRecordHostIDs(got)) != 1 {
		t.Fatalf("approved change gained hosts: %v", changeRecordHostIDs(got))
	}
	// Narrowing is fine.
	rr = s14bDo(t, srv.handleUpsertChange, http.MethodPost, "/api/v1/changes", op, fmt.Sprintf(`{"id":%d,"title":"approved","host_ids":[]}`, rec.ID), nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("removing hosts from an approved change: %d %s", rr.Code, rr.Body.String())
	}
}

// ---- r1-9: related-changes hides changes that also bind foreign hosts ----

func TestS14bIncidentRelatedChangesScoped(t *testing.T) {
	srv, tok, _ := s14bServer(t)
	inc := srv.incidents.CreateManual("alpha", "warning", "host-a", "alpha-node", "admin")
	now := time.Now().Unix()
	_, _ = srv.changes.Upsert(ChangeRecord{Title: "MULTI-HOST-CHANGE", HostIDs: []string{"host-a", "host-b"}, StartedAt: now}, "admin")
	_, _ = srv.changes.Upsert(ChangeRecord{Title: "own-change", HostIDs: []string{"host-a"}, StartedAt: now, Plan: "RUNBOOK-TEXT"}, "admin")
	rr := s14bDo(t, srv.handleIncidentRelatedChanges, http.MethodGet, "/api/v1/incidents/x/related-changes", tok, "", map[string]string{"id": strconv.FormatInt(inc.ID, 10)})
	if rr.Code != http.StatusOK {
		t.Fatalf("related: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, "MULTI-HOST-CHANGE") || !strings.Contains(body, "own-change") || strings.Contains(body, "RUNBOOK-TEXT") {
		t.Fatalf("related-changes leaked / lost rows: %s", body)
	}
}

// ---- r1-10 / r1-11: service impact, list, upsert-by-id, delete ----

func TestS14bServiceImpactAndUpsertScoped(t *testing.T) {
	srv, tok, _ := s14bServer(t)
	foreignSvc, _ := srv.cfg.UpsertBusinessService(BusinessService{Name: "billing", HostIDs: []string{"host-b"}})
	_, _ = srv.cfg.UpsertTopologyEdge(TopologyEdge{ID: autoServiceEdgeID(foreignSvc.ID, "host-b"), From: "svc:billing", To: "host:host-b", Kind: "runs_on"})

	// Overwriting a foreign service by id is refused.
	rr := s14bDo(t, srv.handleUpsertBusinessService, http.MethodPost, "/api/v1/services", tok, fmt.Sprintf(`{"id":%q,"name":"billing","host_ids":[]}`, foreignSvc.ID), nil)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("overwrite foreign service: %d %s", rr.Code, rr.Body.String())
	}
	if got, _ := srv.cfg.businessServiceByID(foreignSvc.ID); len(got.HostIDs) != 1 {
		t.Fatalf("foreign service was modified: %+v", got)
	}
	// The list hides it.
	rr = s14bDo(t, srv.handleListBusinessServices, http.MethodGet, "/api/v1/services", tok, "", nil)
	if strings.Contains(rr.Body.String(), "billing") {
		t.Fatalf("service list leaked a foreign service: %s", rr.Body.String())
	}

	// A host-less service of the scoped user must not pull foreign incidents/changes
	// in by name.
	rr = s14bDo(t, srv.handleUpsertBusinessService, http.MethodPost, "/api/v1/services", tok, `{"name":"payments"}`, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("create host-less service: %d %s", rr.Code, rr.Body.String())
	}
	var svc BusinessService
	_ = json.Unmarshal(rr.Body.Bytes(), &svc)
	finc := srv.incidents.CreateManual("FOREIGN-PAYMENTS-INCIDENT", "warning", "host-b", "bravo-secret-node", "admin")
	srv.incidents.AddLinks(finc.ID, []OpsLink{{Type: "service", ID: "payments"}}, "admin", "")
	_, _ = srv.changes.Upsert(ChangeRecord{Title: "FOREIGN-PAYMENTS-CHANGE", HostIDs: []string{"host-b"}, Services: []string{"payments"}, StartedAt: time.Now().Unix()}, "admin")
	_, _ = srv.changes.Upsert(ChangeRecord{Title: "platform-payments-change", Services: []string{"payments"}, StartedAt: time.Now().Unix(), Plan: "PLAN-TEXT"}, "admin")
	rr = s14bDo(t, srv.handleBusinessServiceImpact, http.MethodGet, "/api/v1/services/x/impact", tok, "", map[string]string{"id": svc.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("impact: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, "FOREIGN-PAYMENTS") || strings.Contains(body, "bravo") || strings.Contains(body, "PLAN-TEXT") {
		t.Fatalf("service impact leaked foreign records / runbooks: %s", body)
	}
	if !strings.Contains(body, "platform-payments-change") {
		t.Fatalf("host-less change missing from impact: %s", body)
	}

	// Admin delete removes the service's auto topology edges.
	admin := srv.auth.issueSession("admin")
	rr = s14bDo(t, srv.handleDeleteBusinessService, http.MethodDelete, "/api/v1/services/x", admin, "", map[string]string{"id": foreignSvc.ID})
	if rr.Code != http.StatusOK {
		t.Fatalf("delete: %d", rr.Code)
	}
	for _, e := range srv.cfg.TopologyEdges() {
		if e.ID == autoServiceEdgeID(foreignSvc.ID, "host-b") {
			t.Fatal("auto service edge left behind after delete")
		}
	}
}

// ---- r1-5 / r1-6 / r1-7: WebSocket push ----

func s14bWSDial(t *testing.T, url, tok string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	req := "GET /ws/push HTTP/1.1\r\nHost: test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n" +
		"Cookie: " + sessionCookie + "=" + tok + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake: %d", resp.StatusCode)
	}
	return conn, br
}

func s14bReadFrame(br *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(br, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(h[1] & 0x7f)
	switch n {
	case 126:
		var e [2]byte
		if _, err := io.ReadFull(br, e[:]); err != nil {
			return 0, nil, err
		}
		n = int(binary.BigEndian.Uint16(e[:]))
	case 127:
		var e [8]byte
		if _, err := io.ReadFull(br, e[:]); err != nil {
			return 0, nil, err
		}
		n = int(binary.BigEndian.Uint64(e[:]))
	}
	p := make([]byte, n)
	_, err := io.ReadFull(br, p)
	return h[0] & 0x0f, p, err
}

func s14bMarkOffline(t *testing.T, srv *Server, ids ...string) {
	t.Helper()
	srv.store.mu.Lock()
	defer srv.store.mu.Unlock()
	for _, id := range ids {
		h, ok := srv.store.hosts[id] // GetHost returns a copy
		if !ok {
			t.Fatalf("host %s missing", id)
		}
		h.LastSeen = time.Now().Unix() - 7200
	}
}
func TestS14bPushScopedAndExitsOnClose(t *testing.T) {
	srv, tok, _ := s14bServer(t)
	s14bMarkOffline(t, srv, "host-a", "host-b") // both raise an offline alert
	srv.store.SetAlertState("host-a/offline/", "acked")
	ts := httptest.NewServer(http.HandlerFunc(srv.handlePushWS))
	defer ts.Close()

	conn, br := s14bWSDial(t, ts.URL, tok)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var summary struct {
		Data map[string]any `json:"data"`
	}
	var alerts struct {
		Data []Alert `json:"data"`
	}
	for i := 0; i < 2; i++ {
		_, p, err := s14bReadFrame(br)
		if err != nil {
			t.Fatal(err)
		}
		var head struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(p, &head)
		switch head.Type {
		case "summary":
			_ = json.Unmarshal(p, &summary)
		case "alerts":
			_ = json.Unmarshal(p, &alerts)
		}
	}
	if total, _ := summary.Data["total_hosts"].(float64); total != 1 {
		t.Fatalf("scoped summary total_hosts=%v want 1", summary.Data["total_hosts"])
	}
	sawA := false
	for _, a := range alerts.Data {
		if a.HostID == "host-b" {
			t.Fatalf("push leaked a foreign-host alert: %+v", a)
		}
		if a.HostID == "host-a" && a.Type == "offline" {
			sawA = true
			if a.Status != "acked" {
				t.Fatalf("push alert lost its ack status (REST parity): %+v", a)
			}
		}
	}
	if !sawA {
		t.Fatalf("own offline alert missing: %+v", alerts.Data)
	}
	if n := srv.push.BroadcastCount(); n != 1 {
		t.Fatalf("clients=%d want 1", n)
	}

	// Closing the socket must end the handler (it used to live forever).
	_ = conn.Close()
	deadline := time.Now().Add(5 * time.Second)
	for srv.push.BroadcastCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("push handler did not exit after the client disconnected")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestS14bPushEndsWhenSessionRevoked(t *testing.T) {
	srv, _, op := s14bServer(t)
	ts := httptest.NewServer(http.HandlerFunc(srv.handlePushWS))
	defer ts.Close()
	conn, br := s14bWSDial(t, ts.URL, op)
	defer conn.Close()
	srv.auth.Logout(op)
	_ = conn.SetReadDeadline(time.Now().Add(8 * time.Second))
	for {
		if _, _, err := s14bReadFrame(br); err != nil {
			break // server closed the connection
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for srv.push.BroadcastCount() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("push kept streaming after logout")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestS14bHostRosterSigIsDigest(t *testing.T) {
	sig := hostRosterSigIDs([]string{"host-a", "host-b"})
	if strings.Contains(sig, "host-a") || len(sig) != 24 {
		t.Fatalf("roster sig must be a fixed-size digest, got %q", sig)
	}
}

// ---- r1-12 / r1-13: message feed scope + per-account read state ----

func TestS14bMessagesScopedAndPerAccountRead(t *testing.T) {
	srv, tok, op := s14bServer(t)
	srv.messages = newMessageHub()
	finc := srv.incidents.CreateManual("FOREIGN-INC-TITLE", "warning", "host-b", "bravo-secret-node", "admin")
	srv.messages = newMessageHub() // drop whatever onChange pushed; build the feed by hand
	srv.messages.pushHost("host-b", "incident", "warning", "HOSTID-FOREIGN", "", "sre", "")
	srv.messages.push("incident", "warning", "LEGACY-FOREIGN", "", "sre", strconv.FormatInt(finc.ID, 10))
	srv.messages.pushHost("host-a", "incident", "warning", "own-host", "", "sre", "")
	srv.messages.push("system", "info", "platform", "", "", "")

	rr := s14bDo(t, srv.handleListMessages, http.MethodGet, "/api/v1/messages", tok, "", nil)
	var feed struct {
		Messages []Message `json:"messages"`
		Unread   int       `json:"unread"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &feed)
	body := rr.Body.String()
	if strings.Contains(body, "FOREIGN") || !strings.Contains(body, "own-host") || !strings.Contains(body, "platform") {
		t.Fatalf("scoped feed: %s", body)
	}
	if feed.Unread != 2 {
		t.Fatalf("scoped unread=%d want 2", feed.Unread)
	}
	if strings.Contains(body, "read_by") {
		t.Fatalf("read_by must not be exposed: %s", body)
	}

	// op marks everything read; the scoped account's badge is untouched.
	_ = s14bDo(t, srv.handleMarkAllMessagesRead, http.MethodPost, "/api/v1/messages/read-all", op, "", nil)
	rr = s14bDo(t, srv.handleListMessages, http.MethodGet, "/api/v1/messages", tok, "", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &feed)
	if feed.Unread != 2 {
		t.Fatalf("another account's read-all cleared this badge: unread=%d", feed.Unread)
	}
	rr = s14bDo(t, srv.handleListMessages, http.MethodGet, "/api/v1/messages", op, "", nil)
	_ = json.Unmarshal(rr.Body.Bytes(), &feed)
	if feed.Unread != 0 || len(feed.Messages) != 4 {
		t.Fatalf("op feed after read-all: unread=%d n=%d", feed.Unread, len(feed.Messages))
	}

	// Viewers may mark their own messages read.
	for _, p := range []string{"/api/v1/messages/read", "/api/v1/messages/read-all"} {
		if !srv.routeAllowed(httptest.NewRequest(http.MethodPost, p, nil), RoleViewer) {
			t.Fatalf("viewer denied %s", p)
		}
	}
}

// ---- r1-14 / r1-15 / r1-16: public status page ----

func TestS14bStatusPageTokenEscapingAndCache(t *testing.T) {
	srv, _, _ := s14bServer(t)
	if err := srv.cfg.SetStatusPage(StatusPageConfig{Enabled: true, PublicToken: "s3cret"}); err != nil {
		t.Fatal(err)
	}
	srv.incidents.CreateManual(`CPU > 90% on "web" & db`, "warning", "host-a", "alpha-node", "admin")

	rr := s14bDo(t, srv.handlePublicStatusHTML, http.MethodGet, "/status", "", "", nil)
	if rr.Code != http.StatusUnauthorized || strings.Contains(rr.Body.String(), "CPU") {
		t.Fatalf("HTML without token: %d %s", rr.Code, rr.Body.String())
	}
	rr = s14bDo(t, srv.handlePublicStatusHTML, http.MethodGet, "/status?token=wrong", "", "", nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("HTML with wrong token: %d", rr.Code)
	}
	rr = s14bDo(t, srv.handlePublicStatusHTML, http.MethodGet, "/status?token=s3cret", "", "", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("HTML with token: %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "CPU &gt; 90% on &#34;web&#34; &amp; db") || strings.Contains(rr.Body.String(), `CPU > 90%`) {
		t.Fatalf("title not HTML-escaped correctly: %s", rr.Body.String())
	}
	cookies := rr.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Value == "s3cret" {
		t.Fatalf("expected a digest cookie, got %+v", cookies)
	}
	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	req.AddCookie(cookies[0])
	rr2 := httptest.NewRecorder()
	srv.handlePublicStatusHTML(rr2, req)
	if rr2.Code != http.StatusOK {
		t.Fatalf("HTML with remembered cookie: %d", rr2.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/public/status", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	rr2 = httptest.NewRecorder()
	srv.handlePublicStatusJSON(rr2, req)
	if rr2.Code != http.StatusOK {
		t.Fatalf("JSON with bearer: %d", rr2.Code)
	}
	// Cached: a second evaluation inside the TTL returns the same snapshot.
	a := srv.statusPagePayloadCached()
	b := srv.statusPagePayloadCached()
	if a.UpdatedAt != b.UpdatedAt || len(a.Incidents) != len(b.Incidents) {
		t.Fatal("status payload not served from cache")
	}
	if apiRateLimitSkip("/status") {
		t.Fatal("/status must be rate limited")
	}
}

// ---- r1-19: search predicate + service scope ----

func TestS14bResourceSearchScoped(t *testing.T) {
	srv, tok, _ := s14bServer(t)
	_, _ = srv.cfg.UpsertBusinessService(BusinessService{Name: "zz-foreign-svc", HostIDs: []string{"host-b"}})
	_, _ = srv.cfg.UpsertBusinessService(BusinessService{Name: "zz-own-svc", HostIDs: []string{"host-a"}})
	req := withScopedSession(httptest.NewRequest(http.MethodGet, "/api/v1/resources/search?q=zz", nil), tok)
	res := srv.searchResources(req, "zz", 20)
	names := []string{}
	for _, r := range res {
		names = append(names, r.Name)
	}
	if strings.Contains(strings.Join(names, ","), "zz-foreign-svc") || !strings.Contains(strings.Join(names, ","), "zz-own-svc") {
		t.Fatalf("search services: %v", names)
	}
	res = srv.searchResources(withScopedSession(httptest.NewRequest(http.MethodGet, "/", nil), tok), "node", 20)
	for _, r := range res {
		if r.HostID == "host-b" {
			t.Fatalf("search leaked foreign host: %+v", r)
		}
	}
}

// ---- r1-20: system:<distro>:<version> matching ----

func TestS14bSystemSelectorMinorVersions(t *testing.T) {
	cases := []struct {
		platform, sel string
		want          bool
	}{
		{"Rocky Linux 9.4 (Blue Onyx)", "rocky:9.2", false},
		{"Rocky Linux 9.2 (Blue Onyx)", "rocky:9.2", true},
		{"Rocky Linux 9.2.1", "rocky:9.2", true},
		{"Rocky Linux 9.4", "rocky:9", true},
		{"Rocky Linux 9.4", "rocky:4", false},
		{"EulerOS 2.0 (SP10)", "euleros:2.5", false},
		{"EulerOS 2.5", "euleros:2.5", true},
		{"EulerOS 2.0 (SP10)", "euleros:2", true},
		{"openEuler 22.09", "openeuler:22.03", false},
		{"openEuler 22.03 LTS", "openeuler:22.03", true},
		{"openEuler 22.03 LTS", "openeuler:22.3", true},
		{"Ubuntu 22.04.3 LTS", "ubuntu:22.10", false},
		{"Ubuntu 22.04.3 LTS", "ubuntu:4", false},
		{"Ubuntu 22.04.3 LTS", "ubuntu:22.04", true},
		{"Kylin Linux Advanced Server V10 (Sword)", "kylin:v10", true},
		{"Kylin Linux Advanced Server V10 (Sword)", "kylin:10", true},
		{"Debian GNU/Linux 12 (bookworm)", "debian:bookworm", true},
		{"Debian GNU/Linux 12 (bookworm)", "debian:book", false},
	}
	for _, c := range cases {
		h := &Host{OS: "linux", Platform: c.platform}
		if got := matchHostSystemSelector(h, c.sel); got != c.want {
			t.Errorf("%q vs system:%s = %v, want %v (profile %+v)", c.platform, c.sel, got, c.want, hostDistro(h))
		}
	}
}

// ---- r1-21: rate limiter prune / cap / IPv6 bucketing ----

func TestS14bRateLimiterBoundedAndIPv6Buckets(t *testing.T) {
	lim := newAPIRateLimiter()
	for i := 0; i < apiRateMaxKeys+500; i++ {
		lim.allow("ip:k"+strconv.Itoa(i), apiRateMaxAnonPerIP)
	}
	lim.mu.Lock()
	n, last := len(lim.hits), lim.lastPrune
	lim.mu.Unlock()
	if n > apiRateMaxKeys {
		t.Fatalf("key map not capped: %d", n)
	}
	if last == 0 {
		t.Fatal("prune never ran past the threshold")
	}
	// Within the prune interval another request must not sweep again.
	lim.allow("ip:another", apiRateMaxAnonPerIP)
	lim.mu.Lock()
	again := lim.lastPrune
	lim.mu.Unlock()
	if again != last {
		t.Fatal("prune ran again inside its interval")
	}
	if a, b := anonRateKeyIP("2001:db8:1:2::1"), anonRateKeyIP("2001:db8:1:2:ffff::9"); a != b {
		t.Fatalf("same /64 must share a bucket: %q vs %q", a, b)
	}
	if a, b := anonRateKeyIP("2001:db8:1:2::1"), anonRateKeyIP("2001:db8:1:3::1"); a == b {
		t.Fatal("different /64s must not share a bucket")
	}
	if got := anonRateKeyIP("10.0.0.1"); got != "10.0.0.1" {
		t.Fatalf("IPv4 key changed: %q", got)
	}
}

// ---- r1-22: oversized image attachments are rejected, never truncated ----

func TestS14bOversizedImageAttachment(t *testing.T) {
	big := strings.Repeat("A", maxAttachImageBytes+4)
	out := sanitizeAttachments([]Attachment{{Kind: "image", Name: "big.png", Data: big}, {Kind: "image", Name: "ok.png", Data: "iVBORw0KGgo="}})
	if len(out) != 1 || out[0].Name != "ok.png" {
		t.Fatalf("oversized image must be dropped, not truncated: %d items", len(out))
	}
	srv, tok, _ := s14bServer(t)
	inc := srv.incidents.CreateManual("alpha", "warning", "host-a", "alpha-node", "admin")
	body, _ := json.Marshal(map[string]any{"text": "see image", "attachments": []Attachment{{Kind: "image", Name: "big.png", Data: big}}})
	rr := s14bDo(t, srv.handleCommentIncident, http.MethodPost, "/api/v1/incidents/x/comment", tok, string(body), map[string]string{"id": strconv.FormatInt(inc.ID, 10)})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("oversized attachment comment: %d", rr.Code)
	}
}

// ---- r1-23: prompt source reflects where the template was read from ----

func TestS14bPromptSourceReflectsOverrideFile(t *testing.T) {
	names := listPromptNames()
	if len(names) < 2 {
		t.Skip("need two embedded prompts")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, names[0]+".md"), []byte("override text"), 0o600); err != nil {
		t.Fatal(err)
	}
	defaultPromptStore.SetOverrideDir(dir)
	defer defaultPromptStore.SetOverrideDir("")
	if _, _, src, err := defaultPromptStore.loadTemplateSource(names[0]); err != nil || src != "override" {
		t.Fatalf("%s source=%q err=%v want override", names[0], src, err)
	}
	if _, _, src, err := defaultPromptStore.loadTemplateSource(names[1]); err != nil || src != "embedded" {
		t.Fatalf("%s source=%q err=%v want embedded", names[1], src, err)
	}
}
