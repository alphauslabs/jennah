package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/approvals/conformance"
	authpg "github.com/alphauslabs/jennah/pkg/authstore/postgres"
)

func TestPostgresDDLInvariants(t *testing.T) {
	var foundReqKey, foundPartialExpiry, foundPartialDelivery, foundPartialDecided bool
	for _, stmt := range ControlPlaneDDL {
		if !strings.Contains(stmt, "IF NOT EXISTS") {
			t.Errorf("DDL statement missing IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(stmt, "idx_approvals_by_request_key") && strings.Contains(stmt, "NULLS NOT DISTINCT") {
			foundReqKey = true
		}
		if strings.Contains(stmt, "idx_approvals_pending_expiry") && strings.Contains(stmt, "WHERE expiry_sweep_at IS NOT NULL") {
			foundPartialExpiry = true
		}
		if strings.Contains(stmt, "idx_approvers_pending_delivery") && strings.Contains(stmt, "WHERE deliver_after IS NOT NULL") {
			foundPartialDelivery = true
		}
		if strings.Contains(stmt, "idx_approvals_by_enterprise_decided") && strings.Contains(stmt, "WHERE decided_at IS NOT NULL") {
			foundPartialDecided = true
		}
	}
	if !foundReqKey {
		t.Error("idx_approvals_by_request_key must use NULLS NOT DISTINCT")
	}
	if !foundPartialExpiry || !foundPartialDelivery || !foundPartialDecided {
		t.Errorf("expected partial sweep/settlement indexes: expiry=%v delivery=%v decided=%v",
			foundPartialExpiry, foundPartialDelivery, foundPartialDecided)
	}
}

func TestPostgresConformance(t *testing.T) {
	ddl := append(append([]string{}, authpg.ControlPlaneDDL...), ControlPlaneDDL...)
	conformance.Run(t, func(t *testing.T) conformance.Env {
		pool := pgtest.Open(t, ddl...)
		// Re-applying ControlPlaneDDL proves migrations are idempotent.
		ctx := context.Background()
		for _, stmt := range ControlPlaneDDL {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("re-apply DDL: %v", err)
			}
		}
		return conformance.Env{
			Store: New(pool),
			SeedMember: func(t *testing.T, enterpriseID, userID, email string) {
				t.Helper()
				if _, err := pool.Exec(ctx,
					`INSERT INTO users (user_id, primary_email) VALUES ($1, $2)
					 ON CONFLICT (user_id) DO UPDATE SET primary_email = EXCLUDED.primary_email`,
					userID, email); err != nil {
					t.Fatalf("seed user: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO memberships (enterprise_id, user_id, role) VALUES ($1, $2, 'MEMBER')
					 ON CONFLICT (enterprise_id, user_id) DO NOTHING`,
					enterpriseID, userID); err != nil {
					t.Fatalf("seed membership: %v", err)
				}
			},
		}
	})
}

func TestPostgresSweepExpiredSends(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	s := New(pool)

	if _, err := pool.Exec(ctx,
		`INSERT INTO approval_sends (enterprise_id, sent_at, approval_id, approver_id, attempt)
		 VALUES ('e1', now() - interval '60 days', 'a1', 'ap1', 0),
		        ('e1', now(), 'a2', 'ap2', 0)`); err != nil {
		t.Fatalf("seed approval_sends: %v", err)
	}
	n, err := s.SweepExpiredSends(ctx, time.Now().UTC().Add(-45*24*time.Hour))
	if err != nil {
		t.Fatalf("SweepExpiredSends: %v", err)
	}
	if n != 1 {
		t.Fatalf("SweepExpiredSends deleted %d, want 1", n)
	}
}

// TestPostgresCreateReplayAcrossSubMicrosecondClock guards against sub-microsecond
// clock truncation shifting expiresAt.Sub(now) from 3600s to 3599.999999s and
// causing exact replays to fail with ErrRequestKeyConflict.
func TestPostgresCreateReplayAcrossSubMicrosecondClock(t *testing.T) {
	ddl := append(append([]string{}, authpg.ControlPlaneDDL...), ControlPlaneDDL...)
	pool := pgtest.Open(t, ddl...)
	ctx := context.Background()

	if _, err := pool.Exec(ctx,
		`INSERT INTO users (user_id, primary_email) VALUES ('u-alice', 'alice@corp.example')
		 ON CONFLICT (user_id) DO UPDATE SET primary_email = EXCLUDED.primary_email`); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO memberships (enterprise_id, user_id, role) VALUES ('ent-clock', 'u-alice', 'MEMBER')
		 ON CONFLICT (enterprise_id, user_id) DO NOTHING`); err != nil {
		t.Fatalf("seed membership: %v", err)
	}

	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) // exact microsecond (.000ns)
	s := New(pool)
	s.SetClock(func() time.Time { return now })

	in := approvals.CreateInput{
		EnterpriseID: "ent-clock",
		RequestKey:   "req-sub-usec",
		Title:        "Approve deploy",
		Summary:      "Release v2.0",
		Approvers:    []approvals.ApproverInput{{Email: "alice@corp.example"}},
		Quorum:       approvals.QuorumAnyOne,
		TTL:          time.Hour,
	}
	r1, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}

	// Replay at a non-zero sub-microsecond instant (.500ns).
	now = now.Add(500 * time.Nanosecond)
	r2, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("replay Create across sub-microsecond boundary: %v", err)
	}
	if !r2.AlreadyExisted || r2.Approval.ApprovalID != r1.Approval.ApprovalID {
		t.Fatalf("unexpected replay result: %+v", r2)
	}
}
