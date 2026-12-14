package dsstore

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// add-commit-idempotency §5 — a duplicate key is answered from the record. This is
// the payoff: the three wrong answers §1.4 pinned become one right answer, and the
// right answer is the ORIGINAL receipt rather than a description of the resend.

// keyedCommit is the request the replay tests resend: a compare-and-set with a
// witness row beside it. Both halves make re-application observable — the CAS would
// find nothing to match the second time, and the witness insert would collide on its
// primary key — so a resend that returns a receipt at all is evidence that neither
// ran.
func keyedCommit() []RowOp {
	return []RowOp{
		casOp(7, 8),
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "shipped"}},
	}
}

// §5.1 — THE RESEND IS ANSWERED, AND NOTHING IS RE-APPLIED. Asserted on the row
// values, not merely on the counts: a receipt can be right while the data is wrong.
func TestEmuResentKeyedCommitReplaysAndAppliesNothing(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if err != nil {
		t.Fatalf("first keyed commit: %v", err)
	}

	// The resend. Under §1.4c this same request returned FailedPrecondition for a
	// commit that had applied; now it returns that commit's receipt.
	replay, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if err != nil {
		t.Fatalf("the resend was refused instead of replayed: %v", err)
	}
	if replay.RowsByTable["accounts"] != first.RowsByTable["accounts"] ||
		replay.RowsByTable["audit_log"] != first.RowsByTable["audit_log"] {
		t.Errorf("replayed counts %v != original %v", replay.RowsByTable, first.RowsByTable)
	}

	// NOTHING RE-APPLIED, on the values. The account sits where the first commit left
	// it, and the witness row is there exactly once — a second application would have
	// had to either move the row or duplicate the witness.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(8)}); n != 1 {
		t.Errorf("%d accounts at version 8, want 1", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "shipped"}); n != 1 {
		t.Errorf("%d accounts 'shipped', want 1", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Errorf("audit_log holds %d rows, want exactly 1 — the resend re-applied its operations", n)
	}
}

// §5.2 — THE TIMESTAMP IS THE FIRST COMMIT'S. A resend reporting "now" would let a
// caller conclude a write happened at a moment when nothing did, and would break any
// ordering derived from commit timestamps.
func TestEmuReplayedReceiptCarriesTheOriginalTimestamp(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if err != nil {
		t.Fatalf("first keyed commit: %v", err)
	}
	// An unrelated commit in between, so "the original timestamp" cannot pass by
	// accident of being the only timestamp in the database.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "unrelated", "note": "later"}},
	}, false, ""); err != nil {
		t.Fatalf("intervening commit: %v", err)
	}

	replay, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if err != nil {
		t.Fatalf("resend: %v", err)
	}
	if !replay.CommitTimestamp.Equal(first.CommitTimestamp) {
		t.Errorf("replayed ts = %v, want the FIRST commit's %v", replay.CommitTimestamp, first.CommitTimestamp)
	}
}

// §5.3 — THE REPLAY CARRIES THE ORIGINAL'S TRUNCATIONS. A commit that truncated an
// embedding must not replay as a clean one: the caller would be told its content is
// fully searchable when part of it is unreachable.
//
// The emulator cannot run ML.PREDICT, so no real truncation can be produced here. The
// record is planted instead, with the fingerprint the resend will compute — a
// white-box fixture rather than a fake assertion: what is under test is that the
// replay path CARRIES what the record holds, and that is exactly what this exercises.
func TestEmuReplayedReceiptCarriesTruncations(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	ops := keyedCommit()
	want := []Truncation{{
		Table: "accounts", Column: "summary",
		PrimaryKey: map[string]any{"account_id": "a1"},
		TokenCount: 4096,
	}}
	payload, err := json.Marshal(storedReceipt{
		RowsByTable: map[string]int64{"accounts": 1, "audit_log": 1},
		Truncations: want,
	})
	if err != nil {
		t.Fatalf("marshal fixture receipt: %v", err)
	}
	client, err := s.dataPlane(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Insert(CommitKeysTable,
			[]string{"EnterpriseId", "DatasetId", "IdempotencyKey", "Fingerprint", "CommitTimestamp", "Receipt"},
			[]any{"e1", "acme.prod", "key-trunc",
				commitFingerprint(ops, false), spanner.CommitTimestamp, spanner.NullJSON{Value: json.RawMessage(payload), Valid: true}}),
	}); err != nil {
		t.Fatalf("plant record: %v", err)
	}

	replay, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, ops, false, "key-trunc")
	if err != nil {
		t.Fatalf("resend: %v", err)
	}
	if len(replay.Truncations) != 1 {
		t.Fatalf("replayed receipt carries %d truncations, want 1 — a truncated commit replayed as clean", len(replay.Truncations))
	}
	got := replay.Truncations[0]
	if got.Table != want[0].Table || got.Column != want[0].Column || got.TokenCount != want[0].TokenCount {
		t.Errorf("replayed truncation = %+v, want %+v", got, want[0])
	}
	if got.PrimaryKey["account_id"] != "a1" {
		t.Errorf("replayed truncation primary key = %v, want account_id a1 — a caller cannot tell which row to split", got.PrimaryKey)
	}
}

// §5.4 — TWO CONCURRENT COMMITS, ONE KEY. Exactly one applies, and the loser receives
// the WINNER'S RECEIPT rather than an error. Spike 1.3 established the read is safe
// here: a duplicate can only be observed after the winner committed.
func TestEmuConcurrentSameKeyCommitsBothGetTheWinnersReceipt(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	var wg sync.WaitGroup
	receipts := make([]*CommitReceipt, 2)
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			receipts[i], errs[i] = s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-race")
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d received an error rather than a receipt: %v", i, err)
		}
	}
	// ONE outcome, reported identically to both callers. Neither can tell whether it
	// won, which is the point: both asked whether their intent was carried out, and it
	// was, once.
	if !receipts[0].CommitTimestamp.Equal(receipts[1].CommitTimestamp) {
		t.Errorf("the two callers got different timestamps (%v vs %v); one of them describes a commit that did not happen",
			receipts[0].CommitTimestamp, receipts[1].CommitTimestamp)
	}
	if receipts[0].RowsByTable["audit_log"] != receipts[1].RowsByTable["audit_log"] {
		t.Errorf("the two callers got different counts: %v vs %v", receipts[0].RowsByTable, receipts[1].RowsByTable)
	}
	// And it really happened once.
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Errorf("audit_log holds %d rows, want 1 — the commit applied more than once", n)
	}
}

// §5.5 — EXPIRY RESTORES RE-APPLICATION, so the retention window is a tested boundary
// rather than an undocumented one.
//
// Expiry is SIMULATED by deleting the record, and it has to be: spike 1.1 found the
// emulator never runs the background deleter, and real Spanner takes up to 72 hours
// after eligibility. Waiting is not a test. What the deletion stands in for is exactly
// what the deleter eventually does, and the behavior under test is what a commit does
// when the record is gone.
func TestEmuExpiredKeyRestoresReApplication(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	absolute := []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:   map[string]any{"status": "shipped", "version": int64(8)},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}}},
	}
	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "key-1")
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	// While the record lives, the resend replays.
	replay, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "key-1")
	if err != nil {
		t.Fatalf("resend before expiry: %v", err)
	}
	if !replay.CommitTimestamp.Equal(first.CommitTimestamp) {
		t.Fatalf("resend before expiry did not replay: ts %v != %v", replay.CommitTimestamp, first.CommitTimestamp)
	}

	// Expiry.
	client, err := s.dataPlane(ctx, emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Delete(CommitKeysTable, spanner.Key{"e1", "acme.prod", "key-1"}),
	}); err != nil {
		t.Fatalf("simulate expiry: %v", err)
	}

	// The same key now commits again, as a NEW commit with its own later timestamp.
	// This is the documented consequence of a bounded window, and a caller must not be
	// able to mistake it for a replay.
	after, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "key-1")
	if err != nil {
		t.Fatalf("commit after expiry: %v", err)
	}
	if !after.CommitTimestamp.After(first.CommitTimestamp) {
		t.Errorf("post-expiry ts %v is not after the original %v; the commit did not re-apply",
			after.CommitTimestamp, first.CommitTimestamp)
	}
}

// §5/§6 — A KEY REUSED WITH A DIFFERENT BODY IS REFUSED, not answered from the record.
// The full three-way distinguishability check is §6.3; this pins the refusal itself,
// since the comparison happens on the same read the replay uses.
func TestEmuKeyReusedWithADifferentBodyIsRefused(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1"); err != nil {
		t.Fatalf("first keyed commit: %v", err)
	}

	// Same key, different operations.
	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "different", "note": "other work"}},
	}, false, "key-1")
	if !errors.Is(err, ErrIdempotencyKeyReused) {
		t.Fatalf("err = %v, want ErrIdempotencyKeyReused", err)
	}
	// Refused, so it wrote nothing.
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log",
		Predicate{Column: "audit_id", Op: OpEquals, Value: "different"}); n != 0 {
		t.Error("the refused commit wrote its row anyway")
	}
}

// §5.1 — a caller's OWN duplicate primary key must NOT be answered from the record.
// Both failures carry AlreadyExists inside the transaction, and conflating them would
// hand a caller a replayed receipt for an unrelated commit while its actual row
// conflict went unreported — the attribution failure this change exists to remove.
func TestEmuDuplicateRowIsNotMistakenForAClaimedKey(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	// Take the audit id first, with no key involved.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "taken", "note": "first"}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// A KEYED commit with a FRESH key whose row collides with that one. The key is
	// new, so nothing may be replayed; the row conflict must surface.
	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "taken", "note": "second"}},
	}, false, "fresh-key")
	if err == nil {
		t.Fatalf("a duplicate row was answered with a receipt (%+v) instead of failing", receipt)
	}
	if errors.Is(err, ErrIdempotencyKeyReused) {
		t.Fatalf("a duplicate ROW was reported as a reused KEY: %v", err)
	}
	// And the failed commit left no key behind, so the caller can fix the row and
	// resend under the same key.
	if commitKeyExists(t, s, "e1", "acme.prod", "fresh-key") {
		t.Error("a commit that failed on a row conflict recorded its key")
	}
}

// §6.3 — ALL THREE OUTCOMES DISTINGUISHABLE, in one test, because the fingerprint buys
// nothing unless they are. These three arrive on the same method, and two of them carry
// AlreadyExists somewhere inside the transaction:
//
//	identical resend      -> SUCCESS, the original receipt
//	same key, new body    -> ErrIdempotencyKeyReused (InvalidArgument at the wire)
//	caller's duplicate PK -> AlreadyExists, and NOT a key error
//
// A caller has to be able to tell "already done" from "you reused a key" from "your
// data conflicts", because the recoveries are respectively: accept the receipt, mint a
// new key, and fix the row.
func TestEmuThreeOutcomesAreDistinguishable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	original, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if err != nil {
		t.Fatalf("first keyed commit: %v", err)
	}

	// 1. IDENTICAL RESEND -> success carrying the original receipt.
	replay, replayErr := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, keyedCommit(), false, "key-1")
	if replayErr != nil {
		t.Fatalf("identical resend: got error %v, want the original receipt", replayErr)
	}
	if !replay.CommitTimestamp.Equal(original.CommitTimestamp) {
		t.Errorf("identical resend replayed ts %v, want %v", replay.CommitTimestamp, original.CommitTimestamp)
	}

	// 2. SAME KEY, DIFFERENT BODY -> a reused-key error, never a receipt.
	reuse, reuseErr := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "other", "note": "other work"}},
	}, false, "key-1")
	if reuseErr == nil {
		t.Fatalf("a spent key with a different body returned a receipt (%+v)", reuse)
	}
	if !errors.Is(reuseErr, ErrIdempotencyKeyReused) {
		t.Errorf("reuse err = %v, want ErrIdempotencyKeyReused", reuseErr)
	}

	// 3. THE CALLER'S OWN DUPLICATE PRIMARY KEY, under a fresh key -> a row conflict.
	dup, dupErr := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "collides"}},
	}, false, "key-2")
	if dupErr == nil {
		t.Fatalf("a duplicate row returned a receipt (%+v)", dup)
	}
	if spanner.ErrCode(dupErr) != codes.AlreadyExists {
		t.Errorf("duplicate-row err = %v, want AlreadyExists", spanner.ErrCode(dupErr))
	}

	// THE ASSERTION THAT MATTERS: the three are mutually distinguishable by type, not
	// by reading prose. Cross-checked in both directions so a future change that
	// collapsed two of them fails here.
	if errors.Is(dupErr, ErrIdempotencyKeyReused) {
		t.Error("a duplicate row is reported as a reused key")
	}
	if errors.Is(reuseErr, errKeyClaimed) {
		t.Error("a reused key is reported as a claimed key, which would replay a receipt")
	}
	// fix-data-insert-already-exists: the row conflict is CLASSIFIED as one, which
	// is what lets the wire answer it as a conflict rather than an internal error,
	// and neither of the other two outcomes is.
	var re *RowExistsError
	if !errors.As(dupErr, &re) {
		t.Errorf("duplicate-row err = %v, want a RowExistsError", dupErr)
	} else if re.OpIndex != 0 || re.Table != "audit_log" {
		t.Errorf("duplicate row attributed to (%d, %q), want (0, \"audit_log\")", re.OpIndex, re.Table)
	}
	if errors.Is(reuseErr, ErrRowExists) {
		t.Error("a reused key is reported as a row conflict")
	}
	if spanner.ErrCode(reuseErr) == codes.AlreadyExists {
		t.Error("a reused key carries AlreadyExists, the code a duplicate row already uses")
	}
}
