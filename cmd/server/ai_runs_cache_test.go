package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// r1-5: runs are served from the 7-day hot cache first, so the cache must hold the
// complete run. A stripped copy lost MetaJSON (A/B feedback never reached its
// experiment) and made run details read ok=false with an empty model.
func TestLookupAIRunFromHotCacheKeepsFullRun(t *testing.T) {
	s := &Server{assistStore: newAssistStore()}
	s.persistAIRun(AIRun{
		ID: "run_full", Kind: "assist", Task: "generic", Actor: "alice", Model: "m-x",
		Input: "q", Answer: "a", OK: true, LatencyMs: 42, IncidentID: 7, MemHits: 2,
		VerifyJSON: json.RawMessage(`{"ok":true}`),
		MetaJSON:   agentMetaJSON(AgentLoopMeta{ExperimentID: "exp-1", Variant: "treatment"}),
	})
	run, ok := s.lookupAIRun("run_full")
	if !ok {
		t.Fatal("run not found in hot cache")
	}
	if !run.OK || run.Model != "m-x" || run.LatencyMs != 42 || run.IncidentID != 7 || run.MemHits != 2 || len(run.VerifyJSON) == 0 {
		t.Fatalf("hot-cache run is stripped: %+v", run)
	}
	var meta AgentLoopMeta
	if err := json.Unmarshal(run.MetaJSON, &meta); err != nil || meta.ExperimentID != "exp-1" || meta.Variant != "treatment" {
		t.Fatalf("A/B attribution lost: meta=%s err=%v", run.MetaJSON, err)
	}
	if run.ContentHash == "" {
		t.Fatal("content hash must be set for feedback source binding")
	}

	s.assistStore.setRunFeedback("run_full", "helpful")
	if run, _ = s.lookupAIRun("run_full"); run.Feedback != "helpful" {
		t.Fatalf("feedback not mirrored onto cached run: %+v", run)
	}
}

func scopedRunsTestServer(t *testing.T) (*Server, sqlmock.Sqlmock, string) {
	t.Helper()
	cfg, err := NewConfigStore(filepath.Join(t.TempDir(), "cfg.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	p, mock := mockPgStore(t)
	s := &Server{cfg: cfg, auth: NewAuth(cfg), pg: p}
	salt := genToken()[:16]
	cfg.cfg.Users = append(cfg.cfg.Users, AccountConfig{
		Username: "alice", Role: RoleOperator, Salt: salt, Hash: hashPassword("Passw0rd!", salt),
	})
	return s, mock, s.auth.issueSession("alice")
}

var aiRunListColumns = []string{
	"id", "kind", "task", "actor", "model", "input", "answer", "content_hash", "verify_json", "meta_json", "ok",
	"latency_ms", "memory_hits", "skill_hits", "feedback", "incident_id", "datasource_id", "created_at", "updated_at",
}

// r1-9: the per-actor restriction for non-admins must be part of the SQL. It used
// to run after LIMIT, so once others produced `limit` newer runs, a user's own
// history vanished from the panel.
func TestListAIRunsPushesActorFilterIntoSQL(t *testing.T) {
	s, mock, tok := scopedRunsTestServer(t)
	mock.ExpectQuery(`FROM ai_runs WHERE \(COALESCE\(actor,''\)='' OR LOWER\(actor\)=LOWER\(\$1\)\) ORDER BY created_at DESC LIMIT \$2`).
		WithArgs("alice", 30).
		WillReturnRows(sqlmock.NewRows(aiRunListColumns).
			AddRow("run_own", "assist", "generic", "alice", "m", "q", "a", "h", []byte("null"), []byte("null"), true,
				10, 0, 0, "", 0, "", 100, 100))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/ai/runs?limit=30", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tok})
	rr := httptest.NewRecorder()
	s.handleListAIRuns(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "run_own") {
		t.Fatalf("own run missing: %d %s", rr.Code, rr.Body.String())
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("actor predicate not pushed into SQL: %v", err)
	}
}

func TestAIRunsListFilterCombinations(t *testing.T) {
	tail, args := aiRunsListFilter("assist", "bob", 20)
	if !strings.Contains(tail, "kind=$1 AND (COALESCE(actor,'')='' OR LOWER(actor)=LOWER($2))") || !strings.HasSuffix(tail, "LIMIT $3") {
		t.Fatalf("unexpected tail %q", tail)
	}
	if len(args) != 3 || args[0] != "assist" || args[1] != "bob" || args[2] != 20 {
		t.Fatalf("unexpected args %v", args)
	}
	tail, args = aiRunsListFilter("", "", 50)
	if strings.Contains(tail, "WHERE") || len(args) != 1 {
		t.Fatalf("admin listing must stay unfiltered: %q %v", tail, args)
	}
}
