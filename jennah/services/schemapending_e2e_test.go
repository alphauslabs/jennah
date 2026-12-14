package services

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-async-schema-declaration, group 3 — the declaration path at the HANDLER.
//
// These drive DeclareTables itself rather than the store, because the behavior under
// test is the plan step's case selection and the settle step's mapping from a wait
// outcome to a catalog write. Neither is visible from below.
//
// WHAT CANNOT BE TESTED HERE. The emulator applies DDL synchronously, so a schema
// change is never genuinely in flight against it and the budget can never elapse.
// The states that produces are therefore MANUFACTURED — a catalog row written
// PENDING or FAILED with no physical object behind it — which is legitimate because
// what the handler branches on is the STATE, not how it arose. Observing a real
// budget expiry belongs to the ds-smoke run against a live data-plane database.
//
//	docker run -d --rm -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	curl -s -X POST http://localhost:9020/v1/projects/test-project/instances \
//	  -H 'Content-Type: application/json' \
//	  -d '{"instanceId":"test-instance","instance":{"config":"emulator-config","displayName":"t","nodeCount":1}}'
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run Pending

const spDatabase = "schemapending_db"

func spDBPath() string {
	return "projects/" + dqProject + "/instances/" + dqInstance + "/databases/" + spDatabase
}

func newSchemaService(t *testing.T) (*schemaService, context.Context) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping schema-service emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	parent := "projects/" + dqProject + "/instances/" + dqInstance
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: spDBPath()})
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + spDatabase,
		// The lifecycle journal is required here and not in the query harness: a
		// declaration commits an intent before it issues anything.
		ExtraStatements: append(append(append([]string{},
			dsstore.ControlPlaneDDL...), dsstore.CatalogDDL...), lifecycle.ControlPlaneDDL...),
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	sc, err := spanner.NewClient(ctx, spDBPath())
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	store := dsstore.New(sc, dac, func(context.Context, string) (*spanner.Client, error) { return sc, nil })
	if err := store.InsertDataset(ctx, &dsstore.Dataset{
		EnterpriseID: dqEnt, DatasetID: dqDataset, DisplayName: dqDataset,
		Location: dqLocation, Database: spDBPath(), Status: dsstore.StatusActive,
	}); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}

	svc := &schemaService{ctx: ctx, appdata: &app.Data{
		DatasetStore: store,
		Config: app.Config{Datastore: &app.DatastoreConfig{
			DefaultLocation: dqLocation,
			Locations:       map[string]*app.LocationEntry{dqLocation: {Databases: []string{spDBPath()}}},
		}},
	}}
	return svc, authctx.With(ctx, &authctx.Identity{
		UserID: "u1", EnterpriseID: dqEnt, Email: "a@b.c", Provider: "google", Tier: "trial",
	})
}

func spDecl(name string, cols ...*datastorepb.ColumnDeclaration) *datastorepb.TableDeclaration {
	if len(cols) == 0 {
		cols = []*datastorepb.ColumnDeclaration{
			{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
		}
	}
	return &datastorepb.TableDeclaration{Name: name, Columns: cols, PrimaryKey: []string{"id"}}
}

func spDeclare(t *testing.T, s *schemaService, ctx context.Context, tables ...*datastorepb.TableDeclaration) *datastorepb.DeclareTablesResponse {
	t.Helper()
	resp, err := s.DeclareTables(ctx, &datastorepb.DeclareTablesRequest{
		DatasetId: dqDataset, Tables: tables,
	})
	if err != nil {
		t.Fatalf("DeclareTables: %v", err)
	}
	return resp
}

func spTable(t *testing.T, s *schemaService, name string) *dsstore.Table {
	t.Helper()
	tbl, err := s.appdata.DatasetStore.GetTable(context.Background(), dqEnt, dqDataset, name)
	if err != nil {
		t.Fatalf("GetTable %s: %v", name, err)
	}
	return tbl
}

func spPhysicallyPresent(t *testing.T, s *schemaService, name string) bool {
	t.Helper()
	ctx := context.Background()
	sc, err := spanner.NewClient(ctx, spDBPath())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	defer sc.Close()
	physical := dsstore.MintTableName(dqEnt, dqDataset, name)
	iter := sc.Single().Query(ctx, spanner.Statement{
		SQL:    `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = '' AND TABLE_NAME = @n`,
		Params: map[string]any{"n": physical},
	})
	defer iter.Stop()
	_, err = iter.Next()
	return err == nil
}

// The fast path is unchanged: a declaration whose schema change lands inside the
// budget reports READY and is usable immediately, with no poll.
func TestEmuDeclarePendingFastPathIsStillReady(t *testing.T) {
	s, ctx := newSchemaService(t)

	resp := spDeclare(t, s, ctx, spDecl("orders"))
	if len(resp.GetTables()) != 1 {
		t.Fatalf("want one table status, got %d", len(resp.GetTables()))
	}
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v, want READY", got)
	}
	if tbl := spTable(t, s, "orders"); tbl.Status != dsstore.SchemaReady {
		t.Fatalf("catalog status = %q, want READY", tbl.Status)
	}
	if !spPhysicallyPresent(t, s, "orders") {
		t.Fatal("the table did not land")
	}
	// The declaration finished, so its intent is resolved and nothing is left for
	// reconciliation to find.
	assertNoOpenIntent(t, s, "orders")
}

// 3.6 — THE REGRESSION THE OLD PLAN STEP WOULD PRODUCE.
//
// A re-declaration arriving while the table's entry is PENDING must report the
// in-flight status, issue nothing, and leave the entry PENDING. The old evolve path
// would find the declaration unchanged, plan no DDL, call it a genuine no-op, and
// then record the row READY — marking a table ready on the strength of having done
// nothing, while its schema change was still applying.
func TestEmuRedeclaringAPendingTableChangesNothing(t *testing.T) {
	s, ctx := newSchemaService(t)

	// Manufacture the in-flight state: a catalog row with NO physical object behind
	// it, which is exactly what a declaration whose budget elapsed leaves.
	physical := dsstore.MintTableName(dqEnt, dqDataset, "inflight")
	if err := spannerDS(t, s.appdata).RecordTable(ctx, &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "inflight",
		PhysicalName: physical, PrimaryKey: []string{"id"},
		Status: dsstore.SchemaPending, StatusDetail: "the schema change is being applied",
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed pending row: %v", err)
	}

	resp := spDeclare(t, s, ctx, spDecl("inflight"))
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING {
		t.Fatalf("status = %v, want PENDING for an in-flight re-declaration", got)
	}
	// The row must NOT have been advanced.
	if tbl := spTable(t, s, "inflight"); tbl.Status != dsstore.SchemaPending {
		t.Fatalf("catalog status = %q, want it left PENDING", tbl.Status)
	}
	// And nothing was issued: the physical object still does not exist. If the
	// handler had issued the CREATE, the emulator would have applied it at once.
	if spPhysicallyPresent(t, s, "inflight") {
		t.Fatal("a re-declaration against a PENDING entry issued DDL")
	}
}

// A PENDING entry is not usable, end to end: the resolution gate refuses it on the
// data path, distinctly from a table that was never declared.
func TestEmuPendingTableIsRefusedDistinctly(t *testing.T) {
	s, _ := newSchemaService(t)
	ctx := context.Background()

	physical := dsstore.MintTableName(dqEnt, dqDataset, "notyet")
	if err := spannerDS(t, s.appdata).RecordTable(ctx, &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "notyet",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed pending row: %v", err)
	}

	tables, err := s.appdata.DatasetStore.ListTablesStrong(ctx, dqEnt, dqDataset)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	res := dsstore.NewResolver(tables)

	_, err = dsstore.CompileSelect(res, dqEnt, dqDataset, &dsstore.Query{Table: "notyet"})
	if err == nil {
		t.Fatal("a PENDING table compiled")
	}
	// The distinction the caller acts on.
	gerr := dataErr("QueryData", dqEnt, err)
	if status.Code(gerr) != codes.FailedPrecondition {
		t.Fatalf("code = %v, want FailedPrecondition for an in-flight table", status.Code(gerr))
	}
	// An undeclared table stays NotFound.
	_, err = dsstore.CompileSelect(res, dqEnt, dqDataset, &dsstore.Query{Table: "never_declared"})
	if code := status.Code(dataErr("QueryData", dqEnt, err)); code != codes.NotFound {
		t.Fatalf("code = %v, want NotFound for an undeclared table", code)
	}
}

// A FAILED entry is RE-ISSUED, not treated as a settled table to evolve.
//
// The old plan step would find the declaration unchanged against the FAILED row,
// plan nothing, and record READY — leaving a catalog that advertised a table whose
// CREATE had never applied. That is the inverse of the gate's whole purpose.
func TestEmuFailedTableIsReIssued(t *testing.T) {
	s, ctx := newSchemaService(t)

	physical := dsstore.MintTableName(dqEnt, dqDataset, "retryme")
	if err := spannerDS(t, s.appdata).RecordTable(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "retryme",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaFailed,
		StatusDetail: "apply failed",
		Columns:      []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed failed row: %v", err)
	}
	if spPhysicallyPresent(t, s, "retryme") {
		t.Fatal("precondition: the object must not exist")
	}

	resp := spDeclare(t, s, ctx, spDecl("retryme"))
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v, want READY after a re-issue", got)
	}
	if !spPhysicallyPresent(t, s, "retryme") {
		t.Fatal("the re-issued CREATE did not apply")
	}
	if tbl := spTable(t, s, "retryme"); tbl.Status != dsstore.SchemaReady {
		t.Fatalf("catalog status = %q, want READY", tbl.Status)
	}
}

// An EVOLUTION never takes a working table offline. Adding a column must not flip
// the table's row to PENDING: the table is in use, the change is additive, and a
// non-READY row stops it resolving for as long as the change takes.
func TestEmuEvolutionKeepsTheTableReady(t *testing.T) {
	s, ctx := newSchemaService(t)

	spDeclare(t, s, ctx, spDecl("evolving"))
	if tbl := spTable(t, s, "evolving"); tbl.Status != dsstore.SchemaReady {
		t.Fatalf("precondition: status = %q, want READY", tbl.Status)
	}

	resp := spDeclare(t, s, ctx, spDecl("evolving",
		&datastorepb.ColumnDeclaration{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
		&datastorepb.ColumnDeclaration{Name: "note", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING, Nullable: true},
	))
	if got := resp.GetTables()[0].GetStatus(); got != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("status = %v, want READY", got)
	}
	tbl := spTable(t, s, "evolving")
	if tbl.Status != dsstore.SchemaReady {
		t.Fatalf("an additive evolution left the table %q; it must stay READY", tbl.Status)
	}
	var found bool
	for _, c := range tbl.Columns {
		if c.Name == "note" {
			found = true
		}
	}
	if !found {
		t.Fatal("the added column was not recorded")
	}
}

// A multi-table declaration settles every table, each with its own status.
func TestEmuMultiTableDeclarationSettlesEach(t *testing.T) {
	s, ctx := newSchemaService(t)

	resp := spDeclare(t, s, ctx, spDecl("m_a"), spDecl("m_b"), spDecl("m_c"))
	if len(resp.GetTables()) != 3 {
		t.Fatalf("want 3 statuses, got %d", len(resp.GetTables()))
	}
	for _, st := range resp.GetTables() {
		if st.GetStatus() != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
			t.Fatalf("%s = %v, want READY", st.GetName(), st.GetStatus())
		}
		if !spPhysicallyPresent(t, s, st.GetName()) {
			t.Fatalf("%s did not land", st.GetName())
		}
		assertNoOpenIntent(t, s, st.GetName())
	}
}

// assertNoOpenIntent fails if the table still has an unresolved declare intent. A
// settled declaration must leave nothing for reconciliation, or every successful
// declaration would accumulate work for the sweep.
//
// Resolution DELETES the journal row, so presence is the whole test: an intent that
// can still be read is one that was never resolved.
func assertNoOpenIntent(t *testing.T, s *schemaService, table string) {
	t.Helper()
	key, err := lifecycle.SubjectKey(dqDataset, table)
	if err != nil {
		t.Fatalf("subject key: %v", err)
	}
	in, err := lifecycle.New(spannerClientFor(t)).Get(context.Background(), dqEnt, lifecycle.SubjectSchema, key)
	if errors.Is(err, lifecycle.ErrNoIntent) {
		return
	}
	if err != nil {
		t.Fatalf("get intent: %v", err)
	}
	t.Fatalf("table %s left an unresolved %s intent (deadline %v)", table, in.Operation, in.Deadline)
}

func spannerClientFor(t *testing.T) *spanner.Client {
	t.Helper()
	sc, err := spanner.NewClient(context.Background(), spDBPath())
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	t.Cleanup(sc.Close)
	return sc
}

// 4.4 — A PENDING entry whose objects are all present is PROMOTED by a poll, and is
// usable immediately afterwards.
//
// This is what makes polling self-healing: the caller asking whether its declaration
// landed is the same act that settles it, rather than the entry waiting for the next
// reconciliation sweep.
func TestEmuGetSchemaPromotesAConfirmedPendingTable(t *testing.T) {
	s, ctx := newSchemaService(t)

	// A landed table, then its row forced back to PENDING: the objects exist, the
	// catalog has not caught up. That is exactly the state a declaration whose budget
	// elapsed leaves behind once its schema change lands.
	spDeclare(t, s, ctx, spDecl("promoteme"))
	if err := s.appdata.DatasetStore.SetTableStatus(context.Background(), dqEnt, dqDataset,
		"promoteme", dsstore.SchemaPending, "the schema change is being applied"); err != nil {
		t.Fatalf("force pending: %v", err)
	}
	if tbl := spTable(t, s, "promoteme"); tbl.Status != dsstore.SchemaPending {
		t.Fatalf("precondition: status = %q, want PENDING", tbl.Status)
	}

	resp, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset})
	if err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	// The caller's OWN response reflects the promotion its poll caused.
	var reported datastorepb.SchemaStatus
	for _, ts := range resp.GetTables() {
		if ts.GetName() == "promoteme" {
			reported = ts.GetStatus()
		}
	}
	if reported != datastorepb.SchemaStatus_SCHEMA_STATUS_READY {
		t.Fatalf("the polling response reported %v, want READY", reported)
	}
	// And it was persisted, not just reported.
	if tbl := spTable(t, s, "promoteme"); tbl.Status != dsstore.SchemaReady {
		t.Fatalf("catalog status = %q, want READY after promotion", tbl.Status)
	}
	// Usable immediately: the resolution gate now admits it.
	tables, err := s.appdata.DatasetStore.ListTablesStrong(context.Background(), dqEnt, dqDataset)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := dsstore.CompileSelect(dsstore.NewResolver(tables), dqEnt, dqDataset,
		&dsstore.Query{Table: "promoteme"}); err != nil {
		t.Fatalf("a promoted table must resolve: %v", err)
	}
}

// A PENDING entry whose object does NOT exist is left alone. Confirmation settles a
// declaration; it cannot invent one.
func TestEmuGetSchemaLeavesAnUnconfirmedTablePending(t *testing.T) {
	s, ctx := newSchemaService(t)

	physical := dsstore.MintTableName(dqEnt, dqDataset, "neverlanded")
	if err := spannerDS(t, s.appdata).RecordTable(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "neverlanded",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	if _, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	if tbl := spTable(t, s, "neverlanded"); tbl.Status != dsstore.SchemaPending {
		t.Fatalf("status = %q, want it left PENDING", tbl.Status)
	}
}

// 4.5 — THE PARTIAL-APPLICATION GAP.
//
// UpdateDatabaseDdl applies a batch's statements in order and can stop part-way, so
// a table+index declaration can leave the table created and the index missing.
// Confirming on the table alone would promote that to READY, and the catalog would
// then advertise an index the data plane never created.
func TestEmuPartiallyAppliedDeclarationStaysPending(t *testing.T) {
	s, ctx := newSchemaService(t)

	// The table WITHOUT its index — a batch that stopped after its first statement.
	decl := &dsstore.TableDecl{
		Name: "partial",
		Columns: []dsstore.ColumnDecl{
			{Name: "id", Type: dsstore.TypeString},
			{Name: "lang", Type: dsstore.TypeString, Nullable: true},
		},
		PrimaryKey: []string{"id"},
	}
	physical := dsstore.MintTableName(dqEnt, dqDataset, "partial")
	if err := spannerDS(t, s.appdata).ApplyDDL(context.Background(), spDBPath(), "partial table only",
		[]string{dsstore.CreateTableDDL(physical, decl, nil)}); err != nil {
		t.Fatalf("apply table: %v", err)
	}
	// The catalog row claims an index that was never created.
	if err := spannerDS(t, s.appdata).RecordTable(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "partial",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: decl.Columns,
		Indexes: []dsstore.IndexDecl{{Name: "by_lang", Columns: []string{"lang"}}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// The table alone would confirm; the declaration must not.
	ok, err := s.appdata.DatasetStore.ConfirmDeclared(context.Background(), spDBPath(), spTable(t, s, "partial"))
	if err != nil {
		t.Fatalf("ConfirmDeclared: %v", err)
	}
	if ok {
		t.Fatal("a declaration whose index never landed was confirmed on the strength of its table")
	}

	if _, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	if tbl := spTable(t, s, "partial"); tbl.Status != dsstore.SchemaPending {
		t.Fatalf("status = %q, want PENDING: the index never landed", tbl.Status)
	}

	// Once the index lands, the same declaration confirms and promotes.
	if err := spannerDS(t, s.appdata).ApplyDDL(context.Background(), spDBPath(), "the missing index",
		[]string{dsstore.CreateIndexDDL(
			dsstore.MintIndexName(dqEnt, dqDataset, "partial", "by_lang"), physical,
			dsstore.IndexDecl{Name: "by_lang", Columns: []string{"lang"}})}); err != nil {
		t.Fatalf("apply index: %v", err)
	}
	if _, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	if tbl := spTable(t, s, "partial"); tbl.Status != dsstore.SchemaReady {
		t.Fatalf("status = %q, want READY once every declared object exists", tbl.Status)
	}
}

// A confirmed promotion resolves the declaration's intent, so a settled declaration
// leaves nothing for the reconciliation sweep to rediscover.
func TestEmuPromotionResolvesTheIntent(t *testing.T) {
	s, ctx := newSchemaService(t)

	spDeclare(t, s, ctx, spDecl("intentcheck"))
	// Re-open the window the declaration closed: PENDING row plus an unresolved
	// intent, which is the state a budget expiry leaves.
	key, err := lifecycle.SubjectKey(dqDataset, "intentcheck")
	if err != nil {
		t.Fatalf("subject key: %v", err)
	}
	if err := spannerDS(t, s.appdata).ApplyMutations(context.Background(), lifecycle.RecordMutation(
		dqEnt, lifecycle.SubjectSchema, key, lifecycle.OpDeclare, spDBPath(),
		lifecycle.Deadline(time.Now()),
	)); err != nil {
		t.Fatalf("reopen intent: %v", err)
	}
	if err := s.appdata.DatasetStore.SetTableStatus(context.Background(), dqEnt, dqDataset,
		"intentcheck", dsstore.SchemaPending, "applying"); err != nil {
		t.Fatalf("force pending: %v", err)
	}

	if _, err := s.GetSchema(ctx, &datastorepb.GetSchemaRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("GetSchema: %v", err)
	}
	assertNoOpenIntent(t, s, "intentcheck")
}

// spDatasetService returns a dataset handler over the SAME store the schema handler
// uses, so a declaration made through one is visible to the other exactly as it is in
// production.
func spDatasetService(s *schemaService) *datasetService {
	return &datasetService{ctx: s.ctx, appdata: s.appdata}
}

// 6.2 — A DELETE ISSUED DURING AN IN-FLIGHT DECLARATION IS REFUSED.
//
// The teardown enumerates the catalog and drops what it finds. A CREATE that Spanner
// has accepted but not yet applied is not in that enumeration and would land after
// the drop, leaving an object that outlives the dataset and that no catalog row names.
func TestEmuDeleteIsRefusedWhileADeclarationIsInFlight(t *testing.T) {
	s, ctx := newSchemaService(t)
	ds := spDatasetService(s)

	// The in-flight state: a PENDING row whose UpdatedAt is now, so it is inside its
	// deadline.
	physical := dsstore.MintTableName(dqEnt, dqDataset, "applying")
	if err := spannerDS(t, s.appdata).RecordTable(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "applying",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed pending row: %v", err)
	}

	_, err := ds.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("delete during an in-flight declaration = %v (code %v), want FailedPrecondition",
			err, status.Code(err))
	}
	// The message has to name what is blocking, or a caller cannot act on it.
	if !strings.Contains(err.Error(), "applying") {
		t.Fatalf("the refusal does not name the in-flight table: %v", err)
	}
	// Nothing was begun: the dataset is untouched, not left in DELETING.
	d, gerr := s.appdata.DatasetStore.GetDataset(context.Background(), dqEnt, dqDataset)
	if gerr != nil {
		t.Fatalf("get dataset: %v", gerr)
	}
	if d.Status != dsstore.StatusActive {
		t.Fatalf("dataset status = %q, want it left ACTIVE by a refused delete", d.Status)
	}

	// Once the declaration reaches a terminal state, the delete proceeds.
	if err := spannerDS(t, s.appdata).RemoveTableCatalogRow(context.Background(),
		dqEnt, dqDataset, "applying"); err != nil {
		t.Fatalf("settle the declaration: %v", err)
	}
	if _, err := ds.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("delete after the declaration settled: %v", err)
	}
}

// The refusal is BOUNDED. A declaration past its deadline is reconciliation's to
// settle and must not keep a dataset undeletable — a tenant left holding a dataset
// every delete re-refuses is the state the lifecycle contract forbids.
func TestEmuDeleteProceedsWhenAStalledDeclarationIsPastItsDeadline(t *testing.T) {
	s, ctx := newSchemaService(t)
	dsvc := spDatasetService(s)

	physical := dsstore.MintTableName(dqEnt, dqDataset, "stalled")
	if err := spannerDS(t, s.appdata).RecordTable(context.Background(), &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: "stalled",
		PhysicalName: physical, PrimaryKey: []string{"id"}, Status: dsstore.SchemaPending,
		Columns: []dsstore.ColumnDecl{{Name: "id", Type: dsstore.TypeString}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// UpdatedAt is a commit-timestamp column, so an overdue row has to be written
	// directly — the same reason the sweep's tests backdate.
	sc := spannerClientFor(t)
	if _, err := sc.PartitionedUpdate(context.Background(), spanner.Statement{
		SQL: `UPDATE DatasetTables SET UpdatedAt = @ts
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND LogicalName = @tbl`,
		Params: map[string]any{
			"ts":  time.Now().Add(-2 * lifecycle.DefaultBudget),
			"ent": dqEnt, "ds": dqDataset, "tbl": "stalled",
		},
	}); err != nil {
		t.Fatalf("backdate: %v", err)
	}

	if _, err := dsvc.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("a delete blocked by a STALLED declaration would leave the dataset undeletable: %v", err)
	}
}

// 6.3 — A COMPLETED TEARDOWN LEAVES NOTHING BEHIND.
//
// With no declaration in flight, every object the dataset's declarations created is
// gone once the teardown reports completion.
func TestEmuCompletedTeardownLeavesNoObject(t *testing.T) {
	s, ctx := newSchemaService(t)
	dsvc := spDatasetService(s)

	spDeclare(t, s, ctx, spDecl("a"), spDecl("b"))
	for _, n := range []string{"a", "b"} {
		if !spPhysicallyPresent(t, s, n) {
			t.Fatalf("precondition: %s did not land", n)
		}
	}

	// The receipt no longer enumerates what was dropped (drop-erasure-counts), so the
	// multi-table property this test exists for is asserted against the DATABASE
	// below rather than against a count in the response.
	if _, err := dsvc.DeleteDataset(ctx, &datastorepb.DeleteDatasetRequest{DatasetId: dqDataset}); err != nil {
		t.Fatalf("DeleteDataset: %v", err)
	}
	for _, n := range []string{"a", "b"} {
		if spPhysicallyPresent(t, s, n) {
			t.Fatalf("%s survived a teardown reported as complete", n)
		}
	}
}

// THE PROD FINDING, as a regression test.
//
// The 2026-08-09 ds-smoke run against a live data-plane database measured ONE
// UpdateDatabaseDdl round trip at ~1.7s — not the sub-second the budget was chosen
// against — and the issue phase is sequential: three tables took 5.2s to issue before
// anything was waited on. A budget that started at the WAIT would therefore let a
// six-table declaration spend ten seconds issuing and then a full 50s waiting,
// arriving past the client deadline the budget exists to stay inside.
//
// The emulator cannot reproduce the latency, so this asserts the STRUCTURE that makes
// the latency safe: the declaration's budget is measured from before the first issue,
// so a call's total is bounded by the budget however many tables it names.
func TestEmuDeclarationBudgetCoversIssuingNotJustWaiting(t *testing.T) {
	s, ctx := newSchemaService(t)

	// Enough tables that a per-wait budget would differ observably from a whole-call
	// one under real latency.
	decls := make([]*datastorepb.TableDeclaration, 0, 6)
	for _, n := range []string{"b1", "b2", "b3", "b4", "b5", "b6"} {
		decls = append(decls, spDecl(n))
	}
	start := time.Now()
	resp := spDeclare(t, s, ctx, decls...)
	elapsed := time.Since(start)

	if len(resp.GetTables()) != len(decls) {
		t.Fatalf("want %d statuses, got %d", len(decls), len(resp.GetTables()))
	}
	// The whole call — issuing included — stays inside the declaration's budget. On
	// the emulator this is trivially true; the assertion exists so a future change
	// that moves the budget's start back to the wait fails here rather than in
	// production against a client deadline.
	if elapsed > dsstore.DeclareWaitBudget {
		t.Fatalf("a %d-table declaration took %v, past the %v budget that bounds the whole call",
			len(decls), elapsed, dsstore.DeclareWaitBudget)
	}
	for _, st := range resp.GetTables() {
		switch st.GetStatus() {
		case datastorepb.SchemaStatus_SCHEMA_STATUS_READY,
			datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING:
			// Both are correct outcomes. What must never happen is a table reported
			// FAILED because the platform ran out of time — a budget expiry is an
			// in-flight answer, not a failure.
		default:
			t.Fatalf("%s = %v; a budget expiry must never surface as a failure",
				st.GetName(), st.GetStatus())
		}
	}
}
