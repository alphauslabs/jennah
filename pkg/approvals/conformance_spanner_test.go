package approvals_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/approvals/conformance"
	"github.com/alphauslabs/jennah/pkg/authstore"
)

// spannerDB creates an empty database on the emulator, or skips the test.
func spannerDB(t *testing.T, name string) (dbPath string, apply func(stmts []string)) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("database admin client: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	parent := "projects/test-project/instances/test-instance"
	dbPath = parent + "/databases/" + name
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE " + name,
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	return dbPath, func(stmts []string) {
		t.Helper()
		op, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: stmts})
		if err != nil {
			t.Fatalf("apply DDL: %v", err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("apply DDL wait: %v", err)
		}
	}
}

func spannerEnv(t *testing.T, dbPath string) conformance.Env {
	t.Helper()
	ctx := context.Background()
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	return conformance.Env{
		Store: approvals.New(sc),
		SeedMember: func(t *testing.T, enterpriseID, userID, email string) {
			t.Helper()
			_, err := sc.Apply(ctx, []*spanner.Mutation{
				spanner.InsertOrUpdateMap("Users", map[string]any{
					"UserId":        userID,
					"PrimaryEmail":  email,
					"EmailVerified": true,
					"CreatedAt":     spanner.CommitTimestamp,
				}),
				spanner.InsertOrUpdateMap("Memberships", map[string]any{
					"EnterpriseId": enterpriseID,
					"UserId":       userID,
					"Role":         "member",
					"CreatedAt":    spanner.CommitTimestamp,
					"UpdatedAt":    spanner.CommitTimestamp,
				}),
			})
			if err != nil {
				t.Fatalf("seed spanner member: %v", err)
			}
		},
	}
}

func TestSpannerConformance(t *testing.T) {
	dbPath, apply := spannerDB(t, "approvals_conf_db")
	apply(append(append([]string{}, authstore.DDL...), approvals.ControlPlaneDDL...))
	conformance.Run(t, func(t *testing.T) conformance.Env { return spannerEnv(t, dbPath) })
}

// TestSpannerUpgradeAddsGatewayColumns runs the store before and after the
// gateway columns exist.
func TestSpannerUpgradeAddsGatewayColumns(t *testing.T) {
	dbPath, apply := spannerDB(t, "approvals_upgrade_db")
	before := append([]string{}, authstore.DDL...)
	for _, stmt := range approvals.ControlPlaneDDL {
		if !strings.Contains(stmt, "Gateway") {
			before = append(before, stmt)
		}
	}
	if n := len(authstore.DDL) + len(approvals.ControlPlaneDDL) - len(before); n != 3 {
		t.Fatalf("found %d gateway statements, want 3", n)
	}
	apply(before)
	env := spannerEnv(t, dbPath)
	ent, id := conformance.BeforeGateway(t, env)
	apply(approvals.ControlPlaneDDL)
	conformance.AfterGateway(t, env, ent, id)
}
