package agentstore

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authstore"
)

// TestEmulatorByoColumnUpgradesAnExistingSchema applies the control-plane schema as
// it stood before add-byo-formation-model, writes a meter row, then applies the
// change's DDL on top: the upgrade a live database takes. The pre-existing row must
// read Byo = false, since every formation before the column ran on the platform's
// model, and a second application must be a no-op.
func TestEmulatorByoColumnUpgradesAnExistingSchema(t *testing.T) {
	skipIfNoEmulator(t)
	ctx := context.Background()
	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer dac.Close()
	dbID := "byo_upgrade_db"
	parent := "projects/" + verifyProject + "/instances/" + verifyInstance
	dbPath := parent + "/databases/" + dbID
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: parent, CreateStatement: "CREATE DATABASE `" + dbID + "`"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}

	var before, byo []string
	for _, s := range ControlPlaneDDL {
		if strings.Contains(s, "ADD COLUMN IF NOT EXISTS Byo") {
			byo = append(byo, s)
			continue
		}
		before = append(before, s)
	}
	// Every formation-model statement is left out, the ALTERs that later added
	// columns included, since they need the tables the "before" schema lacks.
	var authBefore []string
	var excluded []string
	for _, s := range authstore.DDL {
		if strings.Contains(s, "FormationModel") {
			excluded = append(excluded, s)
			continue
		}
		authBefore = append(authBefore, s)
	}
	for _, table := range []string{"FormationModelSetup", "FormationModels", "FormationModelChanges"} {
		create := "CREATE TABLE IF NOT EXISTS " + table + " ("
		found := false
		for _, s := range excluded {
			if strings.Contains(s, create) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("authstore.DDL has no %q statement to leave out of the before schema", create)
		}
	}
	if len(byo) != 2 {
		t.Fatalf("expected two Byo statements, got %d", len(byo))
	}
	applyDDLBatch(t, dac, dbPath, before)
	applyDDLBatch(t, dac, dbPath, authBefore)

	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.Insert("AgentFormationUsage",
		[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
		[]any{"ent-old", spanner.CommitTimestamp, "f-old", "scope", "ap-northeast-1", int64(2)})}); err != nil {
		t.Fatal(err)
	}

	// The change's DDL, twice: IF NOT EXISTS makes a re-run of migrate harmless.
	for i := 0; i < 2; i++ {
		applyDDLBatch(t, dac, dbPath, ControlPlaneDDL)
		applyDDLBatch(t, dac, dbPath, authstore.DDL)
	}
	var got []bool
	err = sc.Single().Query(ctx, spanner.Statement{SQL: `SELECT Byo FROM AgentFormationUsage WHERE EnterpriseId = 'ent-old'`}).
		Do(func(r *spanner.Row) error {
			var b bool
			got = append(got, b)
			return r.Columns(&got[len(got)-1])
		})
	if err != nil {
		t.Fatalf("read Byo: %v", err)
	}
	if len(got) != 1 || got[0] {
		t.Errorf("rows written before the column read Byo = %v, want [false]", got)
	}
}
