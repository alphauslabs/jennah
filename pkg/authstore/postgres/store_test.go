package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authstore/conformance"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgresDDLInvariants(t *testing.T) {
	var foundSingleRoot bool
	for _, stmt := range ControlPlaneDDL {
		if !strings.Contains(stmt, "IF NOT EXISTS") {
			t.Errorf("DDL statement missing IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(stmt, "idx_memberships_single_root") && strings.Contains(stmt, "WHERE role = 'root' AND deleted_at IS NULL") {
			foundSingleRoot = true
		}
	}
	if !foundSingleRoot {
		t.Error("expected partial unique index idx_memberships_single_root on memberships")
	}
}

func TestMapSingleRootViolation(t *testing.T) {
	pgShape := &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "idx_memberships_single_root",
	}
	if !errors.Is(mapSingleRootViolation(pgShape), authstore.ErrSingleRootViolation) {
		t.Errorf("PostgreSQL PgError did not map to ErrSingleRootViolation")
	}

	ybShape := &pgconn.PgError{
		Code:    "23505",
		Message: `duplicate key value violates unique constraint "idx_memberships_single_root"`,
	}
	if !errors.Is(mapSingleRootViolation(ybShape), authstore.ErrSingleRootViolation) {
		t.Errorf("YugabyteDB PgError did not map to ErrSingleRootViolation")
	}

	other := &pgconn.PgError{
		Code:           "23505",
		ConstraintName: "idx_other_unique",
		Message:        `duplicate key value violates unique constraint "idx_other_unique"`,
	}
	if errors.Is(mapSingleRootViolation(other), authstore.ErrSingleRootViolation) {
		t.Errorf("unrelated 23505 error mapped to ErrSingleRootViolation")
	}
}

func TestPostgresConformance(t *testing.T) {
	conformance.Run(t, func(t *testing.T) authstore.Backend {
		pool := pgtest.Open(t, ControlPlaneDDL...)
		// Re-apply DDL to verify migrations are idempotent.
		ctx := context.Background()
		for _, stmt := range ControlPlaneDDL {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("re-apply DDL: %v", err)
			}
		}
		return New(pool)
	})
}

func TestPostgresSingleRootSchemaBackstop(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	s := New(pool)

	acc, err := s.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: "g-sr", Email: "sr@example.com", EmailVerified: true,
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}
	// Attempting to insert a second live root membership for the same enterprise
	// must be rejected by idx_memberships_single_root and map to ErrSingleRootViolation.
	_, err = pool.Exec(ctx,
		`INSERT INTO memberships (user_id, enterprise_id, role) VALUES ('u-second-root', $1, 'root')`,
		acc.ActiveEnterpriseID,
	)
	if !errors.Is(mapSingleRootViolation(err), authstore.ErrSingleRootViolation) {
		t.Fatalf("second live root insert err = %v, want ErrSingleRootViolation", err)
	}
}
