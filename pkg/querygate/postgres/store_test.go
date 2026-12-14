package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/alphauslabs/jennah/pkg/querygate/conformance"
)

func TestPostgresConformance(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	conformance.Run(t, func(t *testing.T) (querygate.Store, querygate.Store) {
		return New(pool, QueryCountsTable), New(pool, WriteCountsTable)
	})
}

func TestPostgresSweepAndValidation(t *testing.T) {
	bad := New(nil, "not_a_real_table")
	if _, err := bad.Add(context.Background(), "ent", time.Now(), 1); err == nil {
		t.Fatal("expected error for unsupported table name")
	}

	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	s := New(pool, querygate.QueryCountsTable)
	day := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	if _, err := s.Add(ctx, "ent-sweep", day, 4); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Backdate the row so SweepExpired deletes it.
	if _, err := pool.Exec(ctx,
		`UPDATE enterprise_query_counts SET updated_at = now() - interval '10 days' WHERE enterprise_id = $1`,
		"ent-sweep"); err != nil {
		t.Fatalf("backdate row: %v", err)
	}
	deleted, err := s.SweepExpired(ctx, time.Now().UTC().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("SweepExpired deleted %d rows, want 1", deleted)
	}
	if got, err := s.Add(ctx, "ent-sweep", day, 0); err != nil || got != 0 {
		t.Fatalf("Add after sweep = (%d, %v), want (0, nil)", got, err)
	}
}
