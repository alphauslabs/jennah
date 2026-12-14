package querygate_test

import (
	"context"
	"os"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/querygate/conformance"
)

func TestSpannerConformance(t *testing.T) {
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner conformance test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping Spanner conformance test")
	}
	ctx := context.Background()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("database admin client: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	if err := spannertest.ApplyDDL(ctx, admin, db, querygate.ControlPlaneDDL); err != nil {
		t.Fatalf("apply DDL: %v", err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(sc.Close)

	conformance.Run(t, func(t *testing.T) (querygate.Store, querygate.Store) {
		return querygate.SpannerStore{Client: sc}, querygate.SpannerStore{Client: sc, Table: querygate.WriteCountsTable}
	})
}
