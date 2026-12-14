package agentstore_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/agentstore/conformance"
	"github.com/alphauslabs/jennah/pkg/authstore"
)

func TestConformanceSpanner(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner conformance test")
	}

	const dims = 8
	var curClient *spanner.Client

	conformance.Run(t, conformance.Factory{
		VectorDims:         dims,
		SupportsGraphQuery: false,
		Open: func(t *testing.T) (agentstore.Backend, string) {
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
				dbID     = "agentstore_conf_db"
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
			applyBatch(agentstore.ControlPlaneDDL)
			applyBatch(authstore.DDL)
			var dpStmts []string
			for _, stmt := range agentstore.DataPlaneSchemaDDL(dims) {
				if strings.Contains(stmt, "PROPERTY GRAPH") {
					continue
				}
				dpStmts = append(dpStmts, stmt)
			}
			applyBatch(dpStmts)
			applyBatch(agentstore.LexicalIndexDDL())

			sc, err := spanner.NewClient(ctx, dbPath)
			if err != nil {
				t.Fatalf("spanner client: %v", err)
			}
			t.Cleanup(func() { sc.Close() })
			curClient = sc

			dp := func(context.Context, string) (*spanner.Client, error) { return sc, nil }
			return agentstore.New(sc, dac, dp), dbPath
		},
		SetLexicalAdoption: func(t *testing.T, entID string, adopted, ready bool) {
			t.Helper()
			var enabledAt, readyAt spanner.NullTime
			now := time.Now().UTC()
			if adopted {
				enabledAt = spanner.NullTime{Time: now, Valid: true}
			}
			if ready {
				readyAt = spanner.NullTime{Time: now, Valid: true}
			}
			if _, err := curClient.Apply(context.Background(), []*spanner.Mutation{
				spanner.InsertOrUpdate("Enterprises",
					[]string{"EnterpriseId", "RootUserId", "CreatedAt", "LexicalEnabledAt", "LexicalReadyAt"},
					[]any{entID, "root-user", spanner.CommitTimestamp, enabledAt, readyAt}),
			}); err != nil {
				t.Fatalf("set lexical adoption on spanner: %v", err)
			}
		},
	})
}
