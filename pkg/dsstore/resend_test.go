package dsstore

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-commit-idempotency §1.4 — the three resend outcomes as they behave TODAY,
// pinned before an idempotency key exists.
//
// A caller whose commit times out cannot find out whether it applied. Resending is
// the only recovery available, and what comes back is wrong in a different way
// depending on what the commit contained. These three tests are that "before": each
// one asserts the CURRENT answer and, more importantly, why the answer is not usable
// as one.
//
// All three must KEEP passing after the change for a commit that supplies no key —
// adding the capability may not alter what an unkeyed commit does (§4.4). The keyed
// counterparts live in §5, and each is the negation of the test below it.

// §1.4a — A RESENT INSERT IS INDISTINGUISHABLE FROM ANOTHER WRITER'S CONFLICT.
//
// Both return AlreadyExists, and the assertion that matters is not the code but the
// EQUALITY: the resend of one's own commit and a different writer's genuine key
// collision produce the same error, byte for byte. Nothing in it says whose row is
// already there, so a caller holding this error cannot tell "I already did this"
// from "someone else got there first" — and those two demand opposite recoveries.
//
// STORE LAYER. AlreadyExists is what Spanner raises and what this package
// propagates; it is NOT what a caller receives. `dataErr` in jennah/services/data.go
// has no case for it, so the API maps it through its default branch to
// codes.Internal ("The request could not be completed.") and logs it at Errorf as a
// server fault. The ambiguity this test pins is therefore strictly worse at the wire
// than in the store: the caller gets an opaque code that also names the wrong party
// as being at fault. Nothing here asserts over that mapping — it is the service's
// test to write — but a reader of this file must not conclude a caller sees a 409.
func TestEmuResentInsertIsIndistinguishableFromAnothersConflict(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	newAccount := func(status string) []RowOp {
		return []RowOp{
			{Table: "accounts", Type: OpInsert,
				Row: map[string]any{"account_id": "a2", "status": status, "version": int64(1)}},
		}
	}

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, newAccount("open"), false, ""); err != nil {
		t.Fatalf("first commit: %v", err)
	}

	// The resend: the SAME intent, sent again because its response was lost.
	_, resend := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, newAccount("open"), false, "")
	if resend == nil {
		t.Fatal("the resent INSERT succeeded; today it must collide")
	}
	if got := spanner.ErrCode(resend); got != codes.AlreadyExists {
		t.Fatalf("resend err = %v, want AlreadyExists", got)
	}

	// A DIFFERENT writer, with a genuinely different intent, that happens to claim
	// the same primary key.
	_, conflict := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, newAccount("closed"), false, "")
	if conflict == nil {
		t.Fatal("the conflicting INSERT succeeded; today it must collide")
	}
	if got := spanner.ErrCode(conflict); got != codes.AlreadyExists {
		t.Fatalf("conflict err = %v, want AlreadyExists", got)
	}

	// THE DEFECT. Two different situations, one indistinguishable error. Compared on
	// the status MESSAGE: the full error strings differ only by a per-RPC requestID,
	// which is generated noise and attributes nothing. If this ever stops being true
	// the proposal's premise has changed and this test should be the thing that says so.
	resendMsg, conflictMsg := status.Convert(resend).Message(), status.Convert(conflict).Message()
	if resendMsg != conflictMsg {
		t.Fatalf("the two errors differ, so they ARE distinguishable:\n resend:   %v\n conflict: %v", resendMsg, conflictMsg)
	}

	// And the first commit's row is untouched by either — the caller's real question
	// ("did mine land?") has an answer, just not one the error carries.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "account_id", Op: OpEquals, Value: "a2"},
		Predicate{Column: "status", Op: OpEquals, Value: "open"}); n != 1 {
		t.Fatalf("a2 is not the 'open' row the first commit wrote (matched %d)", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "closed"}); n != 0 {
		t.Fatalf("%d accounts are 'closed'; the conflicting writer's intent must not have landed", n)
	}
}

// §1.4b — A RESENT ABSOLUTE UPDATE SUCCEEDS, AND MINTS A SECOND RECEIPT.
//
// The row ends in the same state either way, so the write itself is harmless. The
// RECEIPT is not: the resend produces a new commit timestamp and its own counts,
// describing a second application of one intent. Any flow that reconciles by receipt
// double-counts, and any ordering a caller derives from commit timestamps now has a
// write recorded at a moment when nothing changed.
//
// This is also the case that will matter most later: add-column-expressions turns
// `version = 8` into `version = version + 1`, at which point "same state either way"
// stops being true and this second application becomes a silently wrong number.
func TestEmuResentAbsoluteUpdateMintsASecondReceipt(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	// Absolute values, no precondition — the shape a caller reaches for precisely
	// BECAUSE it believes resending is safe.
	absolute := []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:   map[string]any{"status": "shipped", "version": int64(8)},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}}},
	}

	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "")
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	second, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "")
	if err != nil {
		t.Fatalf("the resend failed; today an absolute update must apply again: %v", err)
	}

	// TWO receipts for ONE intent, and the platform cannot say they are the same one.
	if !second.CommitTimestamp.After(first.CommitTimestamp) {
		t.Fatalf("resend ts %s is not after the first %s; the second receipt must describe its own commit",
			second.CommitTimestamp, first.CommitTimestamp)
	}
	if second.RowsByTable["accounts"] != first.RowsByTable["accounts"] {
		t.Fatalf("counts differ (%v vs %v); the resend must report the same one row affected",
			second.RowsByTable, first.RowsByTable)
	}
	if first.RowsByTable["accounts"] != 1 {
		t.Fatalf("receipt = %v, want one affected row", first.RowsByTable)
	}

	// The row state is identical, which is exactly why the double receipt is the
	// hazard rather than the write.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(8)}); n != 1 {
		t.Fatalf("%d accounts at version 8, want 1", n)
	}
}

// §1.4c — A RESENT COMPARE-AND-SET REPORTS FAILURE FOR A COMMIT THAT APPLIED.
//
// The sharpest of the three, and the one that decided this change. The first commit
// moved the row off the version it guarded, so the resend's precondition cannot hold
// and the caller is told FailedPrecondition — for work that succeeded. The better a
// caller's concurrency control, the more confidently the platform misreports it.
//
// Note what a caller can and cannot conclude here. FailedPrecondition means either
// "someone else moved the row" or "I moved it myself and lost the receipt", and the
// error carries nothing that separates them: the observed count is 0 in both cases.
func TestEmuResentCASReportsFailureForACommitThatApplied(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{casOp(7, 8)}, false, "")
	if err != nil {
		t.Fatalf("the winning CAS was refused: %v", err)
	}
	if receipt.RowsByTable["accounts"] != 1 {
		t.Fatalf("receipt = %v, want one affected row", receipt.RowsByTable)
	}

	// The resend — same key, same expected version, same everything.
	_, err = s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{casOp(7, 8)}, false, "")
	if err == nil {
		t.Fatal("the resent CAS succeeded; it must observe 0 affected rows and be refused")
	}
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("err = %v, want ErrPreconditionFailed (the service maps it to codes.FailedPrecondition)", err)
	}
	var pe *PreconditionError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PreconditionError", err)
	}
	// Observed 0 — identical to what a caller sees when another writer genuinely won
	// the race. That equality is the defect, not the refusal.
	if pe.Observed != 0 || pe.Expected != 1 {
		t.Fatalf("detail = %+v, want expected 1 observed 0", pe)
	}

	// THE DEFECT, as an assertion: the commit the caller was just told failed is
	// sitting in the table.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(8)}); n != 1 {
		t.Fatal("the account is not at version 8, so the first CAS did not apply and this test proves nothing")
	}
}
