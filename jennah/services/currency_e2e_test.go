package services

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// End-to-end verification of the behind-region refusal against a REAL database that
// is really missing an object, through the REAL startup evaluation
// (EvaluateSchemaCurrency and its live INFORMATION_SCHEMA read, not the injected
// test seam):
//
//	SPANNER_EMULATOR_HOST=localhost:9010 TEST_SPANNER_DB=... go test ./jennah/services/ -run Currency_E2E
//
// This is fix-region-schema-drift task 8.2. The unit tests above drive the
// advertisement and the refusals from a synthetic schema result, which proves the
// wiring; what they cannot prove is that the check actually reads a real database
// correctly and that the two halves compose. Here a required table is dropped, the
// server evaluates currency exactly as it does at boot, and the same appdata is then
// asked to serve a read and to list locations.
func TestCurrency_E2E_BehindRegionIsRefusedAndUnadvertised(t *testing.T) {
	ctx := context.Background()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	base := os.Getenv("TEST_SPANNER_DB")
	if base == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}

	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })

	// Its OWN database on the configured instance, dropped and recreated per run. This
	// test deliberately breaks the schema it runs against, so it must not share the
	// database the rest of the package's emulator tests use.
	const dbID = "currency_e2e_db"
	parent := base[:strings.LastIndex(base, "/databases/")]
	db := parent + "/databases/" + dbID
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: db})
	cop, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: parent, CreateStatement: "CREATE DATABASE `" + dbID + "`",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create database: %v", err)
	}
	ddl := func(stmts ...string) error {
		c, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		op, err := admin.UpdateDatabaseDdl(c, &databasepb.UpdateDatabaseDdlRequest{
			Database: db, Statements: stmts,
		})
		if err != nil {
			return err
		}
		return op.Wait(c)
	}
	for _, s := range agentstore.ControlPlaneDDL {
		if err := ddl(s); err != nil {
			t.Fatalf("control-plane DDL: %v", err)
		}
	}
	for _, s := range agentstore.DataPlaneSchemaDDL(8) {
		if strings.Contains(s, "PROPERTY GRAPH") {
			continue // unsupported on the emulator; every other object is real
		}
		if err := ddl(s); err != nil {
			t.Fatalf("data-plane DDL: %v", err)
		}
	}

	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)

	const region = "us-east-1"
	appdata := &app.Data{
		SpannerClient: sc,
		Config: app.Config{
			DataPlane: &app.DataPlaneConfig{
				DefaultRegion: region,
				Regions:       map[string]*app.RegionConfig{region: {Database: db, Location: "Ashburn"}},
			},
		},
	}
	appdata.AgentStore = agentstore.New(sc, admin,
		func(context.Context, string) (*spanner.Client, error) { return sc, nil })
	mem := &memoryService{ctx: ctx, appdata: appdata}
	agents := &agentService{ctx: ctx, appdata: appdata}
	plat := &platformService{ctx: ctx, appdata: appdata}

	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	// A scope created while the region is CURRENT, so the refusal below is about the
	// region rather than about a scope that does not exist.
	scopeID := "currency-e2e-" + uuid.NewString()
	appdata.EvaluateSchemaCurrency(ctx)
	if r := appdata.RegionCurrency(region); r.Status.String() != "CURRENT" {
		t.Fatalf("a freshly provisioned database evaluated as %v (missing %v); the rest of this test would be meaningless",
			r.Status, r.Missing)
	}
	if _, err := agents.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: scopeID}); err != nil {
		t.Fatalf("CreateAgent while current: %v", err)
	}

	// Now put the database a migration behind, exactly as us-central-1 was, and
	// re-evaluate the way a restarted instance would.
	if err := ddl("DROP TABLE AgentExecutionLogMeta"); err != nil {
		t.Fatalf("drop AgentExecutionLogMeta: %v", err)
	}
	appdata.EvaluateSchemaCurrency(ctx)

	r := appdata.RegionCurrency(region)
	if !r.Behind() {
		t.Fatalf("after dropping a required table the region evaluated as %v; the live check did not see it", r.Status)
	}
	if got := r.MissingSummary(); got != "AgentExecutionLogMeta" {
		t.Errorf("missing = %q, want AgentExecutionLogMeta (this is what the operator log names)", got)
	}

	// 1. A READ is refused with FailedPrecondition naming the region, and NOT with the
	// Internal that a statement failing to compile in the store would have produced.
	_, err = mem.QueryMemory(caller, &agentpb.QueryMemoryRequest{
		ScopeId: scopeID,
		Log:     &agentpb.LogQuery{Limit: 1},
	})
	assertRegionRefusal(t, err, region, "QueryMemory")

	// 2. A WRITE is refused on the same terms, so a commit cannot half-land on the
	// objects that do exist.
	_, err = mem.CommitMemory(caller, &agentpb.CommitMemoryRequest{
		ScopeId: scopeID,
		Log: &agentpb.ExecutionLogStep{
			StepId:         "step-1",
			ThoughtProcess: "should never be written",
		},
	})
	assertRegionRefusal(t, err, region, "CommitMemory")

	// 3. A NEW SCOPE is not placed there either: it would succeed and then fail on its
	// first memory read.
	_, err = agents.CreateAgent(caller, &agentpb.CreateAgentRequest{
		AgentInstanceId: "currency-e2e-late-" + uuid.NewString(),
	})
	assertRegionRefusal(t, err, region, "CreateAgent")

	// 4. And the region no longer advertises agents, so a picker or an auto-pick skips
	// it rather than choosing it and failing.
	res, err := plat.ListLocations(ctx, &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	loc := byID(res.GetLocations(), region)
	if loc == nil {
		t.Fatal("the place vanished from the listing; only the CAPABILITY is withheld")
	}
	if loc.GetAgents() != nil {
		t.Error("a behind region still advertises agent support")
	}
}

// assertRegionRefusal checks one refusal against everything D3 requires of it: the
// status a caller must not retry against, the region named so they can tell their
// operator which one, and NO object names, which are operator-facing detail an API
// caller cannot act on.
func assertRegionRefusal(t *testing.T, err error, region, op string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: succeeded against a region whose data plane is behind", op)
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition {
		t.Fatalf("%s: code = %v (%v), want FailedPrecondition; Internal is the failure this change replaces",
			op, st.Code(), st.Message())
	}
	if !strings.Contains(st.Message(), region) {
		t.Errorf("%s: refusal does not name the region: %q", op, st.Message())
	}
	if strings.Contains(st.Message(), "AgentExecutionLogMeta") {
		t.Errorf("%s: refusal leaks the missing object name to the caller: %q", op, st.Message())
	}
}
