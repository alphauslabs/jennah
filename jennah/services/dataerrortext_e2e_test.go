package services

import (
	"strings"
	"testing"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-datastore-error-text: A DATASTORE REFUSAL NAMES NOTHING INTERNAL TO THE
// PLATFORM, as a caller receives it from the handlers.
//
// The services forward the store's error text verbatim, so a refusal used to reach
// the caller as `dsstore: invalid query: ...`. These drive real refusals through
// the data and schema handlers and check the status a caller gets.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./jennah/services/ -run ErrorText_E2E

func wantRefusal(t *testing.T, name string, err error, code codes.Code) {
	t.Helper()
	st, _ := status.FromError(err)
	if st.Code() != code {
		t.Fatalf("%s: code = %v (%v), want %v", name, st.Code(), err, code)
	}
	if strings.Contains(strings.ToLower(st.Message()), "dsstore") {
		t.Errorf("%s: message names the internal package: %q", name, st.Message())
	}
}

func TestErrorText_E2E_DataRefusals(t *testing.T) {
	svc, ctx := newDataService(t)
	if err := spannerDS(t, svc.appdata).ApplyDDL(ctx, dqDBPath(), "commit keys", dsstore.DataPlaneDDL(7)); err != nil {
		t.Fatalf("commit-key table: %v", err)
	}
	dqDeclare(t, svc, dqOrdersDecl())

	_, err := svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: []*datastorepb.RowOperation{
		{Table: "orders", Type: datastorepb.OperationType_OPERATION_TYPE_DELETE},
	}})
	wantRefusal(t, "where-less delete", err, codes.InvalidArgument)
	if st, _ := status.FromError(err); !strings.HasPrefix(st.Message(), "invalid query:") {
		t.Errorf("where-less delete: message %q, want it to begin with the refusal itself", st.Message())
	}

	_, err = svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, Operations: []*datastorepb.RowOperation{
		arInsert("no_such_table", "o1"),
	}})
	wantRefusal(t, "unknown table", err, codes.NotFound)

	first := &datastorepb.CommitDataRequest{DatasetId: dqDataset, IdempotencyKey: "k-text", Operations: []*datastorepb.RowOperation{arInsert("orders", "o1")}}
	if _, err := svc.CommitData(ctx, first); err != nil {
		t.Fatalf("keyed commit: %v", err)
	}
	_, err = svc.CommitData(ctx, &datastorepb.CommitDataRequest{DatasetId: dqDataset, IdempotencyKey: "k-text",
		Operations: []*datastorepb.RowOperation{arInsert("orders", "o2")}})
	wantRefusal(t, "reused idempotency key", err, codes.InvalidArgument)
}

func TestErrorText_E2E_SchemaRefusal(t *testing.T) {
	s, ctx := newSchemaService(t)
	_, err := s.DeclareTables(ctx, &datastorepb.DeclareTablesRequest{DatasetId: dqDataset, Tables: []*datastorepb.TableDeclaration{{
		Name: "dup",
		Columns: []*datastorepb.ColumnDeclaration{
			{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
			{Name: "id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
		},
		PrimaryKey: []string{"id"},
	}}})
	wantRefusal(t, "invalid declaration", err, codes.InvalidArgument)
}

// A location with nothing to place on is described in platform terms: no
// capacity, not the internal infrastructure that is missing.
func TestErrorText_E2E_NoCapacityLocation(t *testing.T) {
	s, ctx := newSchemaService(t)
	s.appdata.DatasetPlacer = dsstore.NewPlacer(s.appdata.DatasetStore)
	s.appdata.Config.Datastore.Locations["empty-loc"] = &app.LocationEntry{}
	// Creating a dataset needs a selector already covering its id; past that check
	// is where placement runs.
	sel, err := authz.ParseSelectorSet(authz.NamespaceDataset, []string{"acme.*"})
	if err != nil {
		t.Fatal(err)
	}
	ctx = authz.WithSelectors(ctx, authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{authz.NamespaceDataset: sel}))
	_, err = spDatasetService(s).CreateDataset(ctx, &datastorepb.CreateDatasetRequest{DatasetId: "acme.new", Location: "empty-loc"})
	wantRefusal(t, "no capacity", err, codes.FailedPrecondition)
	st, _ := status.FromError(err)
	if msg := strings.ToLower(st.Message()); strings.Contains(msg, "data-plane") || !strings.Contains(msg, "no capacity") {
		t.Errorf("no capacity: message %q, want it to say there is no capacity without naming internal infrastructure", st.Message())
	}
}
