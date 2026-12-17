package subcmds

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// TestControlPlaneInventoryMatchesDDL holds the declared inventory and the migrated
// statements in agreement, in both directions. An object only in the statements
// would be reported CURRENT while missing; one only in the inventory would be
// reported BEHIND forever.
func TestControlPlaneInventoryMatchesDDL(t *testing.T) {
	parsed, err := schemachk.ParseCreateStatements("control-plane", controlPlaneDDL())
	if err != nil {
		t.Fatalf("parse control-plane DDL: %v", err)
	}
	fromDDL, declared := schemachk.Merge("control-plane", parsed), ControlPlaneInventory()
	for _, m := range schemachk.Evaluate(presentFrom(declared), fromDDL).Missing {
		t.Errorf("`jennah migrate` creates %s, which no ControlPlaneInventory declares: add it to inventory.go in the package that owns the statement", m)
	}
	for _, m := range schemachk.Evaluate(presentFrom(fromDDL), declared).Missing {
		t.Errorf("a ControlPlaneInventory requires %s, which `jennah migrate` does not create", m)
	}
	if !t.Failed() && !reflect.DeepEqual(fromDDL, declared) {
		t.Error("the inventory and the statements differ in a way the two checks above did not name")
	}
}

// presentFrom builds the database an inventory describes.
func presentFrom(inv schemachk.Inventory) schemachk.Present {
	p := schemachk.Present{}
	for _, tb := range inv.Tables {
		p[tb.Name] = map[string]bool{}
		for _, c := range tb.Columns {
			p[tb.Name][c] = true
		}
	}
	for _, x := range inv.Indexes {
		p[x] = map[string]bool{}
	}
	return p
}

// TestControlPlaneSchemaCheckNamesASkippedMigration runs the startup check against a
// real database: current after a migration, and naming each object when columns, an
// index, or a table are missing.
func TestControlPlaneSchemaCheckNamesASkippedMigration(t *testing.T) {
	shared := os.Getenv("TEST_SPANNER_DB")
	if shared == "" {
		t.Skip("TEST_SPANNER_DB not set")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	// Its own database, because the test drops schema.
	instance := shared[:strings.Index(shared, "/databases/")]
	name := fmt.Sprintf("cpschema%d", time.Now().UnixNano()%1e12)
	db := instance + "/databases/" + name
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent: instance, CreateStatement: "CREATE DATABASE `" + name + "`", ExtraStatements: controlPlaneDDL(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	defer admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: db})
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()

	inv := ControlPlaneInventory()
	check := func() schemachk.Report {
		return app.CheckControlPlaneSchema(ctx, db, schemachk.SpannerReader(sc, inv), inv)
	}
	if r := check(); r.Status != schemachk.StatusCurrent {
		t.Fatalf("after a migration: %v, missing %s, err %v", r.Status, r.MissingSummary(), r.Err)
	}

	drop, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: []string{
		"ALTER TABLE FormationModels DROP COLUMN OpenAIBaseUrl",
		"DROP INDEX ApprovalsByGatewayAction",
		"DROP TABLE GatewayPrices",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := drop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"FormationModels.OpenAIBaseUrl", "GatewayPrices", "index ApprovalsByGatewayAction"}
	if r := check(); !r.Behind() || !reflect.DeepEqual(r.Missing, want) {
		t.Fatalf("after dropping them: %v, missing %v, want %v (err %v)", r.Status, r.Missing, want, r.Err)
	}
}
