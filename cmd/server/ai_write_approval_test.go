package main

import (
	"testing"
	"time"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

// r1-12: one approval authorizes exactly one execution. The memory consume used to
// delete the token before PG recorded used=true, so a second consumer that missed
// memory in that window found used=false in PG and succeeded too. The PG mock
// below answers like that stale row would; the second consume must still fail.
func TestWriteApprovalCannotBeConsumedTwiceViaPG(t *testing.T) {
	p, mock := mockPgStore(t)
	mock.MatchExpectationsInOrder(false)
	h := newAIGovHub()
	h.pg = p

	mock.ExpectExec(`INSERT INTO ai_write_approvals`).WillReturnResult(sqlmock.NewResult(0, 1)) // issue
	a := h.issueWriteApproval("bob", "k8s_scale", "hash1", 60)

	mock.ExpectExec(`INSERT INTO ai_write_approvals`).WillReturnResult(sqlmock.NewResult(0, 1)) // mark used
	if !h.consumeWriteApproval(a.ID, "k8s_scale", "hash1") {
		t.Fatal("first consume should succeed")
	}

	// A stale PG row (used=false) for anyone who falls through to the PG path.
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id, tool, args_hash, actor, created_at, expires_at, used FROM ai_write_approvals`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tool", "args_hash", "actor", "created_at", "expires_at", "used"}).
			AddRow(a.ID, "k8s_scale", "hash1", "bob", a.CreatedAt, a.ExpiresAt, false))
	mock.ExpectExec(`UPDATE ai_write_approvals SET used=TRUE`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if h.consumeWriteApproval(a.ID, "k8s_scale", "hash1") {
		t.Fatal("second consume of the same approval must fail")
	}
}

// Another server instance sharing PG consumed the token first: the conditional
// update affects no row and the local consume is refused.
func TestWriteApprovalLosesRaceToOtherInstance(t *testing.T) {
	p, mock := mockPgStore(t)
	h := newAIGovHub()
	h.pg = p
	mock.ExpectExec(`INSERT INTO ai_write_approvals`).WillReturnResult(sqlmock.NewResult(0, 1))
	a := h.issueWriteApproval("bob", "restart", "h", 60)
	mock.ExpectExec(`WHERE ai_write_approvals.used = FALSE`).WillReturnResult(sqlmock.NewResult(0, 0))
	if h.consumeWriteApproval(a.ID, "restart", "h") {
		t.Fatal("consume must fail when PG shows the approval already used")
	}
}

func TestWriteApprovalTTLIsClamped(t *testing.T) {
	h := newAIGovHub()
	now := time.Now().Unix()
	for _, tc := range []struct{ in, want int }{
		{0, writeApprovalDefaultTTL}, {-5, writeApprovalDefaultTTL}, {5, writeApprovalMinTTL},
		{120, 120}, {1 << 62, writeApprovalMaxTTL},
	} {
		a := h.issueWriteApproval("bob", "t", "h", tc.in)
		if got := a.ExpiresAt - a.CreatedAt; got != int64(tc.want) {
			t.Errorf("ttl %d → %d, want %d", tc.in, got, tc.want)
		}
		if a.ExpiresAt < now {
			t.Errorf("ttl %d produced an expiry in the past (overflow): %d", tc.in, a.ExpiresAt)
		}
	}
}
