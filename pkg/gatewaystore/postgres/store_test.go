package postgres

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore/conformance"
)

func TestPostgresDDLInvariants(t *testing.T) {
	var foundBudgetUnique, foundTraceDedup, foundExpiresIdx bool
	for _, stmt := range ControlPlaneDDL {
		if !strings.Contains(stmt, "IF NOT EXISTS") {
			t.Errorf("DDL statement missing IF NOT EXISTS: %s", stmt)
		}
		if strings.Contains(stmt, "idx_gateway_budgets_target") && strings.Contains(stmt, "UNIQUE INDEX") {
			foundBudgetUnique = true
		}
		if strings.Contains(stmt, "idx_gateway_events_trace_span") && strings.Contains(stmt, "WHERE trace_id <> '' AND span_id <> ''") {
			foundTraceDedup = true
		}
		if strings.Contains(stmt, "idx_gateway_events_expires_at") {
			foundExpiresIdx = true
		}
	}
	if !foundBudgetUnique || !foundTraceDedup || !foundExpiresIdx {
		t.Errorf("missing expected indexes: budgetUnique=%v traceDedup=%v expiresIdx=%v",
			foundBudgetUnique, foundTraceDedup, foundExpiresIdx)
	}
}

func TestPostgresConformance(t *testing.T) {
	conformance.Run(t, func(t *testing.T) conformance.Env {
		pool := pgtest.Open(t, ControlPlaneDDL...)
		ctx := context.Background()
		// Re-applying ControlPlaneDDL proves idempotency.
		for _, stmt := range ControlPlaneDDL {
			if _, err := pool.Exec(ctx, stmt); err != nil {
				t.Fatalf("re-apply DDL: %v", err)
			}
		}
		return conformance.Env{Store: New(pool)}
	})
}

func TestPostgresSweepExpiredEvents(t *testing.T) {
	pool := pgtest.Open(t, ControlPlaneDDL...)
	ctx := context.Background()
	st := New(pool)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	if _, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID: "ent-ttl",
		EventID:      "ev-expired",
		OccurredAt:   now.Add(-100 * 24 * time.Hour),
		ExpiresAt:    now.Add(-1 * time.Hour),
		Outcome:      gatewaystore.OutcomeAllow,
	}, false); err != nil {
		t.Fatalf("RecordEvent expired: %v", err)
	}
	if _, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID: "ent-ttl",
		EventID:      "ev-fresh",
		OccurredAt:   now.Add(-1 * time.Hour),
		ExpiresAt:    now.Add(24 * time.Hour),
		Outcome:      gatewaystore.OutcomeAllow,
	}, false); err != nil {
		t.Fatalf("RecordEvent fresh: %v", err)
	}

	n, err := st.SweepExpiredEvents(ctx, now)
	if err != nil {
		t.Fatalf("SweepExpiredEvents: %v", err)
	}
	if n != 1 {
		t.Fatalf("SweepExpiredEvents deleted %d, want 1", n)
	}

	page, err := st.ListEvents(ctx, "ent-ttl", gatewaystore.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(page.Events) != 1 || page.Events[0].EventID != "ev-fresh" {
		t.Fatalf("remaining events = %+v, want [ev-fresh]", page.Events)
	}
}

// TestPostgresUpgradeAddsApprovalTerms migrates a database that already holds a
// policy saved before approvers existed.
func TestPostgresUpgradeAddsApprovalTerms(t *testing.T) {
	const alter = "ALTER TABLE gateway_policies"
	var before, added []string
	for _, stmt := range ControlPlaneDDL {
		if strings.HasPrefix(stmt, alter) {
			added = append(added, stmt)
		} else {
			before = append(before, stmt)
		}
	}
	if len(added) != 3 {
		t.Fatalf("found %d added policy columns, want 3", len(added))
	}
	pool := pgtest.Open(t, before...)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO gateway_policies (enterprise_id, policy_id, effect, require_approval, mcp_tools)
		VALUES ('ent-old', 'refunds', 'allow', TRUE, '{refund:*}')`); err != nil {
		t.Fatalf("insert old policy: %v", err)
	}
	for _, stmt := range ControlPlaneDDL {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("migrate: %v", err)
		}
	}
	list, err := New(pool).ListPolicies(ctx, "ent-old")
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPolicies = %v, %v", list, err)
	}
	if p := list[0]; !p.RequireApproval || !reflect.DeepEqual(p.Approval, gatewaystore.ApprovalTerms{}) {
		t.Fatalf("old policy read as %+v", p)
	}
}
