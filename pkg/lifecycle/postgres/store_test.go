package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/lifecycle/conformance"
)

func TestPostgresConformance(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	conformance.Run(t, func(t *testing.T) lifecycle.Backend {
		return New(pool)
	})
}

func TestPostgresRecordAndResolveInTx(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	s := New(pool)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := RecordExec(ctx, tx, lifecycle.IntentRecord{
		EnterpriseID: "ent-tx",
		Kind:         lifecycle.SubjectSchema,
		Key:          "ds1/orders",
		Operation:    lifecycle.OpDeclare,
		Scope:        "pg-main",
		Deadline:     time.Now().Add(time.Minute),
	}); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("RecordExec: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	if _, err := s.Get(ctx, "ent-tx", lifecycle.SubjectSchema, "ds1/orders"); err != nil {
		t.Fatalf("Get after tx commit: %v", err)
	}

	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx2: %v", err)
	}
	if err := ResolveExec(ctx, tx2, lifecycle.IntentResolve{
		EnterpriseID: "ent-tx",
		Kind:         lifecycle.SubjectSchema,
		Key:          "ds1/orders",
	}); err != nil {
		_ = tx2.Rollback(ctx)
		t.Fatalf("ResolveExec: %v", err)
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("commit tx2: %v", err)
	}

	if _, err := s.Get(ctx, "ent-tx", lifecycle.SubjectSchema, "ds1/orders"); err != lifecycle.ErrNoIntent {
		t.Fatalf("Get after resolve tx = %v, want ErrNoIntent", err)
	}
}
