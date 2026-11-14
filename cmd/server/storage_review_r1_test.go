package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aiops-monitor/shared"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// TestSearchStatsHonoursSinceForLevelsAndHosts: the level chips and Top-5 hosts
// sit right above the result list, so they must use the same `since` window the
// list uses. Only the 1h/6h/24h time distribution may look further back.
func TestSearchStatsHonoursSinceForLevelsAndHosts(t *testing.T) {
	ls := newLogStore()
	now := time.Now().Unix()
	// 3 lines inside the last hour on host "fresh"…
	ls.ingest("h-fresh", "fresh", []shared.LogLine{
		{Ts: now - 60, Level: "error", Message: "a"},
		{Ts: now - 120, Level: "error", Message: "b"},
		{Ts: now - 180, Level: "warn", Message: "c"},
	})
	// …and 5 older lines (2h–20h ago) on host "stale".
	var old []shared.LogLine
	for i := 0; i < 5; i++ {
		old = append(old, shared.LogLine{Ts: now - int64(2+i*4)*3600, Level: "error", Message: "old"})
	}
	ls.ingest("h-stale", "stale", old)

	since := now - 3600
	_, total := ls.searchPage("", "", "", since, 1, 50, nil)
	if total != 3 {
		t.Fatalf("list total=%d want 3", total)
	}
	stats := ls.searchStats("", "", "", since, nil)
	if stats.ByLevel["error"] != 2 || stats.ByLevel["warn"] != 1 {
		t.Fatalf("ByLevel must only count lines inside since, got %+v", stats.ByLevel)
	}
	for _, h := range stats.TopHosts {
		if h.Hostname == "stale" {
			t.Fatalf("TopHosts must not include hosts whose lines are all older than since: %+v", stats.TopHosts)
		}
	}
	// The time distribution keeps its 24h view.
	if got := stats.TimeDistribution["1h"] + stats.TimeDistribution["6h"] + stats.TimeDistribution["24h"]; got != 8 {
		t.Fatalf("time distribution should still cover 24h (8 lines), got %+v", stats.TimeDistribution)
	}
}

// TestDurableHistoryProbeSkipsLongOfflineHost: a decommissioned host that was
// never deleted has no samples in the probe window; probing it raised a false
// "VictoriaMetrics history missing" critical on every restart.
func TestDurableHistoryProbeSkipsLongOfflineHost(t *testing.T) {
	s := &Server{store: NewStore()}
	boot := time.Now().Unix()
	day := int64(86400)
	s.store.hosts["dead"] = &Host{ID: "dead", Hostname: "dead", FirstSeen: boot - 400*day, LastSeen: boot - 30*day}
	if got := s.durableHistoryProbeHost(boot); got != nil {
		t.Fatalf("a host offline for 30 days must not be probed, got %s", got.ID)
	}
	s.store.hosts["live"] = &Host{ID: "live", Hostname: "live", FirstSeen: boot - 10*day, LastSeen: boot + 60}
	got := s.durableHistoryProbeHost(boot)
	if got == nil || got.ID != "live" {
		t.Fatalf("want the host that was reporting through the window, got %+v", got)
	}
}

func backupCfgTestServer(t *testing.T) *Server {
	t.Helper()
	return &Server{cfg: newTestConfigStore(t), store: NewStore()}
}

// TestGetBackupCfgReturnsVMAndRecordingsFlags: the settings page reads
// include_vm / vm_days / include_recordings back from GET and posts them on
// every save. Omitting them turned both DR halves off on any unrelated save.
func TestGetBackupCfgReturnsVMAndRecordingsFlags(t *testing.T) {
	s := backupCfgTestServer(t)
	if err := s.cfg.SetBackupCfg(BackupConfig{Enabled: true, IncludeVM: true, VMDays: 30, IncludeRecordings: true}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleGetBackupCfg(rec, httptest.NewRequest(http.MethodGet, "/api/v1/admin/backup-config", nil))
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["include_vm"] != true || got["include_recordings"] != true {
		t.Fatalf("GET must echo include_vm/include_recordings, got %v", got)
	}
	if v, _ := got["vm_days"].(float64); v != 30 {
		t.Fatalf("GET must echo vm_days=30, got %v", got["vm_days"])
	}
}

// TestSetBackupCfgResponseMasksRemoteCredentials: GET masks the S3 keys; the
// save response must not hand them back in plaintext.
func TestSetBackupCfgResponseMasksRemoteCredentials(t *testing.T) {
	s := backupCfgTestServer(t)
	body := `{"enabled":true,"daily_at":"03:15","remote":{"enabled":true,"endpoint":"https://s3.example.com","bucket":"b","access_key":"AKIAEXAMPLEKEY123","secret_key":"super-secret-value-xyz"}}`
	rec := httptest.NewRecorder()
	s.handleSetBackupCfg(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/backup-config", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "super-secret-value-xyz") || strings.Contains(rec.Body.String(), "AKIAEXAMPLEKEY123") {
		t.Fatalf("save response leaked remote credentials: %s", rec.Body.String())
	}
	// The stored values are untouched.
	if b := s.cfg.BackupCfg(); b.Remote.SecretKey != "super-secret-value-xyz" || b.Remote.AccessKey != "AKIAEXAMPLEKEY123" {
		t.Fatalf("stored credentials changed: %+v", b.Remote)
	}
}

// TestSetBackupCfgValidatesDailyAt: the scheduler compares "15:04" output by
// exact string equality, so "2:30" or "02:30:00" silently disabled backups.
func TestSetBackupCfgValidatesDailyAt(t *testing.T) {
	post := func(s *Server, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.handleSetBackupCfg(rec, httptest.NewRequest(http.MethodPost, "/api/v1/admin/backup-config", bytes.NewBufferString(body)))
		return rec
	}
	s := backupCfgTestServer(t)
	if rec := post(s, `{"enabled":true,"daily_at":"2:30"}`); rec.Code != http.StatusOK {
		t.Fatalf("H:MM should be accepted, status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := s.cfg.BackupCfg().DailyAt; got != "02:30" {
		t.Fatalf("daily_at must be normalised to HH:MM, got %q", got)
	}
	for _, bad := range []string{"02:30:00", "230", "25:00", "ab:cd", "12:60"} {
		if rec := post(s, `{"enabled":true,"daily_at":"`+bad+`"}`); rec.Code != http.StatusBadRequest {
			t.Fatalf("daily_at %q must be rejected, status=%d", bad, rec.Code)
		}
	}
	if got := s.cfg.BackupCfg().DailyAt; got != "02:30" {
		t.Fatalf("rejected input must not overwrite the stored value, got %q", got)
	}
	if rec := post(s, `{"enabled":true,"daily_at":"","retain_count":100000}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("absurd retain_count must be rejected, status=%d", rec.Code)
	}
	if rec := post(s, `{"enabled":true,"vm_days":100000}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("absurd vm_days must be rejected, status=%d", rec.Code)
	}
	if rec := post(s, `{"enabled":true,"daily_at":""}`); rec.Code != http.StatusOK {
		t.Fatalf("blank daily_at falls back to the default, status=%d", rec.Code)
	}
	if got := s.cfg.BackupCfg().DailyAt; got != "02:30" {
		t.Fatalf("blank daily_at should default to 02:30, got %q", got)
	}
}

// TestInsertFlowRecordsNullsInvalidIPs: IPv6 templates the agent cannot decode
// produce records with empty IPs; an empty string is not a valid INET, and one bad row used
// to fail the whole multi-row INSERT.
func TestInsertFlowRecordsNullsInvalidIPs(t *testing.T) {
	p, mock := mockPgStore(t)
	ts := time.Unix(1_700_000_000, 0)
	mock.ExpectExec(`INSERT INTO flow_records`).
		WithArgs("h1", "netflow", nil, "10.0.0.2", 1, 2, 6, 10, 1, ts, ts,
			"h1", "netflow", "2001:db8::1", nil, 3, 4, 17, 20, 2, ts, ts).
		WillReturnResult(sqlmock.NewResult(0, 2))
	p.insertFlowRecords("h1", "netflow", []shared.FlowRecord{
		{SrcIP: "", DstIP: "10.0.0.2", SrcPort: 1, DstPort: 2, Protocol: 6, Bytes: 10, Packets: 1, FirstSeen: ts.Unix(), LastSeen: ts.Unix()},
		{SrcIP: "2001:db8::1", DstIP: "not-an-ip", SrcPort: 3, DstPort: 4, Protocol: 17, Bytes: 20, Packets: 2, FirstSeen: ts.Unix(), LastSeen: ts.Unix()},
	})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("invalid IPs must be written as NULL: %v", err)
	}
}

// TestInsertFlowRecordsContinuesAfterFailedChunk: a failing 500-row chunk must
// not silently abandon every later chunk of the same job, and the loss counts.
func TestInsertFlowRecordsContinuesAfterFailedChunk(t *testing.T) {
	p, mock := mockPgStore(t)
	flows := make([]shared.FlowRecord, 1200)
	for i := range flows {
		flows[i] = shared.FlowRecord{SrcIP: "10.0.0.1", DstIP: "10.0.0.2", FirstSeen: 1, LastSeen: 1}
	}
	mock.ExpectExec(`INSERT INTO flow_records`).WillReturnError(errors.New("boom"))
	mock.ExpectExec(`INSERT INTO flow_records`).WillReturnResult(sqlmock.NewResult(0, 500))
	mock.ExpectExec(`INSERT INTO flow_records`).WillReturnResult(sqlmock.NewResult(0, 200))
	p.insertFlowRecords("h1", "netflow", flows)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("later chunks must still be written: %v", err)
	}
	if got := p.flowDrop.Load(); got != 1 {
		t.Fatalf("failed chunk must be counted as a dropped batch, flowDrop=%d", got)
	}
}
