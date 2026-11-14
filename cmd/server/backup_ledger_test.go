package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func ledgerTestServer(t *testing.T, dir string) (*Server, sqlmock.Sqlmock) {
	t.Helper()
	t.Setenv("AIOPS_BACKUP_DIR", dir)
	srv := testBackupServer(t)
	p, mock := mockPgStore(t)
	srv.pg = p
	return srv, mock
}

func writeAged(t *testing.T, dir, name string, ageMin int) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("dump:"+name), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Add(-time.Duration(ageMin) * time.Minute)
	if err := os.Chtimes(p, ts, ts); err != nil {
		t.Fatal(err)
	}
	return p
}

var ledgerCols = []string{"id", "created_at", "size_bytes", "sha256", "operator", "path", "note"}

// TestListBackupsMergesLedgerAndDirectory: after an online restore the ledger
// is back at the dump's contents; backups taken later must still be listed
// (and restorable/downloadable) from the directory, and ledger rows whose file
// is gone must not be offered.
func TestListBackupsMergesLedgerAndDirectory(t *testing.T) {
	dir := t.TempDir()
	srv, mock := ledgerTestServer(t, dir)
	known := writeAged(t, dir, "aiops-pg-20260101-000000-000001.dump", 60)
	writeAged(t, dir, "aiops-pg-20260102-000000-000002.dump", 30)
	writeAged(t, dir, "aiops-vm-20260102-000000-000003.native.gz", 20)
	mock.ExpectQuery(`SELECT id, created_at, size_bytes, sha256, operator, path, note FROM backup_meta`).
		WillReturnRows(sqlmock.NewRows(ledgerCols).
			AddRow("aiops-pg-20260101-000000-000001.dump", time.Now().Add(-time.Hour).Unix(), 10, "abc", "admin", known, "manual").
			AddRow("aiops-pg-gone.dump", time.Now().Unix(), 10, "def", "admin", filepath.Join(dir, "aiops-pg-gone.dump"), ""))

	list, err := srv.listBackups()
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]BackupMeta{}
	for _, m := range list {
		ids[m.ID] = m
	}
	if len(list) != 3 {
		t.Fatalf("want 3 restorable artifacts (1 ledger + 2 directory-only), got %d: %v", len(list), ids)
	}
	if _, ok := ids["aiops-pg-gone.dump"]; ok {
		t.Fatal("ledger row whose file is gone must not be listed")
	}
	if ids["aiops-pg-20260101-000000-000001.dump"].SHA256 != "abc" {
		t.Fatal("ledger metadata (sha256/operator) must win over the bare directory entry")
	}
	for i := 1; i < len(list); i++ {
		if list[i-1].CreatedAt < list[i].CreatedAt {
			t.Fatal("list must stay newest-first")
		}
	}
}

// TestPruneBackupsCoversDirectoryOrphansAndWholeLedger: prune used to look at
// the newest 100 ledger rows only, so artifacts the ledger did not know about
// (or beyond row 100) were never deleted and filled the disk. Hand-placed
// archives without the aiops- prefix are never pruned.
func TestPruneBackupsCoversDirectoryOrphansAndWholeLedger(t *testing.T) {
	dir := t.TempDir()
	srv, mock := ledgerTestServer(t, dir)
	newest := writeAged(t, dir, "aiops-pg-20260110-000000-000010.dump", 1)
	for i, age := range []int{10, 20, 30, 40, 50} {
		writeAged(t, dir, "aiops-pg-2026010"+string(rune('1'+i))+"-000000-00000"+string(rune('1'+i))+".dump", age)
	}
	manual := writeAged(t, dir, "prod-copy.dump", 500)

	mock.ExpectQuery(`SELECT id, created_at, size_bytes, sha256, operator, path, note FROM backup_meta`).
		WillReturnRows(sqlmock.NewRows(ledgerCols).
			AddRow("aiops-pg-20260110-000000-000010.dump", time.Now().Unix(), 10, "abc", "admin", newest, ""))
	mock.MatchExpectationsInOrder(false)
	for i := 0; i < 4; i++ {
		mock.ExpectExec(`DELETE FROM backup_meta WHERE id=\$1`).WillReturnResult(sqlmock.NewResult(0, 0))
	}
	srv.pruneBackups(2)

	ents, _ := os.ReadDir(dir)
	var left []string
	for _, e := range ents {
		left = append(left, e.Name())
	}
	if len(left) != 3 {
		t.Fatalf("want newest 2 managed dumps + the manual one, got %v", left)
	}
	if _, err := os.Stat(manual); err != nil {
		t.Fatalf("hand-placed archive must not be pruned: %v", err)
	}
	if _, err := os.Stat(newest); err != nil {
		t.Fatalf("newest dump must survive: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("pruned artifacts must also leave the ledger: %v", err)
	}
}

// TestBackupLedgerQueryHasNoLimit: prune and restore lookups need the whole
// ledger; LIMIT 100 made large retain_count values stop pruning entirely.
func TestBackupLedgerQueryHasNoLimit(t *testing.T) {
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
	srv := testBackupServer(t)
	srv.pg = &pgStore{db: db}
	mock.ExpectQuery(`FROM backup_meta`).WillReturnRows(sqlmock.NewRows(ledgerCols))
	if _, err := srv.backupLedgerRows(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToUpper(seen), "LIMIT") {
		t.Fatalf("ledger query must not be limited: %s", seen)
	}
}

// TestVerifyBackupArtifactDetectsChecksumMismatch: a bit-rotted or replaced
// file must be rejected before the safety dump and the database swap.
func TestVerifyBackupArtifactDetectsChecksumMismatch(t *testing.T) {
	p := writeAged(t, t.TempDir(), "aiops-pg-x.dump", 1)
	sum, _, err := fileSHA256(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyBackupArtifact(BackupMeta{Path: p, SHA256: sum}); err != nil {
		t.Fatalf("matching checksum must pass: %v", err)
	}
	if err := verifyBackupArtifact(BackupMeta{Path: p}); err != nil {
		t.Fatalf("directory-only rows have no checksum to compare: %v", err)
	}
	if err := os.WriteFile(p, []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyBackupArtifact(BackupMeta{Path: p, SHA256: sum}); err == nil {
		t.Fatal("changed file must fail checksum verification")
	}
}

func TestPgRestoreScratchNameFitsIdentifierLimit(t *testing.T) {
	now := time.Date(2026, 11, 14, 3, 4, 5, 0, time.UTC)
	if got := pgRestoreScratchName("aiops", now); got != "aiops_restore_20261114030405" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("库", 30) // 90 bytes
	got := pgRestoreScratchName(long, now)
	if len(got) > pgMaxIdentLen || !strings.HasSuffix(got, "_restore_20261114030405") {
		t.Fatalf("scratch name %q (%d bytes) exceeds the identifier limit", got, len(got))
	}
	if !strings.HasPrefix(long, strings.TrimSuffix(got, "_restore_20261114030405")) {
		t.Fatalf("prefix must be cut at a rune boundary: %q", got)
	}
}

func TestPgDSNWithDatabaseKeepsParams(t *testing.T) {
	got, err := pgDSNWithDatabase("postgres://u:p@db:5432/aiops?sslmode=disable", "aiops_restore_1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "postgres://u:p@db:5432/aiops_restore_1?sslmode=disable" {
		t.Fatalf("got %q", got)
	}
	if _, err := pgDSNWithDatabase("host=db dbname=aiops", "x"); err == nil {
		t.Fatal("keyword/value DSN cannot be re-pointed and must be rejected")
	}
}

// TestFreezePGFlushWaitsForInFlightFlush: the restore must not swap databases
// while a flush is still writing pre-restore memory.
func TestFreezePGFlushWaitsForInFlightFlush(t *testing.T) {
	was := pgFlushSuspended.Load()
	t.Cleanup(func() { pgFlushSuspended.Store(was) })
	pgFlushSuspended.Store(false)

	pgFlushMu.Lock() // an in-flight flush
	done := make(chan bool)
	go func() { done <- freezePGFlushForRestore() }()
	select {
	case <-done:
		t.Fatal("freeze returned while a flush was still running")
	case <-time.After(100 * time.Millisecond):
	}
	pgFlushMu.Unlock()
	select {
	case prev := <-done:
		if prev {
			t.Fatal("hold was not set before")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("freeze never returned")
	}
	if !pgFlushSuspended.Load() {
		t.Fatal("hold must be set")
	}
	srv := &Server{store: NewStore()}
	srv.pgFlush(nil, true) // suspended: returns before touching ps
}
