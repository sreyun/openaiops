package main

import (
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// TestResolveAlertResolvesEveryOpenRecordForKey: a key that was firing at
// shutdown is reloaded as record A; after restart the notifier re-fires it as
// record B. Recovery used to resolve only B, leaving A "firing" forever.
func TestResolveAlertResolvesEveryOpenRecordForKey(t *testing.T) {
	s := NewStore()
	s.ImportAlertHistory([]AlertRecord{
		{ID: 1, Key: "h1/cpu/", HostID: "h1", Type: "cpu", FiredAt: 100, Status: "firing"},
	})
	s.AddAlertRecord(AlertRecord{Key: "h1/cpu/", HostID: "h1", Type: "cpu", FiredAt: 200})
	s.ResolveAlert("h1/cpu/", 300)
	if open := s.AlertHistory(0, true); len(open) != 0 {
		t.Fatalf("every open record of the key must be resolved, still open: %+v", open)
	}
}

// TestResolveAlertRecordUpdatesAllOpenRows: the PG side must match the memory
// side — every unresolved row of the key, not just the newest one.
func TestResolveAlertRecordUpdatesAllOpenRows(t *testing.T) {
	var seen string
	matcher := sqlmock.QueryMatcherFunc(func(expected, actual string) error {
		seen = actual
		return sqlmock.QueryMatcherRegexp.Match(expected, actual)
	})
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := &pgStore{db: db}
	mock.ExpectExec(`UPDATE alert_history`).WithArgs(int64(500), "h1/cpu/").
		WillReturnResult(sqlmock.NewResult(0, 2))
	p.resolveAlertRecord("h1/cpu/", 500)
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(seen, "LIMIT") {
		t.Fatalf("resolve must update every open row of the key, got LIMIT in:\n%s", seen)
	}
}

// TestResolveAlertPersistsWhenRecordRotatedOut: when the in-memory record has
// already rotated out of the 500-entry ring the PG row still needs resolving.
func TestResolveAlertPersistsWhenRecordRotatedOut(t *testing.T) {
	p, mock := mockPgStore(t)
	s := NewStore()
	s.pg = p
	mock.ExpectExec(`UPDATE alert_history`).WithArgs(int64(900), "h9/disk//").
		WillReturnResult(sqlmock.NewResult(0, 1))
	s.ResolveAlert("h9/disk//", 900)
	if !p.drainAlertOps(2 * time.Second) {
		t.Fatal("drain timed out")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("PG resolve must be issued even when memory has no record: %v", err)
	}
}

// TestAddAlertRecordDoesNotBlockOnSlowPG: alert evaluation runs AddAlertRecord
// inline for every transition; a slow/partitioned PG must not stall it, while
// insert-before-resolve order is still preserved.
func TestAddAlertRecordDoesNotBlockOnSlowPG(t *testing.T) {
	p, mock := mockPgStore(t)
	s := NewStore()
	s.pg = p
	mock.ExpectExec(`INSERT INTO alert_history`).WillDelayFor(1500 * time.Millisecond).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec(`UPDATE alert_history`).WillReturnResult(sqlmock.NewResult(0, 1))

	start := time.Now()
	s.AddAlertRecord(AlertRecord{Key: "h1/mem/", HostID: "h1", Type: "mem"})
	s.ResolveAlert("h1/mem/", time.Now().Unix())
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Fatalf("alert record persistence blocked the caller for %v", el)
	}
	if !p.drainAlertOps(5 * time.Second) {
		t.Fatal("drain timed out")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("insert must precede resolve: %v", err)
	}
}

// TestResolveStaleAlertsAfterStartup: notifier records still marked firing whose
// key is not active after the post-start reconcile were resolved during the
// downtime and must not stay "active" forever. Fire-only records (CI/CD,
// playbook approvals) are not notifier keys and are left alone.
func TestResolveStaleAlertsAfterStartup(t *testing.T) {
	s := NewStore()
	s.ImportAlertHistory([]AlertRecord{
		{ID: 1, Key: "h1/cpu/", HostID: "h1", Type: "cpu", FiredAt: 100, Status: "firing"},
		{ID: 2, Key: "h2/disk//", HostID: "h2", Type: "disk", Scope: "/", FiredAt: 100, Status: "firing"},
		{ID: 3, Key: "cicd/c1/r1", Type: "cicd_failed", Scope: "proj", FiredAt: 100, Status: "firing"},
	})
	keys := s.ResolveStaleAlerts(func(k string) bool { return k == "h2/disk//" }, 500)
	if len(keys) != 1 || keys[0] != "h1/cpu/" {
		t.Fatalf("only the inactive notifier key should be resolved, got %v", keys)
	}
	open := map[string]bool{}
	for _, r := range s.AlertHistory(0, true) {
		open[r.Key] = true
	}
	if open["h1/cpu/"] || !open["h2/disk//"] || !open["cicd/c1/r1"] {
		t.Fatalf("unexpected open set after stale resolve: %v", open)
	}
}

// TestNotifierResolvesStaleHistoryOnceAfterStartup wires the store sweep into
// the notifier: once the confirm window and start-up grace have passed, history
// records for keys that are neither active nor pending are resolved, once.
func TestNotifierResolvesStaleHistoryOnceAfterStartup(t *testing.T) {
	was := startupStaleAlertGrace
	startupStaleAlertGrace = 0
	t.Cleanup(func() { startupStaleAlertGrace = was })

	st := NewStore()
	st.ImportAlertHistory([]AlertRecord{
		{ID: 1, Key: "gone/cpu/", HostID: "gone", Type: "cpu", FiredAt: 100, Status: "firing"},
		{ID: 2, Key: "still/cpu/", HostID: "still", Type: "cpu", FiredAt: 100, Status: "firing"},
	})
	n := &Notifier{store: st, active: map[string]Alert{}, pending: map[string]int{}, missing: map[string]int{}, since: map[string]int64{}, recordIDs: map[string]int64{}}
	cur := map[string]Alert{"still/cpu/": {HostID: "still", Type: "cpu"}}
	for i := 0; i < alertConfirmTicks-1; i++ {
		n.reconcile(cur)
		n.maybeResolveStaleHistory(cur)
		if len(st.AlertHistory(0, true)) != 2 {
			t.Fatal("must not sweep before the confirm window has passed")
		}
	}
	n.reconcile(cur)
	n.maybeResolveStaleHistory(cur)
	open := st.AlertHistory(0, true)
	if len(open) != 1 || open[0].Key != "still/cpu/" {
		t.Fatalf("stale record must be resolved, active one kept: %+v", open)
	}
}
