package dsstore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-commit-preconditions §1 — what a commit does TODAY, pinned before anything
// changes.
//
// These three tests are the "before" the change points at. The first is the gap
// itself and must keep passing afterwards for an operation carrying no
// expectation; the other two establish the two mechanisms the design rests on —
// that a duplicate key really does roll back DML issued earlier in the same
// commit (the guard-table workaround the proposal describes as the pre-change
// answer), and that an error returned from inside the transaction closure is not
// replayed by the client library.

// declareEmuAccounts declares a table carrying a version column, so a
// compare-and-set is expressible as an UPDATE guarded by the version it expects.
func declareEmuAccounts(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	return declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "accounts",
		Columns: []ColumnDecl{
			{Name: "account_id", Type: TypeString},
			{Name: "status", Type: TypeString, Nullable: true},
			{Name: "version", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"account_id"},
	}, 0)
}

// declareEmuAudit declares the SECOND table a commit writes, so "the other table's
// row landed beside an update that did nothing" is observable rather than inferred.
func declareEmuAudit(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	return declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "audit_log",
		Columns: []ColumnDecl{
			{Name: "audit_id", Type: TypeString},
			{Name: "note", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"audit_id"},
	}, 0)
}

// declareEmuSimple applies a declaration to the emulator and records it in the
// catalog, returning the catalog form. modelWidth is the dataset location's
// embedding width; it must be non-zero for a column requesting server-side
// generation, which the emulator cannot run but can hold.
func declareEmuSimple(t *testing.T, s *Store, ent, ds string, d *TableDecl, modelWidth int64) *Table {
	t.Helper()
	ctx := context.Background()
	if err := ValidateTableDecl(d, modelWidth); err != nil {
		t.Fatalf("validate %s: %v", d.Name, err)
	}
	physical := MintTableName(ent, ds, d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+d.Name,
		[]string{CreateTableDDL(physical, d, ManagedColumnsFor(d.Columns))}); err != nil {
		t.Fatalf("apply %s: %v", d.Name, err)
	}
	tbl := &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record %s: %v", d.Name, err)
	}
	return tbl
}

// countRows returns how many rows of a table the dataset's slice holds.
func countRows(t *testing.T, s *Store, res Resolver, ent, ds, table string, where ...Predicate) int {
	t.Helper()
	rows, _, err := s.QueryData(context.Background(), emuDBPath(), ent, ds, res,
		&Query{Table: table, Where: where}, StrongRead())
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return len(rows)
}

// §1.1 — THE GAP. A commit is atomic; the conditions inside it are not. An UPDATE
// whose predicate matches nothing is a silent no-op that still lets every other
// operation land, so the audit row below describes a state change that never
// happened.
//
// This must PASS today, and must KEEP passing after the change for an operation
// carrying no expectation: adding the capability may not alter what an
// unconditional commit does.
func TestEmuUnconditionalCommitLetsANoOpUpdateThrough(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	accounts := declareEmuAccounts(t, s, "e1", "acme.prod")
	audit := declareEmuAudit(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{accounts, audit})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a1", "status": "open", "version": int64(7)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The compare-and-set someone else already won: the guarded row is at version 7,
	// this commit believes it is at 99.
	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:   map[string]any{"status": "shipped", "version": int64(8)},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}, {Column: "version", Op: OpEquals, Value: int64(99)}}},
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "shipped by user X"}},
	}, false, "")
	if err != nil {
		t.Fatalf("the unconditional commit failed; today it must succeed: %v", err)
	}
	if receipt.RowsByTable["accounts"] != 0 {
		t.Errorf("the lost CAS affected %d rows, want 0", receipt.RowsByTable["accounts"])
	}
	if receipt.RowsByTable["audit_log"] != 1 {
		t.Errorf("the audit insert affected %d rows, want 1", receipt.RowsByTable["audit_log"])
	}

	// The defect, stated as an assertion rather than as prose: the audit row is
	// persisted even though the state change it describes did not happen. The
	// receipt reports the 0 honestly, but only AFTER the transaction the caller
	// would have wanted to abort has committed.
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Fatalf("audit_log holds %d rows, want 1 — this test pins the current gap and must observe it", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "shipped"}); n != 0 {
		t.Fatalf("%d accounts are 'shipped'; the guarded update must have matched nothing", n)
	}
}

// §1.2 — the pre-change answer is real. A duplicate primary key on a BUFFERED
// mutation rolls back DML issued EARLIER in the same commit, which is what makes
// the guard-table workaround work: a table keyed on the state transition being
// consumed turns any conditional into an insert collision.
//
// The ordering matters and is not incidental. The UPDATE runs as DML inside the
// closure and has already affected its row by the time the mutation is applied at
// commit; only a genuine whole-transaction rollback undoes it.
func TestEmuDuplicateKeyRollsBackEarlierDML(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	accounts := declareEmuAccounts(t, s, "e1", "acme.prod")
	audit := declareEmuAudit(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{accounts, audit})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a1", "status": "open", "version": int64(7)}},
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "taken", "note": "already consumed"}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The UPDATE matches, so it is a real effect — then the guard insert collides.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:   map[string]any{"status": "shipped", "version": int64(8)},
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}, {Column: "version", Op: OpEquals, Value: int64(7)}}},
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "taken", "note": "second consumer"}},
	}, false, ""); err == nil {
		t.Fatal("a commit whose guard insert collided succeeded")
	}

	// The DML issued before the collision left nothing behind.
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(7)}); n != 1 {
		t.Fatalf("the account is no longer at version 7; the earlier DML survived a rolled-back commit")
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "shipped"}); n != 0 {
		t.Fatalf("%d accounts are 'shipped' after a rolled-back commit", n)
	}
}

// §1.3 — THE WHOLE ERROR DESIGN RESTS ON THIS. An error returned from inside the
// ReadWriteTransaction closure is propagated, not replayed: only ABORTED from the
// backend drives a retry. ErrTruncated already depends on it, and the precondition
// failure will too — a blind replay of a lost compare-and-set either fails
// identically or succeeds against a state the caller never evaluated.
//
// Verified rather than inferred, and verified for FailedPrecondition specifically,
// because that is the code the precondition failure will carry.
func TestEmuClosureErrorIsNotRetried(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"FailedPrecondition", status.Error(codes.FailedPrecondition, "a condition the caller set was not met")},
		{"a plain error", ErrTruncated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := 0
			_, err := s.sc.ReadWriteTransaction(ctx, func(context.Context, *spanner.ReadWriteTransaction) error {
				attempts++
				return tc.err
			})
			if err == nil {
				t.Fatal("the closure's error was swallowed")
			}
			if attempts != 1 {
				t.Fatalf("the closure ran %d times; an error returned from inside it must not be replayed", attempts)
			}
			if c := status.Code(err); c == codes.Aborted {
				t.Fatalf("the propagated error carries codes.Aborted, which every layer treats as replay-me")
			}
		})
	}
}

// add-commit-preconditions §5 — the four shapes the capability exists to enable,
// against real Spanner. A precondition is evaluated against a count only the
// backend produces, so none of this is settleable without one.

// seedAccount plants one account at the given version and returns the resolver
// over accounts + audit_log.
func seedAccount(t *testing.T, s *Store, version int64) Resolver {
	t.Helper()
	mustInsert(t, s, "e1", "acme.prod")
	accounts := declareEmuAccounts(t, s, "e1", "acme.prod")
	audit := declareEmuAudit(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{accounts, audit})
	if _, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a1", "status": "open", "version": version}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return res
}

// casOp is the compare-and-set: set the row forward, but only if it is still at
// the version this caller evaluated.
func casOp(fromVersion, toVersion int64) RowOp {
	return RowOp{
		Table: "accounts", Type: OpUpdate,
		Row: map[string]any{"status": "shipped", "version": toVersion},
		Where: []Predicate{
			{Column: "account_id", Op: OpEquals, Value: "a1"},
			{Column: "version", Op: OpEquals, Value: fromVersion},
		},
		Expect: &RowExpectation{Kind: ExpectExactly, Count: 1},
	}
}

// §5.1 — CAS WINS. The guarded update matches, so the commit lands with the audit
// row beside it, and the receipt reports both.
func TestEmuPreconditionCASWins(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		casOp(7, 8),
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "shipped by user X"}},
	}, false, "")
	if err != nil {
		t.Fatalf("a satisfied precondition refused the commit: %v", err)
	}
	if receipt.RowsByTable["accounts"] != 1 || receipt.RowsByTable["audit_log"] != 1 {
		t.Fatalf("receipt = %v, want one row in each table", receipt.RowsByTable)
	}
	if receipt.CommitTimestamp.IsZero() {
		t.Error("the receipt carries no commit timestamp")
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(8)}); n != 1 {
		t.Fatalf("the account is not at version 8; the winning CAS did not persist")
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Fatalf("audit_log holds %d rows, want 1", n)
	}
}

// §5.2 — CAS LOSES, AND TAKES THE COMMIT WITH IT. This is the defect
// TestEmuUnconditionalCommitLetsANoOpUpdateThrough pins, now refused: the same
// commit against a row someone else has moved writes NOTHING, rather than landing
// an audit row that describes a state change that never happened.
func TestEmuPreconditionCASLosesAndRollsBackTheCommit(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		casOp(99, 100), // stale: someone else won the race
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "shipped by user X"}},
	}, false, "")
	if err == nil {
		t.Fatal("a lost compare-and-set committed")
	}
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("err = %v, want ErrPreconditionFailed", err)
	}

	// The failure carries enough for an optimistic-concurrency loop to act on
	// without reading prose.
	var pe *PreconditionError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PreconditionError", err)
	}
	if pe.OpIndex != 0 || pe.Table != "accounts" || pe.Kind != ExpectExactly || pe.Expected != 1 || pe.Observed != 0 {
		t.Fatalf("detail = %+v, want operation 0 on accounts expecting exactly 1 and observing 0", pe)
	}
	// LOGICAL table name only: a minted physical identifier must never reach a
	// caller, and neither must a table outside this dataset.
	if strings.Contains(pe.Error(), MintTableName("e1", "acme.prod", "accounts")) {
		t.Errorf("the failure discloses a physical identifier: %v", pe)
	}

	// NEITHER half persisted.
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 0 {
		t.Fatalf("audit_log holds %d rows; the other table's insert survived a refused commit", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "version", Op: OpEquals, Value: int64(7)}); n != 1 {
		t.Fatal("the account moved off version 7; the refused update was applied")
	}
}

// §5.3 — DELETE-IF-EXISTS. at_least_one fails when the row is already gone and
// succeeds when it is not; today a DELETE matching nothing reports success for a
// deletion that removed nothing.
func TestEmuPreconditionDeleteIfExists(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	del := func(id string) (*CommitReceipt, error) {
		return s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
			{Table: "accounts", Type: OpDelete,
				Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: id}},
				Expect: &RowExpectation{Kind: ExpectAtLeastOne}},
		}, false, "")
	}

	// The row is not there.
	_, err := del("nonexistent")
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("delete-if-exists on a missing row: err = %v, want ErrPreconditionFailed", err)
	}
	var pe *PreconditionError
	if errors.As(err, &pe); pe == nil || pe.Kind != ExpectAtLeastOne || pe.Observed != 0 {
		t.Fatalf("detail = %+v, want at-least-one observing 0", pe)
	}

	// The row is there.
	r, err := del("a1")
	if err != nil {
		t.Fatalf("delete-if-exists on a present row: %v", err)
	}
	if r.RowsByTable["accounts"] != 1 {
		t.Fatalf("delete affected %d rows, want 1", r.RowsByTable["accounts"])
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts"); n != 0 {
		t.Fatalf("accounts holds %d rows after a satisfied delete, want 0", n)
	}

	// And now it is gone, so the same request fails — which is the point.
	if _, err := del("a1"); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("repeating the delete: err = %v, want ErrPreconditionFailed", err)
	}
}

// §5.4 — ASSERT-ABSENCE. exactly: 0 is a real precondition and is distinguishable
// from no precondition at all. This is the presence test D1 exists for: encoded as
// a bare int64, "exactly zero" would be the same bytes as "unset" and would
// silently do nothing.
func TestEmuPreconditionAssertAbsence(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	// Nothing matches the predicate, so the expectation holds and the commit lands.
	absent := []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:    map[string]any{"status": "frozen"},
			Where:  []Predicate{{Column: "status", Op: OpEquals, Value: "closed"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 0}},
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-1", "note": "no closed accounts"}},
	}
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, absent, false, ""); err != nil {
		t.Fatalf("assert-absence over data where nothing matches: %v", err)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Fatalf("audit_log holds %d rows, want 1", n)
	}

	// Now a row DOES match, and the same request is refused. A bare-integer
	// encoding would have read this as "no precondition" and committed.
	present := []RowOp{
		{Table: "accounts", Type: OpUpdate,
			Row:    map[string]any{"status": "frozen"},
			Where:  []Predicate{{Column: "status", Op: OpEquals, Value: "open"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 0}},
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "log-2", "note": "never written"}},
	}
	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, present, false, "")
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("assert-absence over data where a row matches: err = %v, want ErrPreconditionFailed", err)
	}
	var pe *PreconditionError
	if errors.As(err, &pe); pe == nil || pe.Expected != 0 || pe.Observed != 1 {
		t.Fatalf("detail = %+v, want expected 0 observed 1", pe)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 1 {
		t.Fatalf("audit_log holds %d rows; the refused commit's insert landed", n)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "open"}); n != 1 {
		t.Fatal("the account was frozen by a refused commit")
	}
}

// §5.5 — REFUSED PLACEMENT. An expectation on INSERT, on UPSERT, and on a
// managed-vector UPSERT is an invalid argument in every case, refused before any
// transaction opens, with nothing written.
//
// The managed-vector case is the one worth having: that path DOES observe a count,
// so it would be technically checkable — and is refused anyway, because validity
// must not depend on whether a table happens to declare a vector column. The same
// logical operation is accepted or refused identically across tables.
func TestEmuPreconditionRefusedOnPredictedCounts(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	accounts := declareEmuAccounts(t, s, "e1", "acme.prod")
	audit := declareEmuAudit(t, s, "e1", "acme.prod")

	// A table whose vector column names a source column, so an omitted vector is
	// GENERATED — the path that runs as DML and observes a count.
	docs := declareEmuSimple(t, s, "e1", "acme.prod", &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 4, SourceColumn: "body"},
		},
		PrimaryKey: []string{"doc_id"},
	}, 4)
	res := NewResolver([]*Table{accounts, audit, docs})

	one := &RowExpectation{Kind: ExpectExactly, Count: 1}
	for _, tc := range []struct {
		name string
		op   RowOp
	}{
		{"insert", RowOp{Table: "accounts", Type: OpInsert,
			Row: map[string]any{"account_id": "a2", "status": "open", "version": int64(1)}, Expect: one}},
		{"upsert", RowOp{Table: "accounts", Type: OpUpsert,
			Row: map[string]any{"account_id": "a3", "status": "open", "version": int64(1)}, Expect: one}},
		// The managed-vector variant. It reaches txn.Update and so has a real
		// observed count, and is refused all the same.
		{"managed-vector upsert", RowOp{Table: "docs", Type: OpUpsert,
			Row: map[string]any{"doc_id": "d1", "body": "x"}, Expect: one}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The valid operation comes FIRST, so a rejection that happened after the
			// transaction opened would leave this row behind.
			_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
				{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "would-land", "note": "n"}},
				tc.op,
			}, false, "")
			if !errors.Is(err, ErrInvalidQuery) {
				t.Fatalf("err = %v, want ErrInvalidQuery", err)
			}
			// Refused BEFORE the transaction: the emulator registers no embedding
			// model, so a managed-vector write that actually opened one would fail
			// with a model error instead of this.
			if errors.Is(err, ErrPreconditionFailed) {
				t.Error("the expectation was evaluated rather than refused")
			}
			if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 0 {
				t.Fatalf("audit_log holds %d rows; a refused commit opened a transaction and wrote", n)
			}
		})
	}
}

// §5.6 — BUFFERED MUTATIONS DO NOT SURVIVE. The failing expectation is evaluated
// AFTER an insert has already been buffered in the same transaction, and across
// the mutation/DML split nothing is persisted.
func TestEmuPreconditionRollsBackBufferedMutations(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedAccount(t, s, 7)

	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "audit_log", Type: OpInsert, Row: map[string]any{"audit_id": "buffered-first", "note": "n"}},
		casOp(99, 100), // fails, after the mutation above is already buffered
	}, false, "")
	if !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("err = %v, want ErrPreconditionFailed", err)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "audit_log"); n != 0 {
		t.Fatalf("audit_log holds %d rows; a mutation buffered before the failing expectation was applied", n)
	}
}

// A precondition is over the operation's OWN effect, not over its table's total.
// Two updates to one table each answer for themselves — the distinction is
// invisible until a commit carries two, and getting it wrong (evaluating against
// the accumulated per-table count) would make the second one's expectation depend
// on the first one's effect.
func TestEmuPreconditionIsPerOperationNotPerTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	accounts := declareEmuAccounts(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{accounts})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a1", "status": "open", "version": int64(1)}},
		{Table: "accounts", Type: OpInsert, Row: map[string]any{"account_id": "a2", "status": "open", "version": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// Two updates, each expecting exactly one row. Against an accumulated per-table
	// count the second would observe 2 and fail.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpUpdate, Row: map[string]any{"status": "x"},
			Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 1}},
		{Table: "accounts", Type: OpUpdate, Row: map[string]any{"status": "y"},
			Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: "a2"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 1}},
	}, false, ""); err != nil {
		t.Fatalf("two single-row updates in one commit: %v", err)
	}

	// And fail-fast: the SECOND operation's failure names the second operation,
	// proving the first was evaluated and passed rather than short-circuited.
	_, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "accounts", Type: OpUpdate, Row: map[string]any{"status": "z"},
			Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: "a1"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 1}},
		{Table: "accounts", Type: OpUpdate, Row: map[string]any{"status": "z"},
			Where:  []Predicate{{Column: "account_id", Op: OpEquals, Value: "gone"}},
			Expect: &RowExpectation{Kind: ExpectExactly, Count: 1}},
	}, false, "")
	var pe *PreconditionError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want a *PreconditionError", err)
	}
	if pe.OpIndex != 1 {
		t.Fatalf("the failure names operation %d, want 1", pe.OpIndex)
	}
	if n := countRows(t, s, res, "e1", "acme.prod", "accounts",
		Predicate{Column: "status", Op: OpEquals, Value: "z"}); n != 0 {
		t.Fatal("the first operation's effect survived the second's failure")
	}
}
