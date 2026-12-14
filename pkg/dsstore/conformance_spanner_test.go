package dsstore_test

import (
	"context"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/dsstore/conformance"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

func TestConformanceSpanner(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner conformance test")
	}

	conformance.Run(t, conformance.Factory{
		Open: func(t *testing.T) (dsstore.Backend, string) {
			t.Helper()
			ctx := context.Background()
			dac, err := database.NewDatabaseAdminClient(ctx)
			if err != nil {
				t.Fatalf("db admin client: %v", err)
			}
			t.Cleanup(func() { dac.Close() })

			const (
				project  = "test-project"
				instance = "test-instance"
				dbID     = "dsstore_conf_db"
			)
			parent := "projects/" + project + "/instances/" + instance
			dbPath := parent + "/databases/" + dbID
			_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
			cop, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
				Parent:          parent,
				CreateStatement: "CREATE DATABASE `" + dbID + "`",
			})
			if err != nil {
				t.Fatalf("create database: %v", err)
			}
			if _, err := cop.Wait(ctx); err != nil {
				t.Fatalf("wait create database: %v", err)
			}

			applyBatch := func(stmts []string) {
				dctx, cancel := context.WithTimeout(ctx, 60*time.Second)
				defer cancel()
				op, err := dac.UpdateDatabaseDdl(dctx, &databasepb.UpdateDatabaseDdlRequest{
					Database:   dbPath,
					Statements: stmts,
				})
				if err == nil {
					err = op.Wait(dctx)
				}
				if err != nil {
					t.Fatalf("apply DDL batch: %v", err)
				}
			}
			applyBatch(dsstore.ControlPlaneDDL)
			applyBatch(dsstore.CatalogDDL)
			applyBatch(lifecycle.ControlPlaneDDL)
			applyBatch(dsstore.DataPlaneDDL(dsstore.DefaultCommitKeyRetentionDays))

			sc, err := spanner.NewClient(ctx, dbPath)
			if err != nil {
				t.Fatalf("spanner client: %v", err)
			}
			t.Cleanup(func() { sc.Close() })

			dp := func(context.Context, string) (*spanner.Client, error) { return sc, nil }
			return dsstore.New(sc, dac, dp), dbPath
		},
	})
}
