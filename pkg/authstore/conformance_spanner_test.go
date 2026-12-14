package authstore_test

import (
	"context"
	"os"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authstore/conformance"
)

func TestSpannerConformance(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner conformance test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("database admin client: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	parent := "projects/test-project/instances/test-instance"
	dbPath := parent + "/databases/authstore_conf_db"
	_ = admin.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	op, err := admin.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE authstore_conf_db",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("create database wait: %v", err)
	}
	ddlOp, err := admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: authstore.DDL,
	})
	if err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	if err := ddlOp.Wait(ctx); err != nil {
		t.Fatalf("apply DDL wait: %v", err)
	}

	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	conformance.Run(t, func(t *testing.T) authstore.Backend {
		s := authstore.New(sc)
		s.SetReadMaxStaleness(0)
		return s
	})
}
