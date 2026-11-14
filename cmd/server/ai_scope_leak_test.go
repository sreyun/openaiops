package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// newScopedAITestServer returns a full test server with two hosts and an operator
// ("scoped") restricted to host-a, plus that operator's session token.
func newScopedAITestServer(t *testing.T) (*Server, string) {
	t.Helper()
	srv, _ := newTestServer(t)
	for _, h := range []struct{ id, name, fp string }{
		{"host-a", "alpha-node", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"host-b", "bravo-secret-node", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	} {
		_ = srv.store.RegisterHost(h.id, h.name, h.fp)
		_, _ = srv.store.UpsertAuthenticated(shared.Report{HostID: h.id, Hostname: h.name, Fingerprint: h.fp}, h.fp)
	}
	salt := genToken()[:16]
	srv.cfg.mu.Lock()
	srv.cfg.cfg.Users = append(srv.cfg.cfg.Users, AccountConfig{
		Username: "scoped", DisplayName: "Scoped", Role: RoleOperator,
		Salt: salt, Hash: hashPassword("Passw0rd!", salt),
		AllowedHostIDs: []string{"host-a"},
	})
	srv.cfg.mu.Unlock()
	return srv, srv.auth.issueSession("scoped")
}

// r1-1: the On-call Copilot context (displayed and fed into the AI brief) must be
// cut to the caller's host scope — duty text, open incidents and pending
// remediation alike. Only the incident list used to be filtered.
func TestCopilotContextRespectsHostScope(t *testing.T) {
	srv, tok := newScopedAITestServer(t)
	srv.incidents.CreateManual("alpha disk full", "critical", "host-a", "alpha-node", "admin")
	srv.incidents.CreateManual("FOREIGN-INCIDENT-TITLE", "critical", "host-b", "bravo-secret-node", "admin")
	srv.remediation.Import([]RemediationRun{
		{ID: 1, RuleName: "rule-a", PlaybookName: "pb-a", HostID: "host-a", Hostname: "alpha-node", Status: "pending_approval"},
		{ID: 2, RuleName: "FOREIGN-RULE", PlaybookName: "FOREIGN-PLAYBOOK", HostID: "host-b", Hostname: "bravo-secret-node", Status: "pending_approval"},
	})

	req := withScopedSession(httptest.NewRequest(http.MethodGet, "/api/v1/ai/copilot/context", nil), tok)
	rr := httptest.NewRecorder()
	srv.handleAICopilotContext(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("copilot context: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, leak := range []string{"bravo-secret-node", "FOREIGN-INCIDENT-TITLE", "FOREIGN-RULE", "FOREIGN-PLAYBOOK"} {
		if strings.Contains(body, leak) {
			t.Errorf("copilot context leaks out-of-scope %q:\n%s", leak, body)
		}
	}
	var out struct {
		Duty    string           `json:"duty_context"`
		Open    []map[string]any `json:"open_incidents"`
		Pending []map[string]any `json:"pending_remediation"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Open) != 1 || len(out.Pending) != 1 || !strings.Contains(out.Duty, "alpha disk full") || !strings.Contains(out.Duty, "rule-a") {
		t.Fatalf("in-scope items must stay visible: %+v", out)
	}

	// The duty-context endpoint behind 「生成值班晨报」 is scoped the same way.
	req = withScopedSession(httptest.NewRequest(http.MethodGet, "/api/v1/ai/duty-context", nil), tok)
	rr = httptest.NewRecorder()
	srv.handleDutyContext(rr, req)
	if strings.Contains(rr.Body.String(), "bravo-secret-node") || strings.Contains(rr.Body.String(), "FOREIGN-RULE") {
		t.Fatalf("duty context leaks out-of-scope data: %s", rr.Body.String())
	}

	// The 08:00 background report keeps the full fleet view.
	full, _ := srv.buildDutyReportContext()
	if !strings.Contains(full, "FOREIGN-INCIDENT-TITLE") || !strings.Contains(full, "FOREIGN-RULE") {
		t.Fatalf("background duty report must stay fleet-wide:\n%s", full)
	}
}

// r1-7: diagnosing a platform-level (host-less) incident — which host-scoped users
// may do — must not pull active alerts of out-of-scope hosts into the prompt or
// into the citations sent to the client.
func TestDiagnoseHostlessIncidentSkipsForeignAlerts(t *testing.T) {
	srv, tok := newScopedAITestServer(t)
	var prompts []string
	ep, _ := newStubAIProvider(t, func(w http.ResponseWriter, body map[string]any, n int) {
		if msgs, ok := body["messages"].([]any); ok {
			for _, m := range msgs {
				if mm, ok := m.(map[string]any); ok {
					if c, ok := mm["content"].(string); ok {
						prompts = append(prompts, c)
					}
				}
			}
		}
		writeStubStream(w, []string{"## 🎯 根因研判\n平台级问题"})
	})
	if err := srv.cfg.SetAIConfig(AIConfig{Enabled: true, Endpoint: ep.URL, Model: "m", APIKey: "k"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	srv.notifier.mu.Lock()
	for _, a := range []Alert{
		{HostID: "host-a", Hostname: "alpha-node", Level: "warning", Type: "cpu", Message: "IN-SCOPE-ALERT", Timestamp: now},
		{HostID: "host-b", Hostname: "bravo-secret-node", Level: "critical", Type: "disk", Message: "FOREIGN-ALERT-MESSAGE", Timestamp: now},
		{Level: "warning", Type: "api", Message: "PLATFORM-ALERT", Timestamp: now},
	} {
		srv.notifier.active[alertKey(a)] = a
	}
	srv.notifier.mu.Unlock()
	inc := srv.incidents.CreateManual("platform latency", "warning", "", "", "admin")

	req := withScopedSession(httptest.NewRequest(http.MethodPost, "/api/v1/incidents/"+strconv.FormatInt(inc.ID, 10)+"/diagnose",
		bytes.NewBufferString(`{"stream":true}`)), tok)
	req.SetPathValue("id", strconv.FormatInt(inc.ID, 10))
	rr := httptest.NewRecorder()
	srv.handleDiagnoseIncident(rr, req)

	body := rr.Body.String()
	if !strings.Contains(body, "平台级问题") {
		t.Fatalf("diagnosis did not run: %s", body)
	}
	if strings.Contains(body, "FOREIGN-ALERT-MESSAGE") || strings.Contains(strings.Join(prompts, "\n"), "FOREIGN-ALERT-MESSAGE") {
		t.Fatalf("out-of-scope alert leaked into citations or prompt:\nbody=%s", body)
	}
	if !strings.Contains(body, "IN-SCOPE-ALERT") || !strings.Contains(body, "PLATFORM-ALERT") {
		t.Fatalf("in-scope and platform alerts should still be cited: %s", body)
	}

	// Unrestricted callers (nil scope) keep the full evidence.
	extra, _ := srv.gatherLiveDiagnoseEvidence(inc, nil)
	if !strings.Contains(extra, "FOREIGN-ALERT-MESSAGE") {
		t.Fatalf("unscoped evidence should include every alert: %s", extra)
	}
}
