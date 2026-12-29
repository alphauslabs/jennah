// Package conformance runs the backend-neutral behavioral suite shared by the
// PostgreSQL and Cloud Spanner implementations of gatewaystore.Backend.
package conformance

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// Env supplies a fresh, empty gatewaystore.Backend for one subtest.
type Env struct {
	Store gatewaystore.Backend
}

// Run executes every conformance subtest against the backend created by newEnv.
func Run(t *testing.T, newEnv func(t *testing.T) Env) {
	t.Helper()
	t.Run("PoliciesCRUDAndIsolation", func(t *testing.T) { testPolicies(t, newEnv(t)) })
	t.Run("BudgetsCRUDAndConflicts", func(t *testing.T) { testBudgets(t, newEnv(t)) })
	t.Run("EventsDedupAndBudgetUsage", func(t *testing.T) { testEventsAndBudgetUsage(t, newEnv(t)) })
	t.Run("RecordBudgetUsage", func(t *testing.T) { testRecordBudgetUsage(t, newEnv(t)) })
	t.Run("BatchRecordEventsAndBudgetUsage", func(t *testing.T) { testBatchRecordEventsAndBudgetUsage(t, newEnv(t)) })
	t.Run("PolicyApprovalTerms", func(t *testing.T) { testPolicyApproval(t, newEnv(t)) })
	t.Run("ListEventsPaginationAndFilters", func(t *testing.T) { testListEvents(t, newEnv(t)) })
	t.Run("GetUsageAggregation", func(t *testing.T) { testGetUsage(t, newEnv(t)) })
	t.Run("UsageAllTimeAndReconcile", func(t *testing.T) { testUsageAllTimeAndReconcile(t, newEnv(t)) })
	t.Run("UsageDailyRangeAndEarliestMonth", func(t *testing.T) { testUsageDailyRangeAndEarliestMonth(t, newEnv(t)) })
	t.Run("UsageSeriesDailyAndMonthly", func(t *testing.T) { testUsageSeries(t, newEnv(t)) })
	t.Run("UsageSeriesCallerFilters", func(t *testing.T) { testUsageSeriesCallerFilters(t, newEnv(t)) })
	t.Run("PricesCRUDAndHistory", func(t *testing.T) { testPrices(t, newEnv(t)) })
	t.Run("PricesConcurrentWrites", func(t *testing.T) { testPricesConcurrent(t, newEnv(t)) })
	t.Run("TokensCRUDIsolationAndLookup", func(t *testing.T) { testTokens(t, newEnv(t)) })
}

func testPolicies(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store

	// Upsert out of order to verify ordering by priority ASC, policy_id ASC.
	pB, err := st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-a",
		PolicyID:     "rule-b",
		Priority:     20,
		Enabled:      true,
		Effect:       gatewaystore.EffectAllow,
		Description:  "allow sonnet",
		Models:       []string{"*sonnet*"},
		CreatedBy:    "u-admin",
	})
	if err != nil {
		t.Fatalf("UpsertPolicy rule-b: %v", err)
	}
	if pB.CreatedAt.IsZero() || pB.UpdatedAt.IsZero() {
		t.Fatalf("timestamps not populated: %+v", pB)
	}

	_, err = st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID:   "ent-a",
		PolicyID:       "rule-a",
		Priority:       10,
		Enabled:        true,
		Effect:         gatewaystore.EffectDeny,
		Models:         []string{"*opus*"},
		CaptureDataset: "llm-traces",
		CaptureBodies:  false,
	})
	if err != nil {
		t.Fatalf("UpsertPolicy rule-a: %v", err)
	}

	_, err = st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-a",
		PolicyID:     "rule-a0",
		Priority:     10,
		Enabled:      false,
		Effect:       gatewaystore.EffectAllow,
		Paths:        []string{"/v1/chat/*"},
	})
	if err != nil {
		t.Fatalf("UpsertPolicy rule-a0: %v", err)
	}

	// Enterprise B must remain isolated.
	_, err = st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-b",
		PolicyID:     "rule-other",
		Priority:     1,
		Enabled:      true,
		Effect:       gatewaystore.EffectDeny,
	})
	if err != nil {
		t.Fatalf("UpsertPolicy ent-b: %v", err)
	}

	list, err := st.ListPolicies(ctx, "ent-a")
	if err != nil {
		t.Fatalf("ListPolicies: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("len(list) = %d, want 3", len(list))
	}
	wantOrder := []string{"rule-a", "rule-a0", "rule-b"}
	for i, w := range wantOrder {
		if list[i].PolicyID != w {
			t.Fatalf("list[%d].PolicyID = %q, want %q", i, list[i].PolicyID, w)
		}
	}

	// Update preserves created_at and created_by when omitted.
	updated, err := st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-a",
		PolicyID:     "rule-b",
		Priority:     5,
		Enabled:      true,
		Effect:       gatewaystore.EffectDeny,
		Models:       []string{"*haiku*"},
	})
	if err != nil {
		t.Fatalf("UpsertPolicy update: %v", err)
	}
	if updated.Priority != 5 || updated.Effect != gatewaystore.EffectDeny || updated.CreatedBy != "u-admin" {
		t.Fatalf("unexpected updated policy: %+v", updated)
	}
	if !updated.CreatedAt.Equal(pB.CreatedAt) {
		t.Fatalf("CreatedAt changed on update: got %v want %v", updated.CreatedAt, pB.CreatedAt)
	}

	// Delete across enterprise must not remove ent-b's rule.
	delWrong, err := st.DeletePolicy(ctx, "ent-a", "rule-other")
	if err != nil || delWrong {
		t.Fatalf("cross-enterprise delete = (%v, %v), want (false, nil)", delWrong, err)
	}
	delOK, err := st.DeletePolicy(ctx, "ent-a", "rule-a0")
	if err != nil || !delOK {
		t.Fatalf("DeletePolicy rule-a0 = (%v, %v), want (true, nil)", delOK, err)
	}
	delAgain, err := st.DeletePolicy(ctx, "ent-a", "rule-a0")
	if err != nil || delAgain {
		t.Fatalf("second DeletePolicy = (%v, %v), want (false, nil)", delAgain, err)
	}

	// Invalid policies are rejected.
	if _, err := st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID:  "ent-a",
		PolicyID:      "bad-capture",
		Effect:        gatewaystore.EffectAllow,
		CaptureBodies: true,
	}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("expected ErrInvalidRule for capture_bodies without dataset, got %v", err)
	}
}

func testBudgets(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)

	b1, err := st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: "ent-bgt",
		BudgetID:     "ent-daily",
		ScopeKind:    gatewaystore.ScopeEnterprise,
		Period:       gatewaystore.PeriodDaily,
		MaxTokens:    100000,
		MaxUSDMicros: 5_000_000,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("UpsertBudget ent-daily: %v", err)
	}
	if b1.MaxTokens != 100000 || b1.MaxUSDMicros != 5_000_000 {
		t.Fatalf("unexpected budget: %+v", b1)
	}

	// Duplicate target+period with a different budget_id must return ErrBudgetConflict.
	_, err = st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: "ent-bgt",
		BudgetID:     "ent-daily-dup",
		ScopeKind:    gatewaystore.ScopeEnterprise,
		Period:       gatewaystore.PeriodDaily,
		MaxTokens:    200000,
		Enabled:      true,
	})
	if !errors.Is(err, gatewaystore.ErrBudgetConflict) {
		t.Fatalf("expected ErrBudgetConflict, got %v", err)
	}

	// Same budget_id updates in place cleanly.
	b1Upd, err := st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: "ent-bgt",
		BudgetID:     "ent-daily",
		ScopeKind:    gatewaystore.ScopeEnterprise,
		Period:       gatewaystore.PeriodDaily,
		MaxTokens:    250000,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("UpsertBudget update: %v", err)
	}
	if b1Upd.MaxTokens != 250000 || b1Upd.MaxUSDMicros != 0 {
		t.Fatalf("unexpected updated budget: %+v", b1Upd)
	}

	// API-key budget for the same period is distinct.
	_, err = st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: "ent-bgt",
		BudgetID:     "key-1-daily",
		ScopeKind:    gatewaystore.ScopeAPIKey,
		ScopeID:      "key-1",
		Period:       gatewaystore.PeriodDaily,
		MaxUSDMicros: 1_000_000,
		Enabled:      true,
	})
	if err != nil {
		t.Fatalf("UpsertBudget key-1-daily: %v", err)
	}

	list, err := st.ListBudgets(ctx, "ent-bgt", now)
	if err != nil {
		t.Fatalf("ListBudgets: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("len(list) = %d, want 2", len(list))
	}
	if list[0].Usage.TotalTokens != 0 || list[0].Usage.RequestCount != 0 {
		t.Fatalf("expected zero usage on fresh budget, got %+v", list[0].Usage)
	}

	delOK, err := st.DeleteBudget(ctx, "ent-bgt", "key-1-daily")
	if err != nil || !delOK {
		t.Fatalf("DeleteBudget = (%v, %v), want (true, nil)", delOK, err)
	}
	delMissing, err := st.DeleteBudget(ctx, "ent-bgt", "key-1-daily")
	if err != nil || delMissing {
		t.Fatalf("second DeleteBudget = (%v, %v), want (false, nil)", delMissing, err)
	}
}

func testEventsAndBudgetUsage(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	ts := time.Date(2026, 12, 15, 15, 30, 0, 0, time.UTC)

	for _, b := range []gatewaystore.Budget{
		{
			EnterpriseID: "ent-u",
			BudgetID:     "b-ent-daily",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    10000,
			Enabled:      true,
		},
		{
			EnterpriseID: "ent-u",
			BudgetID:     "b-ent-monthly",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodMonthly,
			MaxUSDMicros: 50_000_000,
			Enabled:      true,
		},
		{
			EnterpriseID: "ent-u",
			BudgetID:     "b-key-daily",
			ScopeKind:    gatewaystore.ScopeAPIKey,
			ScopeID:      "key-1",
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    5000,
			Enabled:      true,
		},
	} {
		if _, err := st.UpsertBudget(ctx, b); err != nil {
			t.Fatalf("UpsertBudget %s: %v", b.BudgetID, err)
		}
	}

	ev := gatewaystore.Event{
		EnterpriseID:  "ent-u",
		EventID:       "ev-1",
		OccurredAt:    ts,
		TraceID:       "trace-aaa",
		SpanID:        "span-111",
		KeyID:         "key-1",
		Model:         "gpt-4o-mini",
		Outcome:       gatewaystore.OutcomeAllow,
		HTTPStatus:    200,
		LatencyMS:     420,
		InputTokens:   1000,
		OutputTokens:  500,
		CachedTokens:  200,
		USDMicros:     450,
		PricingStatus: gatewaystore.PricingPriced,
	}
	ins1, err := st.RecordEvent(ctx, ev, true)
	if err != nil || !ins1 {
		t.Fatalf("first RecordEvent = (%v, %v), want (true, nil)", ins1, err)
	}

	// Retry with same (trace_id, span_id) and a different event_id must deduplicate
	// and must not double-count budget usage.
	retry := ev
	retry.EventID = "ev-1-retry"
	ins2, err := st.RecordEvent(ctx, retry, true)
	if err != nil || ins2 {
		t.Fatalf("retry RecordEvent = (%v, %v), want (false, nil)", ins2, err)
	}

	// Denied event without budget increment must still persist in gateway_events
	// without changing budget usage counters.
	deny := gatewaystore.Event{
		EnterpriseID:  "ent-u",
		EventID:       "ev-deny-1",
		OccurredAt:    ts.Add(time.Second),
		KeyID:         "key-1",
		Model:         "claude-opus-4",
		Outcome:       gatewaystore.OutcomeDeny,
		Reason:        "policy_denied",
		HTTPStatus:    403,
		PricingStatus: gatewaystore.PricingNotApplicable,
	}
	ins3, err := st.RecordEvent(ctx, deny, false)
	if err != nil || !ins3 {
		t.Fatalf("deny RecordEvent = (%v, %v), want (true, nil)", ins3, err)
	}

	budgets, err := st.ListBudgets(ctx, "ent-u", ts)
	if err != nil {
		t.Fatalf("ListBudgets: %v", err)
	}
	byID := map[string]gatewaystore.BudgetWithUsage{}
	for _, b := range budgets {
		byID[b.Budget.BudgetID] = b
	}
	for _, id := range []string{"b-ent-daily", "b-ent-monthly", "b-key-daily"} {
		u := byID[id].Usage
		if u.TotalTokens != 1500 || u.InputTokens != 1000 || u.OutputTokens != 500 || u.CachedTokens != 200 || u.USDMicros != 450 || u.RequestCount != 1 {
			t.Fatalf("budget %s usage = %+v, want 1500 total tokens / 450 micros / 1 req", id, u)
		}
	}

	defs, err := st.ListBudgetDefs(ctx, "ent-u")
	if err != nil {
		t.Fatalf("ListBudgetDefs: %v", err)
	}
	if len(defs) != 3 {
		t.Fatalf("len(ListBudgetDefs) = %d, want 3", len(defs))
	}

	usages, err := st.ListBudgetUsage(ctx, "ent-u", ts)
	if err != nil {
		t.Fatalf("ListBudgetUsage: %v", err)
	}
	// Daily + monthly for enterprise, plus daily + monthly for key-1.
	if len(usages) != 4 {
		t.Fatalf("len(ListBudgetUsage) = %d, want 4", len(usages))
	}
	for _, u := range usages {
		if u.TotalTokens != 1500 || u.USDMicros != 450 || u.RequestCount != 1 {
			t.Fatalf("ListBudgetUsage entry = %+v, want 1500 total tokens / 450 micros / 1 req", u)
		}
	}
}

func testRecordBudgetUsage(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	ts := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)

	if err := st.RecordBudgetUsage(ctx, gatewaystore.Event{InputTokens: 10}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("empty enterprise_id err = %v, want ErrInvalidRule", err)
	}

	// Seed existing event + budget usage via RecordEvent.
	if ins, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID:  "ent-bu",
		EventID:       "ev-seed",
		OccurredAt:    ts,
		KeyID:         "key-1",
		Model:         "gpt-4o-mini",
		Outcome:       gatewaystore.OutcomeAllow,
		InputTokens:   100,
		OutputTokens:  50,
		CachedTokens:  10,
		USDMicros:     200,
		PricingStatus: gatewaystore.PricingPriced,
	}, true); err != nil || !ins {
		t.Fatalf("seed RecordEvent = (%v, %v), want (true, nil)", ins, err)
	}

	// RecordBudgetUsage with KeyID increments all 4 buckets without inserting an event.
	if err := st.RecordBudgetUsage(ctx, gatewaystore.Event{
		EnterpriseID: "ent-bu",
		OccurredAt:   ts.Add(time.Minute),
		KeyID:        "key-1",
		InputTokens:  1000,
		OutputTokens: 500,
		CachedTokens: 200,
		USDMicros:    450,
	}); err != nil {
		t.Fatalf("RecordBudgetUsage with key: %v", err)
	}

	// RecordBudgetUsage without KeyID increments only the 2 enterprise buckets.
	if err := st.RecordBudgetUsage(ctx, gatewaystore.Event{
		EnterpriseID: "ent-bu",
		OccurredAt:   ts.Add(2 * time.Minute),
		InputTokens:  300,
		OutputTokens: 100,
		CachedTokens: 50,
		USDMicros:    120,
	}); err != nil {
		t.Fatalf("RecordBudgetUsage enterprise-only: %v", err)
	}

	usages, err := st.ListBudgetUsage(ctx, "ent-bu", ts)
	if err != nil {
		t.Fatalf("ListBudgetUsage: %v", err)
	}
	if len(usages) != 4 {
		t.Fatalf("len(ListBudgetUsage) = %d, want 4", len(usages))
	}
	for _, u := range usages {
		switch u.ScopeKind {
		case gatewaystore.ScopeEnterprise:
			if u.InputTokens != 1400 || u.OutputTokens != 650 || u.CachedTokens != 260 || u.TotalTokens != 2050 || u.USDMicros != 770 || u.RequestCount != 3 {
				t.Fatalf("enterprise %s usage = %+v, want in=1400 out=650 cached=260 total=2050 usd=770 req=3", u.Period, u)
			}
		case gatewaystore.ScopeAPIKey:
			if u.ScopeID != "key-1" {
				t.Fatalf("unexpected api key scope %q", u.ScopeID)
			}
			if u.InputTokens != 1100 || u.OutputTokens != 550 || u.CachedTokens != 210 || u.TotalTokens != 1650 || u.USDMicros != 650 || u.RequestCount != 2 {
				t.Fatalf("api_key %s usage = %+v, want in=1100 out=550 cached=210 total=1650 usd=650 req=2", u.Period, u)
			}
		}
	}

	// Only the seeded event must exist in GatewayEvents.
	page, err := st.ListEvents(ctx, "ent-bu", gatewaystore.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents: %v", err)
	}
	if len(page.Events) != 1 || page.Events[0].EventID != "ev-seed" {
		t.Fatalf("ListEvents = %+v, want only [ev-seed]", page.Events)
	}
}

func testListEvents(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	base := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)

	seed := []gatewaystore.Event{
		{EnterpriseID: "ent-p", EventID: "e1", OccurredAt: base.Add(1 * time.Minute), KeyID: "k1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200, GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-p", EventID: "e2", OccurredAt: base.Add(2 * time.Minute), KeyID: "k2", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeDeny, Reason: "policy_denied", HTTPStatus: 403, GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-p", EventID: "e3", OccurredAt: base.Add(3 * time.Minute), KeyID: "k1", MCPTool: "list_agents", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200, GatewayTokenID: "tok-gcp"},
		{EnterpriseID: "ent-p", EventID: "e4", OccurredAt: base.Add(3 * time.Minute), KeyID: "k1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200},
		{EnterpriseID: "ent-other", EventID: "e-other", OccurredAt: base.Add(4 * time.Minute), KeyID: "k1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200, GatewayTokenID: "tok-aws"},
	}
	for _, ev := range seed {
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("seed %s: %v", ev.EventID, err)
		}
	}

	// Keyset pagination newest first (e4, e3, e2, e1) with page size 2.
	p1, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{PageSize: 2})
	if err != nil {
		t.Fatalf("ListEvents p1: %v", err)
	}
	if len(p1.Events) != 2 || p1.Events[0].EventID != "e4" || p1.Events[1].EventID != "e3" || p1.NextPageToken == "" {
		t.Fatalf("p1 = %+v, want [e4 e3] with next token", p1)
	}
	p2, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{PageSize: 2, PageToken: p1.NextPageToken})
	if err != nil {
		t.Fatalf("ListEvents p2: %v", err)
	}
	if len(p2.Events) != 2 || p2.Events[0].EventID != "e2" || p2.Events[1].EventID != "e1" || p2.NextPageToken != "" {
		t.Fatalf("p2 = %+v, want [e2 e1] with empty next token", p2)
	}

	// Filter by outcome, model, mcp_tool, key_id, and time range.
	byOutcome, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{Outcome: gatewaystore.OutcomeDeny})
	if err != nil || len(byOutcome.Events) != 1 || byOutcome.Events[0].EventID != "e2" {
		t.Fatalf("filter outcome = (%+v, %v), want [e2]", byOutcome.Events, err)
	}
	byMCP, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{MCPTool: "list_agents"})
	if err != nil || len(byMCP.Events) != 1 || byMCP.Events[0].EventID != "e3" {
		t.Fatalf("filter mcp_tool = (%+v, %v), want [e3]", byMCP.Events, err)
	}
	byWindow, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{
		Since: base.Add(2 * time.Minute),
		Until: base.Add(3 * time.Minute),
	})
	if err != nil || len(byWindow.Events) != 1 || byWindow.Events[0].EventID != "e2" {
		t.Fatalf("filter since/until = (%+v, %v), want [e2]", byWindow.Events, err)
	}
	byGateway, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{GatewayTokenID: "tok-aws"})
	if err != nil || len(byGateway.Events) != 2 || byGateway.Events[0].EventID != "e2" || byGateway.Events[1].EventID != "e1" {
		t.Fatalf("filter gateway_token_id = (%+v, %v), want [e2 e1]", byGateway.Events, err)
	}
	if byGateway.Events[0].GatewayTokenID != "tok-aws" || byGateway.Events[1].GatewayTokenID != "tok-aws" {
		t.Fatalf("gateway_token_id not persisted on returned events: %+v", byGateway.Events)
	}
	byOtherGateway, err := st.ListEvents(ctx, "ent-p", gatewaystore.EventFilter{GatewayTokenID: "tok-gcp"})
	if err != nil || len(byOtherGateway.Events) != 1 || byOtherGateway.Events[0].EventID != "e3" || byOtherGateway.Events[0].GatewayTokenID != "tok-gcp" {
		t.Fatalf("filter gateway_token_id tok-gcp = (%+v, %v), want [e3]", byOtherGateway.Events, err)
	}

	// Filter by actor_id (including passive OTLP / JWT events with empty KeyID)
	// and combine actor_id with outcome and gateway_token_id.
	actorSeed := []gatewaystore.Event{
		{EnterpriseID: "ent-actor", EventID: "a1", OccurredAt: base.Add(1 * time.Minute), ActorID: "alice@example.com", AuthType: "otlp_claude_code", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200, GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-actor", EventID: "a2", OccurredAt: base.Add(2 * time.Minute), ActorID: "alice@example.com", AuthType: "otlp_claude_code", Outcome: gatewaystore.OutcomeDeny, Reason: "policy_denied", HTTPStatus: 403, GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-actor", EventID: "a3", OccurredAt: base.Add(3 * time.Minute), ActorID: "alice@example.com", AuthType: "jwt", Outcome: gatewaystore.OutcomeDeny, Reason: "policy_denied", HTTPStatus: 403, GatewayTokenID: "tok-gcp"},
		{EnterpriseID: "ent-actor", EventID: "b1", OccurredAt: base.Add(4 * time.Minute), ActorID: "bob@example.com", AuthType: "otlp_claude_code", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200, GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-actor", EventID: "k1-ev", OccurredAt: base.Add(5 * time.Minute), KeyID: "k1", ActorID: "user-1", AuthType: "api_key", Outcome: gatewaystore.OutcomeAllow, HTTPStatus: 200},
	}
	for _, ev := range actorSeed {
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("seed actor %s: %v", ev.EventID, err)
		}
	}

	byAlice, err := st.ListEvents(ctx, "ent-actor", gatewaystore.EventFilter{ActorID: "alice@example.com"})
	if err != nil || len(byAlice.Events) != 3 || byAlice.Events[0].EventID != "a3" || byAlice.Events[1].EventID != "a2" || byAlice.Events[2].EventID != "a1" {
		t.Fatalf("filter actor_id alice = (%+v, %v), want [a3 a2 a1]", byAlice.Events, err)
	}
	for _, ev := range byAlice.Events {
		if ev.KeyID != "" || ev.ActorID != "alice@example.com" {
			t.Fatalf("unexpected alice event fields: %+v", ev)
		}
	}

	byBob, err := st.ListEvents(ctx, "ent-actor", gatewaystore.EventFilter{ActorID: "bob@example.com"})
	if err != nil || len(byBob.Events) != 1 || byBob.Events[0].EventID != "b1" {
		t.Fatalf("filter actor_id bob = (%+v, %v), want [b1]", byBob.Events, err)
	}

	byAliceDenyAWS, err := st.ListEvents(ctx, "ent-actor", gatewaystore.EventFilter{
		ActorID:        "alice@example.com",
		Outcome:        gatewaystore.OutcomeDeny,
		GatewayTokenID: "tok-aws",
	})
	if err != nil || len(byAliceDenyAWS.Events) != 1 || byAliceDenyAWS.Events[0].EventID != "a2" {
		t.Fatalf("filter actor_id+outcome+gateway = (%+v, %v), want [a2]", byAliceDenyAWS.Events, err)
	}

	byAPIKeyActor, err := st.ListEvents(ctx, "ent-actor", gatewaystore.EventFilter{
		ActorID: "user-1",
		KeyID:   "k1",
	})
	if err != nil || len(byAPIKeyActor.Events) != 1 || byAPIKeyActor.Events[0].EventID != "k1-ev" {
		t.Fatalf("filter actor_id+key_id = (%+v, %v), want [k1-ev]", byAPIKeyActor.Events, err)
	}
}

func testGetUsage(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	base := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	events := []gatewaystore.Event{
		{
			EnterpriseID: "ent-sum", EventID: "u1", OccurredAt: base.Add(1 * time.Minute),
			KeyID: "k1", Model: "claude-sonnet", GatewayTokenID: "tok-aws", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 1000, OutputTokens: 500, CachedTokens: 200, CacheWriteTokens: 300, USDMicros: 10500, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-sum", EventID: "u2", OccurredAt: base.Add(2 * time.Minute),
			KeyID: "k1", Model: "custom-vllm", GatewayTokenID: "tok-aws", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 400, OutputTokens: 100, USDMicros: 0, PricingStatus: gatewaystore.PricingUnpriced,
		},
		{
			EnterpriseID: "ent-sum", EventID: "u3", OccurredAt: base.Add(3 * time.Minute),
			KeyID: "k2", Model: "claude-sonnet", MCPTool: "deploy_release", GatewayTokenID: "tok-gcp", Outcome: gatewaystore.OutcomeDeny,
			Reason: "budget_exceeded", PricingStatus: gatewaystore.PricingNotApplicable,
		},
		// An approval admitting a call: ext_authz records it, and the gateway's
		// trace of the same call is counted instead. Must be excluded everywhere,
		// so key k3 does not appear.
		{
			EnterpriseID: "ent-sum", EventID: "u-admit", OccurredAt: base.Add(4 * time.Minute),
			KeyID: "k3", Model: "claude-sonnet", GatewayTokenID: "tok-excluded", Outcome: gatewaystore.OutcomeAllow,
			Reason: gatewaystore.AdmissionReasonPrefix + "appr-1", PricingStatus: gatewaystore.PricingNotApplicable,
		},
		// Outside window: must be excluded.
		{
			EnterpriseID: "ent-sum", EventID: "u-old", OccurredAt: base.Add(-48 * time.Hour),
			KeyID: "k1", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 99999, OutputTokens: 99999, USDMicros: 999999, PricingStatus: gatewaystore.PricingPriced,
		},
	}
	for _, ev := range events {
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("seed %s: %v", ev.EventID, err)
		}
	}

	sum, err := st.GetUsage(ctx, "ent-sum", base, base.Add(time.Hour))
	if err != nil {
		t.Fatalf("GetUsage: %v", err)
	}
	if sum.TotalRequests != 3 || sum.AllowedRequests != 2 || sum.DeniedRequests != 1 || sum.ErrorRequests != 0 {
		t.Fatalf("request counts = %+v", sum)
	}
	if sum.InputTokens != 1400 || sum.OutputTokens != 600 || sum.CachedTokens != 200 || sum.CacheWriteTokens != 300 || sum.TotalTokens != 2000 || sum.USDMicros != 10500 || sum.UnpricedRequests != 1 {
		t.Fatalf("token/usd totals = %+v", sum)
	}
	if len(sum.ByModel) != 2 || sum.ByModel[0].Model != "claude-sonnet" || sum.ByModel[0].CacheWriteTokens != 300 || sum.ByModel[1].Model != "custom-vllm" || !sum.ByModel[1].HasUnpriced {
		t.Fatalf("ByModel = %+v", sum.ByModel)
	}
	if len(sum.ByKey) != 2 || sum.ByKey[0].KeyID != "k1" || sum.ByKey[0].InputTokens != 1400 || sum.ByKey[0].OutputTokens != 600 || sum.ByKey[0].CacheWriteTokens != 300 || sum.ByKey[0].TotalTokens != 2000 || !sum.ByKey[0].HasUnpriced || sum.ByKey[1].HasUnpriced {
		t.Fatalf("ByKey = %+v", sum.ByKey)
	}
	if len(sum.ByGateway) != 2 {
		t.Fatalf("ByGateway = %+v, want 2 entries", sum.ByGateway)
	}
	aws := sum.ByGateway[0]
	if aws.GatewayTokenID != "tok-aws" || aws.RequestCount != 2 || aws.AllowedRequests != 2 || aws.DeniedRequests != 0 || aws.ErrorRequests != 0 ||
		aws.CacheWriteTokens != 300 || aws.TotalTokens != 2000 || aws.USDMicros != 10500 || !aws.HasUnpriced ||
		!slices.Equal(aws.Models, []string{"claude-sonnet", "custom-vllm"}) ||
		len(aws.MCPTools) != 0 || !slices.Equal(aws.KeyIDs, []string{"k1"}) {
		t.Fatalf("ByGateway[0] = %+v", aws)
	}
	gcp := sum.ByGateway[1]
	if gcp.GatewayTokenID != "tok-gcp" || gcp.RequestCount != 1 || gcp.AllowedRequests != 0 || gcp.DeniedRequests != 1 || gcp.ErrorRequests != 0 ||
		!slices.Equal(gcp.Models, []string{"claude-sonnet"}) ||
		!slices.Equal(gcp.MCPTools, []string{"deploy_release"}) ||
		!slices.Equal(gcp.KeyIDs, []string{"k2"}) {
		t.Fatalf("ByGateway[1] = %+v", gcp)
	}
}

func testTokens(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	tok1, err := st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: "ent-a",
		TokenID:      "gw-1",
		Name:         "aws-prod-vpc",
		TokenHash:    "hash-aws-prod-1",
		Last4:        "a1b2",
		CreatedBy:    "user-admin",
		CreatedAt:    t0,
	})
	if err != nil {
		t.Fatalf("CreateToken gw-1: %v", err)
	}
	if tok1.CreatedAt.IsZero() || !tok1.RevokedAt.IsZero() || !tok1.LastUsedAt.IsZero() || tok1.Kind != gatewaystore.TokenKindGateway {
		t.Fatalf("unexpected timestamps/kind on create: %+v", tok1)
	}

	_, err = st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: "ent-a",
		TokenID:      "gw-2",
		Name:         "gcp-prod-vpc",
		TokenHash:    "hash-gcp-prod-2",
		Last4:        "c3d4",
		Kind:         gatewaystore.TokenKindOTLP,
		CreatedBy:    "user-admin",
		CreatedAt:    t0.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateToken gw-2: %v", err)
	}

	_, err = st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: "ent-b",
		TokenID:      "gw-b",
		Name:         "other-vpc",
		TokenHash:    "hash-other-b",
		Last4:        "e5f6",
		CreatedBy:    "user-b",
		CreatedAt:    t0.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CreateToken gw-b: %v", err)
	}

	// ListTokens returns newest first and isolates enterprises.
	listA, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil {
		t.Fatalf("ListTokens ent-a: %v", err)
	}
	if len(listA) != 2 || listA[0].TokenID != "gw-2" || listA[0].Kind != gatewaystore.TokenKindOTLP ||
		listA[1].TokenID != "gw-1" || listA[1].Kind != gatewaystore.TokenKindGateway {
		t.Fatalf("ListTokens ent-a = %+v, want [gw-2(otlp) gw-1(gateway)]", listA)
	}

	// GetTokenByHash resolves across enterprises by unique hash.
	resolved, err := st.GetTokenByHash(ctx, "hash-aws-prod-1")
	if err != nil {
		t.Fatalf("GetTokenByHash: %v", err)
	}
	if resolved.EnterpriseID != "ent-a" || resolved.TokenID != "gw-1" || resolved.Name != "aws-prod-vpc" ||
		resolved.Last4 != "a1b2" || resolved.Kind != gatewaystore.TokenKindGateway {
		t.Fatalf("GetTokenByHash = %+v", resolved)
	}
	resolvedOTLP, err := st.GetTokenByHash(ctx, "hash-gcp-prod-2")
	if err != nil {
		t.Fatalf("GetTokenByHash otlp: %v", err)
	}
	if resolvedOTLP.Kind != gatewaystore.TokenKindOTLP {
		t.Fatalf("GetTokenByHash otlp Kind = %q, want %q", resolvedOTLP.Kind, gatewaystore.TokenKindOTLP)
	}
	if _, err := st.GetTokenByHash(ctx, "no-such-hash"); !errors.Is(err, gatewaystore.ErrTokenNotFound) {
		t.Fatalf("missing hash err = %v, want ErrTokenNotFound", err)
	}

	// TouchToken updates LastUsedAt for matching enterprise only.
	usedAt := t0.Add(5 * time.Minute)
	if err := st.TouchToken(ctx, "ent-b", "gw-1", usedAt); err != nil {
		t.Fatalf("cross-tenant TouchToken: %v", err)
	}
	checkNoTouch, err := st.GetTokenByHash(ctx, "hash-aws-prod-1")
	if err != nil || !checkNoTouch.LastUsedAt.IsZero() {
		t.Fatalf("cross-tenant TouchToken mutated LastUsedAt: %+v, err=%v", checkNoTouch, err)
	}
	if err := st.TouchToken(ctx, "ent-a", "gw-1", usedAt); err != nil {
		t.Fatalf("TouchToken: %v", err)
	}
	touched, err := st.GetTokenByHash(ctx, "hash-aws-prod-1")
	if err != nil || !touched.LastUsedAt.Equal(usedAt) {
		t.Fatalf("after TouchToken, LastUsedAt = %v, want %v (err=%v)", touched.LastUsedAt, usedAt, err)
	}

	// SetTokenVersion records last seen agentgateway version for matching enterprise only.
	findToken := func(toks []gatewaystore.GatewayToken, id string) (gatewaystore.GatewayToken, bool) {
		for _, tok := range toks {
			if tok.TokenID == id {
				return tok, true
			}
		}
		return gatewaystore.GatewayToken{}, false
	}
	initialList, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil {
		t.Fatalf("ListTokens before SetTokenVersion: %v", err)
	}
	if tok, ok := findToken(initialList, "gw-1"); !ok || tok.LastSeenVersion != "" {
		t.Fatalf("initial gw-1 LastSeenVersion = %q (ok=%v), want empty", tok.LastSeenVersion, ok)
	}
	if err := st.SetTokenVersion(ctx, "ent-b", "gw-1", "1.8.1"); err != nil {
		t.Fatalf("cross-tenant SetTokenVersion: %v", err)
	}
	afterCross, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil {
		t.Fatalf("ListTokens after cross-tenant SetTokenVersion: %v", err)
	}
	if tok, ok := findToken(afterCross, "gw-1"); !ok || tok.LastSeenVersion != "" {
		t.Fatalf("cross-tenant SetTokenVersion mutated LastSeenVersion: %+v (ok=%v)", tok, ok)
	}
	if err := st.SetTokenVersion(ctx, "ent-a", "gw-1", "1.8.1"); err != nil {
		t.Fatalf("SetTokenVersion 1.8.1: %v", err)
	}
	afterV1, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil {
		t.Fatalf("ListTokens after 1.8.1: %v", err)
	}
	if tok, ok := findToken(afterV1, "gw-1"); !ok || tok.LastSeenVersion != "1.8.1" {
		t.Fatalf("after SetTokenVersion 1.8.1, got %+v (ok=%v)", tok, ok)
	}
	if err := st.SetTokenVersion(ctx, "ent-a", "gw-1", "1.9.0"); err != nil {
		t.Fatalf("SetTokenVersion 1.9.0: %v", err)
	}
	if err := st.SetTokenVersion(ctx, "ent-a", "gw-1", "   "); err != nil {
		t.Fatalf("SetTokenVersion empty: %v", err)
	}
	afterBlank, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil {
		t.Fatalf("ListTokens after blank SetTokenVersion: %v", err)
	}
	if tok, ok := findToken(afterBlank, "gw-1"); !ok || tok.LastSeenVersion != "1.9.0" {
		t.Fatalf("after blank SetTokenVersion, got %+v (ok=%v), want 1.9.0", tok, ok)
	}

	// Cross-enterprise RevokeToken must not revoke ent-a's token.
	revWrong, err := st.RevokeToken(ctx, "ent-b", "gw-1")
	if err != nil || revWrong {
		t.Fatalf("cross-tenant RevokeToken = (%v, %v), want (false, nil)", revWrong, err)
	}

	// RevokeToken marks gw-1 revoked; repeating returns false.
	rev1, err := st.RevokeToken(ctx, "ent-a", "gw-1")
	if err != nil || !rev1 {
		t.Fatalf("RevokeToken gw-1 = (%v, %v), want (true, nil)", rev1, err)
	}
	revAgain, err := st.RevokeToken(ctx, "ent-a", "gw-1")
	if err != nil || revAgain {
		t.Fatalf("second RevokeToken gw-1 = (%v, %v), want (false, nil)", revAgain, err)
	}

	// ListTokens omits revoked tokens unless includeRevoked is true.
	activeOnly, err := st.ListTokens(ctx, "ent-a", false)
	if err != nil || len(activeOnly) != 1 || activeOnly[0].TokenID != "gw-2" {
		t.Fatalf("active ListTokens = (%+v, %v), want [gw-2]", activeOnly, err)
	}
	withRevoked, err := st.ListTokens(ctx, "ent-a", true)
	if err != nil || len(withRevoked) != 2 || withRevoked[1].RevokedAt.IsZero() {
		t.Fatalf("includeRevoked ListTokens = (%+v, %v), want 2 with gw-1 revoked", withRevoked, err)
	}

	// GetTokenByHash still returns the row with RevokedAt populated so callers reject it.
	revokedRow, err := st.GetTokenByHash(ctx, "hash-aws-prod-1")
	if err != nil || revokedRow.RevokedAt.IsZero() {
		t.Fatalf("revoked GetTokenByHash = (%+v, %v), want non-zero RevokedAt", revokedRow, err)
	}

	// Validation rejects missing fields and unknown token kinds.
	if _, err := st.CreateToken(ctx, gatewaystore.GatewayToken{EnterpriseID: "ent-a"}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("invalid CreateToken err = %v, want ErrInvalidRule", err)
	}
	if _, err := st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: "ent-a",
		TokenID:      "gw-bad-kind",
		Name:         "bad-kind",
		TokenHash:    "hash-bad-kind",
		Last4:        "9999",
		Kind:         "invalid",
	}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("invalid kind CreateToken err = %v, want ErrInvalidRule", err)
	}
}

func testUsageAllTimeAndReconcile(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store

	// Use dates distinct from 2026-12-15 (used by testRecordBudgetUsage) so
	// cross-enterprise ReconcileUsageDays only sees this test's rows when a
	// backend shares one database across subtests (as TestSpannerConformance does).
	dayOld := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	day1 := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 11, 11, 8, 0, 0, 0, time.UTC)

	// Empty enterprise returns zero totals and zero Since.
	empty, err := st.GetUsageAllTime(ctx, "ent-empty")
	if err != nil {
		t.Fatalf("GetUsageAllTime empty: %v", err)
	}
	if empty.TotalRequests != 0 || !empty.Since.IsZero() || len(empty.ByModel) != 0 || len(empty.ByKey) != 0 {
		t.Fatalf("empty GetUsageAllTime = %+v", empty)
	}

	// Seed events across three UTC days (including one already expired).
	seed := []gatewaystore.Event{
		{
			EnterpriseID: "ent-all", EventID: "old-1", OccurredAt: dayOld,
			ExpiresAt: dayOld.Add(time.Hour), KeyID: "k1", Model: "claude-sonnet",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 500, OutputTokens: 200,
			CachedTokens: 50, USDMicros: 3000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-all", EventID: "d1-allow", OccurredAt: day1,
			TraceID: "tr-1", SpanID: "sp-1", KeyID: "k1", ActorID: "ignored-actor", AuthType: "api_key",
			Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow, InputTokens: 1000, OutputTokens: 500,
			CachedTokens: 200, USDMicros: 10500, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-all", EventID: "d1-unpriced", OccurredAt: day1.Add(time.Minute),
			KeyID: "k2", Model: "custom-llm", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 400, OutputTokens: 100, USDMicros: 0, PricingStatus: gatewaystore.PricingUnpriced,
		},
		{
			EnterpriseID: "ent-all", EventID: "d1-deny", OccurredAt: day1.Add(2 * time.Minute),
			KeyID: "k2", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeDeny,
			Reason: "policy_denied", PricingStatus: gatewaystore.PricingNotApplicable,
		},
		{
			EnterpriseID: "ent-all", EventID: "d1-err", OccurredAt: day1.Add(3 * time.Minute),
			KeyID: "k1", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeError,
			HTTPStatus: 502, PricingStatus: gatewaystore.PricingNotApplicable,
		},
		// Passive OTLP actor-only event (empty KeyID, non-empty ActorID) lands in ByActor and actor rollup.
		{
			EnterpriseID: "ent-all", EventID: "d1-otlp-actor", OccurredAt: day1.Add(5 * time.Minute),
			TraceID: "tr-actor-1", SpanID: "sp-actor-1", ActorID: "alice@example.com", AuthType: "otlp_claude_code",
			GatewayTokenID: "tok-otlp", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 300, OutputTokens: 100, CachedTokens: 40, CacheWriteTokens: 20, USDMicros: 2000,
			PricingStatus: gatewaystore.PricingPriced,
		},
		// Admission-only allow row must be excluded from rollups.
		{
			EnterpriseID: "ent-all", EventID: "d1-admit", OccurredAt: day1.Add(4 * time.Minute),
			KeyID: "k-admit", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			Reason: gatewaystore.AdmissionReasonPrefix + "appr-9", PricingStatus: gatewaystore.PricingNotApplicable,
		},
		// Second enterprise on day2 for cross-enterprise reconcile check.
		{
			EnterpriseID: "ent-other", EventID: "o1", OccurredAt: day2,
			KeyID: "k-o", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 100, OutputTokens: 50, USDMicros: 250, PricingStatus: gatewaystore.PricingPriced,
		},
	}
	for _, ev := range seed {
		if ins, err := st.RecordEvent(ctx, ev, false); err != nil || !ins {
			t.Fatalf("seed %s: (%v, %v)", ev.EventID, ins, err)
		}
	}

	// Trace/span retry must not double-count rollups.
	if ins, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID: "ent-all", EventID: "d1-allow-retry", OccurredAt: day1.Add(10 * time.Second),
		TraceID: "tr-1", SpanID: "sp-1", KeyID: "k1", Model: "claude-sonnet",
		Outcome: gatewaystore.OutcomeAllow, InputTokens: 1000, OutputTokens: 500,
		CachedTokens: 200, USDMicros: 10500, PricingStatus: gatewaystore.PricingPriced,
	}, false); err != nil || ins {
		t.Fatalf("duplicate trace/span RecordEvent = (%v, %v), want (false, nil)", ins, err)
	}
	// Duplicate actor event retry must not double-count actor rollups.
	if ins, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID: "ent-all", EventID: "d1-otlp-actor-retry", OccurredAt: day1.Add(5 * time.Minute),
		TraceID: "tr-actor-1", SpanID: "sp-actor-1", ActorID: "alice@example.com", AuthType: "otlp_claude_code",
		GatewayTokenID: "tok-otlp", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
		InputTokens: 300, OutputTokens: 100, CachedTokens: 40, CacheWriteTokens: 20, USDMicros: 2000,
		PricingStatus: gatewaystore.PricingPriced,
	}, false); err != nil || ins {
		t.Fatalf("duplicate actor trace/span RecordEvent = (%v, %v), want (false, nil)", ins, err)
	}

	// Bounded GetUsage exposes disjoint ByActor and per-gateway Actors.
	bounded, err := st.GetUsage(ctx, "ent-all", day1, day1.Add(time.Hour))
	if err != nil {
		t.Fatalf("GetUsage bounded: %v", err)
	}
	if len(bounded.ByActor) != 1 || bounded.ByActor[0].ActorID != "alice@example.com" ||
		bounded.ByActor[0].AuthType != "otlp_claude_code" || bounded.ByActor[0].USDMicros != 2000 {
		t.Fatalf("bounded ByActor = %+v", bounded.ByActor)
	}
	foundOtlpGw := false
	for _, g := range bounded.ByGateway {
		if g.GatewayTokenID == "tok-otlp" {
			foundOtlpGw = true
			if len(g.KeyIDs) != 0 || len(g.Actors) != 1 || g.Actors[0].ActorID != "alice@example.com" || g.Actors[0].AuthType != "otlp_claude_code" {
				t.Fatalf("tok-otlp gateway refs = %+v", g)
			}
		}
	}
	if !foundOtlpGw {
		t.Fatalf("tok-otlp missing from bounded ByGateway: %+v", bounded.ByGateway)
	}

	// Paused audit storage: RecordBudgetUsage increments rollup counters without inserting an event.
	if err := st.RecordBudgetUsage(ctx, gatewaystore.Event{
		EnterpriseID: "ent-all", OccurredAt: day2, KeyID: "k1", Model: "custom-llm",
		InputTokens: 200, OutputTokens: 100, CachedTokens: 20, USDMicros: 0,
		PricingStatus: gatewaystore.PricingUnpriced,
	}); err != nil {
		t.Fatalf("RecordBudgetUsage paused: %v", err)
	}

	// Sweep expired events (only meaningful on PostgreSQL; Spanner returns 0).
	if _, err := st.SweepExpiredEvents(ctx, day2.Add(time.Hour)); err != nil {
		t.Fatalf("SweepExpiredEvents: %v", err)
	}

	all, err := st.GetUsageAllTime(ctx, "ent-all")
	if err != nil {
		t.Fatalf("GetUsageAllTime: %v", err)
	}
	wantSince := gatewaystore.WindowStart(dayOld, gatewaystore.PeriodDaily)
	if !all.Since.Equal(wantSince) {
		t.Fatalf("Since = %v, want %v", all.Since, wantSince)
	}
	if all.TotalRequests != 7 || all.AllowedRequests != 5 || all.DeniedRequests != 1 || all.ErrorRequests != 1 || all.UnpricedRequests != 2 {
		t.Fatalf("counts = %+v", all)
	}
	if all.InputTokens != 2400 || all.OutputTokens != 1000 || all.CachedTokens != 310 || all.CacheWriteTokens != 20 || all.TotalTokens != 3400 || all.USDMicros != 15500 {
		t.Fatalf("totals = %+v", all)
	}
	if len(all.ByModel) != 2 || all.ByModel[0].Model != "claude-sonnet" || all.ByModel[0].HasUnpriced ||
		all.ByModel[1].Model != "custom-llm" || !all.ByModel[1].HasUnpriced {
		t.Fatalf("ByModel = %+v", all.ByModel)
	}
	if len(all.ByKey) != 2 || all.ByKey[0].KeyID != "k1" || !all.ByKey[0].HasUnpriced ||
		all.ByKey[1].KeyID != "k2" || !all.ByKey[1].HasUnpriced {
		t.Fatalf("ByKey = %+v", all.ByKey)
	}
	if len(all.ByActor) != 1 || all.ByActor[0].ActorID != "alice@example.com" ||
		all.ByActor[0].AuthType != "otlp_claude_code" || all.ByActor[0].TotalTokens != 400 ||
		all.ByActor[0].CacheWriteTokens != 20 || all.ByActor[0].USDMicros != 2000 {
		t.Fatalf("all-time ByActor = %+v", all.ByActor)
	}

	// Dry-run reconcile on day2 (which has paused-storage rollup with no raw event)
	// reports drift without deleting the row.
	dryRes, err := st.ReconcileUsageDays(ctx, gatewaystore.ReconcileUsageOptions{
		EnterpriseID: "ent-all",
		SinceDay:     day2,
		UntilDay:     day2,
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("ReconcileUsageDays dry-run: %v", err)
	}
	if dryRes.DaysChecked != 1 || dryRes.DaysChanged != 1 || dryRes.RowsDeleted != 1 {
		t.Fatalf("dryRes = %+v, want 1 checked / 1 changed / 1 row deleted", dryRes)
	}
	afterDry, err := st.GetUsageAllTime(ctx, "ent-all")
	if err != nil || afterDry.TotalRequests != 7 {
		t.Fatalf("dry-run mutated rollup: %+v, err=%v", afterDry, err)
	}

	// Live reconcile on day1 (matches events) reports 0 changes.
	d1Res, err := st.ReconcileUsageDays(ctx, gatewaystore.ReconcileUsageOptions{
		EnterpriseID: "ent-all",
		SinceDay:     day1,
		UntilDay:     day1,
	})
	if err != nil {
		t.Fatalf("ReconcileUsageDays day1: %v", err)
	}
	if d1Res.DaysChanged != 0 {
		t.Fatalf("day1 unexpectedly changed: %+v", d1Res)
	}

	// Live reconcile on day2 replaces paused-storage row with raw events (empty for ent-all),
	// leaving dayOld and day1 untouched.
	d2Res, err := st.ReconcileUsageDays(ctx, gatewaystore.ReconcileUsageOptions{
		EnterpriseID: "ent-all",
		SinceDay:     day2,
		UntilDay:     day2,
	})
	if err != nil {
		t.Fatalf("ReconcileUsageDays day2: %v", err)
	}
	if d2Res.DaysChanged != 1 || d2Res.RowsDeleted != 1 {
		t.Fatalf("d2Res = %+v", d2Res)
	}
	afterD2, err := st.GetUsageAllTime(ctx, "ent-all")
	if err != nil {
		t.Fatalf("GetUsageAllTime after day2 reconcile: %v", err)
	}
	if afterD2.TotalRequests != 6 || !afterD2.Since.Equal(wantSince) {
		t.Fatalf("after day2 reconcile = %+v, want 6 requests preserving dayOld", afterD2)
	}

	// Re-running day2 reconcile is idempotent.
	d2Again, err := st.ReconcileUsageDays(ctx, gatewaystore.ReconcileUsageOptions{
		EnterpriseID: "ent-all",
		SinceDay:     day2,
		UntilDay:     day2,
	})
	if err != nil || d2Again.DaysChanged != 0 {
		t.Fatalf("second day2 reconcile = (%+v, %v), want 0 changes", d2Again, err)
	}

	// Cross-enterprise reconcile discovers ent-all and ent-other when EnterpriseID is empty.
	multiRes, err := st.ReconcileUsageDays(ctx, gatewaystore.ReconcileUsageOptions{
		SinceDay: day1,
		UntilDay: day2,
		DryRun:   true,
	})
	if err != nil {
		t.Fatalf("cross-enterprise reconcile: %v", err)
	}
	if multiRes.Enterprises < 2 || multiRes.DaysChanged != 0 {
		t.Fatalf("multiRes = %+v, want >=2 enterprises and 0 changes", multiRes)
	}
}

func testUsageSeries(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store

	today := gatewaystore.WindowStart(time.Now().UTC(), gatewaystore.PeriodDaily)
	d1 := today.AddDate(0, 0, -2).Add(10 * time.Hour)
	d2 := today.Add(6 * time.Hour)
	oldMonthDay := gatewaystore.WindowStart(time.Now().UTC(), gatewaystore.PeriodMonthly).AddDate(0, -6, 4).Add(9 * time.Hour)

	events := []gatewaystore.Event{
		{
			EnterpriseID: "ent-series", EventID: "s-old", OccurredAt: oldMonthDay,
			ExpiresAt: oldMonthDay.Add(time.Hour), KeyID: "k-old", Model: "claude-sonnet",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 400, OutputTokens: 100,
			CachedTokens: 50, USDMicros: 2000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-series", EventID: "s-d1-a", OccurredAt: d1,
			KeyID: "k-a", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 1000, OutputTokens: 500, CachedTokens: 100,
			USDMicros: 9000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-series", EventID: "s-d1-deny", OccurredAt: d1,
			KeyID: "k-b", Model: "gpt-4o", Outcome: gatewaystore.OutcomeDeny,
			USDMicros: 0, PricingStatus: gatewaystore.PricingNotApplicable,
		},
		{
			EnterpriseID: "ent-series", EventID: "s-d2-err", OccurredAt: d2,
			KeyID: "k-a", Model: "gpt-4o", Outcome: gatewaystore.OutcomeError,
			InputTokens: 200, OutputTokens: 0, USDMicros: 0, PricingStatus: gatewaystore.PricingUnpriced,
		},
	}
	for _, ev := range events {
		if ev.ExpiresAt.IsZero() {
			ev.ExpiresAt = ev.OccurredAt.Add(30 * 24 * time.Hour)
		}
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("RecordEvent %s: %v", ev.EventID, err)
		}
	}
	if _, err := st.SweepExpiredEvents(ctx, today.Add(24*time.Hour)); err != nil {
		t.Fatalf("SweepExpiredEvents: %v", err)
	}

	// Default daily series returns 30 contiguous UTC days ending today.
	daily, err := st.GetUsageSeries(ctx, "ent-series", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
	})
	if err != nil {
		t.Fatalf("GetUsageSeries daily: %v", err)
	}
	if len(daily.Buckets) != gatewaystore.DefaultUsageSeriesDays {
		t.Fatalf("daily buckets = %d, want %d", len(daily.Buckets), gatewaystore.DefaultUsageSeriesDays)
	}
	last := daily.Buckets[len(daily.Buckets)-1]
	if !last.BucketStart.Equal(today) || last.TotalRequests != 1 || last.ErrorRequests != 1 || last.UnpricedRequests != 1 {
		t.Fatalf("today bucket = %+v", last)
	}
	bD1 := daily.Buckets[len(daily.Buckets)-3]
	if bD1.TotalRequests != 2 || bD1.AllowedRequests != 1 || bD1.DeniedRequests != 1 || bD1.USDMicros != 9000 {
		t.Fatalf("d-2 bucket = %+v", bD1)
	}
	bQuiet := daily.Buckets[len(daily.Buckets)-2]
	if bQuiet.TotalRequests != 0 || bQuiet.USDMicros != 0 {
		t.Fatalf("quiet bucket should be zero-filled: %+v", bQuiet)
	}

	// Default monthly series returns 12 UTC months preserving expired month rollups.
	monthly, err := st.GetUsageSeries(ctx, "ent-series", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityMonthly,
	})
	if err != nil {
		t.Fatalf("GetUsageSeries monthly: %v", err)
	}
	if len(monthly.Buckets) != gatewaystore.DefaultUsageSeriesMonths {
		t.Fatalf("monthly buckets = %d, want %d", len(monthly.Buckets), gatewaystore.DefaultUsageSeriesMonths)
	}
	oldMonthStart := gatewaystore.WindowStart(oldMonthDay, gatewaystore.PeriodMonthly)
	foundOld := false
	for _, b := range monthly.Buckets {
		if b.BucketStart.Equal(oldMonthStart) {
			foundOld = true
			if b.TotalRequests != 1 || b.USDMicros != 2000 || b.TotalTokens != 500 {
				t.Fatalf("expired month bucket = %+v", b)
			}
		}
	}
	if !foundOld {
		t.Fatalf("monthly series missing expired month %v", oldMonthStart)
	}

	// Optional model and key_id filters keep contiguous zero-filled buckets.
	filtered, err := st.GetUsageSeries(ctx, "ent-series", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
		Model:       "claude-sonnet",
		KeyID:       "k-a",
	})
	if err != nil {
		t.Fatalf("GetUsageSeries filtered: %v", err)
	}
	if len(filtered.Buckets) != gatewaystore.DefaultUsageSeriesDays {
		t.Fatalf("filtered daily buckets = %d, want %d", len(filtered.Buckets), gatewaystore.DefaultUsageSeriesDays)
	}
	var sumReqs int64
	for _, b := range filtered.Buckets {
		sumReqs += b.TotalRequests
	}
	if sumReqs != 1 {
		t.Fatalf("filtered total requests = %d, want 1", sumReqs)
	}

	// Invalid bounds and excessive spans return ErrInvalidRule.
	for name, q := range map[string]gatewaystore.UsageSeriesQuery{
		"since equals until": {Granularity: gatewaystore.GranularityDaily, Since: today, Until: today},
		"since after until":  {Granularity: gatewaystore.GranularityDaily, Since: today.AddDate(0, 0, 2), Until: today},
		"daily > 366 days":   {Granularity: gatewaystore.GranularityDaily, Since: today.AddDate(0, 0, -400), Until: today},
		"monthly > 60 mo":    {Granularity: gatewaystore.GranularityMonthly, Since: today.AddDate(-6, 0, 0), Until: today},
	} {
		if _, err := st.GetUsageSeries(ctx, "ent-series", q); !errors.Is(err, gatewaystore.ErrInvalidRule) {
			t.Errorf("%s: got err %v, want ErrInvalidRule", name, err)
		}
	}
}

func testUsageDailyRangeAndEarliestMonth(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store

	// Empty enterprise returns empty earliest month.
	emptyMonth, err := st.GetEarliestUsageMonth(ctx, "ent-dr-empty")
	if err != nil || emptyMonth != "" {
		t.Fatalf("empty GetEarliestUsageMonth = (%q, %v), want (\"\", nil)", emptyMonth, err)
	}

	// Actor row in June precedes key row in July; both expire before today.
	junActor := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)
	julKey := time.Date(2026, 7, 2, 12, 0, 0, 0, time.UTC)
	augKey := time.Date(2026, 8, 20, 8, 0, 0, 0, time.UTC)
	today := gatewaystore.WindowStart(time.Now().UTC(), gatewaystore.PeriodDaily)
	todayEv := today.Add(time.Minute)

	events := []gatewaystore.Event{
		{
			EnterpriseID: "ent-dr", EventID: "dr-jun", OccurredAt: junActor,
			ExpiresAt: junActor.Add(time.Hour), ActorID: "Alice@Example.com", AuthType: "otlp_claude_code",
			Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 300, OutputTokens: 100, USDMicros: 1500, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-dr", EventID: "dr-jul", OccurredAt: julKey,
			ExpiresAt: julKey.Add(time.Hour), KeyID: "k-1",
			Model: "custom-llm", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 200, OutputTokens: 50, USDMicros: 0, PricingStatus: gatewaystore.PricingUnpriced,
		},
		{
			EnterpriseID: "ent-dr", EventID: "dr-aug", OccurredAt: augKey,
			ExpiresAt: augKey.Add(time.Hour), KeyID: "k-2",
			Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 400, OutputTokens: 100, USDMicros: 2500, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-dr", EventID: "dr-today", OccurredAt: todayEv,
			ExpiresAt: todayEv.Add(24 * time.Hour), KeyID: "k-1",
			Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 100, OutputTokens: 50, USDMicros: 500, PricingStatus: gatewaystore.PricingPriced,
		},
	}
	for _, ev := range events {
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("RecordEvent %s: %v", ev.EventID, err)
		}
	}
	if _, err := st.SweepExpiredEvents(ctx, today.Add(time.Hour)); err != nil {
		t.Fatalf("SweepExpiredEvents: %v", err)
	}

	earliest, err := st.GetEarliestUsageMonth(ctx, "ent-dr")
	if err != nil || earliest != "2026-06" {
		t.Fatalf("GetEarliestUsageMonth = (%q, %v), want (\"2026-06\", nil)", earliest, err)
	}

	// Single UTC calendar month (July 2026) past event retention.
	julStart := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	augStart := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	julSum, err := st.GetUsageDailyRange(ctx, "ent-dr", julStart, augStart)
	if err != nil {
		t.Fatalf("GetUsageDailyRange jul: %v", err)
	}
	if julSum.TotalRequests != 1 || julSum.UnpricedRequests != 1 || len(julSum.ByKey) != 1 || julSum.ByKey[0].UnpricedRequests != 1 || len(julSum.ByActor) != 0 {
		t.Fatalf("julSum = %+v", julSum)
	}

	// Multi-month custom range (June 14 through August 20) includes actor and key rows.
	multiSum, err := st.GetUsageDailyRange(ctx, "ent-dr",
		time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 8, 21, 0, 0, 0, 0, time.UTC),
	)
	if err != nil {
		t.Fatalf("GetUsageDailyRange multi: %v", err)
	}
	if multiSum.TotalRequests != 3 || multiSum.USDMicros != 4000 || len(multiSum.ByKey) != 2 || len(multiSum.ByActor) != 1 {
		t.Fatalf("multiSum = %+v", multiSum)
	}

	// Open-ended until includes today's in-progress day.
	openSum, err := st.GetUsageDailyRange(ctx, "ent-dr", julStart, time.Time{})
	if err != nil {
		t.Fatalf("GetUsageDailyRange open: %v", err)
	}
	if openSum.TotalRequests != 3 || openSum.USDMicros != 3000 {
		t.Fatalf("openSum = %+v, want 3 requests / 3000 micros", openSum)
	}

	// Invalid bounds return ErrInvalidRule.
	for name, pair := range map[string][2]time.Time{
		"zero since":         {time.Time{}, augStart},
		"since equals until": {augStart, augStart},
		"since after until":  {augStart, julStart},
	} {
		if _, err := st.GetUsageDailyRange(ctx, "ent-dr", pair[0], pair[1]); !errors.Is(err, gatewaystore.ErrInvalidRule) {
			t.Errorf("%s: got err %v, want ErrInvalidRule", name, err)
		}
	}
}

func testUsageSeriesCallerFilters(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store

	today := gatewaystore.WindowStart(time.Now().UTC(), gatewaystore.PeriodDaily)
	d1 := today.AddDate(0, 0, -1).Add(10 * time.Hour)
	events := []gatewaystore.Event{
		{
			EnterpriseID: "ent-sc", EventID: "sc-k1", OccurredAt: d1,
			KeyID: "k-1", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 500, OutputTokens: 100, USDMicros: 3000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-sc", EventID: "sc-k2", OccurredAt: d1,
			KeyID: "k-2", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 200, OutputTokens: 50, USDMicros: 1000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-sc", EventID: "sc-a1", OccurredAt: d1,
			ActorID: "Alice@Example.com", AuthType: "otlp_claude_code",
			Model: "claude-sonnet", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 300, OutputTokens: 100, USDMicros: 2000, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-sc", EventID: "sc-a2", OccurredAt: d1,
			ActorID: "alice@example.com", AuthType: "otlp",
			Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 100, OutputTokens: 50, USDMicros: 500, PricingStatus: gatewaystore.PricingPriced,
		},
		{
			EnterpriseID: "ent-sc", EventID: "sc-other", OccurredAt: d1,
			ActorID: "bob@example.com", AuthType: "otlp",
			Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 900, OutputTokens: 100, USDMicros: 9000, PricingStatus: gatewaystore.PricingPriced,
		},
	}
	for _, ev := range events {
		ev.ExpiresAt = ev.OccurredAt.Add(30 * 24 * time.Hour)
		if _, err := st.RecordEvent(ctx, ev, false); err != nil {
			t.Fatalf("RecordEvent %s: %v", ev.EventID, err)
		}
	}

	sumUSD := func(s gatewaystore.UsageSeries) (int64, int64) {
		var reqs, usd int64
		for _, b := range s.Buckets {
			reqs += b.TotalRequests
			usd += b.USDMicros
		}
		return reqs, usd
	}

	// Keys only.
	keysOnly, err := st.GetUsageSeries(ctx, "ent-sc", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
		KeyIDs:      []string{"k-1", "k-2", "k-1"},
	})
	if err != nil {
		t.Fatalf("keysOnly: %v", err)
	}
	if reqs, usd := sumUSD(keysOnly); reqs != 2 || usd != 4000 {
		t.Fatalf("keysOnly = (%d, %d), want (2, 4000)", reqs, usd)
	}

	// Actors only (case-insensitive across auth_type).
	actorsOnly, err := st.GetUsageSeries(ctx, "ent-sc", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
		ActorIDs:    []string{"ALICE@EXAMPLE.COM", "alice@example.com"},
	})
	if err != nil {
		t.Fatalf("actorsOnly: %v", err)
	}
	if reqs, usd := sumUSD(actorsOnly); reqs != 2 || usd != 2500 {
		t.Fatalf("actorsOnly = (%d, %d), want (2, 2500)", reqs, usd)
	}

	// Combined disjoint union (no double-counting).
	combined, err := st.GetUsageSeries(ctx, "ent-sc", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
		KeyIDs:      []string{"k-1"},
		ActorIDs:    []string{"alice@example.com"},
	})
	if err != nil {
		t.Fatalf("combined: %v", err)
	}
	if reqs, usd := sumUSD(combined); reqs != 3 || usd != 5500 {
		t.Fatalf("combined = (%d, %d), want (3, 5500)", reqs, usd)
	}

	// Model + actor filter returns ErrInvalidRule.
	if _, err := st.GetUsageSeries(ctx, "ent-sc", gatewaystore.UsageSeriesQuery{
		Granularity: gatewaystore.GranularityDaily,
		Model:       "claude-sonnet",
		ActorID:     "alice@example.com",
	}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("model+actor err = %v, want ErrInvalidRule", err)
	}
}

func testBatchRecordEventsAndBudgetUsage(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	br, ok := st.(gatewaystore.BatchRecorder)
	if !ok {
		t.Fatalf("store %T does not implement gatewaystore.BatchRecorder", st)
	}
	ts := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	// Empty batch is a no-op.
	if ins, err := br.RecordEventsBatch(ctx, nil); err != nil || ins != nil {
		t.Fatalf("empty RecordEventsBatch = (%v, %v), want (nil, nil)", ins, err)
	}
	if err := br.RecordBudgetUsageBatch(ctx, nil); err != nil {
		t.Fatalf("empty RecordBudgetUsageBatch: %v", err)
	}

	// Validation error on any item rejects the whole batch before writing.
	if _, err := br.RecordEventsBatch(ctx, []gatewaystore.BatchEvent{
		{Event: gatewaystore.Event{EnterpriseID: "ent-batch-a", EventID: "bad-ok", OccurredAt: ts, Outcome: gatewaystore.OutcomeAllow}, IncrementBudgets: true},
		{Event: gatewaystore.Event{EnterpriseID: "", EventID: "bad-missing-ent", OccurredAt: ts, Outcome: gatewaystore.OutcomeAllow}, IncrementBudgets: true},
	}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("missing enterprise_id err = %v, want ErrInvalidRule", err)
	}
	if _, err := br.RecordEventsBatch(ctx, []gatewaystore.BatchEvent{
		{Event: gatewaystore.Event{EnterpriseID: "ent-batch-a", EventID: "", OccurredAt: ts, Outcome: gatewaystore.OutcomeAllow}, IncrementBudgets: true},
	}); !errors.Is(err, gatewaystore.ErrInvalidRule) {
		t.Fatalf("missing event_id err = %v, want ErrInvalidRule", err)
	}
	if page, err := st.ListEvents(ctx, "ent-batch-a", gatewaystore.EventFilter{}); err != nil || len(page.Events) != 0 {
		t.Fatalf("validation error wrote events: (%+v, %v)", page.Events, err)
	}

	// Seed one existing event to test cross-batch trace/span dedupe.
	if ins, err := st.RecordEvent(ctx, gatewaystore.Event{
		EnterpriseID:  "ent-batch-a",
		EventID:       "ev-existing",
		OccurredAt:    ts,
		TraceID:       "tr-existing",
		SpanID:        "sp-existing",
		KeyID:         "key-1",
		Model:         "gpt-4o-mini",
		Outcome:       gatewaystore.OutcomeAllow,
		InputTokens:   100,
		OutputTokens:  50,
		USDMicros:     100,
		PricingStatus: gatewaystore.PricingPriced,
	}, true); err != nil || !ins {
		t.Fatalf("seed event = (%v, %v), want (true, nil)", ins, err)
	}

	batch := []gatewaystore.BatchEvent{
		// 0: key-1 event (inserted, counted in budget + daily).
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-1", OccurredAt: ts.Add(time.Second),
			TraceID: "tr-1", SpanID: "sp-1", KeyID: "key-1", Model: "gpt-4o-mini",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 1000, OutputTokens: 200,
			CachedTokens: 100, CacheWriteTokens: 50, USDMicros: 500, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 1: intra-batch duplicate (trace_id, span_id) of index 0.
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-1-dup-trace", OccurredAt: ts.Add(2 * time.Second),
			TraceID: "tr-1", SpanID: "sp-1", KeyID: "key-1", Model: "gpt-4o-mini",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 9999, OutputTokens: 9999,
			USDMicros: 9999, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 2: intra-batch duplicate PK of index 0.
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-1", OccurredAt: ts.Add(time.Second),
			KeyID: "key-1", Model: "gpt-4o-mini",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 8888, OutputTokens: 8888,
			USDMicros: 8888, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 3: cross-batch duplicate (trace_id, span_id) of ev-existing.
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-existing-retry", OccurredAt: ts.Add(3 * time.Second),
			TraceID: "tr-existing", SpanID: "sp-existing", KeyID: "key-1", Model: "gpt-4o-mini",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 7777, OutputTokens: 7777,
			USDMicros: 7777, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 4: non-key actor event in ent-batch-a (counted in budget + daily + actor).
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-actor", OccurredAt: ts.Add(4 * time.Second),
			TraceID: "tr-actor", SpanID: "sp-actor", ActorID: "alice@example.com", AuthType: "otlp_claude_code",
			Model: "claude-sonnet-4-6", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 400, OutputTokens: 100, USDMicros: 300, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 5: enterprise B event in the same call (must stay isolated).
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-b", EventID: "ev-b-1", OccurredAt: ts.Add(5 * time.Second),
			TraceID: "tr-b", SpanID: "sp-b", KeyID: "key-b", Model: "gpt-4o-mini",
			Outcome: gatewaystore.OutcomeAllow, InputTokens: 300, OutputTokens: 100,
			USDMicros: 200, PricingStatus: gatewaystore.PricingPriced,
		}, IncrementBudgets: true},
		// 6: denied event with IncrementBudgets=false (stored + daily, NOT budget).
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-deny", OccurredAt: ts.Add(6 * time.Second),
			KeyID: "key-2", Model: "claude-opus-4", Outcome: gatewaystore.OutcomeDeny,
			Reason: "policy_denied", PricingStatus: gatewaystore.PricingNotApplicable,
		}, IncrementBudgets: false},
		// 7: admission-only allow event (stored, NOT daily, NOT actor, NOT budget).
		{Event: gatewaystore.Event{
			EnterpriseID: "ent-batch-a", EventID: "ev-admit", OccurredAt: ts.Add(7 * time.Second),
			ActorID: "bob@example.com", AuthType: "jwt", Outcome: gatewaystore.OutcomeAllow,
			Reason: gatewaystore.AdmissionReasonPrefix + "apr-1", PricingStatus: gatewaystore.PricingNotApplicable,
		}, IncrementBudgets: false},
	}

	gotIns, err := br.RecordEventsBatch(ctx, batch)
	if err != nil {
		t.Fatalf("RecordEventsBatch: %v", err)
	}
	wantIns := []bool{true, false, false, false, true, true, true, true}
	if !slices.Equal(gotIns, wantIns) {
		t.Fatalf("RecordEventsBatch inserted = %v, want %v", gotIns, wantIns)
	}

	// Verify ent-batch-a events: ev-existing, ev-1, ev-actor, ev-deny, ev-admit (5).
	pageA, err := st.ListEvents(ctx, "ent-batch-a", gatewaystore.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents ent-batch-a: %v", err)
	}
	if len(pageA.Events) != 5 {
		t.Fatalf("ent-batch-a events count = %d, want 5", len(pageA.Events))
	}
	pageB, err := st.ListEvents(ctx, "ent-batch-b", gatewaystore.EventFilter{})
	if err != nil {
		t.Fatalf("ListEvents ent-batch-b: %v", err)
	}
	if len(pageB.Events) != 1 || pageB.Events[0].EventID != "ev-b-1" {
		t.Fatalf("ent-batch-b events = %+v, want [ev-b-1]", pageB.Events)
	}

	// Verify RecordBudgetUsageBatch (key + actor-only) adds rollups without inserting events.
	if err := br.RecordBudgetUsageBatch(ctx, []gatewaystore.Event{
		{EnterpriseID: "ent-batch-a", OccurredAt: ts.Add(10 * time.Second), KeyID: "key-1", Model: "gpt-4o-mini", InputTokens: 200, OutputTokens: 50, USDMicros: 150},
		{EnterpriseID: "ent-batch-a", OccurredAt: ts.Add(11 * time.Second), ActorID: "alice@example.com", AuthType: "otlp_claude_code", Model: "claude-sonnet-4-6", InputTokens: 50, OutputTokens: 25, USDMicros: 50},
		{EnterpriseID: "ent-batch-b", OccurredAt: ts.Add(12 * time.Second), KeyID: "key-b", Model: "gpt-4o-mini", InputTokens: 100, OutputTokens: 50, USDMicros: 75},
	}); err != nil {
		t.Fatalf("RecordBudgetUsageBatch: %v", err)
	}

	// Event count for ent-batch-a must remain 5.
	pageAAfter, err := st.ListEvents(ctx, "ent-batch-a", gatewaystore.EventFilter{})
	if err != nil || len(pageAAfter.Events) != 5 {
		t.Fatalf("ent-batch-a events after budget batch = %d, err=%v; want 5", len(pageAAfter.Events), err)
	}

	// Verify ent-batch-a enterprise budget usage:
	// ev-existing (100+50, $100) + ev-1 (1000+200, cw=50, $500) + ev-actor (400+100, $300)
	// + budget batch key-1 (200+50, $150) + budget batch actor (50+25, $50)
	// = in=1750, out=425, total=2175, cached=100, cw=50, usd=1100, req=5.
	usagesA, err := st.ListBudgetUsage(ctx, "ent-batch-a", ts)
	if err != nil {
		t.Fatalf("ListBudgetUsage ent-batch-a: %v", err)
	}
	foundEntDaily := false
	foundKey1Daily := false
	for _, u := range usagesA {
		if u.ScopeKind == gatewaystore.ScopeEnterprise && u.Period == gatewaystore.PeriodDaily {
			foundEntDaily = true
			if u.InputTokens != 1750 || u.OutputTokens != 425 || u.TotalTokens != 2175 ||
				u.CachedTokens != 100 || u.CacheWriteTokens != 50 || u.USDMicros != 1100 || u.RequestCount != 5 {
				t.Fatalf("ent-batch-a enterprise daily budget = %+v, want in=1750 out=425 total=2175 cached=100 cw=50 usd=1100 req=5", u)
			}
		}
		if u.ScopeKind == gatewaystore.ScopeAPIKey && u.ScopeID == "key-1" && u.Period == gatewaystore.PeriodDaily {
			foundKey1Daily = true
			// ev-existing + ev-1 + budget batch key-1 = in=1300 out=300 total=1600 usd=750 req=3.
			if u.InputTokens != 1300 || u.OutputTokens != 300 || u.TotalTokens != 1600 || u.USDMicros != 750 || u.RequestCount != 3 {
				t.Fatalf("ent-batch-a key-1 daily budget = %+v, want in=1300 out=300 total=1600 usd=750 req=3", u)
			}
		}
	}
	if !foundEntDaily || !foundKey1Daily {
		t.Fatalf("missing expected budget rows: entDaily=%v key1Daily=%v (%+v)", foundEntDaily, foundKey1Daily, usagesA)
	}

	// Verify ent-batch-a all-time daily rollup includes ev-deny (6 reqs total) and excludes ev-admit.
	sumA, err := st.GetUsageAllTime(ctx, "ent-batch-a")
	if err != nil {
		t.Fatalf("GetUsageAllTime ent-batch-a: %v", err)
	}
	if sumA.TotalRequests != 6 || sumA.AllowedRequests != 5 || sumA.DeniedRequests != 1 ||
		sumA.InputTokens != 1750 || sumA.OutputTokens != 425 || sumA.USDMicros != 1100 {
		t.Fatalf("GetUsageAllTime ent-batch-a = %+v, want total=6 allow=5 deny=1 in=1750 out=425 usd=1100", sumA)
	}
	if len(sumA.ByActor) != 1 || sumA.ByActor[0].ActorID != "alice@example.com" ||
		sumA.ByActor[0].RequestCount != 2 || sumA.ByActor[0].USDMicros != 350 {
		t.Fatalf("GetUsageAllTime ent-batch-a ByActor = %+v, want alice (2 reqs, 350 usd)", sumA.ByActor)
	}
}
