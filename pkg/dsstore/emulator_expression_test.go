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

// add-column-expressions §4 - the failure modes, against a real backend.
//
// These are emulator tests rather than compiler tests because every property here
// is about what SPANNER does with the statement we emit: whether an overflow
// aborts, whether an unmatched predicate is silent, and whether the rest of the
// commit rolls back with it. A unit test could only assert the SQL we hoped would
// behave this way.

const maxInt64 = int64(9223372036854775807)

// declareEmuCounters is the fixture the capability is FOR: a NOT NULL INT64
// counter beside a ledger of the facts that move it.
func declareEmuCounters(t *testing.T, s *Store, ent, ds string) (*Table, *Table) {
	t.Helper()
	totals := declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "totals",
		Columns: []ColumnDecl{
			{Name: "account_id", Type: TypeString},
			{Name: "total", Type: TypeInt64},
		},
		PrimaryKey: []string{"account_id"},
	}, 0)
	ledger := declareEmuSimple(t, s, ent, ds, &TableDecl{
		Name: "ledger",
		Columns: []ColumnDecl{
			{Name: "entry_id", Type: TypeString},
			{Name: "account_id", Type: TypeString, Nullable: true},
			{Name: "amount", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"entry_id"},
	}, 0)
	return totals, ledger
}

func seedCounter(t *testing.T, s *Store, start int64) Resolver {
	t.Helper()
	mustInsert(t, s, "e1", "acme.prod")
	totals, ledger := declareEmuCounters(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{totals, ledger})
	if _, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "totals", Type: OpInsert, Row: map[string]any{"account_id": "a-1", "total": start}},
	}, false, ""); err != nil {
		t.Fatalf("seed counter: %v", err)
	}
	return res
}

func readCounter(t *testing.T, s *Store) int64 {
	t.Helper()
	client, err := s.dataPlane(context.Background(), emuDBPath())
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	row, err := client.Single().ReadRow(context.Background(),
		MintTableName("e1", "acme.prod", "totals"), spanner.Key{"e1", "acme.prod", "a-1"}, []string{"total"})
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	var v int64
	if err := row.Column(0, &v); err != nil {
		t.Fatalf("scan counter: %v", err)
	}
	return v
}

func incr(n int64) RowOp {
	return RowOp{
		Table: "totals", Type: OpUpdate,
		SetExpressions: map[string]ColumnExpression{
			"total": {Column: "total", Operator: ExprAdd, Operand: n},
		},
		Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
	}
}

// The headline: an increment with no prior read and no compare-and-set.
func TestEmuExpressionIncrementsWithoutARead(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, 100)
	provisionCommitKeys(t, s, 1)

	receipt, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res,
		[]RowOp{incr(1200)}, false, "k-incr")
	if err != nil {
		t.Fatalf("increment: %v", err)
	}
	if receipt.RowsByTable["totals"] != 1 {
		t.Errorf("receipt = %v, want one affected row", receipt.RowsByTable)
	}
	if got := readCounter(t, s); got != 1300 {
		t.Errorf("counter = %d, want 1300", got)
	}
}

// The spec's rollup scenario: a fact and the counter it moves land together, so no
// reader can see one without the other.
func TestEmuFactAndRollupCommitTogether(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, 0)
	provisionCommitKeys(t, s, 1)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "ledger", Type: OpInsert, Row: map[string]any{"entry_id": "e-1", "account_id": "a-1", "amount": int64(500)}},
		incr(500),
	}, false, "k-rollup")
	if err != nil {
		t.Fatalf("fact+rollup commit: %v", err)
	}
	if got := readCounter(t, s); got != 500 {
		t.Errorf("rollup = %d, want 500", got)
	}
}

// §4.3 - an overflowing result aborts the WHOLE commit with a typed error, and
// nothing wrapped or saturated is stored.
//
// Per §1.1 the backend already reports OutOfRange, so this asserts the code
// SURVIVES rather than that we translate it: a flattening to Internal somewhere in
// the path would turn a precise, actionable refusal into an opaque one.
func TestEmuExpressionOverflowAbortsWholeCommit(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, maxInt64)
	provisionCommitKeys(t, s, 1)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{
		// A second operation in a DIFFERENT table, to prove the abort is whole-commit
		// rather than per-operation.
		{Table: "ledger", Type: OpInsert, Row: map[string]any{"entry_id": "e-overflow", "account_id": "a-1", "amount": int64(1)}},
		incr(1),
	}, false, "k-overflow")
	if err == nil {
		t.Fatal("an overflowing increment committed; it must abort")
	}
	if !errors.Is(err, ErrArithmeticOverflow) {
		t.Errorf("overflow is not classified; the service would flatten it to Internal: %v", err)
	}
	// Nothing wrapped, nothing saturated.
	if got := readCounter(t, s); got != maxInt64 {
		t.Errorf("counter = %d after an overflowing increment, want it untouched at %d", got, maxInt64)
	}
	// And the other table's row is gone with it.
	client, cerr := s.dataPlane(context.Background(), emuDBPath())
	if cerr != nil {
		t.Fatalf("data-plane client: %v", cerr)
	}
	_, rerr := client.Single().ReadRow(context.Background(),
		MintTableName("e1", "acme.prod", "ledger"), spanner.Key{"e1", "acme.prod", "e-overflow"}, []string{"entry_id"})
	if spanner.ErrCode(rerr) != codes.NotFound {
		t.Errorf("the ledger row survived a commit that aborted (read err = %v)", rerr)
	}
}

// Underflow is the same rule from the other end - SUBTRACT past the floor.
func TestEmuExpressionUnderflowAborts(t *testing.T) {
	s := newEmuStore(t)
	const minInt64 = int64(-9223372036854775808)
	res := seedCounter(t, s, minInt64)
	provisionCommitKeys(t, s, 1)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{{
		Table: "totals", Type: OpUpdate,
		SetExpressions: map[string]ColumnExpression{
			"total": {Column: "total", Operator: ExprSubtract, Operand: int64(1)},
		},
		Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
	}}, false, "k-underflow")
	if err == nil {
		t.Fatal("an underflowing decrement committed; it must abort")
	}
	if !errors.Is(err, ErrArithmeticOverflow) {
		t.Errorf("underflow is not classified as an arithmetic overflow: %v", err)
	}
	if got := readCounter(t, s); got != minInt64 {
		t.Errorf("counter = %d after an underflowing decrement, want it untouched", got)
	}
}

// §4.4 - BOTH halves of the documented pattern, because the pattern is only proven
// if the unguarded case is shown to be the silent one.
func TestEmuIncrementOfAnAbsentRow(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, 100)
	provisionCommitKeys(t, s, 1)
	ctx := context.Background()

	missing := func() RowOp {
		return RowOp{
			Table: "totals", Type: OpUpdate,
			SetExpressions: map[string]ColumnExpression{
				"total": {Column: "total", Operator: ExprAdd, Operand: int64(50)},
			},
			// No such account.
			Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "nobody"}},
		}
	}

	// Without a precondition: zero rows, and the commit SUCCEEDS. This is the sharp
	// edge - the increment vanished and the receipt is the only trace.
	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{missing()}, false, "k-absent-unguarded")
	if err != nil {
		t.Fatalf("unguarded increment of an absent row errored; it must be a silent no-op: %v", err)
	}
	if receipt.RowsByTable["totals"] != 0 {
		t.Errorf("receipt = %v, want zero affected rows", receipt.RowsByTable)
	}
	// No row was created to receive it.
	client, _ := s.dataPlane(ctx, emuDBPath())
	_, rerr := client.Single().ReadRow(ctx,
		MintTableName("e1", "acme.prod", "totals"), spanner.Key{"e1", "acme.prod", "nobody"}, []string{"total"})
	if spanner.ErrCode(rerr) != codes.NotFound {
		t.Errorf("an absent row was implicitly created (read err = %v)", rerr)
	}

	// WITH the precondition: the same commit is refused, so the missing target is
	// reported rather than absorbed. This is the pairing the docs must recommend.
	guarded := missing()
	guarded.Expect = &RowExpectation{Kind: ExpectExactly, Count: 1}
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{guarded}, false, "k-absent-guarded"); err == nil {
		t.Fatal("a guarded increment of an absent row committed; expect must make it loud")
	}

	// The real counter was never touched by either attempt.
	if got := readCounter(t, s); got != 100 {
		t.Errorf("counter = %d, want it untouched at 100", got)
	}
}

// §5.1 - an expression commit with no key is refused BEFORE a transaction opens.
func TestEmuExpressionCommitRequiresAKey(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, 100)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res,
		[]RowOp{incr(50)}, false, "")
	if err == nil {
		t.Fatal("an unkeyed expression commit was accepted; a resend could double-apply it")
	}
	if !errors.Is(err, ErrInvalidQuery) {
		t.Errorf("want ErrInvalidQuery (InvalidArgument at the wire), got %v", err)
	}
	// Refused before anything ran: the counter is untouched.
	if got := readCounter(t, s); got != 100 {
		t.Errorf("counter = %d; the refused commit must have written nothing", got)
	}
}

// §5.2 - the rule is scoped to the write that needs it. A commit of absolute values
// still needs no key, so this capability changes nothing for an existing caller.
func TestEmuAbsoluteValueCommitStillNeedsNoKey(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, 100)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res, []RowOp{{
		Table: "totals", Type: OpUpdate,
		Row:   map[string]any{"total": int64(4242)},
		Where: []Predicate{{Column: "account_id", Op: OpEquals, Value: "a-1"}},
	}}, false, "")
	if err != nil {
		t.Fatalf("an unkeyed absolute-value commit was refused: %v", err)
	}
	if got := readCounter(t, s); got != 4242 {
		t.Errorf("counter = %d, want 4242", got)
	}
}

// §5.3 - the end-to-end property the rule exists for. The mechanism belongs to
// add-commit-idempotency; the TEST belongs here, because this is the change that
// made a double application possible in the first place.
func TestEmuKeyedIncrementResentAppliesOnce(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	res := seedCounter(t, s, 100)
	provisionCommitKeys(t, s, 1)

	first, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{incr(50)}, false, "incr-key-1")
	if err != nil {
		t.Fatalf("first increment: %v", err)
	}
	if got := readCounter(t, s); got != 150 {
		t.Fatalf("counter = %d after the first increment, want 150", got)
	}

	// The caller never learned the outcome and resends the identical request.
	second, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{incr(50)}, false, "incr-key-1")
	if err != nil {
		t.Fatalf("resend: %v", err)
	}
	if got := readCounter(t, s); got != 150 {
		t.Errorf("counter = %d after a resend, want 150 - the increment applied twice", got)
	}
	// And the resend is answered from the original receipt rather than a fresh one.
	if second.RowsByTable["totals"] != first.RowsByTable["totals"] {
		t.Errorf("resend receipt %v != original %v", second.RowsByTable, first.RowsByTable)
	}
	if !second.CommitTimestamp.Equal(first.CommitTimestamp) {
		t.Errorf("resend reported a new commit timestamp; it must replay the original")
	}
}

// §4.3 at the classification boundary: the overflow carries a sentinel the service
// maps to OutOfRange, rather than falling through to a generic Internal.
func TestEmuOverflowIsTypedNotGeneric(t *testing.T) {
	s := newEmuStore(t)
	res := seedCounter(t, s, maxInt64)
	provisionCommitKeys(t, s, 1)

	_, err := s.CommitData(context.Background(), emuDBPath(), "e1", "acme.prod", res,
		[]RowOp{incr(1)}, false, "overflow-key")
	if err == nil {
		t.Fatal("an overflowing increment committed")
	}
	if !errors.Is(err, ErrArithmeticOverflow) {
		t.Errorf("overflow is not classified; the service would flatten it to Internal: %v", err)
	}
	msg := err.Error()
	// The message names the column and the caller's own operand, which Spanner's
	// own message does not.
	if !strings.Contains(msg, "total = total + 1") {
		t.Errorf("message does not name the assignment responsible: %v", err)
	}

	// And it carries NOTHING from the backend. classifyOverflow selects on the status
	// CODE, so appending the backend's string would rest the platform's
	// "a minted physical identifier never leaves here" rule on Spanner's message
	// format. These assertions are what keeps that decision from being undone.
	if strings.Contains(msg, "int64 overflow") {
		t.Errorf("Spanner's own message text reached the caller: %v", err)
	}
	// The stored value must not leak: a principal may hold write without read, and
	// the backend's message states the operand it was added to.
	if strings.Contains(msg, "9223372036854775807") {
		t.Errorf("the column's stored value reached the caller: %v", err)
	}
	// A minted physical identifier must never leave the platform.
	if phys := MintTableName("e1", "acme.prod", "totals"); strings.Contains(msg, phys) {
		t.Errorf("minted physical table name %q reached the caller: %v", phys, err)
	}
}

// An OutOfRange from something OTHER than an expression must NOT be relabelled as an
// arithmetic overflow - a confident wrong answer is worse than a generic one.
func TestOverflowClassificationIsScopedToExpressions(t *testing.T) {
	plain := status.Error(codes.OutOfRange, "some other range error")
	op := RowOp{Table: "totals", Type: OpUpdate, Row: map[string]any{"total": int64(1)}}
	if got := classifyOverflow(op, plain); errors.Is(got, ErrArithmeticOverflow) {
		t.Error("an OutOfRange on an operation with no expression was labelled an arithmetic overflow")
	}
	// And a non-OutOfRange error on an expression op passes through untouched.
	other := status.Error(codes.NotFound, "nope")
	exprOp := RowOp{Table: "totals", Type: OpUpdate, SetExpressions: map[string]ColumnExpression{
		"total": {Column: "total", Operator: ExprAdd, Operand: int64(1)},
	}}
	if got := classifyOverflow(exprOp, other); errors.Is(got, ErrArithmeticOverflow) {
		t.Error("a NotFound was labelled an arithmetic overflow")
	}
}
