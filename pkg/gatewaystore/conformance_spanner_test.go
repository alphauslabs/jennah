package gatewaystore_test

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore/conformance"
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

func TestSpannerConformance(t *testing.T) {
	dbPath, apply := spannerDB(t, "gatewaystore_conf_db")
	apply(gatewaystore.ControlPlaneDDL)

	sc, err := spanner.NewClient(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	conformance.Run(t, func(t *testing.T) conformance.Env {
		return conformance.Env{Store: gatewaystore.New(sc)}
	})
}

// TestSpannerUpgradeAddsApprovalTerms migrates a database that already holds a
// policy saved before approvers existed.
func TestSpannerUpgradeAddsApprovalTerms(t *testing.T) {
	dbPath, apply := spannerDB(t, "gatewaystore_upgrade_db")
	var before []string
	for _, stmt := range gatewaystore.ControlPlaneDDL {
		if !strings.HasPrefix(stmt, "ALTER TABLE GatewayPolicies") {
			before = append(before, stmt)
		}
	}
	if n := len(gatewaystore.ControlPlaneDDL) - len(before); n != 3 {
		t.Fatalf("found %d added policy columns, want 3", n)
	}
	apply(before)

	ctx := context.Background()
	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)
	now := time.Now().UTC()
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.InsertMap("GatewayPolicies", map[string]any{
		"EnterpriseId": "ent-old", "PolicyId": "refunds", "Priority": int64(1), "Enabled": true, "Effect": "allow",
		"McpTools": []string{"refund:*"}, "RequireApproval": true, "CaptureBodies": false, "CreatedAt": now, "UpdatedAt": now,
	})}); err != nil {
		t.Fatalf("insert old policy: %v", err)
	}
	apply(gatewaystore.ControlPlaneDDL)

	list, err := gatewaystore.New(sc).ListPolicies(ctx, "ent-old")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPolicies = %v, %v", list, err)
	}
	if p := list[0]; !p.RequireApproval || !reflect.DeepEqual(p.Approval, gatewaystore.ApprovalTerms{}) {
		t.Fatalf("old policy read as %+v", p)
	}
}
