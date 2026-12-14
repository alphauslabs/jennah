package dsstore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// Tests for the teardown's durable-intent behavior (add-lifecycle-intents §3).
//
// The state under test is the one that used to be unrecoverable: a dataset in
// DELETING whose teardown stopped. It is reached here WITHOUT killing anything,
// because that is how it actually happened in production on 2026-08-08 —
// DeleteDataset returned a handled error, dropped nothing, and left DELETING on
// purpose. Marking DELETING and then not finishing is a faithful reproduction, not a
// shortcut around fault injection.

// strandTeardown marks a dataset DELETING with a destroy intent and stops there,
// exactly as a teardown that failed at its first step leaves things. deadline is
// explicit so a test can strand something already overdue.
func strandTeardown(t *testing.T, s *Store, d *Dataset, deadline time.Time) {
	t.Helper()
	intent := lifecycle.RecordMutation(
		d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID,
		lifecycle.OpDelete, d.Database, deadline,
	)
	if err := s.SetDatasetStatus(context.Background(), d.EnterpriseID, d.DatasetID,
		StatusDeleting, "teardown in progress", intent); err != nil {
		t.Fatalf("strand teardown: %v", err)
	}
}

// 3.5 — the intent and the status move in ONE commit, and a teardown that stops
// leaves both behind for the sweep to find.
func TestEmuStrandedTeardownLeavesAnOverdueIntent(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	d := teardownFixture(t, s, "ent-strand", "sales", 3)

	past := time.Now().Add(-time.Hour)
	strandTeardown(t, s, d, past)

	// The directory row is in DELETING and NOT tombstoned — which is exactly the
	// state the retired ds-reclaim command's `WHERE DeletedAt IS NOT NULL` scan could
	// not see, and the whole reason the intent has to exist.
	_, deletedAt, found, err := s.readDatasetRow(ctx, readStrong, d.EnterpriseID, d.DatasetID)
	if err != nil {
		t.Fatalf("read directory row: %v", err)
	}
	if !found {
		t.Fatal("directory row is gone; a stranded teardown must leave it")
	}
	if deletedAt.Valid {
		t.Error("directory row is tombstoned; a failed teardown must not tombstone")
	}

	in, err := j.Get(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID)
	if err != nil {
		t.Fatalf("intent should exist for a stranded teardown: %v", err)
	}
	if in.Operation != lifecycle.OpDelete {
		t.Errorf("Operation = %q, want %q", in.Operation, lifecycle.OpDelete)
	}
	if in.Scope != d.Database {
		t.Errorf("Scope = %q, want the data-plane database %q", in.Scope, d.Database)
	}
	if !in.Overdue(time.Now()) {
		t.Error("intent is not overdue; the sweep would not pick it up")
	}

	// And the sweep's read finds it by scope, across tenants, which is how an
	// operator discovers it without knowing who owns it.
	overdue, err := j.OverdueInScope(ctx, d.Database, time.Now(), 100)
	if err != nil {
		t.Fatalf("OverdueInScope: %v", err)
	}
	var seen bool
	for _, o := range overdue {
		if o.Enterprise == d.EnterpriseID && o.Key == d.DatasetID {
			seen = true
		}
	}
	if !seen {
		t.Errorf("scope sweep did not surface the stranded teardown: %+v", overdue)
	}
}

// 3.5 — FinishTeardown drives a stranded dataset to its terminal state, resolves the
// intent in the same commit as the tombstone, and is safe to run twice.
func TestEmuFinishTeardownCompletesAndResolves(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	j := lifecycle.New(s.sc)
	d := teardownFixture(t, s, "ent-finish", "sales", 4)
	physical := MintTableName(d.EnterpriseID, d.DatasetID, "notes")

	strandTeardown(t, s, d, time.Now().Add(-time.Hour))

	resolve := lifecycle.ResolveMutation(d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID)
	dropped, held, err := s.FinishTeardown(ctx, d, resolve)
	if err != nil {
		t.Fatalf("FinishTeardown: %v", err)
	}
	if dropped != 1 {
		t.Errorf("dropped = %d, want 1", dropped)
	}
	if len(held) != 1 || held[0] != "notes" {
		t.Errorf("held = %v, want [notes]", held)
	}

	// The physical table is gone, not emptied.
	present, err := presentTables(ctx, s.sc, []*Table{{PhysicalName: physical}})
	if err != nil {
		t.Fatalf("presentTables: %v", err)
	}
	if present[physical] {
		t.Error("physical table survived the resumed teardown")
	}
	// The directory row is tombstoned.
	if _, err := s.GetDataset(ctx, d.EnterpriseID, d.DatasetID); !errors.Is(err, ErrDatasetNotFound) {
		t.Errorf("GetDataset after teardown = %v, want ErrDatasetNotFound", err)
	}
	// And the intent is gone — resolved in the tombstone's commit, so "finished" and
	// "resolved" cannot disagree.
	if _, err := j.Get(ctx, d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Errorf("intent after teardown = %v, want ErrNoIntent", err)
	}

	// Twice. The sweep may reach a dataset the handler already finished, or two
	// sweeps may overlap, so convergence matters more than the second call's counts.
	if _, _, err := s.FinishTeardown(ctx, d, resolve); err != nil {
		t.Fatalf("second FinishTeardown: %v", err)
	}
}

// 3.6 — the teardown must not be weakened by having a second finisher. A teardown
// completed by the resume path drops EVERY table the dataset holds, exactly as a
// first-attempt teardown would.
//
// This test used to assert the erasure receipt's per-table row counts, which is how
// it happened to cover the multi-table case. drop-erasure-counts removed those
// counts, so the assertion is re-anchored on the property that actually mattered:
// the physical objects are gone. It reads INFORMATION_SCHEMA rather than the
// catalog, because asking the catalog would only prove the catalog forgot them.
func TestEmuResumedTeardownDropsEveryTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	d := teardownFixture(t, s, "ent-receipt", "sales", 2)
	// A second table, because a single-table fixture is what hid the multi-table
	// teardown defect once already (fix-teardown-multi-table): the loop's second
	// iteration never ran.
	declareSecond(t, s, d, "ledger", 5)

	prefix := datasetPrefix(d.EnterpriseID, d.DatasetID)
	if before := physicalTables(t, s, prefix); len(before) != 2 {
		t.Fatalf("fixture holds %d physical tables, want 2: %v", len(before), before)
	}

	strandTeardown(t, s, d, time.Now().Add(-time.Hour))

	resolve := lifecycle.ResolveMutation(d.EnterpriseID, lifecycle.SubjectDataset, d.DatasetID)
	dropped, present, err := s.FinishTeardown(ctx, d, resolve)
	if err != nil {
		t.Fatalf("FinishTeardown: %v", err)
	}
	if dropped != 2 {
		t.Errorf("dropped = %d, want 2", dropped)
	}
	if len(present) != 2 {
		t.Errorf("present = %v, want both tables held by the database", present)
	}
	if after := physicalTables(t, s, prefix); len(after) != 0 {
		t.Errorf("resumed teardown left physical tables behind: %v", after)
	}
}

// 3.1a — the create path is one transaction, so a create that fails writes NOTHING.
// D3a leans on this to justify having no create intent, so it is pinned rather than
// assumed: a future split of the create into two writes fails here.
func TestEmuFailedCreateLeavesTheDirectoryUntouched(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "ent-create", "sales"

	first := &Dataset{
		EnterpriseID: ent, DatasetID: ds, DisplayName: "original",
		Location: "us-central1", Database: "db-original", Status: StatusActive,
	}
	if err := s.InsertDataset(ctx, first); err != nil {
		t.Fatalf("first insert: %v", err)
	}

	// A conflicting create must be refused AND must leave the live row exactly as it
	// was — not partially overwritten with the loser's placement.
	second := &Dataset{
		EnterpriseID: ent, DatasetID: ds, DisplayName: "overwritten",
		Location: "europe-west1", Database: "db-other", Status: StatusActive,
	}
	if err := s.InsertDataset(ctx, second); !errors.Is(err, ErrDatasetExists) {
		t.Fatalf("second insert = %v, want ErrDatasetExists", err)
	}
	got, err := s.GetDataset(ctx, ent, ds)
	if err != nil {
		t.Fatalf("get after failed create: %v", err)
	}
	if got.DisplayName != "original" || got.Database != "db-original" || got.Location != "us-central1" {
		t.Errorf("a failed create modified the row: %+v", got)
	}

	// And it left no intent behind, because the create path records none — the
	// single transaction is the whole guarantee (D3a).
	j := lifecycle.New(s.sc)
	if _, err := j.Get(ctx, ent, lifecycle.SubjectDataset, ds); !errors.Is(err, lifecycle.ErrNoIntent) {
		t.Errorf("create recorded an intent it does not need: %v", err)
	}
}

// declareSecond declares one more table on an already-registered dataset and commits
// rows into it, so a fixture can hold more than one table.
func declareSecond(t *testing.T, s *Store, d *Dataset, logical string, rows int) {
	t.Helper()
	ctx := context.Background()
	decl := &TableDecl{
		Name: logical,
		Columns: []ColumnDecl{
			{Name: "id", Type: TypeString},
			{Name: "amount", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"id"},
	}
	if err := ValidateTableDecl(decl, 0); err != nil {
		t.Fatalf("validate %s: %v", logical, err)
	}
	physical := MintTableName(d.EnterpriseID, d.DatasetID, logical)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+logical, []string{CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("declare %s: %v", logical, err)
	}
	tbl := &Table{
		EnterpriseID: d.EnterpriseID, DatasetID: d.DatasetID, LogicalName: logical,
		PhysicalName: physical, PrimaryKey: decl.PrimaryKey, Status: SchemaReady,
		Columns: decl.Columns,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record %s: %v", logical, err)
	}
	ops := make([]RowOp, 0, rows)
	for i := 0; i < rows; i++ {
		ops = append(ops, RowOp{Table: logical, Type: OpInsert, Row: map[string]any{
			"id": string(rune('a' + i)), "amount": int64(i),
		}})
	}
	if len(ops) > 0 {
		all, err := s.ListTablesStrong(ctx, d.EnterpriseID, d.DatasetID)
		if err != nil {
			t.Fatalf("list tables: %v", err)
		}
		if _, err := s.CommitData(ctx, emuDBPath(), d.EnterpriseID, d.DatasetID,
			NewResolver(all), ops, false, ""); err != nil {
			t.Fatalf("commit %s rows: %v", logical, err)
		}
	}
}
