package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Playbook execution: per-step targets, ring trim, import, approve CAS
// ---------------------------------------------------------------------------

func withFastPickup(t *testing.T) {
	t.Helper()
	old := execPickupTimeout
	execPickupTimeout = 80 * time.Millisecond
	t.Cleanup(func() { execPickupTimeout = old })
}

// A step must only run on the hosts its own target selector picks, even though
// the execution spans the union of every step's targets.
func TestPlaybookStepTargetsAreHonouredPerHost(t *testing.T) {
	withFastPickup(t)
	s, _ := newTestServer(t)
	ha := s.store.RegisterHost("host-a", "alpha", "fp-step-a")
	hb := s.store.RegisterHost("host-b", "beta", "fp-step-b")
	hc := s.store.RegisterHost("host-c", "gamma", "fp-step-c")
	for _, h := range []*Host{ha, hb, hc} {
		h.OS = "linux"
	}
	pb := Playbook{
		ID: "pt-steps", Name: "per-step",
		Steps: []PlaybookStep{
			{Name: "on-a", Command: "echo a", Target: "host:host-a", TimeoutSec: 5, MaxAttempts: 1, ContinueErr: true},
			{Name: "on-b", Command: "echo b", Target: "host:host-b", TimeoutSec: 5, MaxAttempts: 1, ContinueErr: true},
		},
	}
	hosts := []*Host{ha, hb, hc}
	exec := s.playbooks.StartExecution(pb, "tester", hosts)
	status, okN := s.runPlaybookExecution(pb, exec, hosts)

	got, ok := s.playbooks.GetExecution(exec.ID)
	if !ok {
		t.Fatal("execution missing")
	}
	stepStatus := func(hostID, step string) string {
		for _, sr := range got.HostResults[hostID].Steps {
			if sr.Name == step {
				return sr.Status
			}
		}
		return "<none>"
	}
	// Targeted steps were dispatched (no agent → failed); the others skipped.
	if st := stepStatus("host-a", "on-a"); st != "failed" {
		t.Fatalf("host-a/on-a = %q, want failed (dispatched)", st)
	}
	if st := stepStatus("host-a", "on-b"); st != "skipped" {
		t.Fatalf("host-a/on-b = %q, want skipped (not targeted)", st)
	}
	if st := stepStatus("host-b", "on-a"); st != "skipped" {
		t.Fatalf("host-b/on-a = %q, want skipped (not targeted)", st)
	}
	if st := stepStatus("host-b", "on-b"); st != "failed" {
		t.Fatalf("host-b/on-b = %q, want failed (dispatched)", st)
	}
	// host-c is targeted by no step: skipped, not a failure.
	if hr := got.HostResults["host-c"]; hr.Status != "skipped" || hr.Reason != "not_targeted" {
		t.Fatalf("host-c = %+v, want skipped/not_targeted", hr)
	}
	if status != "failed" || okN != 0 {
		t.Fatalf("status=%q okN=%d, want failed/0", status, okN)
	}
}

// Hosts no step targets do not count as failures in the final status.
func TestPlaybookUntargetedHostsDoNotFailTheRun(t *testing.T) {
	s, _ := newTestServer(t)
	ha := s.store.RegisterHost("host-a", "alpha", "fp-noop-a")
	hb := s.store.RegisterHost("host-b", "beta", "fp-noop-b")
	ha.OS, hb.OS = "linux", "linux"
	// Command empty for Linux → the step is a no-op success on host-a.
	pb := Playbook{ID: "pt-noop", Name: "noop", Steps: []PlaybookStep{
		{Name: "win-only", CommandWin: "echo x", Target: "host:host-a", TimeoutSec: 5, MaxAttempts: 1},
	}}
	hosts := []*Host{ha, hb}
	exec := s.playbooks.StartExecution(pb, "tester", hosts)
	status, okN := s.runPlaybookExecution(pb, exec, hosts)
	if status != "completed" || okN != 1 {
		t.Fatalf("status=%q okN=%d, want completed/1", status, okN)
	}
}

// The ring keeps chronological order: a run that just finished is not evicted
// by the next start while ~99 older runs stay.
func TestExecRingTrimKeepsJustFinishedRun(t *testing.T) {
	pm := newPlaybookManager(nil)
	pb := Playbook{ID: "p", Name: "p"}
	for i := 0; i < playbookExecRingCap; i++ {
		e := pm.StartExecution(pb, "t", nil)
		pm.FinishExecution(e.ID, "completed")
	}
	e101 := pm.StartExecution(pb, "t", nil)
	pm.FinishExecution(e101.ID, "completed")
	e102 := pm.StartExecution(pb, "t", nil)
	if _, ok := pm.GetExecution(e101.ID); !ok {
		t.Fatalf("execution %d (just finished) was evicted", e101.ID)
	}
	if _, ok := pm.GetExecution(e102.ID); !ok {
		t.Fatal("running execution evicted")
	}
	if n := len(pm.executions); n > playbookExecRingCap {
		t.Fatalf("ring len=%d > cap", n)
	}
	hist := pm.ExecutionHistory()
	if hist[0].ID != e102.ID {
		t.Fatalf("history must be newest-first, got first id=%d", hist[0].ID)
	}
}

// PG returns newest-first. The import must keep the newest rows, advance the ID
// counter past the full set and report the orphan corrections for write-back.
func TestImportExecutionsNewestFirstKeepsNewestAndAdvancesID(t *testing.T) {
	pm := newPlaybookManager(nil)
	var list []PlaybookExecution
	for id := int64(150); id >= 1; id-- {
		st := "completed"
		if id == 150 {
			st = "running"
		}
		list = append(list, PlaybookExecution{
			ID: id, Status: st,
			HostResults: map[string]HostExecResult{"h1": {Status: map[bool]string{true: "running", false: "success"}[id == 150]}},
		})
	}
	corrected := pm.importExecutions(list)
	if _, ok := pm.GetExecution(149); !ok {
		t.Fatal("newest history (149) missing after import")
	}
	if _, ok := pm.GetExecution(1); ok {
		t.Fatal("oldest row kept instead of newest")
	}
	got, ok := pm.GetExecution(150)
	if !ok || got.Status != "cancelled" || got.HostResults["h1"].Status != "cancelled" {
		t.Fatalf("orphan running not cancelled: %+v ok=%v", got, ok)
	}
	if len(corrected) != 1 || corrected[0].ID != 150 || corrected[0].Status != "cancelled" {
		t.Fatalf("corrected=%+v, want only #150 cancelled", corrected)
	}
	if list[0].Status != "running" || list[0].HostResults["h1"].Status != "running" {
		t.Fatal("import must not mutate the caller's rows (KV migration writes them first)")
	}
	next := pm.StartExecution(Playbook{ID: "p"}, "t", nil)
	if next.ID <= 150 {
		t.Fatalf("new execution id=%d reuses an id already stored in PG", next.ID)
	}
}

func TestExecutionStatusTransitionsAreGuarded(t *testing.T) {
	pm := newPlaybookManager(nil)
	e := pm.StartPendingExecution(Playbook{ID: "p"}, "sched", nil, "risk")
	if !pm.CompareAndSetStatus(e.ID, "pending_approval", "running", false) {
		t.Fatal("first approve must win")
	}
	if pm.CompareAndSetStatus(e.ID, "pending_approval", "running", false) {
		t.Fatal("second approve must lose")
	}
	e2 := pm.StartPendingExecution(Playbook{ID: "p"}, "sched", nil, "risk")
	if !pm.CompareAndSetStatus(e2.ID, "pending_approval", "rejected", true) {
		t.Fatal("reject must win")
	}
	if pm.SetExecutionStatus(e2.ID, "running", false) {
		t.Fatal("SetExecutionStatus overwrote a terminal status")
	}
	if st, _ := pm.executionStatus(e2.ID); st != "rejected" {
		t.Fatalf("status=%q want rejected", st)
	}
}

func TestClaimPlaybookRunRefusesDuplicateRunner(t *testing.T) {
	s := &Server{}
	ctx1, release1, ok1 := s.claimPlaybookRun(9101)
	if !ok1 {
		t.Fatal("first claim failed")
	}
	if _, _, ok2 := s.claimPlaybookRun(9101); ok2 {
		t.Fatal("second runner must be refused")
	}
	if ctx1.Err() != nil {
		t.Fatal("refused claim must not cancel the live runner")
	}
	if sig, _ := s.signalPlaybookCancel(9101); !sig {
		t.Fatal("live runner must stay signalable")
	}
	release1()
	_, release3, ok3 := s.claimPlaybookRun(9101)
	if !ok3 {
		t.Fatal("claim after release failed")
	}
	release1() // a stale release must not drop the new owner
	if sig, _ := s.signalPlaybookCancel(9101); !sig {
		t.Fatal("stale release removed the new runner's cancel func")
	}
	release3()
}

// A run cancelled before its runner registers never dispatches.
func TestRunnerSkipsAlreadyCancelledExecution(t *testing.T) {
	withFastPickup(t)
	s, _ := newTestServer(t)
	h := s.store.RegisterHost("host-x", "x", "fp-cancel-x")
	h.OS = "linux"
	pb := Playbook{ID: "pc", Name: "pc", Steps: []PlaybookStep{{Name: "s", Command: "echo 1", Target: "all", TimeoutSec: 5, MaxAttempts: 1}}}
	exec := s.playbooks.StartExecution(pb, "t", []*Host{h})
	s.playbooks.CancelUnfinishedHosts(exec.ID)
	s.playbooks.FinishExecution(exec.ID, "cancelled")
	if st, okN := s.runPlaybookExecution(pb, exec, []*Host{h}); st != "cancelled" || okN != 0 {
		t.Fatalf("status=%q okN=%d, want cancelled/0", st, okN)
	}
	got, _ := s.playbooks.GetExecution(exec.ID)
	for _, sr := range got.HostResults["host-x"].Steps {
		if sr.Name == "s" {
			t.Fatalf("step dispatched after cancel: %+v", sr)
		}
	}
}

func adminSession(t *testing.T, s *Server) string {
	t.Helper()
	salt := genToken()[:16]
	s.cfg.mu.Lock()
	s.cfg.cfg.Users = append(s.cfg.cfg.Users, AccountConfig{
		Username: "boss", DisplayName: "Boss", Role: RoleAdmin,
		Salt: salt, Hash: hashPassword("Passw0rd!", salt),
	})
	s.cfg.mu.Unlock()
	return s.auth.issueSession("boss")
}

// Approving a scheduled run whose recorded host went offline marks that host
// skipped instead of leaving it pending (and counting it as a failure).
func TestApproveMarksOfflineHostsSkipped(t *testing.T) {
	s, _ := newTestServer(t)
	tok := adminSession(t, s)
	ha := s.store.RegisterHost("host-a", "alpha", "fp-appr-a")
	hb := s.store.RegisterHost("host-b", "beta", "fp-appr-b")
	ha.OS, hb.OS = "linux", "linux"
	ha.LastSeen = time.Now().Unix()
	hb.LastSeen = 0 // went offline after the run was scheduled
	pb, err := s.playbooks.Upsert(Playbook{Name: "sched", Steps: []PlaybookStep{
		{Name: "noop", CommandWin: "echo x", Target: "all", TimeoutSec: 5, MaxAttempts: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	exec := s.playbooks.StartPendingExecution(pb, "scheduler", []*Host{ha, hb}, "risk")
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.SetPathValue("id", strconv.FormatInt(exec.ID, 10))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleApprovePlaybookExecution(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, _ := s.playbooks.executionStatus(exec.ID); playbookTerminalStatus(st) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	got, _ := s.playbooks.GetExecution(exec.ID)
	if got.HostResults["host-b"].Status != "skipped" {
		t.Fatalf("offline host = %+v, want skipped", got.HostResults["host-b"])
	}
	if got.Status != "completed" {
		t.Fatalf("status=%q want completed (offline host is not a failure)", got.Status)
	}
	// Second approve of the same execution → 409.
	rr = httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/x", nil)
	req2.SetPathValue("id", strconv.FormatInt(exec.ID, 10))
	req2.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	s.handleApprovePlaybookExecution(rr, req2)
	if rr.Code != http.StatusConflict {
		t.Fatalf("second approve: %d want 409", rr.Code)
	}
}

func TestValidatePlaybookVariablesAcceptsBuiltinHostVars(t *testing.T) {
	for _, v := range []string{"host_id", "hostname", "ip", "os", "category", "arch", "platform", "os_family", "distro", "distro_id", "distro_version"} {
		steps := []PlaybookStep{{Name: "s", Command: "echo ok", When: "{{" + v + "}} != x", Target: "all"}}
		if err := validatePlaybookVariables(steps); err != nil {
			t.Fatalf("{{%s}} rejected: %v", v, err)
		}
	}
	if err := validatePlaybookVariables([]PlaybookStep{{Name: "s", Command: "echo {{nope}}"}}); err == nil {
		t.Fatal("unknown variable must still be rejected")
	}
}

// Delete / overwrite of an existing playbook checks the STORED playbook's scope.
func TestPlaybookDeleteAndOverwriteRespectStoredScope(t *testing.T) {
	s, tok := playbookExecScopedServer(t)
	fleet, err := s.playbooks.Upsert(Playbook{Name: "fleet", Steps: []PlaybookStep{
		{Name: "s", Command: "uname -a", Target: "all", TimeoutSec: 30},
	}})
	if err != nil {
		t.Fatal(err)
	}
	call := func(h http.HandlerFunc, method, body, id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/playbooks", strings.NewReader(body))
		req.SetPathValue("id", id)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rr := httptest.NewRecorder()
		h(rr, req)
		return rr
	}
	if rr := call(s.handleDeletePlaybook, http.MethodDelete, "", fleet.ID); rr.Code != http.StatusForbidden {
		t.Fatalf("scoped delete of fleet playbook: %d want 403", rr.Code)
	}
	if _, ok := s.playbooks.Get(fleet.ID); !ok {
		t.Fatal("fleet playbook deleted")
	}
	if rr := call(s.handleDeletePlaybook, http.MethodDelete, "", "missing-id"); rr.Code != http.StatusNotFound {
		t.Fatalf("delete missing: %d want 404", rr.Code)
	}
	body := fmt.Sprintf(`{"id":%q,"name":"hijack","steps":[{"name":"x","command":"uname -a","target":"host:host-a","timeout_sec":30}]}`, fleet.ID)
	if rr := call(s.handleUpsertPlaybook, http.MethodPost, body, ""); rr.Code != http.StatusForbidden {
		t.Fatalf("scoped overwrite of fleet playbook: %d want 403 body=%s", rr.Code, rr.Body.String())
	}
	if got, _ := s.playbooks.Get(fleet.ID); got.Name != "fleet" {
		t.Fatalf("fleet playbook overwritten: %+v", got)
	}
	// In-scope playbook: delete allowed.
	mine, _ := s.playbooks.Upsert(Playbook{Name: "mine", Steps: []PlaybookStep{
		{Name: "s", Command: "uname -a", Target: "host:host-a", TimeoutSec: 30},
	}})
	if rr := call(s.handleDeletePlaybook, http.MethodDelete, "", mine.ID); rr.Code != http.StatusOK {
		t.Fatalf("delete own playbook: %d", rr.Code)
	}
}

// Cancelling a manual run must not release the scheduled-run guard.
func TestCancelManualRunKeepsScheduleGuard(t *testing.T) {
	s, tok := playbookExecScopedServer(t)
	pb, err := s.playbooks.Upsert(Playbook{Name: "p", Steps: []PlaybookStep{
		{Name: "s", Command: "uname -a", Target: "host:host-a", TimeoutSec: 30},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ha, _ := s.store.GetHost("host-a")
	s.playbooks.mu.Lock()
	s.playbooks.schedBusy[pb.ID] = true
	s.playbooks.mu.Unlock()
	manual := s.playbooks.StartExecution(pb, "op", []*Host{ha})
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.SetPathValue("id", strconv.FormatInt(manual.ID, 10))
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleCancelPlaybookExecution(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", rr.Code, rr.Body.String())
	}
	s.playbooks.mu.Lock()
	busy := s.playbooks.schedBusy[pb.ID]
	s.playbooks.mu.Unlock()
	if !busy {
		t.Fatal("cancelling a manual run cleared the scheduled-run guard")
	}
}

// ---------------------------------------------------------------------------
// Change records / freeze windows
// ---------------------------------------------------------------------------

func TestChangeUpsertCannotForgeWorkflowFields(t *testing.T) {
	s, tok := scopedChangeTestServer(t)
	post := func(body string) *httptest.ResponseRecorder {
		req := withScopedSession(httptest.NewRequest(http.MethodPost, "/api/v1/changes", strings.NewReader(body)), tok)
		rr := httptest.NewRecorder()
		s.handleUpsertChange(rr, req)
		return rr
	}
	if rr := post(`{"title":"forge","host_ids":["host-a"],"status":"approved"}`); rr.Code != http.StatusBadRequest {
		t.Fatalf("create as approved: %d want 400", rr.Code)
	}
	rr := post(`{"title":"ok","host_ids":["host-a"],"status":"draft","author":"bob","approver":"carol","approved_at":123,"executed_at":5}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("create draft: %d %s", rr.Code, rr.Body.String())
	}
	var rec ChangeRecord
	_ = json.Unmarshal(rr.Body.Bytes(), &rec)
	if rec.Author != "scoped" || rec.Approver != "" || rec.ApprovedAt != 0 || rec.ExecutedAt != 0 || rec.Status != ChangeDraft {
		t.Fatalf("workflow fields taken from client: %+v", rec)
	}
	// Status changes only via workflow actions.
	if rr := post(fmt.Sprintf(`{"id":%d,"title":"ok","status":"approved"}`, rec.ID)); rr.Code != http.StatusBadRequest {
		t.Fatalf("update to approved: %d want 400", rr.Code)
	}
	// A partial update without status keeps the stored status (no reset to draft).
	if _, err := s.changes.TransitionSoD(rec.ID, "submit", "scoped", false, false); err != nil {
		t.Fatal(err)
	}
	rr = post(fmt.Sprintf(`{"id":%d,"title":"renamed"}`, rec.ID))
	if rr.Code != http.StatusOK {
		t.Fatalf("partial update: %d %s", rr.Code, rr.Body.String())
	}
	got, _ := s.changes.Get(rec.ID)
	if got.Status != ChangePendingApproval || got.Title != "renamed" || got.Author != "scoped" {
		t.Fatalf("partial update changed workflow state: %+v", got)
	}
	// Author cannot be reassigned to sidestep author≠approver.
	_ = post(fmt.Sprintf(`{"id":%d,"title":"renamed","author":"someone-else"}`, rec.ID))
	if _, err := s.changes.TransitionSoD(rec.ID, "approve", "scoped", false, false); err == nil {
		t.Fatal("author self-approval must still be blocked")
	}
}

func TestFreezeWindowMatchesEffectiveCategory(t *testing.T) {
	s, _ := newTestServer(t)
	h := s.store.RegisterHost("h-cat", "db-01", "fp-cat")
	h.Category = "web" // agent-reported
	s.cfg.mu.Lock()
	if s.cfg.cfg.Categories == nil {
		s.cfg.cfg.Categories = map[string]string{}
	}
	s.cfg.cfg.Categories["h-cat"] = "db" // operator override
	now := time.Now().Unix()
	s.cfg.cfg.ChangeWindows = []ChangeWindow{{ID: "w", Name: "db-freeze", Freeze: true, Start: now - 60, End: now + 3600, Categories: []string{"db"}}}
	s.cfg.mu.Unlock()
	if _, ok := s.freezeWindowForHost("h-cat", now); !ok {
		t.Fatal("category freeze must match the effective (override) category")
	}
	if _, ok := s.activeFreezeForHosts([]string{"h-cat"}, now); !ok {
		t.Fatal("activeFreezeForHosts ignored category-scoped window")
	}
	pb := Playbook{Name: "p", Steps: []PlaybookStep{{Name: "s", Command: "uname -a", Target: "all"}}}
	h.LastSeen = now
	if pf := s.buildPlaybookPreflight(pb); !pf.FreezeActive {
		t.Fatal("preflight missed the category freeze")
	}
}

func TestWeeklyOvernightWindowOnlyCoversListedSlots(t *testing.T) {
	// Find a Monday in local time.
	d := time.Date(2026, 11, 2, 0, 0, 0, 0, time.Local)
	for d.Weekday() != time.Monday {
		d = d.AddDate(0, 0, 1)
	}
	at := func(dayOff, hh int) int64 {
		return time.Date(d.Year(), d.Month(), d.Day()+dayOff, hh, 0, 0, 0, time.Local).Unix()
	}
	w := ChangeWindow{Recur: "weekly", RecurStartHM: "22:00", RecurEndHM: "06:00", RecurWeekdays: []int{1}, Freeze: true}
	cases := []struct {
		name   string
		ts     int64
		active bool
	}{
		{"Mon 01:00 (Sunday's tail)", at(0, 1), false},
		{"Mon 23:00", at(0, 23), true},
		{"Tue 01:00 (Monday's tail)", at(1, 1), true},
		{"Tue 23:00", at(1, 23), false},
		{"Sun 23:00", at(-1, 23), false},
	}
	for _, c := range cases {
		if got := changeWindowActiveAt(w, c.ts); got != c.active {
			t.Errorf("%s: active=%v want %v", c.name, got, c.active)
		}
	}
	day := ChangeWindow{Recur: "weekly", RecurStartHM: "09:00", RecurEndHM: "18:00", RecurWeekdays: []int{1}}
	if !changeWindowActiveAt(day, at(0, 10)) || changeWindowActiveAt(day, at(1, 10)) {
		t.Fatal("same-day weekly window broken")
	}
}

func TestRelatedToHostsKeepsOpenChangesStartedEarlier(t *testing.T) {
	m := newChangeManager()
	now := time.Now().Unix()
	old := now - 30*86400
	open, _ := m.Upsert(ChangeRecord{Title: "open", HostIDs: []string{"h1"}, Status: ChangeApproved, StartedAt: old}, "a")
	_, _ = m.Upsert(ChangeRecord{Title: "stale draft", HostIDs: []string{"h1"}, Status: ChangeDraft, StartedAt: old}, "a")
	_, _ = m.Upsert(ChangeRecord{Title: "ended", HostIDs: []string{"h1"}, Status: ChangeCompleted, StartedAt: old, EndedAt: old + 60}, "a")
	rels := m.RelatedToHosts([]string{"h1"}, now-14*86400)
	if len(rels) != 1 || rels[0].ID != open.ID {
		t.Fatalf("related=%+v, want only the open approved change", rels)
	}
}

// ---------------------------------------------------------------------------
// On-call
// ---------------------------------------------------------------------------

func TestOnCallRotationAdvancesWithoutStartAt(t *testing.T) {
	sch := OnCallSchedule{ID: "s", Name: "s", Timezone: "UTC", Layers: []OnCallLayer{{
		Name: "primary", Rotation: "weekly", HandoffAt: "10:00", Members: []string{"alice", "bob"},
	}}}
	t0 := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	a, b := resolveOnCallUser(sch, t0), resolveOnCallUser(sch, t0.AddDate(0, 0, 7))
	if a == b {
		t.Fatalf("weekly rotation did not advance: %q both weeks", a)
	}
	sch.Layers[0].Rotation = "daily"
	before := resolveOnCallUser(sch, time.Date(2026, 3, 4, 9, 59, 0, 0, time.UTC))
	after := resolveOnCallUser(sch, time.Date(2026, 3, 4, 10, 1, 0, 0, time.UTC))
	if before == after {
		t.Fatalf("daily rotation did not change at handoff_at: %q", before)
	}
}

func TestOnCallScheduleSaveAnchorsRotation(t *testing.T) {
	cs := newTestConfigStore(t)
	saved, err := cs.UpsertOnCallSchedule(OnCallSchedule{Name: "s", Timezone: "UTC", Layers: []OnCallLayer{{
		Name: "primary", Rotation: "weekly", HandoffAt: "10:00", Members: []string{"alice", "bob"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	anchor := saved.Layers[0].StartAt
	if anchor <= 0 || anchor > time.Now().Unix() {
		t.Fatalf("start_at not anchored at the current shift: %d", anchor)
	}
	if got := resolveOnCallUser(saved, time.Now()); got != "alice" {
		t.Fatalf("first member should be on call right after creation, got %q", got)
	}
	// The UI re-saves layers without start_at: the anchor must be kept.
	saved.Layers = []OnCallLayer{{Name: "primary", Rotation: "weekly", HandoffAt: "10:00", Members: []string{"alice", "bob"}}}
	again, err := cs.UpsertOnCallSchedule(saved)
	if err != nil {
		t.Fatal(err)
	}
	if again.Layers[0].StartAt != anchor {
		t.Fatalf("anchor reset on re-save: %d != %d", again.Layers[0].StartAt, anchor)
	}
}

func TestEscalationTimingUsesEachStepsDelay(t *testing.T) {
	steps := []EscalationStep{
		{AfterSec: 0, Target: EscalationTarget{Users: []string{"A"}}},
		{AfterSec: 300, Target: EscalationTarget{Users: []string{"B"}}},
		{AfterSec: 600, Target: EscalationTarget{Users: []string{"C"}}},
	}
	m := newOnCallManager()
	before := time.Now().Unix()
	p := m.Start(Incident{ID: 1}, EscalationPolicy{ID: "p", Enabled: true, Steps: steps}, "", []string{"A"})
	if d := p.NextEscalateAt - before; d < 300 || d > 302 {
		t.Fatalf("step 1 should fire 300s after the page, got +%d", d)
	}
	now := int64(1_000_000)
	if got := escalationNextAt(steps, 1, now); got != now+600 {
		t.Fatalf("after step 1, step 2 fires after ITS 600s delay; got +%d", got-now)
	}
	if got := escalationNextAt(steps, 2, now); got != now+600 {
		t.Fatalf("after the last step, exhaustion waits the last step's delay; got +%d", got-now)
	}
	// A delayed step 0 must not shift step 1 onto step 0's delay.
	steps2 := []EscalationStep{{AfterSec: 120}, {AfterSec: 45}}
	if got := escalationNextAt(steps2, 0, now); got != now+45 {
		t.Fatalf("Start must use step 1's delay; got +%d", got-now)
	}
}

// ---------------------------------------------------------------------------
// Incident loop / remediation
// ---------------------------------------------------------------------------

func TestDiagnosisLowConfidenceParsesTheConfidenceLine(t *testing.T) {
	cases := []struct {
		text string
		low  bool
	}{
		{"根因：磁盘写满。\n置信度：高\n建议降低日志级别，低于阈值后恢复。", false},
		{"Root cause: slow disk below threshold, allow retry.\nConfidence: high", false},
		{"根因不明\n置信度：低（证据不足）", true},
		{"**置信度**：低", true},
		{"Confidence: Low", true},
		{"置信度：中", false},
		{"没有置信度行，但提到了低负载", false},
	}
	for _, c := range cases {
		if got := diagnosisLowConfidence(c.text); got != c.low {
			t.Errorf("%q: low=%v want %v", c.text, got, c.low)
		}
	}
}

func TestRemediationProposerCannotSelfApprove(t *testing.T) {
	m := newRemediationManager(nil)
	launched := 0
	m.getPlaybook = func(id string) (Playbook, bool) {
		return Playbook{ID: id, Name: "fix", Steps: []PlaybookStep{{Name: "n", Command: "echo ok"}}}, true
	}
	m.resolveHost = func(id string) *Host { return &Host{ID: id} }
	m.trigger = func(pb Playbook, host *Host, op string, onDone func(bool)) int64 { launched++; return 1 }
	pb := Playbook{ID: "pb", Name: "fix", Steps: []PlaybookStep{{Name: "n", Command: "echo ok"}}}
	run, err := m.ProposeManual(pb, "h1", "web", 7, "t", "alice")
	if err != nil {
		t.Fatal(err)
	}
	if run.ProposedBy != "alice" {
		t.Fatalf("proposer not recorded: %+v", run)
	}
	if err := m.Approve(run.ID, "ALICE"); err == nil || launched != 0 {
		t.Fatalf("self-approval must be refused (err=%v launched=%d)", err, launched)
	}
	if err := m.ApproveSoD(run.ID, "alice", true); err != nil || launched != 1 {
		t.Fatalf("admin break-glass approval failed: err=%v launched=%d", err, launched)
	}
	// Legacy rows only carry the proposer in Reason.
	legacy := RemediationRun{Reason: "proposed_by:bob"}
	if legacy.runProposer() != "bob" {
		t.Fatal("legacy proposer not parsed")
	}
}

// Pending-approval runs are persisted complete (playbook name included) and
// synchronously.
func TestRemediationRecordPersistsCompleteRow(t *testing.T) {
	m := newRemediationManager(nil)
	var rows []RemediationRun
	m.onPersist = func(r RemediationRun) { rows = append(rows, r) }
	m.getPlaybook = func(id string) (Playbook, bool) {
		return Playbook{ID: id, Name: "restart-nginx", Steps: []PlaybookStep{{Name: "n", Command: "echo"}}}, true
	}
	rule := RemediationRule{ID: "r1", Name: "cpu", Enabled: true, PlaybookID: "pb", RequireApproval: true}
	m.evaluateRule(rule, Alert{HostID: "h1", Hostname: "web", Type: "cpu"}, 0)
	if len(rows) == 0 {
		t.Fatal("pending run not persisted synchronously")
	}
	last := rows[len(rows)-1]
	if last.Status != "pending_approval" || last.PlaybookName != "restart-nginx" {
		t.Fatalf("persisted row incomplete: %+v", last)
	}
}

func TestRemediationImportKeepsNewestAndPendingRuns(t *testing.T) {
	m := newRemediationManager(nil)
	var list []RemediationRun
	for id := int64(1000); id >= 1; id-- {
		st := "success"
		switch id {
		case 5:
			st = "pending_approval"
		case 999:
			st = "running"
		}
		list = append(list, RemediationRun{ID: id, Status: st, RuleID: "r"})
	}
	corrected := m.Import(list)
	find := func(id int64) (RemediationRun, bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if r := m.findRun(id); r != nil {
			return *r, true
		}
		return RemediationRun{}, false
	}
	if _, ok := find(1000); !ok {
		t.Fatal("newest run dropped on import")
	}
	if _, ok := find(5); !ok {
		t.Fatal("old pending approval dropped on import")
	}
	if _, ok := find(6); ok {
		t.Fatal("old finished run kept instead of newer ones")
	}
	if r, _ := find(999); r.Status != "failed" {
		t.Fatalf("orphan running run = %q, want failed", r.Status)
	}
	if len(corrected) != 1 || corrected[0].ID != 999 {
		t.Fatalf("corrected=%+v", corrected)
	}
	// A burst of new skipped runs must not evict the pending approval.
	m.mu.Lock()
	for i := 0; i < remediationRunCap+10; i++ {
		m.recordLocked(RemediationRule{ID: "r"}, Alert{HostID: "h"}, 0, "skipped_cooldown", "", "")
	}
	m.mu.Unlock()
	if _, ok := find(5); !ok {
		t.Fatal("pending approval evicted by skipped runs")
	}
	if m.nextID < 1000 {
		t.Fatalf("nextID=%d below imported max", m.nextID)
	}
}

func TestRemediationHourlyIsPrunedWithoutCap(t *testing.T) {
	m := newRemediationManager(nil)
	now := time.Now().Unix()
	m.hourly["r"] = []int64{now - 7200, now - 4000}
	m.mu.Lock()
	m.noteHourlyLocked("r", now)
	m.mu.Unlock()
	if got := m.hourly["r"]; len(got) != 1 || got[0] != now {
		t.Fatalf("hourly not pruned: %v", got)
	}
	m.ImportGuards(nil, map[string][]int64{"x": {now - 9000}, "y": {now - 10}})
	if _, ok := m.hourly["x"]; ok {
		t.Fatal("stale imported timestamps not pruned")
	}
	if len(m.hourly["y"]) != 1 {
		t.Fatal("recent imported timestamps dropped")
	}
}

// An alert on a host the playbook does not target never runs the playbook.
func TestRemediationSkipsHostOutsidePlaybookTargets(t *testing.T) {
	s, _ := newTestServer(t)
	s.store.RegisterHost("host-a", "alpha", "fp-rem-a")
	s.store.RegisterHost("host-b", "beta", "fp-rem-b")
	pb, err := s.playbooks.Upsert(Playbook{Name: "only-a", Steps: []PlaybookStep{
		{Name: "s", Command: "uname -a", Target: "host:host-a", TimeoutSec: 30},
	}})
	if err != nil {
		t.Fatal(err)
	}
	rule := RemediationRule{ID: "r-scope", Name: "any-cpu", Enabled: true, PlaybookID: pb.ID, MatchTypes: []string{"cpu"}}
	before := len(s.playbooks.ExecutionHistory())
	s.remediation.evaluateRule(rule, Alert{HostID: "host-b", Hostname: "beta", Type: "cpu", Level: "critical"}, 0)
	if n := len(s.playbooks.ExecutionHistory()); n != before {
		t.Fatalf("playbook executed on a host it does not target (%d executions)", n-before)
	}
	runs := s.remediation.Runs()
	if len(runs) == 0 || runs[0].Status != "skipped_scope" {
		t.Fatalf("expected skipped_scope run, got %+v", runs)
	}
}

func TestRemediationRuleWriteRequiresPlaybookScope(t *testing.T) {
	s, tok := playbookExecScopedServer(t)
	fleet, _ := s.playbooks.Upsert(Playbook{Name: "fleet", Steps: []PlaybookStep{{Name: "s", Command: "uname -a", Target: "all", TimeoutSec: 30}}})
	mine, _ := s.playbooks.Upsert(Playbook{Name: "mine", Steps: []PlaybookStep{{Name: "s", Command: "uname -a", Target: "host:host-a", TimeoutSec: 30}}})
	post := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/remediation/rules", strings.NewReader(body))
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
		rr := httptest.NewRecorder()
		s.handleUpsertRemediationRule(rr, req)
		return rr.Code
	}
	if code := post(fmt.Sprintf(`{"name":"r","enabled":true,"playbook_id":%q}`, fleet.ID)); code != http.StatusForbidden {
		t.Fatalf("rule on fleet-wide playbook: %d want 403", code)
	}
	if code := post(fmt.Sprintf(`{"name":"r","enabled":true,"playbook_id":%q}`, mine.ID)); code != http.StatusOK {
		t.Fatalf("rule on in-scope playbook: %d want 200", code)
	}
}

// ---------------------------------------------------------------------------
// Inspect persistence
// ---------------------------------------------------------------------------

func TestInspectPersistIsCoalesced(t *testing.T) {
	m := newHostInspectManager()
	m.persistEvery = 20 * time.Millisecond
	var calls atomic.Int32
	var last atomic.Value
	m.setPersist(func(b []*hostInspectBatch) {
		calls.Add(1)
		if len(b) > 0 {
			last.Store(b[0].Status + "/" + strconv.Itoa(b[0].DoneCount))
		}
	})
	b := &hostInspectBatch{ID: "b1", Status: "running", Items: make([]hostInspectItem, 50)}
	m.add(b)
	for i := 0; i < 50; i++ {
		m.updateItem("b1", i, hostInspectItem{HostID: fmt.Sprint(i), Status: "ok", Report: json.RawMessage(`{"x":1}`)}, true)
	}
	m.finish("b1")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if v, _ := last.Load().(string); v == "done/50" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v, _ := last.Load().(string); v != "done/50" {
		t.Fatalf("final persisted state = %q, want done/50", v)
	}
	if n := calls.Load(); n > 5 {
		t.Fatalf("persist called %d times for 52 mutations; writes are not coalesced", n)
	}
	// List view carries no report bodies but flags them.
	list := m.listCompact()
	if len(list) != 1 || list[0].Items[0].Report != nil || !list[0].Items[0].HasReport {
		t.Fatalf("listCompact = %+v", list[0].Items[0])
	}
}

// ---------------------------------------------------------------------------
// Tickets / case export / ops actions
// ---------------------------------------------------------------------------

func TestTicketSLABreachesAreHostScoped(t *testing.T) {
	s, tok := scopedChangeTestServer(t)
	inc := s.incidents.CreateManual("foreign", "warning", "host-b", "beta", "admin")
	past := time.Now().Unix() - 3600
	tk, err := s.tickets.Create(Ticket{Title: "foreign-ticket", Priority: "p1", IncidentID: inc.ID, DueAt: past}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if len(s.ticketSLABreaches()) == 0 {
		t.Fatal("setup: expected a breach")
	}
	req := withScopedSession(httptest.NewRequest(http.MethodGet, "/api/v1/tickets/sla/breaches", nil), tok)
	rr := httptest.NewRecorder()
	s.handleTicketSLABreaches(rr, req)
	if strings.Contains(rr.Body.String(), "foreign-ticket") || strings.Contains(rr.Body.String(), fmt.Sprintf(`"ticket_id":%d`, tk.ID)) {
		t.Fatalf("scoped user sees foreign ticket breach: %s", rr.Body.String())
	}
}

func TestSLAWatcherLogsEachBreachOnce(t *testing.T) {
	s, _ := scopedChangeTestServer(t)
	_, _ = s.tickets.Create(Ticket{Title: "late", Priority: "p1", DueAt: time.Now().Unix() - 60}, "admin")
	count := func() int {
		n := 0
		for _, e := range s.store.RecentActivity() {
			if e.Actor == "sla-watcher" {
				n++
			}
		}
		return n
	}
	notified := map[string]int64{}
	now := time.Now().Unix()
	s.slaWatcherTick(notified, now)
	s.slaWatcherTick(notified, now+300)
	s.slaWatcherTick(notified, now+600)
	if n := count(); n != 1 {
		t.Fatalf("breach logged %d times over 3 ticks, want 1", n)
	}
	s.slaWatcherTick(notified, now+int64(slaBreachRemindEvery/time.Second)+1)
	if n := count(); n != 2 {
		t.Fatalf("daily reminder not logged: %d", n)
	}
}

func TestCaseExportFiltersForeignChanges(t *testing.T) {
	s, tok := scopedChangeTestServer(t)
	inc := s.incidents.CreateManual("platform", "warning", "", "", "admin")
	_, err := s.changes.Upsert(ChangeRecord{Title: "foreign-change", HostIDs: []string{"host-b"}, LinkedIncidentIDs: []int64{inc.ID}, Status: ChangeApproved}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	req := withScopedSession(httptest.NewRequest(http.MethodGet, "/x", nil), tok)
	req.SetPathValue("id", strconv.FormatInt(inc.ID, 10))
	rr := httptest.NewRecorder()
	s.handleIncidentCaseExport(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("export: %d %s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "foreign-change") {
		t.Fatal("case export leaked a change bound to an out-of-scope host")
	}
}

func TestOpsHostPlaybookStepsBoundToActionHost(t *testing.T) {
	plan := &OpsActionPlan{Actions: []OpsAction{{
		Type:   "host_playbook",
		Target: map[string]any{"host_id": "h1"},
		Params: map[string]any{"steps": []any{
			map[string]any{"name": "a", "command": "uname -a", "target": "all"},
			map[string]any{"name": "b", "command": "df -h"},
		}},
	}}}
	norm, _, err := ValidateOpsActionPlan(plan)
	if err != nil {
		t.Fatal(err)
	}
	steps, _ := norm.Actions[0].Params["steps"].([]map[string]any)
	if len(steps) != 2 {
		t.Fatalf("steps=%v", norm.Actions[0].Params["steps"])
	}
	for _, st := range steps {
		if st["target"] != "host:h1" {
			t.Fatalf("step target=%v, want host:h1", st["target"])
		}
	}
	bad := &OpsActionPlan{Actions: []OpsAction{{
		Type: "host_playbook", Target: map[string]any{"host_id": "h1,all"},
		Params: map[string]any{"steps": []any{map[string]any{"command": "uname -a"}}},
	}}}
	if _, _, err := ValidateOpsActionPlan(bad); err == nil {
		t.Fatal("host_id with a comma must be rejected")
	}
}

func TestOpsSQLDDLOnProdFilesChangeRequest(t *testing.T) {
	s, _ := newTestServer(t)
	c, err := s.cfg.UpsertMySQLConnection(MySQLConnection{Name: "prod-db", Host: "127.0.0.1", Env: "prod", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	parent := httptest.NewRequest(http.MethodPost, "/api/v1/ops/actions/apply", nil)
	res := s.executeOpsAction(parent, OpsAction{
		Type:   "sql_ddl",
		Target: map[string]any{"connection_id": c.ID},
		Params: map[string]any{"sql": "CREATE INDEX idx_a ON t (a)", "reason": "ai"},
	}, true)
	if !res.OK || res.Mode != "change_request" {
		t.Fatalf("prod DDL should file a change request: %+v", res)
	}
	if n := len(s.sqlChanges.List(time.Now())); n != 1 {
		t.Fatalf("change requests=%d want 1", n)
	}
}

func TestInvokeOpsHandlerKeepsClientAddress(t *testing.T) {
	s := &Server{}
	parent := httptest.NewRequest(http.MethodPost, "/api/v1/ops/actions/apply", nil)
	parent.RemoteAddr = "10.1.2.3:4567"
	var seen string
	res := s.invokeOpsHandler("t", parent, http.MethodPost, "/x", []byte("{}"), nil, func(w http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	if !res.OK || seen != "10.1.2.3:4567" {
		t.Fatalf("sub-request RemoteAddr=%q res=%+v", seen, res)
	}
}
