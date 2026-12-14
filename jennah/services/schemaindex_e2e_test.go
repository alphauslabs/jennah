package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-index-evolution, group 4: adding a secondary index to an existing table, at
// the HANDLER. Same emulator recipe and the same caveat as schemapending_e2e_test.go:
// the emulator applies DDL synchronously, so a still-building index is MANUFACTURED
// (a PENDING index row with no physical index behind it, or one created later).

// ixDecl is a two-column table declaration (id, email) with the given indexes.
func ixDecl(name string, ixs ...*datastorepb.IndexDeclaration) *datastorepb.TableDeclaration {
	d := spDecl(name,
		&datastorepb.ColumnDeclaration{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
		&datastorepb.ColumnDeclaration{Name: "email", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING, Nullable: true},
	)
	d.Indexes = ixs
	return d
}

func byEmail(unique bool) *datastorepb.IndexDeclaration {
	return &datastorepb.IndexDeclaration{Name: "by_email", Columns: []string{"email"}, Unique: unique}
}

// schemaOf returns the table's entry in a GetSchema response.
func schemaOf(t *testing.T, s *schemaService, ctx context.Context, name string) (*datastorepb.TableSchema, *datastorepb.SchemaUsage) {
	t.Helper()
	resp, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset})
	if err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	for _, ts := range resp.GetTables() {
		if ts.GetName() == name {
			return ts, resp.GetUsage()
		}
	}
	t.Fatalf("GetSchema does not list %s", name)
	return nil, nil
}

func listsIndex(ts *datastorepb.TableSchema, name string) bool {
	for _, ix := range ts.GetIndexes() {
		if ix.GetName() == name {
			return true
		}
	}
	return false
}

// physicalIndexState asks the data plane about one of the table's indexes.
func physicalIndexState(t *testing.T, s *schemaService, table, index string) dsstore.IndexState {
	t.Helper()
	tbl := spTable(t, s, table)
	probe := *tbl
	probe.Indexes = []dsstore.IndexDecl{{Name: index}}
	states, err := s.appdata.DatasetStore.IndexStates(context.Background(), spDBPath(), &probe, []string{index})
	if err != nil {
		t.Fatalf("index states: %v", err)
	}
	return states[index]
}

func insertRows(t *testing.T, table string, rows map[string]string) {
	t.Helper()
	physical := dsstore.MintTableName(dqEnt, dqDataset, table)
	var muts []*spanner.Mutation
	for id, email := range rows {
		muts = append(muts, spanner.InsertMap(physical, map[string]any{
			"EnterpriseId": dqEnt, "DatasetId": dqDataset,
			dsstore.PhysicalColumnName("id"): id, dsstore.PhysicalColumnName("email"): email,
		}))
	}
	if _, err := spannerClientFor(t).Apply(context.Background(), muts); err != nil {
		t.Fatalf("insert rows: %v", err)
	}
}

// 4.1: re-declaring a READY table with one more index creates it, the table stays
// READY, and the index is listed once built. Re-declaring it again is a no-op.
func TestEmuIndexAddedToAReadyTable(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, ixDecl("users"))
	insertRows(t, "users", map[string]string{"u1": "a@x", "u2": "b@x"})

	resp := spDeclare(t, s, ctx, ixDecl("users", byEmail(false)))
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v (%s), want READY", got, resp.GetTables()[0].GetStatusDetail())
	}
	if physicalIndexState(t, s, "users", "by_email") != dsstore.IndexBuilt {
		t.Fatal("the index was not created on the data plane")
	}
	ts, usage := schemaOf(t, s, ctx, "users")
	if !listsIndex(ts, "by_email") || ts.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY || ts.GetStatusDetail() != "" {
		t.Fatalf("schema = %+v, want READY listing by_email with no detail", ts)
	}
	if usage.GetIndexes() != 1 {
		t.Errorf("usage.indexes = %d, want 1", usage.GetIndexes())
	}
	assertNoOpenIntent(t, s, "users")

	// Re-declaring the same index issues nothing and reports READY.
	resp = spDeclare(t, s, ctx, ixDecl("users", byEmail(false)))
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("re-declare status = %v, want READY", got)
	}
	// Omitting it keeps it.
	spDeclare(t, s, ctx, ixDecl("users"))
	if ts, _ := schemaOf(t, s, ctx, "users"); !listsIndex(ts, "by_email") {
		t.Fatal("omitting an index from a declaration removed it")
	}
}

// 4.1: THE MISREPORT. A declaration adding both a column and an index applies both,
// and the catalog names neither before it exists. The old settle step recorded every
// declared index as present although it never issued a CREATE INDEX.
func TestEmuColumnPlusIndexEvolution(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, ixDecl("orders"))

	d := ixDecl("orders", &datastorepb.IndexDeclaration{Name: "by_total", Columns: []string{"total"}})
	d.Columns = append(d.Columns, &datastorepb.ColumnDeclaration{Name: "total", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64, Nullable: true})
	resp := spDeclare(t, s, ctx, d)
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v (%s), want READY", got, resp.GetTables()[0].GetStatusDetail())
	}
	if physicalIndexState(t, s, "orders", "by_total") != dsstore.IndexBuilt {
		t.Fatal("the catalog lists by_total but the data plane does not hold it")
	}
	tbl := spTable(t, s, "orders")
	if len(tbl.Columns) != 3 {
		t.Fatalf("columns = %v, want the new column recorded", tbl.Columns)
	}
	if len(tbl.Indexes) != 1 || tbl.Indexes[0].Name != "by_total" || tbl.Indexes[0].Status != dsstore.SchemaReady {
		t.Fatalf("indexes = %+v, want exactly by_total READY", tbl.Indexes)
	}
	assertNoOpenIntent(t, s, "orders")
}

// 4.2: a UNIQUE index over existing duplicate values fails, is reported FAILED
// naming the index, is not listed or counted, and leaves the table READY and its rows
// intact.
func TestEmuUniqueIndexOverDuplicatesFails(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, ixDecl("people"))
	insertRows(t, "people", map[string]string{"p1": "same@x", "p2": "same@x", "p3": "other@x"})

	resp := spDeclare(t, s, ctx, ixDecl("people", byEmail(true)))
	st := resp.GetTables()[0]
	if st.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED {
		t.Fatalf("status = %v, want FAILED", st.GetStatus())
	}
	if !strings.Contains(st.GetStatusDetail(), `"by_email"`) {
		t.Errorf("the failure does not name the index: %q", st.GetStatusDetail())
	}
	tbl := spTable(t, s, "people")
	if tbl.Status != dsstore.SchemaReady || len(tbl.Indexes) != 0 {
		t.Fatalf("catalog = status %q indexes %+v, want READY with the index row withdrawn", tbl.Status, tbl.Indexes)
	}
	ts, usage := schemaOf(t, s, ctx, "people")
	if listsIndex(ts, "by_email") || usage.GetIndexes() != 0 {
		t.Fatalf("a failed index is listed or counted: %+v usage=%d", ts.GetIndexes(), usage.GetIndexes())
	}
	if physicalIndexState(t, s, "people", "by_email") != dsstore.IndexAbsent {
		t.Fatal("the failed index exists on the data plane")
	}
	// The table still resolves and its rows are intact.
	tables, err := s.appdata.DatasetStore.ListTablesStrong(context.Background(), dqEnt, dqDataset)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := dsstore.CompileSelect(dsstore.NewResolver(tables), dqEnt, dqDataset, &dsstore.Query{Table: "people"}); err != nil {
		t.Fatalf("the table no longer resolves: %v", err)
	}
	iter := spannerClientFor(t).Single().Query(context.Background(), spanner.Statement{
		SQL: "SELECT COUNT(*) FROM " + dsstore.MintTableName(dqEnt, dqDataset, "people"),
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count rows: %v", err)
	}
	var n int64
	if err := row.Column(0, &n); err != nil || n != 3 {
		t.Fatalf("rows = %d (%v), want the 3 rows intact", n, err)
	}
	// Everything the declaration did is accounted for, so its intent is resolved.
	assertNoOpenIntent(t, s, "people")
}

// 4.3: while an index added to an existing table is building, GetSchema reports the
// table READY, names the index in status_detail, does not list it, and counts it in
// usage. Once the data plane reports it built, the next GetSchema promotes and lists
// it.
func TestEmuGetSchemaReportsAndPromotesAPendingIndex(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, ixDecl("accounts"))
	// Manufacture a build in progress: the PENDING row exists, the index does not
	// yet (the record-before-issue window, or a build Spanner has not finished).
	if err := spannerDS(t, s.appdata).RecordIndexes(context.Background(), dqEnt, dqDataset, "accounts",
		[]dsstore.IndexDecl{{Name: "by_email", Columns: []string{"email"}}}); err != nil {
		t.Fatalf("seed pending index: %v", err)
	}

	ts, usage := schemaOf(t, s, ctx, "accounts")
	if ts.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v, want READY while an index builds", ts.GetStatus())
	}
	if listsIndex(ts, "by_email") {
		t.Fatal("a pending index is listed")
	}
	if !strings.Contains(ts.GetStatusDetail(), `"by_email"`) {
		t.Fatalf("status_detail %q does not name the pending index", ts.GetStatusDetail())
	}
	if usage.GetIndexes() != 1 {
		t.Errorf("usage.indexes = %d, want the pending index counted", usage.GetIndexes())
	}
	// A re-declaration while it builds is a no-op that reports it pending.
	resp := spDeclare(t, s, ctx, ixDecl("accounts", byEmail(false)))
	if got := resp.GetTables()[0]; got.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING ||
		!strings.Contains(got.GetStatusDetail(), `"by_email"`) {
		t.Fatalf("re-declare = %v %q, want PENDING naming the index", got.GetStatus(), got.GetStatusDetail())
	}
	if physicalIndexState(t, s, "accounts", "by_email") != dsstore.IndexAbsent {
		t.Fatal("re-declaring an index still building issued a second CREATE")
	}

	// The build finishes.
	if err := spannerDS(t, s.appdata).ApplyDDL(context.Background(), spDBPath(), "the index lands",
		[]string{dsstore.CreateIndexDDL(dsstore.MintIndexName(dqEnt, dqDataset, "accounts", "by_email"),
			dsstore.MintTableName(dqEnt, dqDataset, "accounts"), dsstore.IndexDecl{Name: "by_email", Columns: []string{"email"}})}); err != nil {
		t.Fatalf("apply index: %v", err)
	}
	ts, _ = schemaOf(t, s, ctx, "accounts")
	if !listsIndex(ts, "by_email") || ts.GetStatusDetail() != "" {
		t.Fatalf("after the build: indexes %v detail %q, want by_email listed and no detail", ts.GetIndexes(), ts.GetStatusDetail())
	}
	if tbl := spTable(t, s, "accounts"); tbl.Indexes[0].Status != dsstore.SchemaReady {
		t.Fatalf("index status = %q, want it promoted in the catalog", tbl.Indexes[0].Status)
	}
}

// 3.2: an evolution's new index spends index budget, counted against every index
// row including PENDING ones: at an enforcing ceiling the declaration is
// RESOURCE_EXHAUSTED and issues no DDL.
func TestEmuIndexEvolutionCountsAgainstTheCeiling(t *testing.T) {
	s, ctx := newSchemaService(t)
	setCeilingEnforced(t, true)
	st, known := entitlements.NewState(entitlements.TierTrial, time.Time{})
	if !known {
		t.Fatal("trial tier must be defined")
	}
	ctx = entitlements.With(ctx, &st)
	max := st.Ent().MaxIndexesPerDataset
	if max <= 0 || max == entitlements.Unlimited {
		t.Fatalf("this test needs a finite index ceiling, got %d", max)
	}

	spDeclare(t, s, ctx, ixDecl("budget"))
	// Fill the budget with PENDING rows: requested, still building.
	var seed []dsstore.IndexDecl
	for i := int64(0); i < max; i++ {
		seed = append(seed, dsstore.IndexDecl{Name: "seed_" + string(rune('a'+i)), Columns: []string{"email"}})
	}
	if err := spannerDS(t, s.appdata).RecordIndexes(context.Background(), dqEnt, dqDataset, "budget", seed); err != nil {
		t.Fatalf("seed: %v", err)
	}

	_, err := s.DeclareTables(ctx, &datastorepb.DeclareTablesRequest{DatasetId: dqDataset,
		Tables: []*datastorepb.TableDeclaration{ixDecl("budget", byEmail(false))}})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("err = %v, want ResourceExhausted", err)
	}
	if physicalIndexState(t, s, "budget", "by_email") != dsstore.IndexAbsent {
		t.Fatal("a refused declaration issued DDL")
	}
	for _, ix := range spTable(t, s, "budget").Indexes {
		if ix.Name == "by_email" {
			t.Fatal("a refused declaration recorded its index")
		}
	}
}

// A create settled by a poll promotes the indexes it declared with the table: left
// PENDING they would be hidden from the served view although they are built.
func TestEmuPromotedCreateServesItsIndexes(t *testing.T) {
	s, ctx := newSchemaService(t)
	spDeclare(t, s, ctx, ixDecl("withix", byEmail(true)))
	// Force the budget-elapsed state: table and index rows PENDING, objects present.
	if err := s.appdata.DatasetStore.SetTableStatus(context.Background(), dqEnt, dqDataset,
		"withix", dsstore.SchemaPending, "applying"); err != nil {
		t.Fatalf("force pending: %v", err)
	}
	if err := spannerDS(t, s.appdata).SetIndexStatus(context.Background(), dqEnt, dqDataset,
		"withix", "by_email", dsstore.SchemaPending); err != nil {
		t.Fatalf("force index pending: %v", err)
	}
	ts, _ := schemaOf(t, s, ctx, "withix")
	if ts.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY || !listsIndex(ts, "by_email") {
		t.Fatalf("schema = %+v, want READY with by_email listed", ts)
	}
	if tbl := spTable(t, s, "withix"); tbl.Indexes[0].Status != dsstore.SchemaReady {
		t.Fatalf("index status = %q, want READY", tbl.Indexes[0].Status)
	}
}

// 4.5: a dataset delete is refused while an index is being added to one of its
// tables, within the index's deadline. Spanner refuses to drop an index that is still
// being built, so a teardown racing the build fails part-way and leaves the dataset
// half-dropped in DELETING (observed live). The table is READY, so the table-level
// guard alone never saw it.
func TestEmuDeleteIsRefusedWhileAnIndexIsBeingBuilt(t *testing.T) {
	s, ctx := newSchemaService(t)
	dsvc := spDatasetService(s)
	spDeclare(t, s, ctx, ixDecl("building"))
	if err := spannerDS(t, s.appdata).RecordIndexes(context.Background(), dqEnt, dqDataset, "building",
		[]dsstore.IndexDecl{{Name: "by_email", Columns: []string{"email"}}}); err != nil {
		t.Fatalf("seed pending index: %v", err)
	}

	_, err := dsvc.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("delete during an index build = %v (code %v), want FailedPrecondition", err, status.Code(err))
	}
	if !strings.Contains(err.Error(), "building (index by_email)") {
		t.Fatalf("the refusal does not name the index being built: %v", err)
	}
	d, gerr := s.appdata.DatasetStore.GetDataset(context.Background(), dqEnt, dqDataset)
	if gerr != nil || d.Status != dsstore.StatusActive {
		t.Fatalf("dataset = %+v (%v), want it left ACTIVE by a refused delete", d, gerr)
	}

	// Once the index is built and promoted, the delete proceeds and drops it.
	if err := spannerDS(t, s.appdata).ApplyDDL(context.Background(), spDBPath(), "the index lands",
		[]string{dsstore.CreateIndexDDL(dsstore.MintIndexName(dqEnt, dqDataset, "building", "by_email"),
			dsstore.MintTableName(dqEnt, dqDataset, "building"), dsstore.IndexDecl{Name: "by_email", Columns: []string{"email"}})}); err != nil {
		t.Fatalf("apply index: %v", err)
	}
	if err := spannerDS(t, s.appdata).SetIndexStatus(context.Background(), dqEnt, dqDataset, "building", "by_email", dsstore.SchemaReady); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if _, err := dsvc.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("delete after the build finished: %v", err)
	}
	if spPhysicallyPresent(t, s, "building") {
		t.Fatal("the teardown left the table behind")
	}
}

// Past its deadline a pending index no longer blocks the delete, for the table
// guard's reason: a stalled build must not make a dataset undeletable.
func TestEmuDeleteProceedsWhenAStalledIndexIsPastItsDeadline(t *testing.T) {
	s, ctx := newSchemaService(t)
	dsvc := spDatasetService(s)
	spDeclare(t, s, ctx, ixDecl("stalledix"))
	if err := spannerDS(t, s.appdata).RecordIndexes(context.Background(), dqEnt, dqDataset, "stalledix",
		[]dsstore.IndexDecl{{Name: "by_email", Columns: []string{"email"}}}); err != nil {
		t.Fatalf("seed pending index: %v", err)
	}
	if _, err := spannerClientFor(t).PartitionedUpdate(context.Background(), spanner.Statement{
		SQL: `UPDATE DatasetIndexes SET CreatedAt = @ts
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @tbl`,
		Params: map[string]any{"ts": time.Now().Add(-2 * lifecycle.DefaultBudget), "ent": dqEnt, "ds": dqDataset, "tbl": "stalledix"},
	}); err != nil {
		t.Fatalf("backdate: %v", err)
	}
	if _, err := dsvc.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("a delete blocked by a STALLED index build would leave the dataset undeletable: %v", err)
	}
}
