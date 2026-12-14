package services

import (
	"context"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-query-projection §5.1 — THE WALK, AT THE LAYER THE DEFECT LIVED ON.
//
// This is the regression test the change exists for, and where it runs matters as
// much as what it asserts. `TestEmuQueryDataPagination` in internal/dsstore walks 7
// rows in pages of 3 and checks each is seen exactly once — but it runs at the STORE
// level and hand-rolls the handler's trim-and-resume logic, so it never calls
// encodeCursor, and its Query carries no Select. Both defects were therefore
// invisible to it, and rewriting this test at that level would recreate the blind
// spot rather than close it.
//
// So this drives the HANDLER: a real QueryDataRequest in, a real
// QueryDataResponse out, and the walk followed through `next_page_token` exactly as a
// caller would follow it.
//
//	docker run -d --rm -p 9010:9010 -p 9020:9020 gcr.io/cloud-spanner-emulator/emulator
//	curl -s -X POST http://localhost:9020/v1/projects/test-project/instances \
//	  -H 'Content-Type: application/json' \
//	  -d '{"instanceId":"test-instance","instance":{"config":"emulator-config","displayName":"t","nodeCount":1}}'
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run QueryProjection_E2E

const (
	dqProject  = "test-project"
	dqInstance = "test-instance"
	dqDatabase = "dataquery_db"
	dqEnt      = "e1"
	dqDataset  = "acme.prod"
	dqLocation = "regional-us-central1"
)

func dqDBPath() string {
	return "projects/" + dqProject + "/instances/" + dqInstance + "/databases/" + dqDatabase
}

// newDataService builds the real handler over an emulator-backed dataset holding one
// table, and returns it with the caller context a served request would carry.
func newDataService(t *testing.T) (*dataService, context.Context) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping data-service emulator test")
	}
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	parent := "projects/" + dqProject + "/instances/" + dqInstance
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dqDBPath()})
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + dqDatabase,
		ExtraStatements: append(append([]string{}, dsstore.ControlPlaneDDL...), dsstore.CatalogDDL...),
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	sc, err := spanner.NewClient(ctx, dqDBPath())
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	// One database serves as both control plane and data plane here; the clamp is a
	// row-level property, so nothing about the test depends on them being separate.
	store := dsstore.New(sc, dac, func(context.Context, string) (*spanner.Client, error) { return sc, nil })
	if err := store.InsertDataset(ctx, &dsstore.Dataset{
		EnterpriseID: dqEnt, DatasetID: dqDataset, DisplayName: dqDataset,
		Location: dqLocation, Database: dqDBPath(), Status: dsstore.StatusActive,
	}); err != nil {
		t.Fatalf("insert dataset: %v", err)
	}

	svc := &dataService{ctx: ctx, appdata: &app.Data{
		DatasetStore: store,
		Config: app.Config{Datastore: &app.DatastoreConfig{
			DefaultLocation: dqLocation,
			Locations:       map[string]*app.LocationEntry{dqLocation: {Databases: []string{dqDBPath()}}},
		}},
	}}
	return svc, authctx.With(ctx, &authctx.Identity{
		UserID: "u1", EnterpriseID: dqEnt, Email: "a@b.c", Provider: "google", Tier: "trial",
	})
}

// spannerDS unwraps the concrete Spanner *dsstore.Store for Spanner-emulator
// test setup helpers that invoke raw Spanner DDL or mutation APIs directly.
func spannerDS(t *testing.T, ad *app.Data) *dsstore.Store {
	t.Helper()
	st, ok := ad.DatasetStore.(*dsstore.Store)
	if !ok {
		t.Fatalf("DatasetStore is %T, want *dsstore.Store", ad.DatasetStore)
	}
	return st
}

// dqDeclare declares a table on the emulator database and records it in the catalog,
// so the handler's own resolve() finds it.
func dqDeclare(t *testing.T, s *dataService, d *dsstore.TableDecl) {
	t.Helper()
	ctx := context.Background()
	if err := dsstore.ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("validate %s: %v", d.Name, err)
	}
	physical := dsstore.MintTableName(dqEnt, dqDataset, d.Name)
	if err := spannerDS(t, s.appdata).ApplyDDL(ctx, dqDBPath(), "declare "+d.Name,
		[]string{dsstore.CreateTableDDL(physical, d, nil)}); err != nil {
		t.Fatalf("apply %s: %v", d.Name, err)
	}
	if err := s.appdata.DatasetStore.RecordTableCatalog(ctx, &dsstore.Table{
		EnterpriseID: dqEnt, DatasetID: dqDataset, LogicalName: d.Name, PhysicalName: physical,
		PrimaryKey: d.PrimaryKey, Status: dsstore.SchemaReady, Columns: d.Columns,
	}); err != nil {
		t.Fatalf("record %s: %v", d.Name, err)
	}
}

func dqOrdersDecl() *dsstore.TableDecl {
	return &dsstore.TableDecl{
		Name: "orders",
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "customer_id", Type: dsstore.TypeString, Nullable: true},
			{Name: "total", Type: dsstore.TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"order_id"},
	}
}

// A PROJECTION NAMING NO KEY COLUMN STILL ENUMERATES FULLY.
//
// Before the fix the first response carried its rows and an EMPTY next_page_token,
// which is the wire signal for exhaustion — so this walk ended after one page and
// reported success having seen 3 of 10 rows. A caller paging a ledger to sum it got a
// wrong total with no error and nothing in the response to indicate it.
func TestQueryProjection_E2E_NarrowProjectionEnumeratesToExhaustion(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())

	const total = 10
	var ops []*datastorepb.RowOperation
	for i := 0; i < total; i++ {
		ops = append(ops, &datastorepb.RowOperation{
			Table: "orders",
			Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
			Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{
				"order_id":    {Kind: &datastorepb.Value_StringValue{StringValue: string(rune('a' + i))}},
				"customer_id": {Kind: &datastorepb.Value_StringValue{StringValue: "c1"}},
				"total":       {Kind: &datastorepb.Value_Int64Value{Int64Value: int64(10 * (i + 1))}},
			}},
		})
	}
	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: ops}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// `total` is not the primary key, and the primary key is nowhere in the
	// projection. That is the whole condition for the defect.
	const pageSize = 3
	seen := map[int64]int{}
	pages, token := 0, ""
	for {
		resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
			DatasetId: dqDataset,
			Relational: &datastorepb.RelationalQuery{
				Table:     "orders",
				Select:    []string{"total"},
				Limit:     pageSize,
				PageToken: token,
			},
		})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		rows := resp.GetRelational().GetRows()
		if len(rows) > pageSize {
			t.Fatalf("page %d returned %d rows, more than the requested %d", pages, len(rows), pageSize)
		}
		for _, r := range rows {
			// §5.2 — the response carries EXACTLY the projected columns. The paging key
			// the platform reads to enumerate must not be visible as data, or a caller
			// comes to depend on a column it never asked for.
			if len(r.GetColumns()) != 1 {
				t.Errorf("row carries %d columns, want only the projected `total`: %v", len(r.GetColumns()), colNames(r))
			}
			v, ok := r.GetColumns()["total"]
			if !ok {
				t.Fatalf("row is missing the projected column: %v", colNames(r))
			}
			seen[v.GetInt64Value()]++
		}
		token = resp.GetNextPageToken()
		if token == "" {
			break
		}
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
	}
	if len(seen) != total {
		t.Fatalf("walked %d distinct rows over %d pages, want %d — an empty next_page_token reported exhaustion before the enumeration was complete",
			len(seen), pages, total)
	}
	for v, n := range seen {
		if n != 1 {
			t.Errorf("row total=%d returned %d times, want exactly once", v, n)
		}
	}
	// The walk must have taken more than one page, or it proves nothing about the
	// continuation at all.
	if pages < 2 {
		t.Fatalf("the whole result arrived in %d page(s); the token was never exercised", pages)
	}
}

// The default projection keeps working, and its rows do NOT gain the paging key.
func TestQueryProjection_E2E_DefaultProjectionIsUnchanged(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())

	if _, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{
		DatasetId: dqDataset,
		Operations: []*datastorepb.RowOperation{{
			Table: "orders",
			Type:  datastorepb.OperationType_OPERATION_TYPE_INSERT,
			Row: &datastorepb.Row{Columns: map[string]*datastorepb.Value{
				"order_id":    {Kind: &datastorepb.Value_StringValue{StringValue: "o1"}},
				"customer_id": {Kind: &datastorepb.Value_StringValue{StringValue: "c1"}},
				"total":       {Kind: &datastorepb.Value_Int64Value{Int64Value: 100}},
			}},
		}},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	resp, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
		DatasetId:  dqDataset,
		Relational: &datastorepb.RelationalQuery{Table: "orders"},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	rows := resp.GetRelational().GetRows()
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	// Exactly the three declared columns — not four.
	if len(rows[0].GetColumns()) != 3 {
		t.Fatalf("default projection returned %d columns, want the table's 3: %v", len(rows[0].GetColumns()), colNames(rows[0]))
	}
	for name := range rows[0].GetColumns() {
		if name == dsstore.KeysetColumn(0) {
			t.Errorf("the paging key %q reached the caller", name)
		}
	}
	if resp.GetNextPageToken() != "" {
		t.Errorf("a single-page result carries token %q, want empty (exhausted)", resp.GetNextPageToken())
	}
}

// D3 END TO END — a colliding projection is refused as the CALLER's error, with the
// ambiguity named, while the platform's own added column never causes that refusal.
func TestQueryProjection_E2E_CollidingProjectionIsRefused(t *testing.T) {
	svc, ctx := newDataService(t)
	dqDeclare(t, svc, dqOrdersDecl())
	// line_items shares `total` with orders (the collision) AND `order_id` with the
	// root's primary key (the case that must NOT be reported as the caller's error).
	dqDeclare(t, svc, &dsstore.TableDecl{
		Name: "line_items",
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "line_no", Type: dsstore.TypeInt64},
			{Name: "total", Type: dsstore.TypeInt64, Nullable: true},
		},
		PrimaryKey: []string{"order_id", "line_no"},
	})

	join := []*datastorepb.Join{{
		Table:       "line_items",
		LeftColumn:  "order_id",
		RightColumn: "order_id",
	}}
	_, err := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
		DatasetId: dqDataset,
		Relational: &datastorepb.RelationalQuery{
			Table:  "orders",
			Select: []string{"orders.total", "line_items.total"},
			Joins:  join,
		},
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("colliding projection: got %v, want InvalidArgument — the response can carry only one `total` and nothing would say which", err)
	}
	for _, want := range []string{"orders.total", "line_items.total"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal does not name %s: %v", want, err)
		}
	}

	// The mirror case: an unambiguous projection of the JOINED table's order_id, which
	// shares its name with the root key the platform injects. Served normally.
	resp, qerr := svc.QueryData(ctx, &datastorepb.QueryDataRequest{
		DatasetId: dqDataset,
		Relational: &datastorepb.RelationalQuery{
			Table:  "orders",
			Select: []string{"line_items.order_id"},
			Joins:  join,
		},
	})
	if qerr != nil {
		t.Fatalf("an unambiguous projection was refused because the platform added a column of its own: %v", qerr)
	}
	if resp.GetRelational() == nil {
		t.Fatal("no relational result")
	}
}

func colNames(r *datastorepb.Row) []string {
	out := make([]string, 0, len(r.GetColumns()))
	for k := range r.GetColumns() {
		out = append(out, k)
	}
	return out
}
