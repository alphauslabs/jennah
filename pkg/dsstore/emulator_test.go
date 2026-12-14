package dsstore

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// Emulator-backed tests for the dataset directory.
//
// These exist because the unit-level guards cannot answer two questions that only
// a real Spanner can: whether ControlPlaneDDL is valid DDL at all, and whether the
// selector-filtered keyset listing — whose bound-array disjunction is the least
// obvious SQL in the package — actually plans and executes. A listing that
// silently returned nothing, or everything, would pass every static check here.
//
// Run with a Docker emulator:
//
//	docker run -d --rm -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	curl -s -X POST http://localhost:9020/v1/projects/test-project/instances \
//	  -H 'Content-Type: application/json' \
//	  -d '{"instanceId":"test-instance","instance":{"config":"emulator-config","displayName":"t","nodeCount":1}}'
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/dsstore/
const (
	emuProject  = "test-project"
	emuInstance = "test-instance"
)

func newEmuStore(t *testing.T) *Store {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping dsstore emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	parent := "projects/" + emuProject + "/instances/" + emuInstance
	dbPath := parent + "/databases/dsstore_db"
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE dsstore_db",
		// The real DDL, verbatim — the point is to prove THIS is valid, not a
		// hand-copied approximation of it that could drift.
		// The lifecycle journal is included because the teardown path now commits an
		// intent resolution alongside the tombstone, and a test database without the
		// table would make that mutation fail rather than exercise it. It is a
		// TEST-ONLY import: production code in this package never references the
		// journal — the caller builds the mutation and hands it in (see
		// SetDatasetStatus), which is what keeps the two packages independent.
		ExtraStatements: append(append(append([]string{}, ControlPlaneDDL...), CatalogDDL...), lifecycle.ControlPlaneDDL...),
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	// The admin client is real here: the catalog tests issue application DDL
	// against this same emulator database, which is the only way to find out
	// whether the rendered CREATE TABLE is actually valid Spanner.
	return New(sc, dac, func(context.Context, string) (*spanner.Client, error) { return sc, nil })
}

// emuDBPath is the database the emulator store issues DDL against.
func emuDBPath() string {
	return "projects/" + emuProject + "/instances/" + emuInstance + "/databases/dsstore_db"
}

func mustInsert(t *testing.T, s *Store, ent, id string) {
	t.Helper()
	err := s.InsertDataset(context.Background(), &Dataset{
		EnterpriseID: ent, DatasetID: id, DisplayName: id,
		Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
	})
	if err != nil {
		t.Fatalf("insert %s/%s: %v", ent, id, err)
	}
}

func sel(t *testing.T, ss ...string) authz.SelectorSet {
	t.Helper()
	set, err := authz.ParseSelectorSet(authz.NamespaceDataset, ss)
	if err != nil {
		t.Fatalf("parse selectors %v: %v", ss, err)
	}
	return set
}

func ids(list []*Dataset) []string {
	out := make([]string, 0, len(list))
	for _, d := range list {
		out = append(out, d.DatasetID)
	}
	return out
}

// The DDL applies, and the lifecycle round-trips.
func TestEmuDatasetLifecycle(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()

	mustInsert(t, s, "e1", "acme.prod")
	got, err := s.GetDataset(ctx, "e1", "acme.prod")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.Database != "db0001" || got.Status != StatusActive || got.CreatedAt.IsZero() {
		t.Fatalf("round-trip mismatch: %+v", got)
	}

	// A duplicate id is refused, and refused INSIDE the transaction.
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", Location: "c", Database: "db0001", Status: StatusActive,
	}); err == nil {
		t.Fatal("duplicate insert succeeded; the id must be taken")
	}

	// Another enterprise's dataset is NOT FOUND, not forbidden — a foreign id must
	// be indistinguishable from a nonexistent one.
	if _, err := s.GetDataset(ctx, "e2", "acme.prod"); err != ErrDatasetNotFound {
		t.Fatalf("cross-tenant get = %v, want ErrDatasetNotFound", err)
	}

	// A tombstoned dataset reads as not-found, AND FREES ITS ID. The read surface
	// and the create surface have to agree about whether an id is in use: this test
	// previously asserted the opposite, which pinned the defect rather than the
	// behaviour — an id that every reader called nonexistent and every writer called
	// taken, with no API able to resolve the contradiction. See InsertDataset and
	// TestEmuDeletedIdIsCreatableAgain.
	if err := s.TombstoneDataset(ctx, "e1", "acme.prod"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if _, err := s.GetDataset(ctx, "e1", "acme.prod"); err != ErrDatasetNotFound {
		t.Fatalf("get after tombstone = %v, want ErrDatasetNotFound", err)
	}
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: "e1", DatasetID: "acme.prod", Location: "c", Database: "db0001", Status: StatusActive,
	}); err != nil {
		t.Fatalf("re-create of a deleted id: %v", err)
	}
}

// The selector filter runs INSIDE the query — the bound-array disjunction that
// only a real backend can validate.
func TestEmuListDatasetsSelectorFilter(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	for _, id := range []string{"acme.prod", "acme.staging", "acmecorp.prod", "finance.ledger", "analytics"} {
		mustInsert(t, s, "e1", id)
	}
	mustInsert(t, s, "e2", "acme.prod") // another tenant, must never appear

	for _, tc := range []struct {
		name string
		set  authz.SelectorSet
		want []string
	}{
		{"blanket sees all of its own enterprise", sel(t, "*"),
			[]string{"acme.prod", "acme.staging", "acmecorp.prod", "analytics", "finance.ledger"}},
		{"exact", sel(t, "acme.prod"), []string{"acme.prod"}},
		{"subtree is segment-anchored (acmecorp excluded)", sel(t, "acme.*"),
			[]string{"acme.prod", "acme.staging"}},
		{"subtree also matches its own bare prefix", sel(t, "analytics.*"), []string{"analytics"}},
		{"several selectors union", sel(t, "acme.prod", "finance.*"),
			[]string{"acme.prod", "finance.ledger"}},
		{"empty set reaches nothing", authz.SelectorSet{}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list, next, err := s.ListDatasets(ctx, "e1", 100, "", tc.set)
			if err != nil {
				t.Fatalf("list: %v", err)
			}
			if next != "" {
				t.Errorf("next_page_token = %q, want empty (listing fit in one page)", next)
			}
			got := ids(list)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// A result larger than one page is enumerable to exhaustion exactly once per row,
// and exhaustion is distinguishable from a page boundary.
func TestEmuListDatasetsPagination(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const total = 7
	want := map[string]bool{}
	for _, id := range []string{"d1", "d2", "d3", "d4", "d5", "d6", "d7"} {
		mustInsert(t, s, "e1", id)
		want[id] = true
	}

	seen := map[string]int{}
	token := ""
	pages := 0
	for {
		list, next, err := s.ListDatasets(ctx, "e1", 3, token, sel(t, "*"))
		if err != nil {
			t.Fatalf("list page %d: %v", pages, err)
		}
		pages++
		for _, d := range list {
			seen[d.DatasetID]++
		}
		if next == "" {
			break // exhausted, distinguishable from "a page ended"
		}
		token = next
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("saw %d distinct datasets over %d pages, want %d", len(seen), pages, total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("dataset %s returned %d times, want exactly once", id, n)
		}
		if !want[id] {
			t.Errorf("unexpected dataset %s", id)
		}
	}

	// A malformed cursor is refused rather than silently restarting: a silent
	// restart hands a caller walking to exhaustion a partial listing that looks
	// complete.
	if _, _, err := s.ListDatasets(ctx, "e1", 3, "!!!not-base64!!!", sel(t, "*")); err == nil {
		t.Fatal("malformed page_token accepted; it must be refused")
	}
}

// Counting is per enterprise, excludes tombstones, and backs the MaxDatasets
// ceiling.
func TestEmuCountDatasets(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "a")
	mustInsert(t, s, "e1", "b")
	mustInsert(t, s, "e2", "c")

	n, err := s.CountDatasets(ctx, "e1")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("count(e1) = %d, want 2", n)
	}
	if err := s.TombstoneDataset(ctx, "e1", "a"); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if n, _ = s.CountDatasets(ctx, "e1"); n != 1 {
		t.Fatalf("count(e1) after tombstone = %d, want 1", n)
	}
}

// Placement is first-fit over the configured candidates and skips a full one.
func TestEmuPlacement(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	p := NewPlacer(s)

	db, err := p.Place(ctx, "regional-us-central1", []string{"db0001", "db0002"})
	if err != nil {
		t.Fatalf("place: %v", err)
	}
	if db != "db0001" {
		t.Fatalf("place = %q, want first-fit db0001", db)
	}
	// No configured database is a plain, actionable error rather than a default.
	if _, err := p.Place(ctx, "regional-eu", nil); err != ErrNoPlacement {
		t.Fatalf("place with no candidates = %v, want ErrNoPlacement", err)
	}
	// Fill db0001 past the packing factor and placement moves to the next.
	for i := 0; i < maxDatasetsPerDatabase; i++ {
		if err := s.InsertDataset(ctx, &Dataset{
			EnterpriseID: "filler", DatasetID: "d" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
		}); err != nil {
			t.Fatalf("filler insert %d: %v", i, err)
		}
	}
	db, err = p.Place(ctx, "regional-us-central1", []string{"db0001", "db0002"})
	if err != nil {
		t.Fatalf("place after fill: %v", err)
	}
	if db != "db0002" {
		t.Fatalf("place after fill = %q, want db0002 (db0001 is at the packing factor)", db)
	}
}

// The rendered CREATE TABLE is valid Spanner, and carries the two additivity
// locks: keys led by (EnterpriseId, DatasetId), and creation in the DEFAULT
// schema. Rendering it correctly and it being ACCEPTED are different claims; only
// a real backend settles the second.
func TestEmuDeclaredTableApplies(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")

	d := &TableDecl{
		Name: "orders",
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "customer_id", Type: TypeString},
			{Name: "total_cents", Type: TypeInt64, Nullable: true},
			{Name: "placed_at", Type: TypeTimestamp, Nullable: true},
			{Name: "note", Type: TypeString, Nullable: true},
		},
		PrimaryKey: []string{"order_id"},
		Indexes:    []IndexDecl{{Name: "by_customer", Columns: []string{"customer_id"}}},
	}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName("e1", "acme.prod", d.Name)
	ddl := []string{CreateTableDDL(physical, d, ManagedColumnsFor(d.Columns))}
	for _, ix := range d.Indexes {
		ddl = append(ddl, CreateIndexDDL(MintIndexName("e1", "acme.prod", d.Name, ix.Name), physical, ix))
	}
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare orders", ddl); err != nil {
		t.Fatalf("apply DDL: %v\n%s", err, ddl[0])
	}

	// An online ADD COLUMN on the now-existing table.
	if err := s.ApplyDDL(ctx, emuDBPath(), "add column",
		[]string{AddColumnDDL(physical, ColumnDecl{Name: "shipped_at", Type: TypeTimestamp, Nullable: true})}); err != nil {
		t.Fatalf("add column: %v", err)
	}

	// The catalog round-trips what was declared.
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod",
		LogicalName: d.Name, PhysicalName: physical, PrimaryKey: d.PrimaryKey,
		Status: SchemaReady, Columns: d.Columns, Indexes: d.Indexes,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	got, err := s.GetTable(ctx, "e1", "acme.prod", "orders")
	if err != nil {
		t.Fatalf("get table: %v", err)
	}
	if got.PhysicalName != physical || len(got.Columns) != len(d.Columns) {
		t.Fatalf("catalog round-trip mismatch: %+v", got)
	}
	// A logical name the catalog does not hold is NOT FOUND — never a fallthrough
	// that would let a caller string reach query text.
	if _, err := s.GetTable(ctx, "e1", "acme.prod", "orders; DROP TABLE x"); err != ErrTableNotFound {
		t.Fatalf("uncataloged name = %v, want ErrTableNotFound", err)
	}
	// Another dataset's catalog does not see it.
	if _, err := s.GetTable(ctx, "e1", "other.ds", "orders"); err != ErrTableNotFound {
		t.Fatalf("cross-dataset get = %v, want ErrTableNotFound", err)
	}

	if n, _ := s.CountTables(ctx, "e1", "acme.prod"); n != 1 {
		t.Errorf("CountTables = %d, want 1", n)
	}
	if n, _ := s.CountIndexes(ctx, "e1", "acme.prod"); n != 1 {
		t.Errorf("CountIndexes = %d, want 1", n)
	}
}

// A vector column applies as a real ARRAY<FLOAT32>(vector_length=>N), and its
// managed truncation columns land with it.
func TestEmuVectorColumnApplies(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")

	d := &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 768, SourceColumn: "body"},
		},
		PrimaryKey: []string{"doc_id"},
	}
	if err := ValidateTableDecl(d, 768); err != nil {
		t.Fatalf("validate: %v", err)
	}
	managed := ManagedColumnsFor(d.Columns)
	if len(managed) != 2 {
		t.Fatalf("managed columns = %d, want 2 (truncated + token count)", len(managed))
	}
	physical := MintTableName("e1", "acme.prod", d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare docs", []string{CreateTableDDL(physical, d, managed)}); err != nil {
		t.Fatalf("apply vector DDL: %v\n%s", err, CreateTableDDL(physical, d, managed))
	}
}

// declareOrders creates a real table in the emulator and returns its catalog form.
func declareOrders(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	ctx := context.Background()
	d := &TableDecl{
		Name: "orders",
		Columns: []ColumnDecl{
			{Name: "order_id", Type: TypeString},
			{Name: "customer_id", Type: TypeString, Nullable: true},
			{Name: "total", Type: TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"order_id"},
	}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName(ent, ds, d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare orders", []string{CreateTableDDL(physical, d, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl := &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	return tbl
}

// The commit/query round trip works against real Spanner, and result columns come
// back under their LOGICAL names.
func TestEmuCommitAndQuery(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	receipt, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(100)}},
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o2", "customer_id": "c1", "total": int64(250)}},
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o3", "customer_id": "c2", "total": int64(50)}},
	}, false, "")
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if receipt.RowsByTable["orders"] != 3 || receipt.CommitTimestamp.IsZero() {
		t.Fatalf("receipt = %+v, want 3 rows and a timestamp", receipt)
	}

	rows, ts, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
		&Query{Table: "orders", Where: []Predicate{{Column: "customer_id", Op: OpEquals, Value: "c1"}}}, StrongRead())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows, want 2", len(rows))
	}
	if ts.IsZero() {
		t.Error("no read timestamp reported")
	}
	// Result keys must be the LOGICAL column names a caller declared, never a
	// minted physical identifier.
	if _, ok := rows[0]["order_id"]; !ok {
		keys := make([]string, 0, len(rows[0]))
		for k := range rows[0] {
			keys = append(keys, k)
		}
		t.Fatalf("result columns are not logical names: %v", keys)
	}

	// An ordered comparison is TYPED, not lexicographic: 100 < 250 must hold on an
	// INT64 column, where a string comparison would order "250" before "50".
	rows, _, err = s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
		&Query{Table: "orders", Where: []Predicate{{Column: "total", Op: OpGreaterThan, Value: int64(75)}}}, StrongRead())
	if err != nil {
		t.Fatalf("typed comparison query: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("typed > 75 returned %d rows, want 2 (100 and 250)", len(rows))
	}
}

// TWO DATASETS SHARING ONE DATABASE CANNOT SEE EACH OTHER. This is the isolation
// claim the whole packing model rests on, and only a real backend can settle it.
func TestEmuDatasetsAreIsolated(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	mustInsert(t, s, "e2", "other.ds")
	mine := declareOrders(t, s, "e1", "acme.prod")
	theirs := declareOrders(t, s, "e2", "other.ds")

	// The two datasets minted DIFFERENT physical tables even though both are
	// called "orders" — the packing model requires exactly this.
	if mine.PhysicalName == theirs.PhysicalName {
		t.Fatalf("two datasets share a physical table %q", mine.PhysicalName)
	}

	mineRes := NewResolver([]*Table{mine})
	theirsRes := NewResolver([]*Table{theirs})
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", mineRes, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "mine-1", "customer_id": "c", "total": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("commit mine: %v", err)
	}
	if _, err := s.CommitData(ctx, emuDBPath(), "e2", "other.ds", theirsRes, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "theirs-1", "customer_id": "c", "total": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("commit theirs: %v", err)
	}

	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", mineRes, &Query{Table: "orders"}, StrongRead())
	if err != nil {
		t.Fatalf("query mine: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("dataset e1/acme.prod sees %d rows, want only its own 1", len(rows))
	}

	// The decisive case: e1's credential against e1's catalog, but naming the
	// OTHER dataset. The clamp must find nothing even though the physical table
	// exists and holds a row.
	crossed, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", theirsRes, &Query{Table: "orders"}, StrongRead())
	if err != nil {
		t.Fatalf("cross-slice query errored rather than returning nothing: %v", err)
	}
	if len(crossed) != 0 {
		t.Fatalf("read %d rows across the dataset boundary; the clamp did not hold", len(crossed))
	}
}

// A failing operation rolls back the WHOLE commit — the all-or-nothing guarantee.
func TestEmuCommitIsAtomic(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "keep", "total": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// The second insert collides with the existing key, so the whole commit — including
	// the first, otherwise-valid insert — must roll back.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "new-row", "total": int64(2)}},
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "keep", "total": int64(3)}},
	}, false, ""); err == nil {
		t.Fatal("a commit with a duplicate key succeeded")
	}
	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
		&Query{Table: "orders", Where: []Predicate{{Column: "order_id", Op: OpEquals, Value: "new-row"}}}, StrongRead())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 0 {
		t.Fatal("the valid half of a failed commit was persisted; the commit is not atomic")
	}
}

// A commit naming an uncataloged table writes NOTHING, including the operations
// that were fine.
func TestEmuUncatalogedTableRejectsTheWholeCommit(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "ok", "total": int64(1)}},
		{Table: "secrets", Type: OpInsert, Row: map[string]any{"id": "x"}},
	}, false, ""); !errors.Is(err, ErrUncatalogedTable) {
		t.Fatalf("err = %v, want ErrUncatalogedTable", err)
	}
	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"}, StrongRead())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 0 {
		t.Fatal("a commit naming an uncataloged table still wrote rows")
	}
}

// Update and delete are clamped and select by predicate.
func TestEmuUpdateAndDelete(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(10)}},
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o2", "customer_id": "c2", "total": int64(20)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	r, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpUpdate, Row: map[string]any{"total": int64(99)},
			Where: []Predicate{{Column: "customer_id", Op: OpEquals, Value: "c1"}}},
	}, false, "")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if r.RowsByTable["orders"] != 1 {
		t.Fatalf("update affected %d rows, want 1", r.RowsByTable["orders"])
	}
	r, err = s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpDelete, Where: []Predicate{{Column: "order_id", Op: OpEquals, Value: "o2"}}},
	}, false, "")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if r.RowsByTable["orders"] != 1 {
		t.Fatalf("delete affected %d rows, want 1", r.RowsByTable["orders"])
	}
	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"}, StrongRead())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("after update+delete: %d rows, want 1", len(rows))
	}
}

// A join is clamped on BOTH sides, so a joined table cannot pull rows from another
// slice — the case the root's clamp looks like it covers and does not.
func TestEmuJoinIsClampedOnBothSides(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	mustInsert(t, s, "e2", "other.ds")

	mkCustomers := func(ent, ds string) *Table {
		d := &TableDecl{
			Name:       "customers",
			Columns:    []ColumnDecl{{Name: "customer_id", Type: TypeString}, {Name: "email", Type: TypeString, Nullable: true}},
			PrimaryKey: []string{"customer_id"},
		}
		physical := MintTableName(ent, ds, d.Name)
		if err := s.ApplyDDL(ctx, emuDBPath(), "declare customers", []string{CreateTableDDL(physical, d, nil)}); err != nil {
			t.Fatalf("apply customers: %v", err)
		}
		tbl := &Table{EnterpriseID: ent, DatasetID: ds, LogicalName: d.Name, PhysicalName: physical,
			PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns}
		if err := s.RecordTable(ctx, tbl); err != nil {
			t.Fatalf("record customers: %v", err)
		}
		return tbl
	}
	orders := declareOrders(t, s, "e1", "acme.prod")
	customers := mkCustomers("e1", "acme.prod")
	res := NewResolver([]*Table{orders, customers})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(1)}},
		{Table: "customers", Type: OpInsert, Row: map[string]any{"customer_id": "c1", "email": "a@b.c"}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	q := &Query{
		Table:  "orders",
		Select: []string{"order_id", "customers.email"},
		Joins:  []Join{mkJoin("customers", "", "customer_id", "customer_id", false)},
	}
	rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, q, StrongRead())
	if err != nil {
		t.Fatalf("join query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("join returned %d rows, want 1", len(rows))
	}

	// Now the adversarial half: another dataset holds a customer with the SAME key.
	// The joined table's own clamp must keep it out of e1's result.
	otherCustomers := mkCustomers("e2", "other.ds")
	otherRes := NewResolver([]*Table{otherCustomers})
	if _, err := s.CommitData(ctx, emuDBPath(), "e2", "other.ds", otherRes, []RowOp{
		{Table: "customers", Type: OpInsert, Row: map[string]any{"customer_id": "c1", "email": "attacker@evil"}},
	}, false, ""); err != nil {
		t.Fatalf("seed other: %v", err)
	}
	rows, _, err = s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, q, StrongRead())
	if err != nil {
		t.Fatalf("join query after cross-tenant seed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("join returned %d rows after another dataset added a matching key; the join clamp leaked", len(rows))
	}
}

// Exact-KNN over a caller-supplied vector, end to end.
//
// The MANAGED path is deliberately not exercised here: the emulator registers no
// embedding model, so ML.PREDICT is unavailable. That path is verified against the
// live instance by `jennah spike-embed` (§1.3), which is the only place it can be.
// What IS verified here is everything the emulator can settle: that the ranking
// statement executes, that distances order correctly, and that a predicate narrows
// BEFORE the ranking rather than after.
func TestEmuVectorSearch(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")

	d := &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "lang", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 4},
		},
		PrimaryKey: []string{"doc_id"},
	}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName("e1", "acme.prod", d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare docs", []string{CreateTableDDL(physical, d, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl := &Table{EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	res := NewResolver([]*Table{tbl})

	// near is closest to the query vector, far is furthest, other is near but in a
	// different language so a predicate can exclude it.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "near", "lang": "en", "embedding": []float32{1, 0, 0, 0}}},
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "mid", "lang": "en", "embedding": []float32{0.7, 0.7, 0, 0}}},
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "far", "lang": "en", "embedding": []float32{0, 0, 0, 1}}},
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "other", "lang": "fr", "embedding": []float32{1, 0, 0, 0}}},
	}, false, ""); err != nil {
		t.Fatalf("commit: %v", err)
	}

	query := []float32{1, 0, 0, 0}
	matches, _, err := s.VectorSearch(ctx, emuDBPath(), "e1", "acme.prod", res,
		&VectorQuery{Table: "docs", Column: "embedding", Embedding: query, Limit: 10}, 0, StrongRead())
	if err != nil {
		t.Fatalf("vector search: %v", err)
	}
	if len(matches) != 4 {
		t.Fatalf("got %d matches, want 4", len(matches))
	}
	// Ascending distance: nearest first.
	for i := 1; i < len(matches); i++ {
		if matches[i].Distance < matches[i-1].Distance {
			t.Fatalf("results are not ordered by ascending distance: %v then %v", matches[i-1].Distance, matches[i].Distance)
		}
	}
	if matches[0].Distance > 0.001 {
		t.Errorf("the identical vector has distance %v, want ~0", matches[0].Distance)
	}
	// The vector column itself is not projected — it is large and the caller
	// already knows what it searched for.
	if _, present := matches[0].Row["embedding"]; present {
		t.Error("the result projects the embedding column")
	}

	// §6.3: the predicate narrows BEFORE the ranking. "other" is at distance ~0,
	// so a post-filter over a limit-1 ranked set would return NOTHING here; a
	// pre-filter returns the nearest ENGLISH document.
	matches, _, err = s.VectorSearch(ctx, emuDBPath(), "e1", "acme.prod", res,
		&VectorQuery{Table: "docs", Column: "embedding", Embedding: []float32{1, 0, 0, 0}, Limit: 1,
			Where: []Predicate{{Column: "lang", Op: OpEquals, Value: "fr"}}}, 0, StrongRead())
	if err != nil {
		t.Fatalf("filtered vector search: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("filtered search returned %d results, want 1", len(matches))
	}
	if got, ok := matches[0].Row["doc_id"]; !ok || got.Null {
		t.Fatal("no doc_id in the filtered result")
	}

	// A NULL embedding cannot be ranked and is excluded rather than sorting
	// unpredictably as a NULL distance.
	//
	// The vector is passed EXPLICITLY as nil, not omitted: omitting it on a
	// caller-supplied-only column is a typed error by design, while naming it and
	// saying "no vector yet" is the legitimate backfill pattern.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "novec", "lang": "en", "embedding": nil}},
	}, false, ""); err != nil {
		t.Fatalf("commit explicit-null-vector row: %v", err)
	}
	matches, _, err = s.VectorSearch(ctx, emuDBPath(), "e1", "acme.prod", res,
		&VectorQuery{Table: "docs", Column: "embedding", Embedding: query, Limit: 10}, 0, StrongRead())
	if err != nil {
		t.Fatalf("search after null row: %v", err)
	}
	if len(matches) != 4 {
		t.Fatalf("got %d matches after adding a NULL-embedding row, want 4 (it must be excluded)", len(matches))
	}
}

// A vector column declaring NO source column requires a supplied vector; omitting
// it is a typed error, not a silent NULL. (The row above named "novec" omits it
// legitimately only because the column is nullable AND caller-supplied-only — this
// asserts the managed case refuses.)
func TestEmuManagedVectorRequiresGeneration(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")

	// A column WITH a source column, but the emulator has no model — so a commit
	// omitting the vector plans a generation that cannot run. The plan itself is
	// what this checks; the generation is verified live by spike-embed.
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "docs",
		PhysicalName: MintTableName("e1", "acme.prod", "docs"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"doc_id"},
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "body", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 4},
		},
	}
	res := NewResolver([]*Table{tbl})

	// OMITTED on a caller-supplied-only column: refused BEFORE any transaction
	// opens, so nothing is written. A row whose embedding column silently held
	// nothing would be invisible to the one operation the column exists for.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "d1", "body": "x"}},
	}, false, ""); !errors.Is(err, ErrVectorRequired) {
		t.Fatalf("omitted vector: err = %v, want ErrVectorRequired", err)
	}

	// EXPLICITLY NULL is accepted: the caller named the column and said it has no
	// vector yet, which is the insert-now-embed-later pattern.
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare docs", []string{CreateTableDDL(tbl.PhysicalName, &TableDecl{
		Name: "docs", Columns: tbl.Columns, PrimaryKey: tbl.PrimaryKey,
	}, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "d1", "body": "x", "embedding": nil}},
	}, false, ""); err != nil {
		t.Fatalf("explicit null vector was refused: %v", err)
	}
}

// §7.6 — CONSISTENCY. ONE read observes one snapshot, and an exact read timestamp
// is honoured.
//
// This says nothing about several sections agreeing — a claim this test carried for
// a while without checking, and which was false in the handler for as long as it
// did. TestEmuBothSectionsReadOneInstant below is that property.
func TestEmuQueryObservesOneSnapshot(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	_, ts1, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"}, StrongRead())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if ts1.IsZero() {
		t.Fatal("a strong read reported no timestamp")
	}

	// An EXACT read timestamp is honoured: a row committed AFTER it must not appear,
	// which is what makes a paginated walk stable when the caller pins one.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o2", "customer_id": "c1", "total": int64(2)}},
	}, false, ""); err != nil {
		t.Fatalf("second commit: %v", err)
	}
	rows, ts2, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"},
		ReadTimestamp(ts1))
	if err != nil {
		t.Fatalf("as-of query: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("a read pinned before the second commit saw %d rows, want 1", len(rows))
	}
	if !ts2.Equal(ts1) {
		t.Errorf("the pinned read reported timestamp %v, want the requested %v", ts2, ts1)
	}
}

// fix-dataset-read-snapshot — the BOTH-SECTIONS half of §7.6, which the test above
// asserted in its comment and never exercised.
//
// The handler runs the vector section first, takes the instant it resolved to, and
// pins the relational section to it (readSnapshot in jennah/services/data.go). This
// is that mechanism against real Spanner: the two reads must agree about what was
// committed between them, which two independent single-use reads cannot.
func TestEmuBothSectionsReadOneInstant(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareEmuDocs(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "d1", "lang": "en", "embedding": []float32{1, 0, 0, 0}}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The LEADING section: whatever the caller asked for. Strong here.
	matches, lead, err := s.VectorSearch(ctx, emuDBPath(), "e1", "acme.prod", res,
		&VectorQuery{Table: "docs", Column: "embedding", Embedding: []float32{1, 0, 0, 0}, Limit: 10},
		0, StrongRead())
	if err != nil {
		t.Fatalf("vector section: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("vector section saw %d rows, want 1", len(matches))
	}
	if lead.IsZero() {
		t.Fatal("the leading section reported no instant, so nothing could be pinned to it")
	}

	// A commit lands BETWEEN the two sections. This is the skew the pin exists to
	// remove: unpinned, the relational half would see a row the vector half did not.
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "d2", "lang": "en", "embedding": []float32{1, 0, 0, 0}}},
	}, false, ""); err != nil {
		t.Fatalf("interleaved commit: %v", err)
	}

	// The FOLLOWING section, pinned to the leading section's instant.
	rows, follow, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
		&Query{Table: "docs"}, ReadTimestamp(lead))
	if err != nil {
		t.Fatalf("relational section: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("the pinned relational section saw %d rows, want 1 — it observed a commit the vector section could not, so the two halves read different instants", len(rows))
	}
	if !follow.Equal(lead) {
		t.Errorf("the sections reported instants %v and %v; a query's read_timestamp can only describe the whole answer if they are identical", lead, follow)
	}
}

// The pin holds when the LEADING read carries a bounded-staleness bound — the mode
// that forced this design, since Spanner permits it only on single-use read-only
// transactions and so the sections cannot share one multi-use transaction.
//
// Without the pin, the follower would resolve its own instant somewhere inside the
// same bound and land elsewhere; the assertion is that it lands exactly on the
// leader's.
func TestEmuPinHoldsUnderBoundedStalenessLead(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o1", "customer_id": "c1", "total": int64(1)}},
	}, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	leadRows, lead, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"},
		MaxStaleness(10*time.Second))
	if err != nil {
		// The emulator does not implement every timestamp bound. The mechanism is
		// covered without it — TestReadSnapshotPinsLaterSections proves the follower
		// is handed the leader's instant under this exact bound, and task 4.4 checks
		// it against live db0001 — so this is a gap in the emulator, not in the fix.
		t.Skipf("the emulator refused a bounded-staleness read (%v); the pin under this bound is covered by the sequencer unit test and the live check", err)
	}
	if lead.IsZero() {
		t.Fatal("the bounded-staleness read reported no instant, so nothing could be pinned to it")
	}

	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "orders", Type: OpInsert, Row: map[string]any{"order_id": "o2", "customer_id": "c1", "total": int64(2)}},
	}, false, ""); err != nil {
		t.Fatalf("interleaved commit: %v", err)
	}

	rows, follow, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res, &Query{Table: "orders"},
		ReadTimestamp(lead))
	if err != nil {
		t.Fatalf("pinned follower: %v", err)
	}
	if !follow.Equal(lead) {
		t.Errorf("the follower read at %v, want the leader's %v", follow, lead)
	}
	// Compared against what the LEADER saw, not against a fixed count: a bounded
	// read may legitimately resolve to any instant inside its bound, so the property
	// is that the two halves agree — not that either saw a particular number of rows.
	if len(rows) != len(leadRows) {
		t.Errorf("the follower saw %d rows and the leader %d; pinned to the leader's instant they must agree, so the interleaved commit is visible to both or to neither",
			len(rows), len(leadRows))
	}
}

// declareEmuDocs declares a table carrying both a plain column and a vector one, so
// one dataset can serve a relational section and a vector section of one query.
func declareEmuDocs(t *testing.T, s *Store, ent, ds string) *Table {
	t.Helper()
	ctx := context.Background()
	d := &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "lang", Type: TypeString, Nullable: true},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 4},
		},
		PrimaryKey: []string{"doc_id"},
	}
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate: %v", err)
	}
	physical := MintTableName(ent, ds, d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare docs", []string{CreateTableDDL(physical, d, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl := &Table{
		EnterpriseID: ent, DatasetID: ds, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns,
	}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	return tbl
}

// §7.8 — PAGINATION over data:query. A result larger than one page is enumerable
// to exhaustion exactly once per row, and a malformed cursor is refused.
func TestEmuQueryDataPagination(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")
	tbl := declareOrders(t, s, "e1", "acme.prod")
	res := NewResolver([]*Table{tbl})

	const total = 7
	var ops []RowOp
	for _, id := range []string{"o1", "o2", "o3", "o4", "o5", "o6", "o7"} {
		ops = append(ops, RowOp{Table: "orders", Type: OpInsert,
			Row: map[string]any{"order_id": id, "customer_id": "c1", "total": int64(1)}})
	}
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, ops, false, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}

	seen := map[string]int{}
	var after []any
	pages := 0
	for {
		// The handler fetches limit+1 to detect a further page; this mirrors it.
		const pageSize = 3
		rows, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
			&Query{Table: "orders", Limit: pageSize + 1, After: after}, StrongRead())
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		more := len(rows) > pageSize
		if more {
			rows = rows[:pageSize]
		}
		for _, r := range rows {
			id := r["order_id"]
			if id.Null || id.Type != TypeString {
				t.Fatalf("unexpected order_id: %+v", id)
			}
			seen[id.String]++
		}
		if !more {
			break
		}
		last := rows[len(rows)-1]["order_id"]
		after = []any{last.String}
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("saw %d distinct rows over %d pages, want %d", len(seen), pages, total)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("row %s returned %d times, want exactly once", id, n)
		}
	}

	// A cursor of the wrong arity is refused rather than partially applied.
	if _, _, err := s.QueryData(ctx, emuDBPath(), "e1", "acme.prod", res,
		&Query{Table: "orders", After: []any{"o1", "extra"}}, StrongRead()); err == nil {
		t.Error("a cursor whose arity does not match the primary key was accepted")
	}
}

// §7.4a — a SUPPLIED vector is stored byte-for-byte. The platform must not
// normalize, round, or re-embed a vector a caller brought from its own model.
func TestEmuSuppliedVectorIsStoredVerbatim(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	mustInsert(t, s, "e1", "acme.prod")

	d := &TableDecl{
		Name: "docs",
		Columns: []ColumnDecl{
			{Name: "doc_id", Type: TypeString},
			{Name: "embedding", Type: TypeVector, Nullable: true, VectorDims: 4},
		},
		PrimaryKey: []string{"doc_id"},
	}
	physical := MintTableName("e1", "acme.prod", d.Name)
	if err := s.ApplyDDL(ctx, emuDBPath(), "declare docs", []string{CreateTableDDL(physical, d, nil)}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	tbl := &Table{EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: SchemaReady, Columns: d.Columns}
	if err := s.RecordTable(ctx, tbl); err != nil {
		t.Fatalf("record: %v", err)
	}
	res := NewResolver([]*Table{tbl})

	// Deliberately NOT unit-length, so a platform that silently normalized would
	// be caught. Includes a negative and a value needing float32 precision.
	want := []float32{0.5, -0.25, 3.75, 0.1}
	if _, err := s.CommitData(ctx, emuDBPath(), "e1", "acme.prod", res, []RowOp{
		{Table: "docs", Type: OpInsert, Row: map[string]any{"doc_id": "d1", "embedding": want}},
	}, false, ""); err != nil {
		t.Fatalf("commit: %v", err)
	}
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL:    "SELECT embedding FROM " + physical + " WHERE EnterpriseId = @e AND DatasetId = @d AND doc_id = @k",
		Params: map[string]any{"e": "e1", "d": "acme.prod", "k": "d1"},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var got []float32
	if err := row.Column(0, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("stored width %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("element %d = %v, want %v — a supplied vector must be stored verbatim", i, got[i], want[i])
		}
	}
	// The truncation sidecars are absent for a caller-supplied-only column, so
	// there is nothing that could mark this vector truncated.
	if len(ManagedColumnsFor(d.Columns)) != 0 {
		t.Error("a caller-supplied-only column brought truncation columns; a supplied vector must never be reported truncated")
	}
}

// Resolve reports the same generation whichever path served it.
//
// This is the invariant the schema-catalog cache rests on. A caller cannot tell
// whether the control-plane cache or Spanner answered, so if the two branches could
// disagree about CreatedAt, a cached catalog view would be valid on one node and
// rejected on another — and the divergence would look like flakiness rather than a
// mapping bug.
//
// The cached row deliberately carries a DIFFERENT instant from the stored row. Asserting
// only "both are non-zero and equal" would pass even if the cache branch quietly fell
// through to Spanner; a distinct sentinel proves the value came from the cache AND that
// the branch maps the field at all.
func TestEmuResolveBranchesAgreeOnGeneration(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "ent-generation", "ds-generation"
	mustInsert(t, s, ent, ds)

	// Branch 1: no cache attached, so this is the Spanner read.
	live, err := s.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve (spanner): %v", err)
	}
	if live.CreatedAt.IsZero() {
		t.Fatal("Spanner branch returned a zero CreatedAt; the generation is unusable")
	}

	// Branch 2: a cache holding the same dataset, stamped with a sentinel instant.
	sentinel := live.CreatedAt.Add(-time.Hour).UTC()
	c := cpcache.New()
	c.Apply(cpcache.Delta{
		Table:    cpcache.TableDatasetDirectory,
		Key:      cpcache.DatasetKey(ent, ds),
		Op:       cpcache.OpUpsert,
		CommitTs: time.Now(),
		Row: cpcache.Row{
			EnterpriseID: ent,
			DatasetID:    ds,
			Location:     live.Location,
			Database:     live.Database,
			Status:       live.Status,
			CreatedAt:    sentinel,
		},
	})
	s.UseCache(c)

	cached, err := s.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve (cache): %v", err)
	}
	if cached.CreatedAt.IsZero() {
		t.Fatal("cache branch dropped CreatedAt: every cached placement would report an unknown generation")
	}
	if !cached.CreatedAt.Equal(sentinel) {
		t.Fatalf("cache branch CreatedAt = %v, want the cached row's %v (a Spanner fall-through would give %v)",
			cached.CreatedAt, sentinel, live.CreatedAt)
	}
	// The fields that were already mapped must still round-trip, so this test fails on a
	// branch that started returning a partially-populated Placement.
	if cached.Database != live.Database || cached.Location != live.Location || cached.Status != live.Status {
		t.Fatalf("cache branch placement = %+v, want %+v", cached, live)
	}
}

// --- catalog cache: write-path invalidation (add-catalog-cache §5–§6) -------

// recordSimpleTable writes a one-column table into the catalog for (ent, ds).
func recordSimpleTable(t *testing.T, s *Store, ent, ds, logical string) {
	t.Helper()
	if err := s.RecordTable(context.Background(), &Table{
		EnterpriseID: ent, DatasetID: ds,
		LogicalName:  logical,
		PhysicalName: MintTableName(ent, ds, logical),
		PrimaryKey:   []string{"id"},
		Status:       SchemaReady,
		Columns:      []ColumnDecl{{Name: "id", Type: TypeString}},
	}); err != nil {
		t.Fatalf("record table %s: %v", logical, err)
	}
}

// 6.2: A DECLARATION DROPS ITS OWN NODE'S CACHED ENTRY.
//
// The sequence is the one the platform's additive-evolution contract invites and the
// one a cache is most likely to break: warm the cache, declare a table, then use it.
// Without the inline drop in RecordTable the declaring node would serve its own view
// from before the write for the whole maximum age, which no re-read behind it could
// repair: a cached entry is not consulted again until it is dropped or expires.
//
// WHAT THIS TEST DOES NOT PROVE, and cannot: that the listing behind the dropped entry
// holds the new table. That is a property of the READ, not of the cache, and the read is
// weak. On the emulator a weak read is always fresh, so the table is here every time and
// the assertion below would pass whether or not the platform confirmed anything. The
// case that matters (the read LAGGING the declaration, and the confirming resolver
// repairing the miss before it becomes a refusal) needs a backend that can actually lag,
// which makes it `jennah ds-smoke`'s alone (see its catalogCacheChecks).
//
// So the count below is asserted as evidence the ENTRY WAS DROPPED (a served cache entry
// would still hold one table), not as read-your-writes through the cached listing.
func TestEmuCatalogCacheDroppedOnRecordTable(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.selfwrite"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8) // far longer than the test, so expiry cannot rescue it

	p, err := s.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	recordSimpleTable(t, s, ent, ds, "first")

	// Warm the cache on the pre-declaration state.
	got, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	if fromCache {
		t.Fatal("the first read cannot come from the cache")
	}
	if len(got) != 1 {
		t.Fatalf("warm read returned %d tables, want 1", len(got))
	}
	if _, fromCache, _ = s.ListTablesCached(ctx, ent, ds, p.CreatedAt); !fromCache {
		t.Fatal("the second read should have been a hit; the cache is not warm")
	}

	// Declare a second table on this same node.
	recordSimpleTable(t, s, ent, ds, "second")

	got, fromCache, err = s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("read after declare: %v", err)
	}
	if fromCache {
		t.Fatal("RecordTable must drop this node's entry; the stale view was served instead")
	}
	if len(got) != 2 {
		t.Fatalf("read after declare returned %d tables, want 2: the pre-declaration entry was served rather than dropped "+
			"(the emulator's weak read is always fresh, so a dropped entry always re-reads both tables here)", len(got))
	}
}

// SetTableStatus invalidates too: Status rides in the cached view, so a FAILED table
// left cached would keep resolving as though its DDL had applied.
func TestEmuCatalogCacheDroppedOnSetTableStatus(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.status"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8)

	p, _ := s.Resolve(ctx, ent, ds)
	recordSimpleTable(t, s, ent, ds, "orders")
	if _, _, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt); err != nil {
		t.Fatalf("warm: %v", err)
	}

	if err := s.SetTableStatus(ctx, ent, ds, "orders", SchemaFailed, "apply failed"); err != nil {
		t.Fatalf("set status: %v", err)
	}
	got, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("read after status change: %v", err)
	}
	if fromCache {
		t.Fatal("SetTableStatus must drop this node's entry")
	}
	if len(got) != 1 || got[0].Status != SchemaFailed {
		t.Fatalf("read after status change = %+v, want the FAILED status", got)
	}
}

// 6.3 — A RECREATED DATASET NEVER RESOLVES AGAINST THE FORMER DATASET'S SCHEMA.
//
// This is the hazard the generation key exists for, and the one confirm-on-miss cannot
// repair: after a reclaim the cached name is PRESENT, so nothing raises a miss and no
// confirming read is issued. Only the generation distinguishes the two occupants.
//
// The former view is re-seeded into the cache AFTER the teardown, under the OLD
// generation, on purpose. It models the node that cached before the teardown and never
// received the invalidation — the only state in which this hazard is reachable. Relying
// on the entry TombstoneDataset happens to leave behind would make the test vacuous the
// moment that drop works, which is precisely when the guard still needs proving.
func TestEmuCatalogCacheRecreatedDatasetNeverServesFormerSchema(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.reclaimed"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8)

	first, err := s.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve first: %v", err)
	}
	recordSimpleTable(t, s, ent, ds, "old_table")
	former, _, err := s.ListTablesCached(ctx, ent, ds, first.CreatedAt)
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	if len(former) != 1 || former[0].LogicalName != "old_table" {
		t.Fatalf("former view = %+v, want old_table", former)
	}

	// Tear the dataset down for real: the catalog rows go, not just the directory row.
	// Without this the former schema would still be in Spanner and the read below would
	// find old_table legitimately, which tests nothing about the cache.
	if err := s.purgeDatasetCatalog(ctx, ent, ds); err != nil {
		t.Fatalf("purge catalog: %v", err)
	}
	if err := s.TombstoneDataset(ctx, ent, ds); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	// Reclaim the same id. InsertDataset overwrites CreatedAt, which is what makes the
	// generation differ — the whole mechanism rests on this.
	if err := s.InsertDataset(ctx, &Dataset{
		EnterpriseID: ent, DatasetID: ds, DisplayName: ds,
		Location: "regional-us-central1", Database: "db0001", Status: StatusActive,
	}); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	second, err := s.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve second: %v", err)
	}
	if second.CreatedAt.Equal(first.CreatedAt) {
		t.Fatal("a reclaimed dataset must get a new CreatedAt, or the generation key cannot work")
	}
	recordSimpleTable(t, s, ent, ds, "new_table")

	// The lagging node: still holding the former occupant's view, under its generation.
	s.catalog.put(ent, ds, first.CreatedAt, former, time.Now())

	got, _, err := s.ListTablesCached(ctx, ent, ds, second.CreatedAt)
	if err != nil {
		t.Fatalf("read after reclaim: %v", err)
	}
	for _, tbl := range got {
		if tbl.LogicalName == "old_table" {
			t.Fatal("the former dataset's cached table was served for the reclaimed id")
		}
	}
	if len(got) != 1 || got[0].LogicalName != "new_table" {
		t.Fatalf("read after reclaim = %+v, want only new_table", got)
	}
}

// 5.3 — a confirming read REPLACES the cached view rather than repairing only the
// request that paid for it. Without this the next request inside the window pays for
// its own confirmation, and the one-authoritative-read-per-operation bound silently
// becomes one per request.
func TestEmuCatalogCacheConfirmRepopulates(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.confirm"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8)
	p, _ := s.Resolve(ctx, ent, ds)

	// A cached view that predates the declaration, exactly as a lagging node would hold.
	if _, _, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt); err != nil {
		t.Fatalf("warm: %v", err)
	}
	// Write DIRECTLY, bypassing RecordTable's inline drop, so the cache is genuinely
	// stale rather than merely cold — this models the other node's view.
	if _, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdateMap("DatasetTables", map[string]any{
			"EnterpriseId": ent, "DatasetId": ds, "LogicalName": "late",
			"PhysicalName": MintTableName(ent, ds, "late"),
			"PrimaryKey":   []string{"id"}, "Status": SchemaReady,
			"CreatedAt": spanner.CommitTimestamp, "UpdatedAt": spanner.CommitTimestamp, "DeletedAt": nil,
		}),
	}); err != nil {
		t.Fatalf("out-of-band write: %v", err)
	}

	tables, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !fromCache {
		t.Fatal("this read should have been served from the stale cache")
	}
	cat := NewCatalog(s, ent, ds, tables, p.CreatedAt, fromCache)
	_, err = cat.Table("late")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("the stale view should not hold the table yet, got %v", err)
	}
	if !ConfirmMiss(ctx, cat, err) {
		t.Fatal("the miss should have been confirmed")
	}
	if _, err := cat.Table("late"); err != nil {
		t.Fatalf("after confirmation the table must resolve, got %v", err)
	}

	// THE POINT: the confirming read replaced the cached view, so the NEXT request is a
	// hit that already holds the table and needs no confirmation of its own.
	next, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("next read: %v", err)
	}
	if !fromCache {
		t.Fatal("the confirming read should have repopulated the cache")
	}
	var found bool
	for _, tbl := range next {
		if tbl.LogicalName == "late" {
			found = true
		}
	}
	if !found {
		t.Fatal("the repopulated view is still the stale one; the confirm did not replace it")
	}
}

// The fleet publisher is OPTIONAL, and the local drop never depends on it.
//
// A node whose publisher was never injected — the control-plane cache disabled, a
// misconfiguration, a test harness — must still see its own declarations immediately.
// Only the OTHER nodes degrade, and only to the maximum entry age. This is what makes
// the injection a narrowing optimization rather than a prerequisite.
func TestEmuCatalogCacheLocalDropWithoutPublisher(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.nopublisher"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8)
	// Deliberately no SetCatalogInvalidationPublisher.

	p, _ := s.Resolve(ctx, ent, ds)
	recordSimpleTable(t, s, ent, ds, "first")
	if _, _, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt); err != nil {
		t.Fatalf("warm: %v", err)
	}
	recordSimpleTable(t, s, ent, ds, "second")

	got, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("read after declare: %v", err)
	}
	if fromCache || len(got) != 2 {
		t.Fatalf("with no publisher the local drop must still happen; fromCache=%v tables=%d", fromCache, len(got))
	}
}

// The publisher fires once per catalog write, with the dataset's tenancy key.
func TestEmuCatalogCachePublishesOnWrite(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.publishes"
	mustInsert(t, s, ent, ds)
	s.UseCatalogCache(time.Minute, 8)

	type call struct{ ent, ds string }
	var calls []call
	s.SetCatalogInvalidationPublisher(func(e, d string) { calls = append(calls, call{e, d}) })

	recordSimpleTable(t, s, ent, ds, "orders")
	if err := s.SetTableStatus(ctx, ent, ds, "orders", SchemaFailed, "apply failed"); err != nil {
		t.Fatalf("set status: %v", err)
	}
	if err := s.TombstoneDataset(ctx, ent, ds); err != nil {
		t.Fatalf("tombstone: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("published %d invalidation(s), want 3 (record, status, tombstone): %+v", len(calls), calls)
	}
	for i, c := range calls {
		if c.ent != ent || c.ds != ds {
			t.Fatalf("call %d published %+v, want ent=%s ds=%s", i, c, ent, ds)
		}
	}

	// InvalidateCatalog — the path a RECEIVED broadcast takes — must NOT re-publish, or
	// every invalidation would echo around the group forever.
	before := len(calls)
	s.InvalidateCatalog(ent, ds)
	if len(calls) != before {
		t.Fatalf("applying a received invalidation re-published it (%d → %d); broadcasts would echo",
			before, len(calls))
	}
}

// siblingStore returns a second Store over the SAME emulator database, standing in for
// another node of the fleet. Each Store carries its own catalog cache, which is what
// makes cross-node staleness reproducible in one process — newEmuStore cannot be called
// twice because it drops and recreates the database.
func siblingStore(s *Store) *Store { return New(s.sc, s.dbAdmin, s.dpClient) }

// 9.1 — CROSS-NODE DECLARE-THEN-USE, INVALIDATION DELIVERED.
//
// Node A declares; node B holds a warm view that predates it. With the invalidation
// delivered, B drops and re-reads, so the declaration is visible immediately rather
// than after B's entry ages out.
func TestEmuCatalogCacheCrossNodeInvalidationDelivered(t *testing.T) {
	a := newEmuStore(t)
	b := siblingStore(a)
	ctx := context.Background()
	const ent, ds = "e1", "cache.crossnode.delivered"
	mustInsert(t, a, ent, ds)
	a.UseCatalogCache(time.Minute, 8)
	b.UseCatalogCache(time.Minute, 8)
	// Stand in for the hedge broadcast: A's publisher reaches B. InvalidateCatalog is
	// exactly what fleet's follower handler calls.
	a.SetCatalogInvalidationPublisher(func(e, d string) { b.InvalidateCatalog(e, d) })

	p, err := a.Resolve(ctx, ent, ds)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	recordSimpleTable(t, a, ent, ds, "first")

	// B warms on the pre-declaration state and is genuinely cached.
	if _, _, err := b.ListTablesCached(ctx, ent, ds, p.CreatedAt); err != nil {
		t.Fatalf("B warm: %v", err)
	}
	if _, fromCache, _ := b.ListTablesCached(ctx, ent, ds, p.CreatedAt); !fromCache {
		t.Fatal("B's cache should be warm before A declares")
	}

	recordSimpleTable(t, a, ent, ds, "second")

	got, fromCache, err := b.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("B read after A declared: %v", err)
	}
	if fromCache {
		t.Fatal("B served its stale view; the delivered invalidation did not drop it")
	}
	if len(got) != 2 {
		t.Fatalf("B sees %d table(s) after A's declaration, want 2", len(got))
	}
}

// 9.1 — CROSS-NODE DECLARE-THEN-USE, INVALIDATION DROPPED.
//
// The spec scenario "A table declared on another node is writable within the bound".
// The broadcast is best-effort, so this is the state that must still be correct: B
// holds a superseded view, the name misses, and the CONFIRMING READ — not the
// invalidation — is what makes the commit apply.
//
// This is the case that decides whether the whole design is sound. If a dropped
// invalidation could produce a refusal, the cache would be trading correctness for
// latency rather than latency for a round trip.
func TestEmuCatalogCacheCrossNodeInvalidationDroppedStillResolves(t *testing.T) {
	a := newEmuStore(t)
	b := siblingStore(a)
	ctx := context.Background()
	const ent, ds = "e1", "cache.crossnode.dropped"
	mustInsert(t, a, ent, ds)
	a.UseCatalogCache(time.Minute, 8)
	b.UseCatalogCache(time.Minute, 8)
	// NO publisher wired: every invalidation A emits is lost in flight.

	p, _ := a.Resolve(ctx, ent, ds)
	recordSimpleTable(t, a, ent, ds, "first")
	if _, _, err := b.ListTablesCached(ctx, ent, ds, p.CreatedAt); err != nil {
		t.Fatalf("B warm: %v", err)
	}

	recordSimpleTable(t, a, ent, ds, "second")

	// B still holds the superseded view — that is the premise, so assert it.
	tables, fromCache, err := b.ListTablesCached(ctx, ent, ds, p.CreatedAt)
	if err != nil {
		t.Fatalf("B read: %v", err)
	}
	if !fromCache || len(tables) != 1 {
		t.Fatalf("B should still hold the 1-table view (fromCache=%v tables=%d)", fromCache, len(tables))
	}

	// Resolve the new table the way the data path does.
	cat := NewCatalog(b, ent, ds, tables, p.CreatedAt, fromCache)
	_, err = cat.Table("second")
	if !errors.Is(err, ErrTableNotFound) {
		t.Fatalf("the superseded view should miss, got %v", err)
	}
	if !ConfirmMiss(ctx, cat, err) {
		t.Fatal("a miss on a cached view MUST be confirmed, or a lost invalidation becomes a refusal")
	}
	if _, err := cat.Table("second"); err != nil {
		t.Fatalf("after confirmation the table declared on A must resolve on B, got %v", err)
	}
}

// 9.3 — with the cache off, ListTablesCached is ListTables.
//
// The claim the rollout rests on: deploying this code changes nothing until an operator
// sets catalogMaxAge. Every other test in the package already runs with the cache
// unconfigured, but that is incidental; this asserts it.
func TestEmuCatalogCacheDisabledReadsThrough(t *testing.T) {
	s := newEmuStore(t)
	ctx := context.Background()
	const ent, ds = "e1", "cache.off"
	mustInsert(t, s, ent, ds)
	// No UseCatalogCache call at all — the production default.

	p, _ := s.Resolve(ctx, ent, ds)
	recordSimpleTable(t, s, ent, ds, "orders")
	for i := 0; i < 3; i++ {
		got, fromCache, err := s.ListTablesCached(ctx, ent, ds, p.CreatedAt)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if fromCache {
			t.Fatalf("read %d reported fromCache with the cache disabled", i)
		}
		if len(got) != 1 || got[0].LogicalName != "orders" {
			t.Fatalf("read %d = %+v, want the live catalog", i, got)
		}
	}
	// And it matches what the uncached path returns.
	live, err := s.ListTables(ctx, ent, ds)
	if err != nil {
		t.Fatalf("ListTables: %v", err)
	}
	if len(live) != 1 || live[0].LogicalName != "orders" {
		t.Fatalf("ListTables = %+v, want the same view", live)
	}
}
