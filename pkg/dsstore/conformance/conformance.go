// Package conformance defines a backend-neutral conformance test suite for
// dsstore.Backend implementations (Spanner and PostgreSQL).
package conformance

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// Factory provisions an isolated dsstore.Backend for a single conformance subtest.
type Factory struct {
	Open func(t *testing.T) (store dsstore.Backend, dbPath string)
}

func mustCreateDataset(t *testing.T, s dsstore.Backend, dbPath, entID, dsID string) *dsstore.Dataset {
	t.Helper()
	d := &dsstore.Dataset{
		EnterpriseID: entID,
		DatasetID:    dsID,
		DisplayName:  "DS " + dsID,
		Location:     "us-central1",
		Database:     dbPath,
		Status:       dsstore.StatusActive,
	}
	if err := s.InsertDataset(context.Background(), d); err != nil {
		t.Fatalf("InsertDataset(%s/%s): %v", entID, dsID, err)
	}
	return d
}

func mustDeclareTable(t *testing.T, s dsstore.Backend, dbPath, entID, dsID string, decl *dsstore.TableDecl) *dsstore.Table {
	t.Helper()
	ctx := context.Background()
	if err := dsstore.ValidateTableDecl(decl, 0); err != nil {
		t.Fatalf("ValidateTableDecl(%s): %v", decl.Name, err)
	}
	phys := dsstore.MintTableName(entID, dsID, decl.Name)
	managed := dsstore.ManagedColumnsFor(decl.Columns)
	op, err := s.IssueTableChange(ctx, dbPath, "create "+decl.Name, dsstore.TableSchemaChange{
		EnterpriseID: entID,
		DatasetID:    dsID,
		LogicalName:  decl.Name,
		PhysicalName: phys,
		Creating:     true,
		Decl:         decl,
		Managed:      managed,
	})
	if err != nil {
		t.Fatalf("IssueTableChange(%s): %v", decl.Name, err)
	}
	if errs := s.WaitDDLAll(ctx, []*dsstore.SchemaOp{op}, 30*time.Second); len(errs) != 1 || errs[0] != nil {
		t.Fatalf("WaitDDLAll(%s): %v", decl.Name, errs)
	}
	tbl := &dsstore.Table{
		EnterpriseID: entID,
		DatasetID:    dsID,
		LogicalName:  decl.Name,
		PhysicalName: phys,
		PrimaryKey:   decl.PrimaryKey,
		Status:       dsstore.SchemaReady,
		Columns:      append(append([]dsstore.ColumnDecl{}, decl.Columns...), managed...),
		Indexes:      decl.Indexes,
	}
	if err := s.RecordTableCatalog(ctx, tbl); err != nil {
		t.Fatalf("RecordTableCatalog(%s): %v", decl.Name, err)
	}
	got, err := s.GetTable(ctx, entID, dsID, decl.Name)
	if err != nil {
		t.Fatalf("GetTable(%s): %v", decl.Name, err)
	}
	return got
}

// Run executes the full dsstore.Backend conformance suite against f.
func Run(t *testing.T, f Factory) {
	t.Run("DatasetLifecycle", func(t *testing.T) { testDatasetLifecycle(t, f) })
	t.Run("SchemaCatalogAndEvolution", func(t *testing.T) { testSchemaCatalogAndEvolution(t, f) })
	t.Run("CommitDataAllTypesAndOps", func(t *testing.T) { testCommitDataAllTypesAndOps(t, f) })
	t.Run("CommitIdempotency", func(t *testing.T) { testCommitIdempotency(t, f) })
	t.Run("QueryDataJoinsAndKeyset", func(t *testing.T) { testQueryDataJoinsAndKeyset(t, f) })
	t.Run("VectorSearchExactKNN", func(t *testing.T) { testVectorSearchExactKNN(t, f) })
	t.Run("CrossTenantAndCrossDatasetIsolation", func(t *testing.T) { testCrossTenantIsolation(t, f) })
}

func testDatasetLifecycle(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-a", "app.alpha")
	if err := s.InsertDataset(ctx, &dsstore.Dataset{
		EnterpriseID: "ent-a", DatasetID: "app.alpha", Location: "us-central1", Database: dbPath, Status: dsstore.StatusActive,
	}); !errors.Is(err, dsstore.ErrDatasetExists) {
		t.Fatalf("duplicate InsertDataset = %v, want ErrDatasetExists", err)
	}
	mustCreateDataset(t, s, dbPath, "ent-a", "app.beta")
	mustCreateDataset(t, s, dbPath, "ent-a", "ops.gamma")

	p, err := s.Resolve(ctx, "ent-a", "app.alpha")
	if err != nil || p.Database != dbPath || p.Status != dsstore.StatusActive {
		t.Fatalf("Resolve = %+v, %v", p, err)
	}
	if n, err := s.CountDatasets(ctx, "ent-a"); err != nil || n != 3 {
		t.Fatalf("CountDatasets = %d, %v; want 3", n, err)
	}

	// ListDatasets with pagination and selectors.
	blanket := authz.NewSelectorSet(authz.BlanketSelector)
	p1, tok, err := s.ListDatasets(ctx, "ent-a", 2, "", blanket)
	if err != nil || len(p1) != 2 || tok == "" {
		t.Fatalf("ListDatasets page1 = %d, %q, %v", len(p1), tok, err)
	}
	p2, tok2, err := s.ListDatasets(ctx, "ent-a", 2, tok, blanket)
	if err != nil || len(p2) != 1 || tok2 != "" {
		t.Fatalf("ListDatasets page2 = %d, %q, %v", len(p2), tok2, err)
	}
	appOnly := authz.SelectorSetFromStrings([]string{"app.*"})
	filtered, _, err := s.ListDatasets(ctx, "ent-a", 10, "", appOnly)
	if err != nil || len(filtered) != 2 {
		t.Fatalf("ListDatasets(app.*) = %d, %v; want 2", len(filtered), err)
	}
	if empty, _, err := s.ListDatasets(ctx, "ent-a", 10, "", authz.SelectorSet{}); err != nil || len(empty) != 0 {
		t.Fatalf("ListDatasets(empty selector) = %d, %v; want 0", len(empty), err)
	}

	// Declare a table, then tear down with lifecycle intent + reclaim ID.
	mustDeclareTable(t, s, dbPath, "ent-a", "app.alpha", &dsstore.TableDecl{
		Name:       "items",
		PrimaryKey: []string{"id"},
		Columns:    []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
		Indexes:    []dsstore.IndexDecl{{Name: "by_id", Columns: []string{"id"}}},
	})
	intentKey, _ := lifecycle.SubjectKey("app.alpha")
	if err := s.SetDatasetStatusWithIntent(ctx, "ent-a", "app.alpha", dsstore.StatusDeleting, "tearing down", &lifecycle.IntentRecord{
		EnterpriseID: "ent-a", Kind: lifecycle.SubjectDataset, Key: intentKey,
		Operation: lifecycle.OpDelete, Scope: dbPath, Deadline: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("SetDatasetStatusWithIntent: %v", err)
	}
	d, err := s.GetDataset(ctx, "ent-a", "app.alpha")
	if err != nil || d.Status != dsstore.StatusDeleting {
		t.Fatalf("GetDataset(deleting) = %+v, %v", d, err)
	}
	dropped, _, err := s.FinishTeardownWithResolve(ctx, d, &lifecycle.IntentResolve{
		EnterpriseID: "ent-a", Kind: lifecycle.SubjectDataset, Key: intentKey,
	})
	if err != nil || dropped != 1 {
		t.Fatalf("FinishTeardownWithResolve = %d, %v; want 1", dropped, err)
	}
	if _, err := s.GetDataset(ctx, "ent-a", "app.alpha"); !errors.Is(err, dsstore.ErrDatasetNotFound) {
		t.Fatalf("GetDataset after teardown = %v, want ErrDatasetNotFound", err)
	}

	// Reclaim the tombstoned ID.
	mustCreateDataset(t, s, dbPath, "ent-a", "app.alpha")
	reclaimed, err := s.GetDataset(ctx, "ent-a", "app.alpha")
	if err != nil || reclaimed.Status != dsstore.StatusActive {
		t.Fatalf("reclaimed dataset = %+v, %v", reclaimed, err)
	}
	tables, err := s.ListTablesStrong(ctx, "ent-a", "app.alpha")
	if err != nil || len(tables) != 0 {
		t.Fatalf("reclaimed dataset inherited catalog tables: %+v, %v", tables, err)
	}
}

func testSchemaCatalogAndEvolution(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-s", "ds-schema")
	decl := &dsstore.TableDecl{
		Name:       "events",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "created_at", Type: dsstore.TypeTimestamp},
			{Name: "category", Type: dsstore.TypeString, Nullable: true},
		},
		Indexes:   []dsstore.IndexDecl{{Name: "by_cat", Columns: []string{"category"}}},
		Retention: &dsstore.Retention{Column: "created_at", Days: 30},
	}
	tbl := mustDeclareTable(t, s, dbPath, "ent-s", "ds-schema", decl)

	// ConfirmDeclared, DeclaredState, IndexStates, ReadRetentions, CountTables, CountIndexes.
	present, built, err := s.DeclaredState(ctx, dbPath, tbl)
	if err != nil || !present || !built {
		t.Fatalf("DeclaredState = (%v, %v, %v), want (true, true, nil)", present, built, err)
	}
	ok, err := s.ConfirmDeclared(ctx, dbPath, tbl)
	if err != nil || !ok {
		t.Fatalf("ConfirmDeclared = (%v, %v), want (true, nil)", ok, err)
	}
	ixStates, err := s.IndexStates(ctx, dbPath, tbl, []string{"by_cat"})
	if err != nil || ixStates["by_cat"] != dsstore.IndexBuilt {
		t.Fatalf("IndexStates = %+v, %v; want IndexBuilt", ixStates, err)
	}
	rets, err := s.ReadRetentions(ctx, dbPath, []*dsstore.Table{tbl})
	if err != nil || rets["events"] == nil || rets["events"].Column != "created_at" || rets["events"].Days != 30 {
		t.Fatalf("ReadRetentions = %+v, %v; want created_at 30d", rets, err)
	}
	if n, err := s.CountTables(ctx, "ent-s", "ds-schema"); err != nil || n != 1 {
		t.Fatalf("CountTables = %d, %v; want 1", n, err)
	}
	if n, err := s.CountIndexes(ctx, "ent-s", "ds-schema"); err != nil || n != 1 {
		t.Fatalf("CountIndexes = %d, %v; want 1", n, err)
	}

	// Additive evolution: add nullable column + new unique index + update retention to 7 days.
	tbl.Retention = rets["events"]
	evolvedDecl := &dsstore.TableDecl{
		Name:       "events",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "created_at", Type: dsstore.TypeTimestamp},
			{Name: "category", Type: dsstore.TypeString, Nullable: true},
			{Name: "code", Type: dsstore.TypeString, Nullable: true},
		},
		Indexes: []dsstore.IndexDecl{
			{Name: "by_cat", Columns: []string{"category"}},
			{Name: "uniq_code", Columns: []string{"code"}, Unique: true},
		},
		Retention: &dsstore.Retention{Column: "created_at", Days: 7},
	}
	_, addedCols, addedIx, err := dsstore.DiffDeclaration(tbl, evolvedDecl)
	if err != nil || len(addedCols) != 1 || len(addedIx) != 1 {
		t.Fatalf("DiffDeclaration = cols=%d ix=%d err=%v", len(addedCols), len(addedIx), err)
	}
	sKey, _ := lifecycle.SubjectKey("ds-schema", "events")
	if err := s.BeginSchemaDeclare(ctx, "ent-s", "ds-schema", "events", addedIx, &lifecycle.IntentRecord{
		EnterpriseID: "ent-s", Kind: lifecycle.SubjectSchema, Key: sKey,
		Operation: lifecycle.OpDeclare, Scope: dbPath, Deadline: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("BeginSchemaDeclare: %v", err)
	}
	inflight, err := s.InFlightDeclarations(ctx, "ent-s", "ds-schema", time.Now().UTC().Add(-time.Minute))
	if err != nil || len(inflight) != 1 {
		t.Fatalf("InFlightDeclarations = %v, %v; want 1 pending index", inflight, err)
	}
	op, err := s.IssueTableChange(ctx, dbPath, "evolve events", dsstore.TableSchemaChange{
		EnterpriseID:    "ent-s",
		DatasetID:       "ds-schema",
		LogicalName:     "events",
		PhysicalName:    tbl.PhysicalName,
		AddedColumns:    addedCols,
		AddedIndexes:    addedIx,
		RetentionChange: dsstore.RetentionChangeOf(tbl.Retention, evolvedDecl.Retention),
	})
	if err != nil {
		t.Fatalf("IssueTableChange(evolve): %v", err)
	}
	if err := s.WaitDDL(ctx, op, 30*time.Second); err != nil {
		t.Fatalf("WaitDDL(evolve): %v", err)
	}
	merged := append(append([]dsstore.ColumnDecl{}, tbl.Columns...), addedCols...)
	if err := s.SettleTable(ctx, &dsstore.Table{
		EnterpriseID: "ent-s", DatasetID: "ds-schema", LogicalName: "events", PhysicalName: tbl.PhysicalName,
		PrimaryKey: tbl.PrimaryKey, Status: dsstore.SchemaReady, Columns: merged,
	}, []string{"uniq_code"}, &lifecycle.IntentResolve{
		EnterpriseID: "ent-s", Kind: lifecycle.SubjectSchema, Key: sKey,
	}); err != nil {
		t.Fatalf("SettleTable: %v", err)
	}
	inflightAfter, err := s.InFlightDeclarations(ctx, "ent-s", "ds-schema", time.Now().UTC().Add(-time.Minute))
	if err != nil || len(inflightAfter) != 0 {
		t.Fatalf("InFlightDeclarations after settle = %v, %v; want empty", inflightAfter, err)
	}
	retsAfter, err := s.ReadRetentions(ctx, dbPath, []*dsstore.Table{tbl})
	if err != nil || retsAfter["events"] == nil || retsAfter["events"].Days != 7 {
		t.Fatalf("ReadRetentions after evolve = %+v, %v; want 7d", retsAfter, err)
	}
}

func testCommitDataAllTypesAndOps(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-d", "ds-ops")
	tbl := mustDeclareTable(t, s, dbPath, "ent-d", "ds-ops", &dsstore.TableDecl{
		Name:       "records",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "cnt", Type: dsstore.TypeInt64},
			{Name: "ratio", Type: dsstore.TypeFloat64, Nullable: true},
			{Name: "active", Type: dsstore.TypeBool, Nullable: true},
			{Name: "ts", Type: dsstore.TypeTimestamp, Nullable: true},
			{Name: "day", Type: dsstore.TypeDate, Nullable: true},
			{Name: "blob", Type: dsstore.TypeBytes, Nullable: true},
			{Name: "meta", Type: dsstore.TypeJSON, Nullable: true},
			{Name: "emb", Type: dsstore.TypeVector, VectorDims: 4, Nullable: true},
		},
	})
	res := dsstore.NewResolver([]*dsstore.Table{tbl})

	tsVal := time.Date(2026, 5, 10, 12, 30, 0, 0, time.UTC)
	rec, err := s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{
			Table: "records",
			Type:  dsstore.OpInsert,
			Row: map[string]any{
				"id":     "r1",
				"cnt":    int64(10),
				"ratio":  float64(0.75),
				"active": true,
				"ts":     tsVal,
				"day":    "2026-05-10",
				"blob":   []byte{0xde, 0xad, 0xbe, 0xef},
				"meta":   dsstore.JSONValue(`{"k":"v"}`),
				"emb":    []float32{1, 0, 0, 0},
			},
		},
	}, false, "")
	if err != nil || rec.RowsByTable["records"] != 1 {
		t.Fatalf("CommitData(insert all types) = %+v, %v", rec, err)
	}

	// Duplicate INSERT returns ErrRowExists.
	if _, err := s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{Table: "records", Type: dsstore.OpInsert, Row: map[string]any{"id": "r1", "cnt": int64(1), "emb": nil}},
	}, false, ""); !errors.Is(err, dsstore.ErrRowExists) {
		t.Fatalf("duplicate INSERT = %v, want ErrRowExists", err)
	}

	// UPSERT updates existing row and inserts a second row (with explicit NULL vector).
	if _, err := s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{Table: "records", Type: dsstore.OpUpsert, Row: map[string]any{"id": "r2", "cnt": int64(20), "emb": nil}},
	}, false, ""); err != nil {
		t.Fatalf("CommitData(upsert): %v", err)
	}

	// UPDATE with SetExpressions (requires idempotency key) + RowExpectation.
	if _, err := s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{
			Table:          "records",
			Type:           dsstore.OpUpdate,
			SetExpressions: map[string]dsstore.ColumnExpression{"cnt": {Column: "cnt", Operator: dsstore.ExprAdd, Operand: int64(5)}},
			Where:          []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "r1"}},
			Expect:         &dsstore.RowExpectation{Kind: dsstore.ExpectExactly, Count: 1},
		},
	}, false, "expr-k1"); err != nil {
		t.Fatalf("CommitData(update expr): %v", err)
	}

	// Unmet RowExpectation aborts atomically (r2 must NOT be deleted).
	_, err = s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{Table: "records", Type: dsstore.OpDelete, Where: []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "r2"}}},
		{
			Table:  "records",
			Type:   dsstore.OpUpdate,
			Row:    map[string]any{"active": false},
			Where:  []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "missing"}},
			Expect: &dsstore.RowExpectation{Kind: dsstore.ExpectAtLeastOne},
		},
	}, false, "")
	if !errors.Is(err, dsstore.ErrPreconditionFailed) {
		t.Fatalf("unmet expectation = %v, want ErrPreconditionFailed", err)
	}

	// Arithmetic overflow aborts with ErrArithmeticOverflow.
	if _, err := s.CommitData(ctx, dbPath, "ent-d", "ds-ops", res, []dsstore.RowOp{
		{
			Table:          "records",
			Type:           dsstore.OpUpdate,
			SetExpressions: map[string]dsstore.ColumnExpression{"cnt": {Column: "cnt", Operator: dsstore.ExprAdd, Operand: int64(math.MaxInt64)}},
			Where:          []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "r1"}},
		},
	}, false, "overflow-k1"); !errors.Is(err, dsstore.ErrArithmeticOverflow) {
		t.Fatalf("overflow = %v, want ErrArithmeticOverflow", err)
	}

	// Verify all types decoded faithfully and r2 survived rollback.
	rows, _, err := s.QueryData(ctx, dbPath, "ent-d", "ds-ops", res, &dsstore.Query{
		Table:  "records",
		Select: []string{"id", "cnt", "ratio", "active", "ts", "day", "blob", "meta", "emb"},
	}, dsstore.StrongRead())
	if err != nil || len(rows) != 2 {
		t.Fatalf("QueryData(all types) = %d, %v; want 2 rows", len(rows), err)
	}
	r1 := rows[0]
	if r1["id"].String != "r1" || r1["cnt"].Int64 != 15 || r1["ratio"].Float64 != 0.75 || !r1["active"].Bool ||
		!r1["ts"].Timestamp.Equal(tsVal) || r1["day"].Date != "2026-05-10" || !bytes.Equal(r1["blob"].Bytes, []byte{0xde, 0xad, 0xbe, 0xef}) ||
		len(r1["emb"].Vector) != 4 || r1["emb"].Vector[0] != 1 {
		t.Fatalf("decoded r1 mismatch: %+v", r1)
	}
}

func testCommitIdempotency(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-i", "ds-idem")
	tbl := mustDeclareTable(t, s, dbPath, "ent-i", "ds-idem", &dsstore.TableDecl{
		Name:       "counters",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "val", Type: dsstore.TypeInt64},
		},
	})
	res := dsstore.NewResolver([]*dsstore.Table{tbl})
	if _, err := s.CommitData(ctx, dbPath, "ent-i", "ds-idem", res, []dsstore.RowOp{
		{Table: "counters", Type: dsstore.OpInsert, Row: map[string]any{"id": "c1", "val": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("seed counter: %v", err)
	}

	incOps := []dsstore.RowOp{
		{
			Table:          "counters",
			Type:           dsstore.OpUpdate,
			SetExpressions: map[string]dsstore.ColumnExpression{"val": {Column: "val", Operator: dsstore.ExprAdd, Operand: int64(10)}},
			Where:          []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "c1"}},
		},
	}
	rec1, err := s.CommitData(ctx, dbPath, "ent-i", "ds-idem", res, incOps, false, "idem-key-1")
	if err != nil {
		t.Fatalf("first keyed commit: %v", err)
	}
	// Identical resend replays the exact original receipt without applying +10 again.
	rec2, err := s.CommitData(ctx, dbPath, "ent-i", "ds-idem", res, incOps, false, "idem-key-1")
	if err != nil {
		t.Fatalf("resend keyed commit: %v", err)
	}
	if !rec2.CommitTimestamp.Equal(rec1.CommitTimestamp) || rec2.RowsByTable["counters"] != 1 {
		t.Fatalf("replayed receipt mismatch: rec1=%+v rec2=%+v", rec1, rec2)
	}

	rows, _, err := s.QueryData(ctx, dbPath, "ent-i", "ds-idem", res, &dsstore.Query{Table: "counters"}, dsstore.StrongRead())
	if err != nil || len(rows) != 1 || rows[0]["val"].Int64 != 11 {
		t.Fatalf("counter after resend = %+v, %v; want val=11", rows, err)
	}

	// Same key with different payload returns ErrIdempotencyKeyReused.
	diffOps := []dsstore.RowOp{
		{
			Table:          "counters",
			Type:           dsstore.OpUpdate,
			SetExpressions: map[string]dsstore.ColumnExpression{"val": {Column: "val", Operator: dsstore.ExprAdd, Operand: int64(99)}},
			Where:          []dsstore.Predicate{{Column: "id", Op: dsstore.OpEquals, Value: "c1"}},
		},
	}
	if _, err := s.CommitData(ctx, dbPath, "ent-i", "ds-idem", res, diffOps, false, "idem-key-1"); !errors.Is(err, dsstore.ErrIdempotencyKeyReused) {
		t.Fatalf("reused key different body = %v, want ErrIdempotencyKeyReused", err)
	}
}

func testQueryDataJoinsAndKeyset(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-q", "ds-query")
	customers := mustDeclareTable(t, s, dbPath, "ent-q", "ds-query", &dsstore.TableDecl{
		Name:       "customers",
		PrimaryKey: []string{"cid"},
		Columns: []dsstore.ColumnDecl{
			{Name: "cid", Type: dsstore.TypeString},
			{Name: "name", Type: dsstore.TypeString},
		},
	})
	orders := mustDeclareTable(t, s, dbPath, "ent-q", "ds-query", &dsstore.TableDecl{
		Name:       "orders",
		PrimaryKey: []string{"oid"},
		Columns: []dsstore.ColumnDecl{
			{Name: "oid", Type: dsstore.TypeString},
			{Name: "cid", Type: dsstore.TypeString},
			{Name: "score", Type: dsstore.TypeInt64, Nullable: true},
		},
	})
	res := dsstore.NewResolver([]*dsstore.Table{customers, orders})

	_, err := s.CommitData(ctx, dbPath, "ent-q", "ds-query", res, []dsstore.RowOp{
		{Table: "customers", Type: dsstore.OpInsert, Row: map[string]any{"cid": "c1", "name": "Alice"}},
		{Table: "orders", Type: dsstore.OpInsert, Row: map[string]any{"oid": "o1", "cid": "c1", "score": int64(30)}},
		{Table: "orders", Type: dsstore.OpInsert, Row: map[string]any{"oid": "o2", "cid": "c1", "score": int64(10)}},
		{Table: "orders", Type: dsstore.OpInsert, Row: map[string]any{"oid": "o3", "cid": "c-missing", "score": nil}},
		{Table: "orders", Type: dsstore.OpInsert, Row: map[string]any{"oid": "o4", "cid": "c1", "score": int64(30)}},
	}, false, "")
	if err != nil {
		t.Fatalf("seed join data: %v", err)
	}

	// LEFT JOIN + DESC ordering (NULLS LAST) + full 2-row-per-page keyset walk!
	j := dsstore.Join{Table: "customers", RightColumn: "cid", LeftOuter: true}
	j.Left.Column = "cid"

	var walked []string
	var after []any
	for page := 0; page < 5; page++ {
		rows, _, err := s.QueryData(ctx, dbPath, "ent-q", "ds-query", res, &dsstore.Query{
			Table:   "orders",
			Select:  []string{"oid", "score", "customers.name"},
			Joins:   []dsstore.Join{j},
			OrderBy: []dsstore.OrderBy{{Column: "score", Descending: true}},
			After:   after,
			Limit:   2,
		}, dsstore.StrongRead())
		if err != nil {
			t.Fatalf("page %d QueryData: %v", page, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			walked = append(walked, r["oid"].String)
			if r["oid"].String == "o3" && !r["name"].Null {
				t.Errorf("LEFT JOIN unmatched row o3 had non-null customer name: %+v", r["name"])
			}
		}
		last := rows[len(rows)-1]
		after = []any{last[dsstore.KeysetColumn(0)].Native(), last[dsstore.KeysetColumn(1)].Native()}
	}
	wantOrder := []string{"o1", "o4", "o2", "o3"}
	if len(walked) != len(wantOrder) {
		t.Fatalf("keyset walk = %v, want %v", walked, wantOrder)
	}
	for i := range wantOrder {
		if walked[i] != wantOrder[i] {
			t.Fatalf("keyset walk = %v, want %v", walked, wantOrder)
		}
	}
}

func testVectorSearchExactKNN(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-v", "ds-vec")
	tbl := mustDeclareTable(t, s, dbPath, "ent-v", "ds-vec", &dsstore.TableDecl{
		Name:       "docs",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "tag", Type: dsstore.TypeString},
			{Name: "emb", Type: dsstore.TypeVector, VectorDims: 4, Nullable: true},
		},
	})
	res := dsstore.NewResolver([]*dsstore.Table{tbl})

	_, err := s.CommitData(ctx, dbPath, "ent-v", "ds-vec", res, []dsstore.RowOp{
		{Table: "docs", Type: dsstore.OpInsert, Row: map[string]any{"id": "d1", "tag": "a", "emb": []float32{1, 0, 0, 0}}},
		{Table: "docs", Type: dsstore.OpInsert, Row: map[string]any{"id": "d2", "tag": "b", "emb": []float32{0.9, 0.1, 0, 0}}},
		{Table: "docs", Type: dsstore.OpInsert, Row: map[string]any{"id": "d3", "tag": "a", "emb": []float32{0, 1, 0, 0}}},
		{Table: "docs", Type: dsstore.OpInsert, Row: map[string]any{"id": "d4", "tag": "a", "emb": nil}},
	}, false, "")
	if err != nil {
		t.Fatalf("seed docs: %v", err)
	}

	hits, _, err := s.VectorSearch(ctx, dbPath, "ent-v", "ds-vec", res, &dsstore.VectorQuery{
		Table:     "docs",
		Column:    "emb",
		Embedding: []float32{1, 0, 0, 0},
		Where:     []dsstore.Predicate{{Column: "tag", Op: dsstore.OpEquals, Value: "a"}},
		Limit:     5,
	}, 4, dsstore.StrongRead())
	if err != nil {
		t.Fatalf("VectorSearch: %v", err)
	}
	if len(hits) != 2 || hits[0].Row["id"].String != "d1" || hits[1].Row["id"].String != "d3" {
		t.Fatalf("VectorSearch hits = %+v, want [d1, d3]", hits)
	}
	if hits[0].Distance >= hits[1].Distance {
		t.Errorf("expected d1 distance < d3 distance, got %v vs %v", hits[0].Distance, hits[1].Distance)
	}
	if _, leaked := hits[0].Row[dsstore.DistanceColumn]; leaked {
		t.Errorf("DistanceColumn leaked into Row map")
	}
}

func testCrossTenantIsolation(t *testing.T, f Factory) {
	s, dbPath := f.Open(t)
	ctx := context.Background()

	mustCreateDataset(t, s, dbPath, "ent-1", "shared")
	mustCreateDataset(t, s, dbPath, "ent-2", "shared")
	decl := &dsstore.TableDecl{
		Name:       "secrets",
		PrimaryKey: []string{"id"},
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "val", Type: dsstore.TypeString},
		},
	}
	t1 := mustDeclareTable(t, s, dbPath, "ent-1", "shared", decl)
	t2 := mustDeclareTable(t, s, dbPath, "ent-2", "shared", decl)
	r1 := dsstore.NewResolver([]*dsstore.Table{t1})
	r2 := dsstore.NewResolver([]*dsstore.Table{t2})

	if _, err := s.CommitData(ctx, dbPath, "ent-1", "shared", r1, []dsstore.RowOp{
		{Table: "secrets", Type: dsstore.OpInsert, Row: map[string]any{"id": "k1", "val": "ent-1-secret"}},
	}, false, ""); err != nil {
		t.Fatalf("commit ent-1: %v", err)
	}

	rows, _, err := s.QueryData(ctx, dbPath, "ent-2", "shared", r2, &dsstore.Query{Table: "secrets"}, dsstore.StrongRead())
	if err != nil || len(rows) != 0 {
		t.Fatalf("cross-enterprise leak: ent-2 saw %+v, %v", rows, err)
	}
}
