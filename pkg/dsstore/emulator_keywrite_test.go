package dsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"cloud.google.com/go/spanner"
)

// add-commit-idempotency §4 — the key is written WITH the commit. Every test here is
// about the atomicity of that pairing: the record exists if and only if the commit it
// describes committed, and it describes the attempt that actually landed.

// readStoredKey returns a key record's stored receipt and commit timestamp.
func readStoredKey(t *testing.T, s *Store, ent, ds, key string) (storedReceipt, spanner.NullTime, string) {
	t.Helper()
	client, err := s.dataPlane(context.Background(), emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	row, err := client.Single().ReadRow(context.Background(), CommitKeysTable,
		spanner.Key{ent, ds, key}, []string{"Receipt", "CommitTimestamp", "Fingerprint"})
	if err != nil {
		t.Fatalf("read key %s: %v", key, err)
	}
	var raw spanner.NullJSON
	var ts spanner.NullTime
	var fp string
	if err := row.Columns(&raw, &ts, &fp); err != nil {
		t.Fatalf("scan key %s: %v", key, err)
	}
	if !raw.Valid {
		t.Fatalf("key %s has no stored receipt; a resend could not be answered", key)
	}
	// NullJSON decodes to Go maps; re-marshal so it lands in the typed shape the
	// replay path will read it back into.
	blob, err := json.Marshal(raw.Value)
	if err != nil {
		t.Fatalf("re-marshal stored receipt: %v", err)
	}
	var sr storedReceipt
	if err := json.Unmarshal(blob, &sr); err != nil {
		t.Fatalf("decode stored receipt: %v", err)
	}
	return sr, ts, fp
}

// §4.1 — a keyed commit records the key, its fingerprint, and a receipt that MATCHES
// the one returned. A stored receipt that disagreed with the returned one would make
// a replay report something the first caller was never told.
func TestEmuKeyedCommitRecordsTheReceiptItReturned(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		casOp(7, 8),
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "shipped"}},
	}, false, "key-1")
	if err != nil {
		t.Fatalf("keyed commit: %v", err)
	}

	stored, ts, fp := readStoredKey(t, s, "e1", "acme.prod", "key-1")
	if stored.RowsByTable["accounts"] != receipt.RowsByTable["accounts"] ||
		stored.RowsByTable["audit_log"] != receipt.RowsByTable["audit_log"] {
		t.Errorf("stored counts %v != returned counts %v", stored.RowsByTable, receipt.RowsByTable)
	}
	if !ts.Valid || !ts.Time.Equal(receipt.CommitTimestamp) {
		t.Errorf("stored timestamp %v != the receipt's %v", ts, receipt.CommitTimestamp)
	}
	if fp == "" {
		t.Error("no fingerprint recorded; a key reused with a different body could not be caught")
	}
}

// §4.1 — the key row itself is never rewritten by a resend. §5 owns what the resend
// RETURNS (the original receipt); this owns what it must not disturb: the record keeps
// the first commit's timestamp, so the receipt every later resend replays stays the
// one the original caller was given.
func TestEmuDuplicateKeyAppliesNothing(t *testing.T) {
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
		t.Fatalf("first keyed commit: %v", err)
	}

	// Resend twice, so the assertion also covers the case a single resend cannot: a
	// record that drifted on each collision would still look right after one.
	for i := 0; i < 2; i++ {
		if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "key-1"); err != nil {
			t.Fatalf("resend %d: %v", i, err)
		}
	}

	_, ts, _ := readStoredKey(t, s, "e1", "acme.prod", "key-1")
	if !ts.Valid || !ts.Time.Equal(first.CommitTimestamp) {
		t.Errorf("the key record moved to %v; the resend must not have rewritten the first commit's timestamp %v",
			ts, first.CommitTimestamp)
	}
}

// §4.3 — A FAILED COMMIT RECORDS NO KEY, so the caller's intent is still resendable.
// Both convenient failures are covered: one refused before the transaction opens
// (uncataloged table) and one refused from INSIDE it after the key was already
// claimed (a rejected precondition), which is the case that actually exercises the
// rollback.
func TestEmuFailedKeyedCommitRecordsNoKey(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	keyExists := func(key string) bool { return commitKeyExists(t, s, "e1", "acme.prod", key) }

	// Refused before the transaction: the table is not in the catalog.
	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "not_a_table", Type: OpInsert, Row: map[string]any{"x": "y"}},
	}, false, "key-uncataloged")
	if !errors.Is(err, ErrUncatalogedTable) {
		t.Fatalf("err = %v, want ErrUncatalogedTable", err)
	}
	if keyExists("key-uncataloged") {
		t.Error("a commit refused before its transaction recorded a key; the caller's intent is now unresendable")
	}

	// Refused from inside the transaction, AFTER the key insert has run. This is the
	// one that proves the rollback: the key statement succeeded and must still leave
	// nothing behind.
	_, err = s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		casOp(99, 100), // stale: cannot match
	}, false, "key-precondition")
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("err = %v, want ErrPreconditionFailed", err)
	}
	if keyExists("key-precondition") {
		t.Error("a commit refused inside its transaction left its key behind; a resend would be answered for work that never happened")
	}

	// And the proof that the intent really is resendable: the same key now commits.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		casOp(7, 8),
	}, false, "key-precondition"); err != nil {
		t.Fatalf("the key from a failed commit was not reusable: %v", err)
	}
}

// §4.4 — AN UNKEYED COMMIT IS UNCHANGED. The §1.4 tests pin this too, from the other
// direction; this one adds the assertion they cannot make, that no key record appears
// for a commit that supplied none.
func TestEmuUnkeyedCommitRecordsNothingAndResendsAsBefore(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	absolute := []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:   map[string]any{"status": "shipped", "version": int64(8)},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}}},
	}
	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "")
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	// Still a SECOND receipt with a later timestamp: the historical behavior, which
	// adding the capability may not alter for a caller that opted out of it.
	second, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absolute, false, "")
	if err != nil {
		t.Fatalf("unkeyed resend failed; it must still apply again: %v", err)
	}
	if !second.CommitTimestamp.After(first.CommitTimestamp) {
		t.Errorf("unkeyed resend ts %v is not after %v", second.CommitTimestamp, first.CommitTimestamp)
	}

	// Nothing was recorded. An empty key must not become a key row of its own —
	// that row would be shared by every unkeyed commit in the dataset and the second
	// one would collide.
	if commitKeyExists(t, s, "e1", "acme.prod", "") {
		t.Error("an unkeyed commit wrote a key record under the empty key")
	}
}

// §4.4 — a no-op commit records no key either. There is nothing for a resend to apply
// twice, and recording one would spend the caller's key on a request that wrote
// nothing: the caller's real commit under that key would then be answered from an
// empty receipt.
func TestEmuNoOpKeyedCommitRecordsNoKey(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	mustInsert(t, s, "e1", "acme.prod")

	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", NewResolver(nil), nil, false, "key-noop")
	if err != nil {
		t.Fatalf("no-op keyed commit: %v", err)
	}
	if len(receipt.RowsByTable) != 0 {
		t.Errorf("receipt = %v, want no affected rows", receipt.RowsByTable)
	}
	if commitKeyExists(t, s, "e1", "acme.prod", "key-noop") {
		t.Error("a no-op commit spent the caller's key")
	}
}

// §4.1 — a key too long for the column is refused as an invalid argument rather than
// truncated. Truncation would let two distinct intents collide on the stored prefix,
// so one caller would be handed the other's receipt.
func TestEmuOversizedKeyIsRefused(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	long := ""
	for len(long) <= MaxIdempotencyKeyLen {
		long += "x"
	}
	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{casOp(7, 8)}, false, long)
	if !errors.Is(err, ErrInvalidIdempotencyKey) {
		t.Fatalf("err = %v, want ErrInvalidIdempotencyKey", err)
	}
	// Refused BEFORE the transaction: nothing may have been applied.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(7)}); n != 1 {
		t.Error("the refused commit applied its operations anyway")
	}
}

// §4.2 — THE PER-ATTEMPT RESET. Spanner may replay the closure on ABORTED, and the
// key insert lives inside it. A replay must leave exactly ONE key row whose recorded
// counts describe the attempt that committed — never an accumulation across attempts.
//
// Contention is manufactured by pointing eight concurrent keyed commits at the SAME
// row with DISTINCT keys, which is the shape that produced a replay in spike 1.3.
// Aborts are likely rather than guaranteed here, so this test cannot fail for lack of
// one; what it does is make the accumulation bug impossible to pass, because a
// replayed closure that did not reset would record 2 where every commit affects 1.
func TestEmuConcurrentKeyedCommitsRecordOneRowEach(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	provisionCommitKeys(t, s, 1)
	res := seedAccount(t, s, 7)

	const writers = 8
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
				{Table: "accounts", Type: OpUpdate,
					Row:   map[string]any{"status": fmt.Sprintf("w%d", i)},
					Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}}},
			}, false, fmt.Sprintf("key-%d", i))
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d failed: %v", i, err)
		}
		stored, ts, _ := readStoredKey(t, s, "e1", "acme.prod", fmt.Sprintf("key-%d", i))
		if got := stored.RowsByTable["accounts"]; got != 1 {
			t.Errorf("key-%d recorded %d affected rows, want 1 — a replayed closure accumulated across attempts", i, got)
		}
		if !ts.Valid {
			t.Errorf("key-%d has no commit timestamp", i)
		}
	}
}
