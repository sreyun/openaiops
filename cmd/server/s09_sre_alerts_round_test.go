package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Second pass over the S09 findings (topology RCA API / incident timeline scope,
// remediation rule scope, list filter predicates, freeze category, repush of
// alerts that started while notifications were off).

// ---- r1-4: GET /topology/rca re-renders summary / nodes / hints in scope ----

func TestS09TopologyRCAAPIScopedSummary(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	_ = s.cfg.SetCategory("host-a", "dbtier")
	_ = s.cfg.SetCategory("host-b", "dbtier")
	if _, err := s.cfg.UpsertTopologyEdge(TopologyEdge{From: "host:host-a", To: "host:host-b", Kind: "depends_on"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.UpsertTopologyEdge(TopologyEdge{From: "host:host-a", To: "svc:web", Kind: "depends_on"}); err != nil {
		t.Fatal(err)
	}
	s.incidents.CreateManual("beta-secret-title", "warning", "host-b", "beta", "s09admin")
	s.incidents.CreateManual("alpha-own", "warning", "host-a", "alpha", "s09admin")

	rr := e.call(e.scopedTok, http.MethodGet, "/api/v1/topology/rca?host_id=host-a", "", s.handleTopologyRCA)
	if rr.Code != http.StatusOK {
		t.Fatalf("scoped rca: %d %s", rr.Code, rr.Body.String())
	}
	var rca TopologyRCA
	if err := json.Unmarshal(rr.Body.Bytes(), &rca); err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"beta", "host-b"} {
		if strings.Contains(rca.Summary, leak) {
			t.Fatalf("scoped summary leaks %q:\n%s", leak, rca.Summary)
		}
	}
	for _, n := range append(append([]TopologyNodeHit{}, rca.Upstream...), rca.Downstream...) {
		if strings.Contains(n.Ref, "host-b") {
			t.Fatalf("scoped node list leaks foreign host ref: %+v", n)
		}
	}
	if !strings.Contains(rca.Summary, "svc:web") {
		t.Fatalf("in-scope upstream svc must stay in the summary:\n%s", rca.Summary)
	}
	for _, h := range rca.Hints {
		if h == topoHintIncidents {
			t.Fatalf("hint derived from foreign incidents survived: %v", rca.Hints)
		}
	}

	rr = e.call(e.adminTok, http.MethodGet, "/api/v1/topology/rca?host_id=host-a", "", s.handleTopologyRCA)
	var full TopologyRCA
	_ = json.Unmarshal(rr.Body.Bytes(), &full)
	if !strings.Contains(full.Summary, "beta") || !strings.Contains(full.Summary, "host:host-b") {
		t.Fatalf("unrestricted summary should keep the full RCA:\n%s", full.Summary)
	}
}

// ---- r1-4: stored topology_rca timeline entries are not served raw to scoped callers ----

func TestS09IncidentTimelineTopologyRCAScoped(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	incA := s.incidents.CreateManual("alpha-cpu", "warning", "host-a", "alpha", "s09admin")
	raw := "拓扑 RCA · alpha 关联主机 1 台：beta(same_category) 关联未决事件：#9 beta-secret-title"
	s.incidents.AddEvent(incA.ID, "topology_rca", "system", raw)
	id := itoa64(incA.ID)

	rr := e.call(e.scopedTok, http.MethodGet, "/api/v1/incidents/"+id, "", s.handleGetIncident, "id", id)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "beta-secret-title") {
		t.Fatalf("scoped incident detail leaks stored RCA: %d %s", rr.Code, rr.Body.String())
	}
	rr = e.call(e.scopedTok, http.MethodGet, "/api/v1/incidents", "", s.handleListIncidents)
	if strings.Contains(rr.Body.String(), "beta-secret-title") {
		t.Fatalf("scoped incident list leaks stored RCA: %s", rr.Body.String())
	}
	rr = e.call(e.scopedTok, http.MethodPost, "/x", `{"text":"hi"}`, s.handleCommentIncident, "id", id)
	if rr.Code != http.StatusOK || strings.Contains(rr.Body.String(), "beta-secret-title") {
		t.Fatalf("scoped comment echo leaks stored RCA: %d %s", rr.Code, rr.Body.String())
	}
	// unrestricted callers keep the stored text, and the stored copy is untouched
	rr = e.call(e.adminTok, http.MethodGet, "/api/v1/incidents/"+id, "", s.handleGetIncident, "id", id)
	if !strings.Contains(rr.Body.String(), "beta-secret-title") {
		t.Fatalf("admin incident detail should keep the stored RCA: %s", rr.Body.String())
	}
	// (the incident manager may append its own async topology_rca entry as well)
	stored, _ := s.incidents.Get(incA.ID)
	kept := false
	for _, ev := range stored.Timeline {
		if ev.Kind == "topology_rca" && ev.Text == raw {
			kept = true
		}
	}
	if !kept {
		t.Fatalf("stored timeline was mutated: %+v", stored.Timeline)
	}
}

// ---- assign: same host-scope gate as ack / resolve / comment ----

func TestS09AssignIncidentRequiresScope(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	incB := s.incidents.CreateManual("b-down", "warning", "host-b", "beta", "s09admin")
	id := itoa64(incB.ID)
	rr := e.call(e.scopedTok, http.MethodPost, "/x", `{"assignee":"mallory"}`, s.handleAssignIncident, "id", id)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("assign foreign incident: want 403, got %d %s", rr.Code, rr.Body.String())
	}
	if got, _ := s.incidents.Get(incB.ID); got.Assignee != "" {
		t.Fatalf("foreign incident reassigned to %q", got.Assignee)
	}
	incA := s.incidents.CreateManual("a-down", "warning", "host-a", "alpha", "s09admin")
	if rr := e.call(e.scopedTok, http.MethodPost, "/x", `{"assignee":"bob"}`, s.handleAssignIncident, "id", itoa64(incA.ID)); rr.Code != http.StatusOK {
		t.Fatalf("assign own incident: want 200, got %d %s", rr.Code, rr.Body.String())
	}
}

// ---- r1-5: scoped accounts cannot write rules whose playbooks they cannot prove
// in scope (here: playbooks that do not exist), nor overwrite / delete such rules ----

func TestS09RemediationRuleScopedForbidden(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	body := `{"name":"auto-gather","enabled":true,"match_types":["cpu"],"playbook_id":"pb-1","require_approval":false}`
	if rr := e.call(e.scopedTok, http.MethodPost, "/api/v1/remediation/rules", body, s.handleUpsertRemediationRule); rr.Code != http.StatusForbidden {
		t.Fatalf("scoped rule create: want 403, got %d %s", rr.Code, rr.Body.String())
	}
	if n := len(s.cfg.RemediationRules()); n != 0 {
		t.Fatalf("scoped account saved %d rule(s)", n)
	}
	rr := e.call(e.adminTok, http.MethodPost, "/api/v1/remediation/rules", body, s.handleUpsertRemediationRule)
	if rr.Code != http.StatusOK {
		t.Fatalf("admin rule create: %d %s", rr.Code, rr.Body.String())
	}
	var out struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	// overwrite by ID / delete by a scoped account → 403, rule untouched
	over := `{"id":"` + out.ID + `","name":"hijack","enabled":true,"playbook_id":"pb-2"}`
	if rr := e.call(e.scopedTok, http.MethodPost, "/api/v1/remediation/rules", over, s.handleUpsertRemediationRule); rr.Code != http.StatusForbidden {
		t.Fatalf("scoped rule overwrite: want 403, got %d", rr.Code)
	}
	if rr := e.call(e.scopedTok, http.MethodDelete, "/api/v1/remediation/rules/"+out.ID, "", s.handleDeleteRemediationRule, "id", out.ID); rr.Code != http.StatusForbidden {
		t.Fatalf("scoped rule delete: want 403, got %d", rr.Code)
	}
	rules := s.cfg.RemediationRules()
	if len(rules) != 1 || rules[0].Name != "auto-gather" || rules[0].PlaybookID != "pb-1" {
		t.Fatalf("rule changed by scoped account: %+v", rules)
	}
}

// ---- r1-17: list filters build the predicate once and keep the same result ----

func TestS09MemoHostAccessAndTicketFilter(t *testing.T) {
	calls := map[string]int{}
	can := memoHostAccess(func(id string) bool { calls[id]++; return id == "host-a" })
	for i := 0; i < 5; i++ {
		if !can("host-a") || can("host-b") {
			t.Fatal("memoised predicate changed its answer")
		}
	}
	if calls["host-a"] != 1 || calls["host-b"] != 1 {
		t.Fatalf("underlying predicate not memoised: %v", calls)
	}

	e := s09Fixture(t)
	s := e.srv
	incA := s.incidents.CreateManual("a", "warning", "host-a", "alpha", "s09admin")
	incB := s.incidents.CreateManual("b", "warning", "host-b", "beta", "s09admin")
	mk := func(title string, tk Ticket) {
		tk.Title = title
		if _, err := s.tickets.Create(tk, "s09admin"); err != nil {
			t.Fatal(err)
		}
	}
	mk("own-incident", Ticket{IncidentID: incA.ID})
	mk("foreign-incident", Ticket{IncidentID: incB.ID})
	mk("foreign-link", Ticket{Links: []OpsLink{incidentOpsLink(incB.ID, "related")}})
	mk("platform", Ticket{})
	got := map[string]bool{}
	for _, tk := range s.filterTicketsForUser(e.scopedReq(), s.tickets.List("")) {
		got[tk.Title] = true
	}
	if !got["own-incident"] || !got["platform"] || got["foreign-incident"] || got["foreign-link"] {
		t.Fatalf("scoped ticket filter: %v", got)
	}
	runs := s.filterRemediationRunsForUser(e.scopedReq(), []RemediationRun{{ID: 1, HostID: "host-a"}, {ID: 2, HostID: "host-b"}, {ID: 3}})
	if len(runs) != 2 || runs[0].ID != 1 || runs[1].ID != 3 {
		t.Fatalf("scoped remediation run filter: %+v", runs)
	}
}

// ---- r1-18: the freeze note matches windows by host category, not alert type ----

func TestS09FreezeNoteUsesHostCategory(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	_ = s.cfg.SetCategory("host-a", "dbtier")
	now := time.Now().Unix()
	if _, err := s.cfg.UpsertChangeWindow(ChangeWindow{Name: "db-freeze", Start: now - 60, End: now + 3600, Freeze: true, Categories: []string{"dbtier"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.UpsertChangeWindow(ChangeWindow{Name: "type-named", Start: now - 60, End: now + 3600, Freeze: true, Categories: []string{"cpu"}}); err != nil {
		t.Fatal(err)
	}
	s09SetCPU(t, s, 99)
	s.notifier.tick()
	s.notifier.tick()
	inc, ok := s09OpenCPUIncident(s)
	if !ok {
		t.Fatal("setup: cpu incident not opened")
	}
	var notes []string
	for _, ev := range inc.Timeline {
		if ev.Actor == "change-window" {
			notes = append(notes, ev.Text)
		}
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "db-freeze") {
		t.Fatalf("freeze note should name the host-category window only: %v", notes)
	}
}

// ---- r1-8: alerts that started while notifications were off get a full fire on enable ----

func TestS09RepushFiresAlertsStartedWhileDisabled(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	n := s.notifier
	s.cfg.mu.Lock()
	s.cfg.cfg.AlertsEnabled = false
	s.cfg.mu.Unlock()
	s09SetCPU(t, s, 99)
	n.tick()
	n.tick()
	if _, ok := s09OpenCPUIncident(s); ok || s09OpenRecords(s) != 0 {
		t.Fatal("setup: alerts disabled must not open incidents / records")
	}
	// enabling alerts goes through a config save → ResetState
	s.cfg.mu.Lock()
	s.cfg.cfg.AlertsEnabled = true
	s.cfg.mu.Unlock()
	n.ResetState()
	n.tick()
	if _, ok := s09OpenCPUIncident(s); !ok {
		t.Fatal("alert still firing after enable: incident not opened")
	}
	if got := s09OpenRecords(s); got != 1 {
		t.Fatalf("alert still firing after enable: want 1 open record, got %d", got)
	}
	// a further unrelated config save only re-pushes
	n.ResetState()
	n.tick()
	if got := s09OpenRecords(s); got != 1 {
		t.Fatalf("second config save duplicated the record: %d", got)
	}
}

// ---- r1-12: only an admin-saved host-less SLO may freeze the whole fleet ----

func TestS09HostlessSLOGlobalFreezeNeedsAdmin(t *testing.T) {
	e := s09Fixture(t)
	s := e.srv
	salt := genToken()[:16]
	s.cfg.mu.Lock()
	s.cfg.cfg.Users = append(s.cfg.cfg.Users, AccountConfig{Username: "s09op", DisplayName: "O", Role: RoleOperator,
		Salt: salt, Hash: hashPassword("Passw0rd!", salt)})
	s.cfg.mu.Unlock()
	opTok := s.auth.issueSession("s09op")
	body := `{"name":"api-avail","enabled":true,"source_type":"promql","total_query":"up","good_query":"up","target":99,"global_freeze":true}`
	save := func(tok string) SLO {
		t.Helper()
		rr := e.call(tok, http.MethodPost, "/api/v1/slos", body, s.handleUpsertSLO)
		if rr.Code != http.StatusOK {
			t.Fatalf("save SLO: %d %s", rr.Code, rr.Body.String())
		}
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		slo, ok := s.findSLO(out.ID)
		if !ok {
			t.Fatal("saved SLO not found")
		}
		return slo
	}
	opSLO := save(opTok)
	if opSLO.GlobalFreeze == nil || *opSLO.GlobalFreeze {
		t.Fatalf("operator-saved host-less SLO must not keep global freeze (client value ignored): %v", opSLO.GlobalFreeze)
	}
	s.slos.ensureSLOFreezeWindow(opSLO, SLOStatus{})
	if _, frozen := s.cfg.activeFreezeWindow("host-b", "", time.Now().Unix()); frozen {
		t.Fatal("operator-saved host-less SLO froze the fleet")
	}
	adminSLO := save(e.adminTok)
	if adminSLO.GlobalFreeze == nil || !*adminSLO.GlobalFreeze {
		t.Fatalf("admin-saved host-less SLO keeps the global freeze: %v", adminSLO.GlobalFreeze)
	}
	s.slos.ensureSLOFreezeWindow(adminSLO, SLOStatus{})
	if _, frozen := s.cfg.activeFreezeWindow("host-b", "", time.Now().Unix()); !frozen {
		t.Fatal("admin-saved host-less SLO should freeze globally")
	}
	// legacy SLOs (saved before the flag existed) keep the global freeze
	legacy := SLO{ID: "legacy1", Name: "legacy", Enabled: true, SourceType: "promql", TotalQuery: "up", Target: 99}
	s.slos.ensureSLOFreezeWindow(legacy, SLOStatus{})
	found := false
	for _, w := range s.cfg.ChangeWindows() {
		if w.ID == "slo-freeze-legacy1" && len(w.HostIDs) == 0 {
			found = true
		}
	}
	if !found {
		t.Fatal("legacy host-less SLO lost its global freeze")
	}
}
