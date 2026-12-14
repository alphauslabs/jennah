package dsstore

import (
	"context"
	"testing"
	"time"
)

// Emulator-backed tests for fix-catalog-read-your-writes. They cover the parts the
// unit tests cannot: that the reads really do assemble at one instant against a
// real backend, and that the paths switched to authoritative reads behave when a
// write landed moments before them.
//
// The emulator has ONE replica and therefore no meaningful staleness to lag by, so
// these deliberately do not try to reproduce a lagging read — confirm_test.go covers
// that. What they prove is the other half: that the reads still return the right
// answer, and that the sequences this change exists to protect actually work
// end-to-end.
//
// Run with the Docker emulator recipe documented at the top of emulator_test.go.

// declareNamed applies and records a table under a caller-chosen logical name,
// returning its physical name. Separate from emulator_test.go's declareOrders, which
// is fixed to one shape; these tests need the name and columns to vary.
func declareNamed(t *testing.T, s *Store, ctx context.Context, ent, ds, name string, cols []ColumnDecl) string {
	t.Helper()
	d := &TableDecl{Name: name, Columns: cols, PrimaryKey: []string{cols[0].Name}}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName(ent, ds, d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare "+name,
		[]string{CreateTableDDL(physical, d, ManagedColumnsFor(d.Columns))}); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	if err := s.RecordTable(ctx, &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	return physical
}

// 7.6 — the catalog is assembled at ONE instant. A table is never returned without
// the columns it was declared with, even when declarations are landing concurrently
// with the read.
//
// The old shape — three single-use reads, three instants — could interleave a
// declaration between the table statement and the column statement and hand back a
// table with no columns. Here the read is repeated while a second table is being
// declared over and over, and every table in every result must carry its columns.
func TestEmuCatalogReadIsOneInstant(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)

	declareNamed(t, s, ctx, "e1", "acme.prod", "orders", []ColumnDecl{
		{Name: "order_id", Type: TypeString},
		{Name: "total", Type: TypeInt64, Nullable: true},
	})

	// Churn the catalog while the reads run: each round re-records a second table,
	// which rewrites its parent row and its interleaved column rows.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = s.RecordTable(ctx, &Table{
				EnterpriseID: "e1", DatasetID: "acme.prod",
				LogicalName: "churn", PhysicalName: MintTableName("e1", "acme.prod", "churn"),
				PrimaryKey: []string{"k"}, Status: SchemaReady,
				Columns: []ColumnDecl{{Name: "k", Type: TypeString}, {Name: "v", Type: TypeString, Nullable: true}},
			})
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tables, err := s.ListTables(ctx, "e1", "acme.prod")
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, tbl := range tables {
			if len(tbl.Columns) == 0 {
				t.Fatalf("table %q came back with no columns: the catalog read split across instants", tbl.LogicalName)
			}
		}
	}
}

// The WEAK path is the hot path, and it is the one whose transaction shape is least
// obvious: a single-use max-staleness leading read, then a second transaction pinned
// to that read's instant. Nothing else here exercises it — the other tests either
// read strong or set no bound — so this asserts it executes at all and returns the
// whole catalog, which a mis-specified timestamp bound would not.
func TestEmuWeakCatalogReadExecutesAndIsComplete(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(15 * time.Second)

	declareNamed(t, s, ctx, "e1", "weak.read", "orders", []ColumnDecl{
		{Name: "order_id", Type: TypeString},
		{Name: "total", Type: TypeInt64, Nullable: true},
	})

	// The declaration is newer than the staleness bound, so this may legitimately
	// come back empty — that is the lag this change exists to make confirmable, not
	// a failure. What must hold is that the read EXECUTES, and that any table it does
	// return arrives complete.
	tables, err := s.ListTables(ctx, "e1", "weak.read")
	if err != nil {
		t.Fatalf("weak catalog read failed to execute: %v", err)
	}
	for _, tbl := range tables {
		if len(tbl.Columns) == 0 {
			t.Fatalf("weak read returned table %q without its columns", tbl.LogicalName)
		}
	}
	// And the confirming read behind GetTable resolves it regardless of the lag.
	got, err := s.GetTable(ctx, "e1", "weak.read", "orders")
	if err != nil {
		t.Fatalf("GetTable must confirm past the staleness bound, got %v", err)
	}
	if len(got.Columns) != 2 {
		t.Fatalf("confirmed table has %d columns, want 2", len(got.Columns))
	}
}

// 7.7 — re-declaring an unchanged table immediately after declaring it is still a
// no-op. This is the read the planning path makes: if it misses the table it plans a
// CREATE, which fails against the table that already exists and reports a valid
// declaration as FAILED.
func TestEmuPlanningReadSeesAJustDeclaredTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	// The bound a leader-remote MIG runs with. The planning read must be unaffected
	// by it, which is the whole point of ListTablesStrong.
	s.SetReadMaxStaleness(15 * time.Second)

	cols := []ColumnDecl{
		{Name: "doc_id", Type: TypeString},
		{Name: "body", Type: TypeString, Nullable: true},
	}
	declareNamed(t, s, ctx, "e1", "acme.prod", "docs", cols)

	// Immediately: what the planner would read.
	existing, err := s.ListTablesStrong(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("planning read: %v", err)
	}
	var found *Table
	for _, tbl := range existing {
		if tbl.LogicalName == "docs" {
			found = tbl
		}
	}
	if found == nil {
		t.Fatal("the planning read missed a table declared moments earlier: it would plan a CREATE against an existing table")
	}
	// And the plan it produces is a no-op, not a create.
	ddl, added, _, err := DiffDeclaration(found, &TableDecl{Name: "docs", Columns: cols, PrimaryKey: []string{"doc_id"}})
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	if len(ddl) != 0 || len(added) != 0 {
		t.Fatalf("re-declaring an unchanged table produced %d statements, want 0", len(ddl))
	}
}

// 7.7 — the counted ceilings see a declaration that just landed, so a budget cannot
// be walked past by declaring twice inside a staleness window.
func TestEmuCeilingCountsSeeAJustDeclaredTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(15 * time.Second)

	declareNamed(t, s, ctx, "e1", "acme.prod", "t_one", []ColumnDecl{{Name: "k", Type: TypeString}})
	n, err := s.CountTables(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 1 {
		t.Fatalf("CountTables = %d immediately after a declaration, want 1", n)
	}
}

// 7.8 — teardown enumerates a table declared moments before it. A table missing from
// that enumeration is never dropped, and outlives the dataset that owned it.
func TestEmuTeardownSeesAJustDeclaredTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(15 * time.Second)

	d := &Dataset{
		EnterpriseID: "e1", DatasetID: "teardown.fresh",
		Location: "us-central-1", Database: emuDBPath(), Status: StatusActive,
	}
	if err := s.InsertDataset(ctx, d); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}
	declareNamed(t, s, ctx, "e1", "teardown.fresh", "fresh", []ColumnDecl{
		{Name: "k", Type: TypeString},
	})

	dropped, _, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if dropped != 1 {
		t.Fatalf("teardown dropped %d tables, want 1 — a table declared just before teardown was left behind", dropped)
	}
	left, err := s.ListTablesStrong(ctx, "e1", "teardown.fresh")
	if err != nil {
		t.Fatalf("post-teardown list: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("%d catalog rows survived teardown", len(left))
	}
}

// A dataset created moments earlier resolves rather than reporting not-found, and a
// genuinely absent one still does. Both under a staleness bound, so the confirming
// read is the one answering.
func TestEmuGetDatasetConfirmsTheNegative(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(15 * time.Second)

	d := &Dataset{
		EnterpriseID: "e1", DatasetID: "confirm.fresh",
		Location: "us-central-1", Database: emuDBPath(), Status: StatusActive,
	}
	if err := s.InsertDataset(ctx, d); err != nil {
		t.Fatalf("insert: %v", err)
	}
	got, err := s.GetDataset(ctx, "e1", "confirm.fresh")
	if err != nil {
		t.Fatalf("a dataset created moments earlier must resolve, got %v", err)
	}
	if got.Database != emuDBPath() {
		t.Fatalf("placement mismatch: %q", got.Database)
	}
	// Confirmation cannot invent one.
	if _, err := s.GetDataset(ctx, "e1", "never.created"); err != ErrDatasetNotFound {
		t.Fatalf("absent dataset = %v, want ErrDatasetNotFound", err)
	}
	// Nor reach another enterprise's.
	if _, err := s.GetDataset(ctx, "e2", "confirm.fresh"); err != ErrDatasetNotFound {
		t.Fatalf("cross-enterprise get = %v, want ErrDatasetNotFound", err)
	}
}
