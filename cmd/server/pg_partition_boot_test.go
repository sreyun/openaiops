package main

import (
	"context"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// TestReconcileAuditMirrorsOnceSkipsWhenGuarded: once the unique guard indexes
// exist, the full GROUP BY over every audit row must not run again on boot —
// with never-pruned audit tables it eventually exceeded statement_timeout and
// made the server unable to start.
func TestReconcileAuditMirrorsOnceSkipsWhenGuarded(t *testing.T) {
	p, mock := mockPgStore(t)
	mock.ExpectQuery(`to_regclass\('audit_log_content_hash_uq'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(true))
	if err := p.reconcileAuditMirrorsOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("guarded database must skip the reconcile entirely: %v", err)
	}
}

// TestReconcileAuditMirrorsOnceLiftsStatementTimeout: when the reconcile does
// run (first upgrade), it runs without the pooled 60s statement_timeout.
func TestReconcileAuditMirrorsOnceLiftsStatementTimeout(t *testing.T) {
	p, mock := mockPgStore(t)
	mock.ExpectQuery(`to_regclass\('audit_log_content_hash_uq'\)`).
		WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(false))
	mock.ExpectBegin()
	mock.ExpectExec(`SET LOCAL statement_timeout = 0`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`(?s)SELECT content_hash.*HAVING COUNT`).WillReturnRows(sqlmock.NewRows([]string{"content_hash"}))
	mock.ExpectQuery(`(?s)SELECT chain_seq.*HAVING COUNT`).WillReturnRows(sqlmock.NewRows([]string{"chain_seq"}))
	mock.ExpectExec(`(?s)DELETE FROM audit_log_p`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`(?s)INSERT INTO audit_log\s*\(`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`(?s)INSERT INTO audit_log_p\s*\(`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`(?s)setval.*audit_log.*MAX\(id\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`(?s)setval.*audit_log_p.*MAX\(id\)`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`(?s)SELECT.*COUNT\(\*\).*audit_log`).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c"}).AddRow(int64(0), int64(0), int64(0)))
	mock.ExpectExec(`CREATE UNIQUE INDEX IF NOT EXISTS audit_log_content_hash_uq`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(`CREATE UNIQUE INDEX IF NOT EXISTS audit_log_p_content_hash_ts_uq`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	if err := p.reconcileAuditMirrorsOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// TestBackfillPartitionTwinsSkipsWhenMarkerPresent: the twin backfill runs once
// per database; afterwards boot does not rescan events / ai_call_events.
func TestBackfillPartitionTwinsSkipsWhenMarkerPresent(t *testing.T) {
	p, mock := mockPgStore(t)
	mock.ExpectBegin()
	mock.ExpectExec(`SET LOCAL statement_timeout = 0`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT EXISTS\(SELECT 1 FROM kv_state WHERE k = \$1\)`).
		WithArgs(partitionTwinsBackfillMarker).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectCommit()
	if err := p.backfillPartitionTwins(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("marker present: no scans expected: %v", err)
	}
}
