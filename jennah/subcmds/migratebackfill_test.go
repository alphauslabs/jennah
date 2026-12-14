package subcmds

import (
	"context"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/google/uuid"
)

// fix-agent-selector-backfill: migrate's backfills never write a principal's agent
// selectors. A key or role created with no agent reach stores NULL, and before this
// change every migrate rewrote that NULL to the blanket selector, widening it to
// every agent. This runs the backfills twice, as two migrates would, and reads the
// column back.
func TestMigrateBackfillsLeaveAgentSelectorsAlone(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	for _, stmt := range spannertest.Pending(db, append(append([]string{}, authstore.DDL...), agentstore.ControlPlaneDDL...)) {
		op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: []string{stmt}})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("apply DDL %q: %v", strings.SplitN(stmt, "\n", 2)[0], err)
		}
		spannertest.Mark(db, stmt)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	st := authstore.New(sc)

	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: "sub-" + uuid.NewString(),
		Email: "migrate-" + uuid.NewString()[:8] + "@example.test", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	ent := acc.ActiveEnterpriseID
	mint := func(selectors []string) string {
		t.Helper()
		k, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
			EnterpriseID: ent, CreatedByUserID: acc.UserID, Label: "migrate-test", Last4: "abcd",
			KeyHash:          token.HashAPIKey(token.APIKeyPrefix + uuid.NewString()),
			Scopes:           []string{"datastore.data:read"},
			AgentSelectors:   selectors,
			DatasetSelectors: []string{"claims"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return k.KeyID
	}
	noReach := mint(nil)
	narrowed := mint([]string{"support.*"})
	role, err := st.CreateRole(ctx, ent, "no-agents-"+uuid.NewString()[:8], []string{string(authz.AgentMemoryRead)}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for run := 1; run <= 2; run++ {
		if err := runControlPlaneBackfills(ctx, sc); err != nil {
			t.Fatalf("migrate backfills, run %d: %v", run, err)
		}
	}

	agentSelectors := func(table, id string) (spanner.NullString, []string) {
		t.Helper()
		row, err := sc.Single().ReadRow(ctx, table, spanner.Key{id}, []string{"AgentSelectors"})
		if table == "Roles" {
			row, err = sc.Single().ReadRow(ctx, table, spanner.Key{ent, id}, []string{"AgentSelectors"})
		}
		if err != nil {
			t.Fatalf("read %s %s: %v", table, id, err)
		}
		var sels []spanner.NullString
		if err := row.Columns(&sels); err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(sels))
		for _, s := range sels {
			out = append(out, s.StringVal)
		}
		return spanner.NullString{Valid: sels != nil}, out
	}

	if present, sels := agentSelectors("ApiKeys", noReach); present.Valid {
		t.Errorf("a key created with no agent reach has agent selectors %v after two migrates; it must still reach no agent", sels)
	}
	if present, sels := agentSelectors("Roles", role.RoleID); present.Valid {
		t.Errorf("a role created with no agent reach has agent selectors %v after two migrates", sels)
	}
	if _, sels := agentSelectors("ApiKeys", narrowed); len(sels) != 1 || sels[0] != "support.*" {
		t.Errorf("a key with narrowed reach has %v after two migrates, want [support.*] unchanged", sels)
	}
}
