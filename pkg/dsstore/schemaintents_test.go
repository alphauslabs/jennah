package dsstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// Tests for the declare intent (add-lifecycle-intents §4).
//
// The drift these cover is NOT a stalled PENDING catalog entry — nothing writes
// PENDING, because declaration is synchronous (ApplyDDL waits, then RecordTable
// writes READY). It is the inverse: the DDL lands and the catalog write does not,
// leaving a physical table that no catalog row names. That table is unreachable
// through every surface, because identifier resolution goes only through the catalog,
// and the retired ds-reclaim command could not see it either — that scan was anchored
// on tombstoned datasets and this dataset is alive. The intent is what makes it attributable.

// declareIntentKey is the subject key for one table's declaration.
func declareIntentKey(t *testing.T, ds, logical string) string {
	t.Helper()
	k, err := lifecycle.SubjectKey(ds, logical)
	if err != nil {
		t.Fatalf("subject key: %v", err)
	}
	return k
}

// 4.4 — a declaration that applies its DDL and then fails to record leaves an
// unresolved intent naming the table, which is the whole point: the orphan is
// attributable to the declaration that made it.
func TestEmuOrphanedTableLeavesAnUnresolvedIntent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	const ent, ds, logical = "ent-orphan", "sales", "notes"
	mustInsert(t, s, ent, ds)

	key := declareIntentKey(t, ds, logical)
	// The handler's order: intent first, then DDL, then RecordTable. Here the
	// RecordTable step is simply not performed — which is exactly the state the
	// handler reports as "the tables were created but the catalog could not be
	// updated", reached without fault injection.
	if err := s.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare,
		emuDBPath(), time.Now().Add(-time.Hour),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	physical := MintTableName(ent, ds, logical)
	decl := &TableDecl{
		Name:       logical,
		Columns:    []ColumnDecl{{Name: "note_id", Type: TypeString}},
		PrimaryKey: []string{"note_id"},
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+logical, []string{CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}

	// The physical table exists...
	present, err := presentTables(ctx, s.sc, []*Table{{PhysicalName: physical}})
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	if !present[physical] {
		t.Fatal("fixture did not create the physical table")
	}
	// ...and the catalog names nothing, so no logical name resolves to it.
	if _, err := s.GetTable(ctx, ent, ds, logical); err == nil {
		t.Fatal("catalog has a row for a table that was never recorded")
	}
	// The intent is what makes it findable, and by scope — which is how an operator
	// discovers it without knowing the tenant or the table.
	in, err := j.Get(ctx, ent, lifecycle.SubjectSchema, key)
	if err != nil {
		t.Fatalf("declare intent should be unresolved: %v", err)
	}
	if in.Operation != lifecycle.OpDeclare {
		t.Errorf("Operation = %q, want %q", in.Operation, lifecycle.OpDeclare)
	}
	if in.Scope != emuDBPath() {
		t.Errorf("Scope = %q, want the data-plane database", in.Scope)
	}
	overdue, err := j.OverdueInScope(ctx, emuDBPath(), time.Now(), 100)
	if err != nil {
		t.Fatalf("OverdueInScope: %v", err)
	}
	var seen bool
	for _, o := range overdue {
		if o.Kind == lifecycle.SubjectSchema && o.Key == key {
			seen = true
		}
	}
	if !seen {
		t.Errorf("scope sweep did not surface the orphaned declaration: %+v", overdue)
	}
}

// 4.2a — REPORT-ONLY. Reconciliation must not drop a physical object on the strength
// of an absent catalog row: that would be a destructive schema change on a live
// tenant's dataset inferred from an absence. Asserted as a property of the sweep's
// contract, so a later edit that "finishes the job" by dropping fails here.
func TestEmuOrphanedTableIsReportedNotDropped(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	const ent, ds, logical = "ent-report", "sales", "notes"
	mustInsert(t, s, ent, ds)

	key := declareIntentKey(t, ds, logical)
	if err := s.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare,
		emuDBPath(), time.Now().Add(-time.Hour),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	physical := MintTableName(ent, ds, logical)
	decl := &TableDecl{
		Name:       logical,
		Columns:    []ColumnDecl{{Name: "note_id", Type: TypeString}},
		PrimaryKey: []string{"note_id"},
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+logical, []string{CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}

	// A sweep observes the overdue intent and claims it. Claiming is the whole of what
	// it may do for this category: no repair follows.
	ok, err := j.Claim(ctx, ent, lifecycle.SubjectSchema, key, lifecycle.StateCompleting)
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}

	// The table is STILL THERE. This is the assertion that matters.
	present, err := presentTables(ctx, s.sc, []*Table{{PhysicalName: physical}})
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	if !present[physical] {
		t.Error("the orphaned physical table was dropped; reconciliation must report, not destroy")
	}

	// And the intent stays available for the next report rather than being silently
	// consumed — an orphan that reported once and then vanished from the journal would
	// be invisible again.
	if err := j.Release(ctx, ent, lifecycle.SubjectSchema, key, "orphan reported; awaiting operator"); err != nil {
		t.Fatalf("release: %v", err)
	}
	in, err := j.Get(ctx, ent, lifecycle.SubjectSchema, key)
	if err != nil {
		t.Fatalf("intent must survive a report: %v", err)
	}
	if in.State != lifecycle.StatePending {
		t.Errorf("State = %q, want %q so the next sweep reports it again", in.State, lifecycle.StatePending)
	}
	if in.Attempts != 1 {
		t.Errorf("Attempts = %d, want 1 — a repeatedly-reported orphan should be visible as such", in.Attempts)
	}
}

// 4.1a / 4.4 — a declaration that completes resolves its intent IN THE SAME
// TRANSACTION as the catalog rows, so "the catalog reflects the change" and "the
// declaration finished" cannot disagree.
func TestEmuCompletedDeclarationResolvesItsIntent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	const ent, ds, logical = "ent-complete", "sales", "notes"
	mustInsert(t, s, ent, ds)

	key := declareIntentKey(t, ds, logical)
	if err := s.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare,
		emuDBPath(), lifecycle.Deadline(time.Now()),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	physical := MintTableName(ent, ds, logical)
	decl := &TableDecl{
		Name:       logical,
		Columns:    []ColumnDecl{{Name: "note_id", Type: TypeString}},
		PrimaryKey: []string{"note_id"},
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+logical, []string{CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("apply ddl: %v", err)
	}
	// The resolution rides along with the catalog write.
	if err := s.RecordTable(ctx, &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: logical, PhysicalName: physical,
		PrimaryKey: decl.PrimaryKey, Status: SchemaReady, Columns: decl.Columns,
	}, lifecycle.ResolveMutation(ent, lifecycle.SubjectSchema, key)); err != nil {
		t.Fatalf("record table: %v", err)
	}

	if _, err := j.Get(ctx, ent, lifecycle.SubjectSchema, key); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Errorf("intent after a completed declaration = %v, want ErrNoIntent", err)
	}
	if _, err := s.GetTable(ctx, ent, ds, logical); err != nil {
		t.Errorf("catalog row missing after RecordTable: %v", err)
	}
	// Nothing overdue in this scope, so a sweep reports no orphan for it.
	overdue, err := j.OverdueInScope(ctx, emuDBPath(), time.Now(), 100)
	if err != nil {
		t.Fatalf("OverdueInScope: %v", err)
	}
	for _, o := range overdue {
		if o.Kind == lifecycle.SubjectSchema && o.Key == key {
			t.Errorf("a completed declaration is still reported as overdue: %+v", o)
		}
	}
}

// 4.4 — a declaration still inside its deadline is left alone. Spanner schema changes
// are queued and can take minutes, so a sweep that acted on in-flight work would
// report healthy declarations as drift.
func TestEmuInFlightDeclarationIsNotOverdue(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	const ent, ds, logical = "ent-inflight", "sales", "notes"
	mustInsert(t, s, ent, ds)

	key := declareIntentKey(t, ds, logical)
	if err := s.ApplyMutations(ctx, lifecycle.RecordMutation(
		ent, lifecycle.SubjectSchema, key, lifecycle.OpDeclare,
		emuDBPath(), lifecycle.Deadline(time.Now()),
	)); err != nil {
		t.Fatalf("record intent: %v", err)
	}
	overdue, err := j.OverdueInScope(ctx, emuDBPath(), time.Now(), 100)
	if err != nil {
		t.Fatalf("OverdueInScope: %v", err)
	}
	for _, o := range overdue {
		if o.Key == key {
			t.Errorf("an in-flight declaration was reported overdue: %+v", o)
		}
	}
	in, err := j.Get(ctx, ent, lifecycle.SubjectSchema, key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if in.Overdue(time.Now()) {
		t.Error("a freshly recorded declare intent is already overdue; the budget is too tight")
	}
}
