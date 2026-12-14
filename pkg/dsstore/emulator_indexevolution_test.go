package dsstore

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

// Emulator-backed tests for add-index-evolution's store layer: the per-index status
// round-trips, the per-index writes touch nothing but their own rows, and index
// confirmation reads INDEX_STATE from a real INFORMATION_SCHEMA.
//
// Run with the Docker emulator recipe documented at the top of emulator_test.go.

// declareReadyOrders creates and records a READY orders table with one index.
func declareReadyOrders(t *testing.T, s *Store, ctx context.Context) *Table {
	t.Helper()
	d := &TableDecl{
		Name: "orders",
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "customer_id", Type: TypeString, Nullable: true},
			{Name: "email", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"order_id"},
		Indexes:    []IndexDecl{{Name: "by_customer", Columns: []string{"customer_id"}}},
	}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName("e1", "acme.prod", d.Name)
	ddl := []string{CreateTableDDL(physical, d, nil)}
	for _, ix := range d.Indexes {
		ddl = append(ddl, CreateIndexDDL(MintIndexName("e1", "acme.prod", d.Name, ix.Name), physical, ix))
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare orders", ddl); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns, Indexes: d.Indexes,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	return tbl
}

// tableUpdatedAt reads the catalog table row's UpdatedAt and status detail, the
// fields a write that "rewrote the parent row" would move.
func tableUpdatedAt(t *testing.T, s *Store, ctx context.Context, logical string) time.Time {
	t.Helper()
	row, err := s.sc.Single().ReadRow(ctx, "DatasetTables", spanner.Key{"e1", "acme.prod", logical}, []string{"UpdatedAt"})
	if err != nil {
		t.Fatalf("read table row: %v", err)
	}
	var ts time.Time
	if err := row.Column(0, &ts); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return ts
}

func indexStatus(t *testing.T, tbl *Table, name string) (string, bool) {
	t.Helper()
	for _, ix := range tbl.Indexes {
		if ix.Name == name {
			return ix.Status, true
		}
	}
	return "", false
}

// 1.1: a PENDING index row reads back PENDING, and existing rows read back with the
// status they were stored with.
func TestEmuIndexStatusRoundTrips(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)
	mustInsert(t, s, "e1", "acme.prod")
	declareReadyOrders(t, s, ctx)

	if err := s.RecordIndexes(ctx, "e1", "acme.prod", "orders",
		[]IndexDecl{{Name: "by_email", Columns: []string{"email"}, Unique: true}}); err != nil {
		t.Fatalf("record indexes: %v", err)
	}
	got, err := s.GetTable(ctx, "e1", "acme.prod", "orders")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if st, _ := indexStatus(t, got, "by_customer"); st != SchemaReady {
		t.Errorf("existing index status = %q, want %q", st, SchemaReady)
	}
	if st, ok := indexStatus(t, got, "by_email"); !ok || st != SchemaPending {
		t.Errorf("new index status = %q (present %v), want %q", st, ok, SchemaPending)
	}
	// The pending index is counted by the ceiling and named by teardown...
	if n, _ := s.CountIndexes(ctx, "e1", "acme.prod"); n != 2 {
		t.Errorf("CountIndexes = %d, want 2 (the pending index counts)", n)
	}
	if ddl := DropTableAndIndexesDDL(got); len(ddl) != 3 {
		t.Errorf("teardown = %v, want both indexes then the table", ddl)
	}
	// ...but not served.
	if served := got.Served(); len(served.Indexes) != 1 || served.Indexes[0].Name != "by_customer" {
		t.Errorf("served indexes = %v, want only by_customer", served.Indexes)
	}
}

// 1.2: RecordIndexes, SetIndexStatus and WithdrawIndex touch only the named index
// row: the parent table row and the other index rows are not rewritten.
func TestEmuPerIndexWritesTouchOnlyTheirRow(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)
	mustInsert(t, s, "e1", "acme.prod")
	declareReadyOrders(t, s, ctx)
	before := tableUpdatedAt(t, s, ctx, "orders")

	check := func(step string) {
		t.Helper()
		if after := tableUpdatedAt(t, s, ctx, "orders"); !after.Equal(before) {
			t.Fatalf("%s rewrote the parent DatasetTables row (UpdatedAt %v -> %v)", step, before, after)
		}
		got, err := s.GetTable(ctx, "e1", "acme.prod", "orders")
		if err != nil {
			t.Fatalf("%s: get: %v", step, err)
		}
		if got.Status != SchemaReady || len(got.Columns) != 3 {
			t.Fatalf("%s: table row changed: %+v", step, got)
		}
		if st, _ := indexStatus(t, got, "by_customer"); st != SchemaReady {
			t.Fatalf("%s: another index row changed: by_customer = %q", step, st)
		}
	}

	if err := s.RecordIndexes(ctx, "e1", "acme.prod", "orders",
		[]IndexDecl{{Name: "by_email", Columns: []string{"email"}}}); err != nil {
		t.Fatalf("record: %v", err)
	}
	check("RecordIndexes")

	if err := s.SetIndexStatus(ctx, "e1", "acme.prod", "orders", "by_email", SchemaReady); err != nil {
		t.Fatalf("set status: %v", err)
	}
	check("SetIndexStatus")
	got, _ := s.GetTable(ctx, "e1", "acme.prod", "orders")
	if st, _ := indexStatus(t, got, "by_email"); st != SchemaReady {
		t.Fatalf("by_email = %q after promotion, want READY", st)
	}

	if err := s.WithdrawIndex(ctx, "e1", "acme.prod", "orders", "by_email"); err != nil {
		t.Fatalf("withdraw: %v", err)
	}
	check("WithdrawIndex")
	got, _ = s.GetTable(ctx, "e1", "acme.prod", "orders")
	if _, ok := indexStatus(t, got, "by_email"); ok {
		t.Fatal("by_email still in the catalog after WithdrawIndex")
	}
}

// 2.1: an index the emulator has built confirms (READ_WRITE), a catalog index never
// created is absent, and ConfirmDeclared requires every one to be built.
func TestEmuIndexConfirmationReadsIndexState(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	s.SetReadMaxStaleness(0)
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareReadyOrders(t, s, ctx)

	states, err := s.IndexStates(ctx, emuDBPath(), tbl, []string{"by_customer"})
	if err != nil {
		t.Fatalf("index states: %v", err)
	}
	if states["by_customer"] != IndexBuilt {
		t.Fatalf("by_customer = %v, want IndexBuilt", states["by_customer"])
	}
	if ok, err := s.ConfirmDeclared(ctx, emuDBPath(), tbl); err != nil || !ok {
		t.Fatalf("ConfirmDeclared = %v, %v; want a built table and index to confirm", ok, err)
	}

	phantom := *tbl
	phantom.Indexes = append(append([]IndexDecl{}, tbl.Indexes...), IndexDecl{Name: "never_created", Columns: []string{"email"}})
	states, err = s.IndexStates(ctx, emuDBPath(), &phantom, []string{"never_created"})
	if err != nil {
		t.Fatalf("index states: %v", err)
	}
	if states["never_created"] != IndexAbsent {
		t.Fatalf("never_created = %v, want IndexAbsent", states["never_created"])
	}
	tablePresent, built, err := s.DeclaredState(ctx, emuDBPath(), &phantom)
	if err != nil || !tablePresent || built {
		t.Fatalf("DeclaredState = (%v, %v, %v), want the table present and not every index built", tablePresent, built, err)
	}
}
