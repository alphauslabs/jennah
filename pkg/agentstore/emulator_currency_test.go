package agentstore

import (
	"context"
	"strings"
	"testing"
	"time"

	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// The currency check against a REAL Spanner schema, gated on SPANNER_EMULATOR_HOST:
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/agentstore/ -run TestEmulatorCurrency -v
//
// TestInventoryMatchesDDL already holds the declared inventory and the DDL text in
// agreement, but it compares two things in one file: if the DDL says
// `AgentVectorContext.RawContent` and Spanner materializes the column under some
// other name, both halves agree with each other and disagree with reality. These
// tests close that gap by provisioning the schema for real and asking
// INFORMATION_SCHEMA what actually exists.
//
// That matters because the whole change rests on the check's answer. A false CURRENT
// would advertise and serve a region that cannot compile its own statements, which
// is the outage this exists to end, and a false BEHIND would refuse a region that is
// perfectly healthy.

// TestEmulatorCurrencyOnAFreshDatabase: a database provisioned by our own DDL is
// CURRENT. This is what makes a BEHIND answer meaningful — if a freshly migrated
// database did not come back current, every region would be refused.
//
// The property graph is skipped on the emulator (see provisionDataPlane) and the
// inventory deliberately holds no graph object, so its absence must NOT make this
// database behind. That is the same reasoning the model is excluded under, and this
// test is where it is checked rather than asserted.
func TestEmulatorCurrencyOnAFreshDatabase(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	r := s.DataPlaneCurrency(context.Background(), dbPath)
	if r.Status != schemachk.StatusCurrent {
		t.Fatalf("a freshly provisioned database is %v, missing %v; the inventory disagrees with what the DDL actually creates",
			r.Status, r.Missing)
	}
	if r.Capability != AgentPlatformCapability {
		t.Errorf("capability = %q, want %q", r.Capability, AgentPlatformCapability)
	}
}

// TestEmulatorCurrencyDetectsTheProductionDrift reproduces the condition exactly:
// drop the three metadata sidecar tables from a provisioned database and ask again.
// This is the check the fleet did not have on 2026-08-24.
func TestEmulatorCurrencyDetectsTheProductionDrift(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	// Dropped child-first: each is interleaved in its item's table.
	dropTables(t, dbPath, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta")

	r := s.DataPlaneCurrency(ctx, dbPath)
	if r.Status != schemachk.StatusBehind {
		t.Fatalf("status = %v, want BEHIND after dropping the three metadata tables", r.Status)
	}
	want := "AgentExecutionLogMeta, GraphEdgeMeta, GraphNodeMeta"
	if got := r.MissingSummary(); got != want {
		t.Fatalf("missing = %q, want %q", got, want)
	}
}

// TestEmulatorCurrencyDetectsAMissingColumn is the other half of the required set: a
// column added by a later ALTER is exactly as load-bearing as one in the original
// CREATE, and a database holding the table without it is behind.
//
// AgentVectorContext.AssertedAt is the one used because it is the most recent
// additive column on the hottest table (add-temporal-vectors), so it is the shape a
// future migration is most likely to miss.
func TestEmulatorCurrencyDetectsAMissingColumn(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	applyDDLBatch(t, adminClient(t), dbPath,
		[]string{"ALTER TABLE AgentVectorContext DROP COLUMN AssertedAt"})

	r := s.DataPlaneCurrency(context.Background(), dbPath)
	if r.Status != schemachk.StatusBehind {
		t.Fatalf("status = %v, want BEHIND with a required column dropped", r.Status)
	}
	if len(r.Missing) != 1 || r.Missing[0] != "AgentVectorContext.AssertedAt" {
		t.Fatalf("missing = %v, want exactly [AgentVectorContext.AssertedAt]", r.Missing)
	}
}

// TestEmulatorCurrencyIgnoresForeignTables: a data-plane database also holds
// tenants' own dataset tables, and the check must neither require them nor be
// confused by them. The read is bound to the inventory's table names precisely so a
// tenant creating a table cannot move the platform's verdict.
func TestEmulatorCurrencyIgnoresForeignTables(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	applyDDLBatch(t, adminClient(t), dbPath, []string{
		`CREATE TABLE t_deadbeef_notes (
			EnterpriseId STRING(64) NOT NULL,
			DatasetId    STRING(128) NOT NULL,
			note_id      STRING(128) NOT NULL,
			body         STRING(MAX),
		) PRIMARY KEY (EnterpriseId, DatasetId, note_id)`,
	})
	if r := s.DataPlaneCurrency(context.Background(), dbPath); r.Status != schemachk.StatusCurrent {
		t.Fatalf("status = %v (missing %v); a tenant's own table changed the platform's verdict",
			r.Status, r.Missing)
	}
}

// TestEmulatorCurrencyIssuesNoDDL is the property the whole design depends on: the
// check REPORTS and never REPAIRS. `dp-smoke` provisioned the schema on its way in
// and was therefore structurally incapable of reporting the drift it ran through, so
// this asserts the replacement does not repeat that: after a BEHIND answer, the
// missing objects are still missing.
func TestEmulatorCurrencyIssuesNoDDL(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	dropTables(t, dbPath, "GraphNodeMeta")

	if r := s.DataPlaneCurrency(ctx, dbPath); r.Status != schemachk.StatusBehind {
		t.Fatalf("status = %v, want BEHIND", r.Status)
	}
	// Asked a second time: if the check had repaired anything, this would now pass and
	// the condition would have been silently migrated away by the thing meant to
	// report it.
	r := s.DataPlaneCurrency(ctx, dbPath)
	if r.Status != schemachk.StatusBehind {
		t.Fatalf("second check = %v, want BEHIND still; the check created what it was reporting missing", r.Status)
	}
	if !strings.Contains(r.MissingSummary(), "GraphNodeMeta") {
		t.Errorf("missing = %q, want it to still name GraphNodeMeta", r.MissingSummary())
	}
}

// dropTables removes tables from the emulator database, in the order given.
func dropTables(t *testing.T, dbPath string, tables ...string) {
	t.Helper()
	dac := adminClient(t)
	for _, tbl := range tables {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		op, err := dac.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
			Database:   dbPath,
			Statements: []string{"DROP TABLE " + tbl},
		})
		if err == nil {
			err = op.Wait(ctx)
		}
		cancel()
		if err != nil {
			t.Fatalf("drop %s: %v", tbl, err)
		}
	}
}

// adminClient returns a database admin client against the emulator, closed on test
// cleanup. The store harness builds its own; these tests need one to mutate the
// schema out from under it.
func adminClient(t *testing.T) *database.DatabaseAdminClient {
	t.Helper()
	dac, err := database.NewDatabaseAdminClient(context.Background())
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })
	return dac
}
