package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aiops-monitor/shared"
)

// reviewScopeFixture: two live hosts (host-a "alpha", host-b "beta") and the
// managers the scope / command-policy regressions below need.
func reviewScopeFixture(t *testing.T) *Server {
	t.Helper()
	dir := t.TempDir()
	cfg, err := NewConfigStore(filepath.Join(dir, "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore()
	s := &Server{
		cfg: cfg, store: store, auth: NewAuth(cfg), hv: newHypervStore(),
		playbooks: newPlaybookManager(cfg), changes: newChangeManager(),
		incidents: newIncidentManager(), hostSec: newHostSecurityManager(filepath.Join(dir, "hs")),
	}
	for _, h := range []struct{ id, name, fp string }{
		{"host-a", "alpha", "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{"host-b", "beta", "fp-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
	} {
		_ = store.RegisterHost(h.id, h.name, h.fp)
		_, _ = store.UpsertAuthenticated(shared.Report{
			HostID: h.id, Hostname: h.name, Fingerprint: h.fp,
			Metrics: shared.Metrics{CPUPercent: 1},
		}, h.fp)
	}
	return s
}

// reviewAddUser adds an account and returns a session token for it.
func reviewAddUser(t *testing.T, s *Server, u AccountConfig) string {
	t.Helper()
	salt := genToken()[:16]
	u.Salt, u.Hash = salt, hashPassword("Passw0rd!", salt)
	if u.DisplayName == "" {
		u.DisplayName = u.Username
	}
	s.cfg.mu.Lock()
	s.cfg.cfg.Users = append(s.cfg.cfg.Users, u)
	s.cfg.mu.Unlock()
	return s.auth.issueSession(u.Username)
}

func reviewReq(tok, method, target, body string) *http.Request {
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	}
	return req
}

func reviewSetHostCategory(s *Server, hostID, cat string) {
	s.store.mu.Lock()
	if h := s.store.hosts[hostID]; h != nil {
		h.Category = cat
	}
	s.store.mu.Unlock()
}

// --- r1-1: folder PATCH / PUT must not pull foreign hosts into a scoped user's tree ---

func TestFolderMutateRespectsFolderScope(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{
		{ID: "f1", Name: "F1", Children: []HostFolderNode{{ID: "f1-a", Name: "A"}, {ID: "f1-b", Name: "B"}}},
		{ID: "f2", Name: "F2"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.assignHostFolder("host-a", "f1"); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.assignHostFolder("host-b", "f2"); err != nil {
		t.Fatal(err)
	}
	u := AccountConfig{Username: "fscoped", Role: RoleOperator, AllowedFolderIDs: []string{"f1"}}
	tok := reviewAddUser(t, s, u)
	scoped, _ := s.cfg.UserByName("fscoped")
	if s.userCanAccessHost(scoped, "host-b") {
		t.Fatal("precondition: host-b must start out of scope")
	}

	patch := func(tok, id, body string) int {
		rr := httptest.NewRecorder()
		req := reviewReq(tok, http.MethodPatch, "/api/v1/host-folders/"+id, body)
		req.SetPathValue("id", id)
		s.handlePatchHostFolder(rr, req)
		return rr.Code
	}
	if code := patch(tok, "f2", `{"parent_id":"f1"}`); code != http.StatusForbidden {
		t.Fatalf("move foreign folder under own scope: want 403 got %d", code)
	}
	if code := patch(tok, "f2", `{"name":"mine"}`); code != http.StatusForbidden {
		t.Fatalf("rename foreign folder: want 403 got %d", code)
	}
	if code := patch(tok, "f1-a", `{"parent_id":""}`); code != http.StatusForbidden {
		t.Fatalf("move own folder to root: want 403 got %d", code)
	}
	rr := httptest.NewRecorder()
	s.handlePutHostFolders(rr, reviewReq(tok, http.MethodPut, "/api/v1/host-folders",
		`{"folders":[{"id":"f1","name":"F1","children":[{"id":"f2","name":"F2"},{"id":"f1-a","name":"A"},{"id":"f1-b","name":"B"}]}]}`))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("PUT re-parenting tree: want 403 got %d body=%s", rr.Code, rr.Body.String())
	}
	if s.userCanAccessHost(scoped, "host-b") {
		t.Fatal("host-b leaked into the scoped user's folder tree")
	}

	// Reorganising inside the own subtree keeps working.
	if code := patch(tok, "f1-b", `{"name":"B2","parent_id":"f1-a"}`); code != http.StatusOK {
		t.Fatalf("rename+move inside own subtree: want 200 got %d", code)
	}
	folders, _ := s.cfg.hostFoldersSnapshot()
	if n := findFolderNode(folders, "f1-a"); n == nil || len(n.Children) != 1 || n.Children[0].Name != "B2" {
		t.Fatalf("own subtree not updated: %+v", folders)
	}

	// Host-id scoped accounts cannot restructure folders at all.
	htok := reviewAddUser(t, s, AccountConfig{Username: "hscoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a"}})
	if code := patch(htok, "f1", `{"name":"x"}`); code != http.StatusForbidden {
		t.Fatalf("host-id scoped rename: want 403 got %d", code)
	}
}

func TestPatchHostFolderIsAtomic(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{{ID: "p", Name: "P", Children: []HostFolderNode{{ID: "c", Name: "C"}}}}); err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "adm", Role: RoleAdmin})
	rr := httptest.NewRecorder()
	req := reviewReq(tok, http.MethodPatch, "/api/v1/host-folders/p", `{"name":"Renamed","parent_id":"c"}`)
	req.SetPathValue("id", "p")
	s.handlePatchHostFolder(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("move into own subtree: want 400 got %d", rr.Code)
	}
	folders, _ := s.cfg.hostFoldersSnapshot()
	if n := findFolderNode(folders, "p"); n == nil || n.Name != "P" {
		t.Fatalf("failed PATCH still renamed the folder: %+v", folders)
	}
}

// --- r1-2 / r1-3: read-only diagnostic gate ---

func TestDiagCommandQuoteAndSensitiveBypasses(t *testing.T) {
	blocked := []string{
		// quotes inside a word are removed by the shell
		`sort --"output"=/etc/hosts /etc/hostname`,
		`journalctl --vacuum"-time=1s"`,
		`date 01010000""20`,
		`kubectl get sec""rets -o yaml`,
		`sort "-o" /etc/hosts /etc/hostname`,
		// "--" consumed as an option value
		`sort --random-source -- -o /etc/hosts /etc/hostname`,
		`sort --files0-from=/tmp/x`,
		// relative paths resolve in the agent install dir
		`cat config.yaml`,
		`cat ./config.yaml`,
		`head -n 5 config.yml`,
		`cat agent_state.json`,
		`date --file=config.yaml`,
		`date -fconfig.yaml`,
		// recursive grep / raw devices / kernel memory
		`grep -r root /etc`,
		`grep -rn root /etc`,
		`grep root -R /etc`,
		`grep --recursive root /etc`,
		`grep -d recurse root /etc`,
		`grep --directories=recurse root /etc`,
		`grep -a root: /dev/sda1`,
		`cat /dev/nvme0n1p1`,
		`cat /dev/mapper/vg0-root`,
		`cat /proc/kcore`,
		`tail -c +4096 /proc/1/mem`,
		`cat /proc/self/cwd/config.yaml`,
		`grep -a root: /proc/self/root/dev/sda1`,
		`cat /dev/shm/../sda1`,
		// Windows cmd.exe forms
		`sort /o C:/Windows/win.ini C:/x.txt`,
		`date 01-01-2020`,
	}
	for _, c := range blocked {
		if ok, _ := diagCommandAllowed(c); ok {
			t.Errorf("diagCommandAllowed(%q) = true, want blocked", c)
		}
	}
	allowed := []string{
		`ps -eo pid,%cpu,%mem --sort=-%cpu`,
		`date +%F`,
		`date -d "2 days ago" +%F`,
		`date -u`,
		`date /t`,
		`grep -i "error timeout" /var/log/syslog`,
		`grep -c fail /var/log/auth.log`,
		`journalctl -u nginx --since "1 hour ago"`,
		`sort -k2 -t " " /proc/loadavg`,
		`kubectl get pods -A`,
		`df -h`,
		`df /dev/sda1`,
		`ls -l /dev/disk/by-uuid`,
		`cat /dev/null`,
		`cat /proc/meminfo`,
		`tail -n 100 /var/log/nginx/error.log | grep -i upstream | sort | uniq -c`,
		`cat /etc/nginx/config.json`,
	}
	for _, c := range allowed {
		if ok, reason := diagCommandAllowed(c); !ok {
			t.Errorf("diagCommandAllowed(%q) blocked: %s", c, reason)
		}
	}
	if ok, _ := diagCommandAllowedOnHost(`sort /%ComSpec:~7,1% C:/x C:/y`, "windows"); ok {
		t.Error("cmd.exe %VAR:~n,m% substring expansion must be blocked on Windows hosts")
	}
	if ok, reason := diagCommandAllowedOnHost(`ps -eo pid,%cpu`, "linux"); !ok {
		t.Errorf("POSIX %% format blocked on Linux: %s", reason)
	}
}

// --- r1-7: playbook command policy separators / exec trampolines / mode case ---

func TestPlaybookCommandPolicySeparators(t *testing.T) {
	strict := CmdPolicyConfig{Mode: "strict"}
	for _, c := range []string{
		"echo hi && sh /tmp/x",
		"echo hi & sh /tmp/x",
		"systemctl status nginx\npython3 -c 'import os'",
		`awk 'BEGIN{system("id")}'`,
		`sed 's/x/id/e' /etc/hosts`,
	} {
		if ok, _, _ := evaluatePlaybookCommand(c, strict); ok {
			t.Errorf("strict accepted %q", c)
		}
	}
	if ok, _, _ := evaluatePlaybookCommand("echo hi; id", CmdPolicyConfig{Mode: "Strict"}); ok {
		t.Error(`Mode "Strict" must still apply the metacharacter check`)
	}
	if ok, force, reason := evaluatePlaybookCommand("systemctl restart nginx && systemctl status nginx", strict); !ok || force {
		t.Errorf("allowlisted && chain: ok=%v force=%v reason=%s", ok, force, reason)
	}
	if ok, force, _ := evaluatePlaybookCommand(`sed -i 's/a/b/' /etc/app.conf`, strict); !ok || !force {
		t.Errorf("sed -i must pass but force approval: ok=%v force=%v", ok, force)
	}
	advisory := CmdPolicyConfig{Mode: "advisory"}
	if ok, force, _ := evaluatePlaybookCommand("echo hi && sh /tmp/x", advisory); !ok || !force {
		t.Errorf("advisory && miss: want ok+force, got ok=%v force=%v", ok, force)
	}
	if got := normalizeCmdPolicyMode(" ADVISORY "); got != "advisory" {
		t.Errorf("normalizeCmdPolicyMode advisory = %q", got)
	}
	if got := normalizeCmdPolicyMode("bogus"); got != "strict" {
		t.Errorf("unknown mode must fail closed, got %q", got)
	}
}

// --- r1-4: topology RCA summary / refs / multi-host changes for scoped users ---

func TestTopologyRCAFilterRecomputesSummary(t *testing.T) {
	s := reviewScopeFixture(t)
	s.cfg.mu.Lock()
	s.cfg.cfg.Categories = map[string]string{"host-a": "web", "host-b": "web"}
	s.cfg.mu.Unlock()
	if _, err := s.cfg.UpsertTopologyEdge(TopologyEdge{From: "host:host-a", To: "host:host-b", Kind: "depends_on", Note: "foreign-note"}); err != nil {
		t.Fatal(err)
	}
	s.incidents.CreateManual("foreign-incident-title", "critical", "host-b", "beta", "admin")
	now := time.Now().Unix()
	if _, err := s.changes.Upsert(ChangeRecord{Title: "both-hosts-change", HostIDs: []string{"host-a", "host-b"}, StartedAt: now}, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.changes.Upsert(ChangeRecord{Title: "own-change", HostIDs: []string{"host-a"}, StartedAt: now}, "admin"); err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a"}})

	rr := httptest.NewRecorder()
	s.handleTopologyRCA(rr, reviewReq(tok, http.MethodGet, "/api/v1/topology/rca?host_id=host-a", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("rca: %d %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, leak := range []string{"beta", "foreign-incident-title", "host:host-b", "foreign-note", "both-hosts-change"} {
		if strings.Contains(body, leak) {
			t.Errorf("scoped RCA leaks %q: %s", leak, body)
		}
	}
	var rca TopologyRCA
	if err := json.Unmarshal(rr.Body.Bytes(), &rca); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range rca.RecentChanges {
		if c.Component == "own-change" {
			found = true
		}
	}
	if !found {
		t.Errorf("in-scope change dropped: %+v", rca.RecentChanges)
	}

	// The incident timeline entry written from the unfiltered RCA is re-rendered.
	inc := s.incidents.CreateManual("own", "warning", "host-a", "alpha", "admin")
	s.incidents.AddEvent(inc.ID, "topology_rca", "system", "拓扑 RCA · alpha\n关联主机 1 台：beta(upstream)")
	got, _ := s.incidents.Get(inc.ID)
	scopedInc := s.scopeIncidentForViewer(reviewReq(tok, http.MethodGet, "/", ""), got)
	for _, ev := range scopedInc.Timeline {
		if ev.Kind == "topology_rca" && strings.Contains(ev.Text, "beta") {
			t.Errorf("timeline topology_rca still names a foreign host: %q", ev.Text)
		}
	}
	if live, _ := s.incidents.Get(inc.ID); !strings.Contains(live.Timeline[len(live.Timeline)-1].Text, "beta") {
		t.Error("redaction must not mutate the stored incident timeline")
	}
}

// --- r1-5 / r1-15: change windows ---

func TestChangeWindowUpsertChecksStoredWindow(t *testing.T) {
	s := reviewScopeFixture(t)
	global, err := s.cfg.UpsertChangeWindow(ChangeWindow{Name: "global-freeze", Freeze: true, Start: 1, End: 9999999999})
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := s.cfg.UpsertChangeWindow(ChangeWindow{Name: "b-freeze", Freeze: true, HostIDs: []string{"host-b"}, Start: 1, End: 9999999999})
	if err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a"}})

	rr := httptest.NewRecorder()
	s.handleUpsertChangeWindow(rr, reviewReq(tok, http.MethodPost, "/api/v1/changes/windows",
		fmt.Sprintf(`{"id":%q,"name":"mine","freeze":true,"host_ids":["host-a"],"start":1,"end":9999999999}`, global.ID)))
	if rr.Code != http.StatusForbidden {
		t.Fatalf("overwrite global window: want 403 got %d body=%s", rr.Code, rr.Body.String())
	}
	for _, w := range s.cfg.ChangeWindows() {
		if w.ID == global.ID && (w.Name != "global-freeze" || len(w.HostIDs) != 0) {
			t.Fatalf("global window was rewritten: %+v", w)
		}
	}

	rr = httptest.NewRecorder()
	s.handleListChangeWindows(rr, reviewReq(tok, http.MethodGet, "/api/v1/changes/windows", ""))
	var list []ChangeWindow
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	sawGlobal := false
	for _, w := range list {
		if w.ID == foreign.ID {
			t.Errorf("foreign-only window listed for scoped user: %+v", w)
		}
		if w.ID == global.ID {
			sawGlobal = true
		}
	}
	if !sawGlobal {
		t.Error("global window must stay visible (read-only) to scoped users")
	}

	// r1-15: an operator without any host scope keeps managing category/global windows.
	otok := reviewAddUser(t, s, AccountConfig{Username: "op", Role: RoleOperator})
	for _, body := range []string{
		`{"name":"cat-freeze","freeze":true,"categories":["db"],"start":1,"end":9999999999}`,
		`{"name":"op-global","freeze":true,"start":1,"end":9999999999}`,
	} {
		rr = httptest.NewRecorder()
		s.handleUpsertChangeWindow(rr, reviewReq(otok, http.MethodPost, "/api/v1/changes/windows", body))
		if rr.Code != http.StatusOK {
			t.Fatalf("unscoped operator window %s: want 200 got %d body=%s", body, rr.Code, rr.Body.String())
		}
	}
}

// --- r1-6: tag scope follows the effective category ---

func TestTagScopeUsesEffectiveCategory(t *testing.T) {
	s := reviewScopeFixture(t)
	reviewSetHostCategory(s, "host-b", "DB") // agent self-reports DB
	s.cfg.mu.Lock()
	s.cfg.cfg.Categories = map[string]string{"host-b": "Web", "host-a": "DB"}
	s.cfg.mu.Unlock()
	u := AccountConfig{Username: "tag", Role: RoleOperator, AllowedTags: []string{"db"}}
	if s.userCanAccessHost(u, "host-b") {
		t.Error("agent-reported category must not override the admin-set category")
	}
	if !s.userCanAccessHost(u, "host-a") {
		t.Error("host filed under DB by the admin must be in the DB tag scope")
	}
}

// --- r1-8: dynamic playbook selectors ---

func TestPlaybookDynamicSelectorsRejectedForScopedUsers(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{{ID: "empty", Name: "Empty"}, {ID: "mine", Name: "Mine"}}); err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a"}})
	ftok := reviewAddUser(t, s, AccountConfig{Username: "fscoped", Role: RoleOperator, AllowedFolderIDs: []string{"mine"}})
	ttok := reviewAddUser(t, s, AccountConfig{Username: "tag", Role: RoleOperator, AllowedTags: []string{"DB"}})
	post := func(tok, target string) int {
		rr := httptest.NewRecorder()
		body := fmt.Sprintf(`{"name":"pb-%d","steps":[{"name":"facts","module":"gather_facts","target":%q,"timeout_sec":60}],"schedule":{"enabled":true,"kind":"interval","interval_min":15}}`, time.Now().UnixNano(), target)
		s.handleUpsertPlaybook(rr, reviewReq(tok, http.MethodPost, "/api/v1/playbooks", body))
		return rr.Code
	}
	for _, target := range []string{"category:unused", "system:windows", "folder:empty"} {
		if code := post(tok, target); code != http.StatusForbidden {
			t.Errorf("host-id scoped target %q: want 403 got %d", target, code)
		}
	}
	if code := post(ftok, "folder:empty"); code != http.StatusForbidden {
		t.Errorf("folder outside scope: want 403 got %d", code)
	}
	if code := post(ftok, "folder:mine"); code != http.StatusOK {
		t.Errorf("own folder target: want 200 got %d", code)
	}
	if code := post(ttok, "category:DB"); code != http.StatusOK {
		t.Errorf("own tag category target: want 200 got %d", code)
	}
	if code := post(tok, "host:host-a"); code != http.StatusOK {
		t.Errorf("own host target: want 200 got %d", code)
	}
}

// --- r1-9: hoisted predicate gives the same answers ---

func TestFilterAlertRecordsFolderScope(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{{ID: "f1", Name: "F1", Children: []HostFolderNode{{ID: "f1c", Name: "C"}}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.assignHostFolder("host-a", "f1c"); err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "fscoped", Role: RoleViewer, AllowedFolderIDs: []string{"f1"}})
	recs := []AlertRecord{{HostID: "host-a"}, {HostID: "host-b"}, {HostID: ""}, {HostID: "ghost"}}
	got := s.filterAlertRecordsForUser(reviewReq(tok, http.MethodGet, "/", ""), recs)
	if len(got) != 2 || got[0].HostID != "host-a" || got[1].HostID != "" {
		t.Fatalf("filtered = %+v", got)
	}
}

// --- r1-10 / r1-18: host security scans ---

func TestHostSecurityScanCancelAndListRespectScope(t *testing.T) {
	s := reviewScopeFixture(t)
	now := time.Now().Unix()
	s.hostSec.mu.Lock()
	s.hostSec.scans = append(s.hostSec.scans, &HostScanResult{ID: "hs-own", HostID: "host-a", Status: "completed", StartedAt: now - 100})
	for i := 0; i < 60; i++ {
		s.hostSec.scans = append([]*HostScanResult{{ID: fmt.Sprintf("hs-b-%d", i), HostID: "host-b", Status: "completed", StartedAt: now}}, s.hostSec.scans...)
	}
	s.hostSec.scans = append([]*HostScanResult{{ID: "hs-foreign-run", HostID: "host-b", Status: "running", StartedAt: now}}, s.hostSec.scans...)
	s.hostSec.mu.Unlock()
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a"}})

	rr := httptest.NewRecorder()
	req := reviewReq(tok, http.MethodPost, "/api/v1/security/host/scans/hs-foreign-run/cancel", "")
	req.SetPathValue("id", "hs-foreign-run")
	s.handleHostSecurityScanCancel(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("cancel foreign scan: want 403 got %d", rr.Code)
	}
	if sc := s.hostSec.get("hs-foreign-run"); sc == nil || sc.Status != "running" {
		t.Fatalf("foreign scan was cancelled: %+v", sc)
	}

	rr = httptest.NewRecorder()
	s.handleHostSecurityScans(rr, reviewReq(tok, http.MethodGet, "/api/v1/security/host/scans?limit=50", ""))
	var out struct {
		Scans []*HostScanResult `json:"scans"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Scans) != 1 || out.Scans[0].ID != "hs-own" {
		t.Fatalf("scoped list should return the own scan despite 61 newer foreign scans, got %d", len(out.Scans))
	}
}

// --- r1-11: OSV querybatch stubs are hydrated; CVSS vectors are scored ---

func TestCVSSBaseScore(t *testing.T) {
	cases := map[string]float64{
		"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H": 9.8,
		"CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:C/C:H/I:H/A:H": 9.9,
		"CVSS:3.0/AV:L/AC:L/PR:L/UI:N/S:U/C:H/I:N/A:N": 5.5,
		"CVSS:3.1/AV:N/AC:H/PR:N/UI:R/S:U/C:L/I:N/A:N": 3.1,
		"AV:N/AC:L/Au:N/C:P/I:P/A:P":                   7.5,
		"AV:N/AC:M/Au:N/C:N/I:P/A:N":                   4.3,
	}
	for vec, want := range cases {
		got, ok := cvssBaseScore(vec)
		if !ok || math.Abs(got-want) > 0.001 {
			t.Errorf("cvssBaseScore(%s) = %v,%v want %v", vec, got, ok, want)
		}
	}
	if _, ok := cvssBaseScore("not a vector"); ok {
		t.Error("garbage must not score")
	}
}

func TestQueryOSVBatchHydratesStubs(t *testing.T) {
	var batches, maxQueries, fetches int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/querybatch"):
			atomic.AddInt32(&batches, 1)
			var req osvBatchReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			if n := int32(len(req.Queries)); n > atomic.LoadInt32(&maxQueries) {
				atomic.StoreInt32(&maxQueries, n)
			}
			results := make([]map[string]any, len(req.Queries))
			for i, q := range req.Queries {
				results[i] = map[string]any{}
				if q.Package != nil && q.Package.Name == "openssl" {
					if q.PageToken == "" {
						results[i] = map[string]any{
							"vulns":           []any{map[string]any{"id": "OSV-HYD-1", "modified": "2026-01-01T00:00:00Z"}},
							"next_page_token": "p2",
						}
					} else {
						results[i] = map[string]any{"vulns": []any{map[string]any{"id": "UBUNTU-CVE-2026-0002", "modified": "x"}}}
					}
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/vulns/OSV-HYD-1"):
			atomic.AddInt32(&fetches, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "OSV-HYD-1", "modified": "2026-01-01T00:00:00Z", "summary": "heap overflow in openssl",
				"aliases":  []string{"GHSA-xxxx", "CVE-2026-0001"},
				"severity": []any{map[string]any{"type": "CVSS_V3", "score": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/vulns/UBUNTU-CVE-2026-0002"):
			atomic.AddInt32(&fetches, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "UBUNTU-CVE-2026-0002", "details": "Something low.\nMore text.",
				"severity": []any{map[string]any{"type": "Ubuntu", "score": "low"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pkgs := make([]hsAgentPkg, 0, 1201)
	pkgs = append(pkgs, hsAgentPkg{Name: "openssl", Version: "3.0.1", Ecosystem: "Ubuntu"})
	for i := 0; i < 1200; i++ {
		pkgs = append(pkgs, hsAgentPkg{Name: fmt.Sprintf("pkg%d", i), Version: "1.0", Ecosystem: "Ubuntu"})
	}
	fs, err := queryOSVBatch(context.Background(), srv.URL+"/v1/querybatch", pkgs, "ubuntu", "dpkg")
	if err != nil {
		t.Fatal(err)
	}
	if maxQueries > hostSecOSVBatchSize || batches < 2 {
		t.Fatalf("packages must be chunked (max %d per request): batches=%d max=%d", hostSecOSVBatchSize, batches, maxQueries)
	}
	byCVE := map[string]HostFinding{}
	for _, f := range fs {
		byCVE[f.CVE] = f
	}
	crit, ok := byCVE["CVE-2026-0001"]
	if !ok || crit.Level != "crit" || crit.Title != "heap overflow in openssl" {
		t.Fatalf("hydrated finding wrong: %+v (all=%+v)", crit, fs)
	}
	low, ok := byCVE["CVE-2026-0002"]
	if !ok || low.Level != "low" || low.Title != "Something low." {
		t.Fatalf("second page / Ubuntu severity wrong: %+v", low)
	}
	// Second scan: served from cache, no new detail fetches.
	before := atomic.LoadInt32(&fetches)
	if _, err := queryOSVBatch(context.Background(), srv.URL+"/v1/querybatch", pkgs[:1], "ubuntu", "dpkg"); err != nil {
		t.Fatal(err)
	}
	if after := atomic.LoadInt32(&fetches); after != before {
		t.Errorf("vuln details refetched despite cache: %d → %d", before, after)
	}
}

// --- r1-12: effective scan timeout and per-scan reaping ---

func TestHostSecurityScanTimeoutFollowsFIMBudget(t *testing.T) {
	c := HostSecurityConfig{TimeoutSec: 180, FIMBudgetSec: 600}
	if got := c.scanTimeoutSec(); got < 600+hostSecModuleMarginSec {
		t.Fatalf("scanTimeoutSec = %d, want >= FIM budget + margin", got)
	}
	if got := (HostSecurityConfig{TimeoutSec: 180, FIMBudgetSec: 600, DisableFIM: true}).scanTimeoutSec(); got != 180 {
		t.Fatalf("FIM disabled: scanTimeoutSec = %d, want 180", got)
	}
	m := newHostSecurityManager(t.TempDir())
	now := time.Now().Unix()
	m.scans = []*HostScanResult{
		{ID: "long", HostID: "h1", Status: "running", StartedAt: now - 300, TimeoutSec: 900},
		{ID: "legacy", HostID: "h2", Status: "running", StartedAt: now - 300},
	}
	if n := m.reapStuck(0); n != 1 {
		t.Fatalf("reaped %d, want only the legacy scan", n)
	}
	if m.scans[0].Status != "running" {
		t.Fatal("scan within its own 900s budget was reaped by the default 180s rule")
	}
}

// --- r1-13: GET /host-folders scoped view ---

func TestGetHostFoldersScopedView(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{{ID: "fa", Name: "A"}, {ID: "fb", Name: "B"}}); err != nil {
		t.Fatal(err)
	}
	_ = s.cfg.assignHostFolder("host-a", "fa")
	_ = s.cfg.assignHostFolder("host-b", "fb")
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleViewer, AllowedHostIDs: []string{"host-a"}})
	rr := httptest.NewRecorder()
	s.handleGetHostFolders(rr, reviewReq(tok, http.MethodGet, "/api/v1/host-folders", ""))
	var out struct {
		Assign map[string]string          `json:"assign"`
		Counts map[string]folderCountView `json:"counts"`
		Fold   []HostFolderNode           `json:"folders"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, leak := out.Assign["host-b"]; leak || out.Assign["host-a"] != "fa" {
		t.Fatalf("assign = %v", out.Assign)
	}
	if out.Counts["fb"].Total != 0 || out.Counts["fa"].Total != 1 {
		t.Fatalf("counts = %+v", out.Counts)
	}
	if len(out.Fold) != 2 {
		t.Fatalf("tree shape must stay unchanged, got %+v", out.Fold)
	}
}

// --- r1-14 / r1-16: folder migration fast path and ungrouped sentinel ---

func TestHostFoldersSettleWithUncategorizedHosts(t *testing.T) {
	s := reviewScopeFixture(t)
	hosts := s.store.ListHosts()
	s.cfg.ensureHostFoldersMigrated(hosts)
	s.cfg.ensureHostFoldersMigrated(hosts)
	if !s.cfg.hostFoldersSettled(hosts) {
		t.Fatal("hosts without any category must not keep the migration off the fast path")
	}
	reviewSetHostCategory(s, "host-b", "DB")
	if s.cfg.hostFoldersSettled(s.store.ListHosts()) {
		t.Fatal("a host that newly reports a category must still be migrated")
	}
}

func TestSetHostFoldersTreeKeepsUngroupedSentinel(t *testing.T) {
	s := reviewScopeFixture(t)
	tree := []HostFolderNode{{ID: "fa", Name: "A"}}
	if err := s.cfg.setHostFoldersTree(tree); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.assignHostFolder("host-a", HostFolderUngroupedID); err != nil {
		t.Fatal(err)
	}
	if err := s.cfg.setHostFoldersTree(tree); err != nil {
		t.Fatal(err)
	}
	_, assign := s.cfg.hostFoldersSnapshot()
	if assign["host-a"] != HostFolderUngroupedID {
		t.Fatalf("explicit ungrouped sentinel dropped: %v", assign)
	}
	if ov, ok := s.cfg.CategoryOverride("host-a"); !ok || ov != "" {
		t.Fatalf("empty category override dropped: %q %v", ov, ok)
	}
}

// --- r1-17: ISO week key ---

func TestHostSecWeeklyScheduleUsesISOWeek(t *testing.T) {
	feb := time.Date(2026, 2, 13, 3, 0, 0, 0, time.UTC)
	mar := time.Date(2026, 3, 13, 3, 0, 0, 0, time.UTC)
	if isoWeekKey(feb) == isoWeekKey(mar) {
		t.Fatalf("different weeks share a key: %s", isoWeekKey(feb))
	}
	m := newHostSecurityManager(t.TempDir())
	sc := &PlaybookSchedule{Enabled: true, Kind: "weekly", Weekday: int(time.Friday), At: "03:00"}
	if !hostSecScheduleDue(sc, m, feb) {
		t.Fatal("first weekly run expected")
	}
	if hostSecScheduleDue(sc, m, feb) {
		t.Fatal("same week must not fire twice")
	}
	if !hostSecScheduleDue(sc, m, mar) {
		t.Fatal("Friday 13 March is a different week and must fire")
	}
	for k := range m.lastRun {
		if strings.HasSuffix(k, isoWeekKey(feb)) {
			t.Errorf("stale weekly key %q not pruned", k)
		}
	}
}

// --- r1-19: duplicate cleanup only deletes what the scoped list showed ---

func TestCleanupDuplicatesOnlyDeletesListedGroups(t *testing.T) {
	s := reviewScopeFixture(t)
	now := time.Now().Unix()
	s.store.mu.Lock()
	s.store.hosts["host-a-old"] = &Host{ID: "host-a-old", Hostname: "alpha", Fingerprint: "fp-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", LastSeen: now - 86400}
	s.store.mu.Unlock()
	// Only the stale twin is in scope; its current identity host-a is not, so the
	// group is hidden from the scoped list and must not be cleaned either.
	tok := reviewAddUser(t, s, AccountConfig{Username: "scoped", Role: RoleOperator, AllowedHostIDs: []string{"host-a-old"}})
	rr := httptest.NewRecorder()
	s.handleHostDuplicates(rr, reviewReq(tok, http.MethodGet, "/api/v1/hosts/duplicates", ""))
	if strings.Contains(rr.Body.String(), "host-a-old") {
		t.Fatalf("precondition: group should be hidden, got %s", rr.Body.String())
	}
	rr = httptest.NewRecorder()
	s.handleCleanupDuplicates(rr, reviewReq(tok, http.MethodPost, "/api/v1/hosts/duplicates/cleanup", ""))
	if rr.Code != http.StatusOK {
		t.Fatalf("cleanup: %d", rr.Code)
	}
	if _, ok := s.store.GetHost("host-a-old"); !ok {
		t.Fatal("cleanup deleted a record the scoped user was never shown")
	}
}

// --- r1-20: single-host folder endpoint ---

func TestSetHostFolderRejectsUnknownHost(t *testing.T) {
	s := reviewScopeFixture(t)
	if err := s.cfg.setHostFoldersTree([]HostFolderNode{{ID: "fa", Name: "A"}}); err != nil {
		t.Fatal(err)
	}
	tok := reviewAddUser(t, s, AccountConfig{Username: "adm", Role: RoleAdmin})
	rr := httptest.NewRecorder()
	req := reviewReq(tok, http.MethodPost, "/api/v1/hosts/ghost/folder", `{"folder_id":"fa"}`)
	req.SetPathValue("id", "ghost")
	s.handleSetHostFolder(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("unknown host: want 404 got %d", rr.Code)
	}
	if _, ok := s.cfg.CategoryOverride("ghost"); ok {
		t.Fatal("orphan category entry written for an unknown host")
	}
	rr = httptest.NewRecorder()
	req = reviewReq(tok, http.MethodPost, "/api/v1/hosts/host-a/folder", `{"folder_id":"@@@"}`)
	req.SetPathValue("id", "host-a")
	s.handleSetHostFolder(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("garbage folder id must not silently ungroup: got %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	req = reviewReq(tok, http.MethodPost, "/api/v1/hosts/host-a/folder", `{"folder_id":"fa"}`)
	req.SetPathValue("id", "host-a")
	s.handleSetHostFolder(rr, req)
	if rr.Code != http.StatusOK || s.cfg.hostFolderOf("host-a") != "fa" {
		t.Fatalf("valid assign: %d folder=%s", rr.Code, s.cfg.hostFolderOf("host-a"))
	}
}
