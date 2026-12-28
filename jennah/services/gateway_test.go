package services

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type fakeGatewayStore struct {
	policies     map[string]map[string]gatewaystore.Policy
	budgets      map[string]map[string]gatewaystore.Budget
	events       []gatewaystore.Event
	tokens       []gatewaystore.GatewayToken
	prices       map[string]map[string]gatewaystore.Price
	priceChanges []gatewaystore.PriceChange
	usageAllTime map[string]gatewaystore.UsageSummary
}

func newFakeGatewayStore() *fakeGatewayStore {
	return &fakeGatewayStore{
		policies: map[string]map[string]gatewaystore.Policy{},
		budgets:  map[string]map[string]gatewaystore.Budget{},
		prices:   map[string]map[string]gatewaystore.Price{},
	}
}

func (f *fakeGatewayStore) ListPolicies(_ context.Context, entID string) ([]gatewaystore.Policy, error) {
	var out []gatewaystore.Policy
	for _, p := range f.policies[entID] {
		out = append(out, p)
	}
	return out, nil
}

func (f *fakeGatewayStore) UpsertPolicy(_ context.Context, p gatewaystore.Policy) (gatewaystore.Policy, error) {
	p, err := gatewaystore.NormalizePolicy(p)
	if err != nil {
		return gatewaystore.Policy{}, err
	}
	if f.policies[p.EnterpriseID] == nil {
		f.policies[p.EnterpriseID] = map[string]gatewaystore.Policy{}
	}
	now := time.Now().UTC()
	p.CreatedAt = now
	p.UpdatedAt = now
	f.policies[p.EnterpriseID][p.PolicyID] = p
	return p, nil
}

func (f *fakeGatewayStore) DeletePolicy(_ context.Context, entID, policyID string) (bool, error) {
	if f.policies[entID] == nil {
		return false, nil
	}
	if _, ok := f.policies[entID][policyID]; !ok {
		return false, nil
	}
	delete(f.policies[entID], policyID)
	return true, nil
}

func (f *fakeGatewayStore) ListBudgets(_ context.Context, entID string, now time.Time) ([]gatewaystore.BudgetWithUsage, error) {
	var out []gatewaystore.BudgetWithUsage
	for _, b := range f.budgets[entID] {
		out = append(out, gatewaystore.BudgetWithUsage{
			Budget: b,
			Usage: gatewaystore.BudgetUsage{
				EnterpriseID: entID,
				ScopeKind:    b.ScopeKind,
				ScopeID:      b.ScopeID,
				Period:       b.Period,
				WindowStart:  gatewaystore.WindowStart(now, b.Period),
			},
		})
	}
	return out, nil
}

func (f *fakeGatewayStore) ListBudgetDefs(_ context.Context, entID string) ([]gatewaystore.Budget, error) {
	var out []gatewaystore.Budget
	for _, b := range f.budgets[entID] {
		out = append(out, b)
	}
	return out, nil
}

func (f *fakeGatewayStore) ListBudgetUsage(_ context.Context, _ string, _ time.Time) ([]gatewaystore.BudgetUsage, error) {
	return nil, nil
}

func (f *fakeGatewayStore) UpsertBudget(_ context.Context, b gatewaystore.Budget) (gatewaystore.Budget, error) {
	if err := gatewaystore.ValidateBudget(b); err != nil {
		return gatewaystore.Budget{}, err
	}
	if f.budgets[b.EnterpriseID] == nil {
		f.budgets[b.EnterpriseID] = map[string]gatewaystore.Budget{}
	}
	for id, ex := range f.budgets[b.EnterpriseID] {
		if id != b.BudgetID && ex.ScopeKind == b.ScopeKind && ex.ScopeID == b.ScopeID && ex.Period == b.Period {
			return gatewaystore.Budget{}, gatewaystore.ErrBudgetConflict
		}
	}
	now := time.Now().UTC()
	b.CreatedAt = now
	b.UpdatedAt = now
	f.budgets[b.EnterpriseID][b.BudgetID] = b
	return b, nil
}

func (f *fakeGatewayStore) DeleteBudget(_ context.Context, entID, budgetID string) (bool, error) {
	if f.budgets[entID] == nil {
		return false, nil
	}
	if _, ok := f.budgets[entID][budgetID]; !ok {
		return false, nil
	}
	delete(f.budgets[entID], budgetID)
	return true, nil
}

func (f *fakeGatewayStore) ListPrices(_ context.Context, entID string) ([]gatewaystore.Price, error) {
	out := slices.Collect(maps.Values(f.prices[entID]))
	slices.SortFunc(out, func(a, b gatewaystore.Price) int { return strings.Compare(a.Pattern, b.Pattern) })
	return out, nil
}

func (f *fakeGatewayStore) SetPrice(_ context.Context, p gatewaystore.Price) (gatewaystore.Price, error) {
	p.Pattern = gatewaystore.NormalizePricePattern(p.Pattern)
	if err := gatewaystore.ValidatePrice(p); err != nil {
		return gatewaystore.Price{}, err
	}
	if f.prices[p.EnterpriseID] == nil {
		f.prices[p.EnterpriseID] = map[string]gatewaystore.Price{}
	}
	change := gatewaystore.PriceChange{EnterpriseID: p.EnterpriseID, Pattern: p.Pattern, After: &p.Terms, ChangedBy: p.UpdatedBy}
	if old, ok := f.prices[p.EnterpriseID][p.Pattern]; ok {
		change.Before = &old.Terms
	}
	f.priceChanges = slices.Insert(f.priceChanges, 0, change)
	f.prices[p.EnterpriseID][p.Pattern] = p
	return p, nil
}

func (f *fakeGatewayStore) DeletePrice(_ context.Context, entID, pattern, by string) (bool, error) {
	pattern = gatewaystore.NormalizePricePattern(pattern)
	old, ok := f.prices[entID][pattern]
	if ok {
		delete(f.prices[entID], pattern)
		f.priceChanges = slices.Insert(f.priceChanges, 0, gatewaystore.PriceChange{EnterpriseID: entID, Pattern: pattern, Before: &old.Terms, ChangedBy: by})
	}
	return ok, nil
}

func (f *fakeGatewayStore) ListPriceChanges(_ context.Context, entID string, _ int) ([]gatewaystore.PriceChange, error) {
	var out []gatewaystore.PriceChange
	for _, c := range f.priceChanges {
		if c.EnterpriseID == entID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (f *fakeGatewayStore) RecordEvent(_ context.Context, ev gatewaystore.Event, _ bool) (bool, error) {
	f.events = append(f.events, ev)
	return true, nil
}

func (f *fakeGatewayStore) RecordBudgetUsage(_ context.Context, _ gatewaystore.Event) error {
	return nil
}

func (f *fakeGatewayStore) ListEvents(_ context.Context, entID string, filter gatewaystore.EventFilter) (gatewaystore.EventPage, error) {
	var out []gatewaystore.Event
	for _, ev := range f.events {
		if ev.EnterpriseID == entID &&
			(filter.GatewayTokenID == "" || filter.GatewayTokenID == ev.GatewayTokenID) &&
			(filter.ActorID == "" || filter.ActorID == ev.ActorID) {
			out = append(out, ev)
		}
	}
	return gatewaystore.EventPage{Events: out}, nil
}

func (f *fakeGatewayStore) GetUsage(_ context.Context, entID string, since, until time.Time) (gatewaystore.UsageSummary, error) {
	sum := gatewaystore.UsageSummary{Since: since, Until: until}
	byKey := map[string]*gatewaystore.KeyUsage{}
	byActor := map[string]*gatewaystore.ActorUsage{}
	var byGateway gatewaystore.GatewayUsageAccumulator
	for _, ev := range f.events {
		if ev.EnterpriseID != entID {
			continue
		}
		sum.TotalRequests++
		sum.InputTokens += ev.InputTokens
		sum.OutputTokens += ev.OutputTokens
		sum.CachedTokens += ev.CachedTokens
		sum.TotalTokens += ev.InputTokens + ev.OutputTokens
		sum.USDMicros += ev.USDMicros
		byGateway.Add(
			ev.GatewayTokenID,
			ev.Outcome,
			ev.Model,
			ev.MCPTool,
			ev.KeyID,
			ev.ActorID,
			ev.AuthType,
			ev.InputTokens,
			ev.OutputTokens,
			ev.CachedTokens,
			ev.CacheWriteTokens,
			ev.USDMicros,
			ev.PricingStatus,
		)
		if ev.KeyID != "" {
			ku := byKey[ev.KeyID]
			if ku == nil {
				ku = &gatewaystore.KeyUsage{KeyID: ev.KeyID}
				byKey[ev.KeyID] = ku
			}
			ku.RequestCount++
			ku.InputTokens += ev.InputTokens
			ku.OutputTokens += ev.OutputTokens
			ku.CachedTokens += ev.CachedTokens
			ku.TotalTokens += ev.InputTokens + ev.OutputTokens
			ku.USDMicros += ev.USDMicros
			if ev.PricingStatus == gatewaystore.PricingUnpriced {
				ku.HasUnpriced = true
			}
		} else if ev.ActorID != "" {
			ak := ev.AuthType + "\x00" + ev.ActorID
			au := byActor[ak]
			if au == nil {
				au = &gatewaystore.ActorUsage{ActorID: ev.ActorID, AuthType: ev.AuthType}
				byActor[ak] = au
			}
			au.RequestCount++
			au.InputTokens += ev.InputTokens
			au.OutputTokens += ev.OutputTokens
			au.CachedTokens += ev.CachedTokens
			au.CacheWriteTokens += ev.CacheWriteTokens
			au.TotalTokens += ev.InputTokens + ev.OutputTokens
			au.USDMicros += ev.USDMicros
			if ev.PricingStatus == gatewaystore.PricingUnpriced {
				au.HasUnpriced = true
			}
		}
	}
	for _, ku := range byKey {
		sum.ByKey = append(sum.ByKey, *ku)
	}
	for _, au := range byActor {
		sum.ByActor = append(sum.ByActor, *au)
	}
	sum.ByGateway = byGateway.Sorted()
	return sum, nil
}

func (f *fakeGatewayStore) GetUsageAllTime(_ context.Context, entID string) (gatewaystore.UsageSummary, error) {
	if sum, ok := f.usageAllTime[entID]; ok {
		return sum, nil
	}
	return f.GetUsage(context.Background(), entID, time.Time{}, time.Now().UTC())
}

func (f *fakeGatewayStore) GetUsageSeries(_ context.Context, entID string, q gatewaystore.UsageSeriesQuery) (gatewaystore.UsageSeries, error) {
	nq, err := gatewaystore.NormalizeUsageSeriesQuery(q, time.Now().UTC())
	if err != nil {
		return gatewaystore.UsageSeries{}, err
	}
	period := gatewaystore.PeriodDaily
	if nq.Granularity == gatewaystore.GranularityMonthly {
		period = gatewaystore.PeriodMonthly
	}
	byBucket := map[time.Time]gatewaystore.UsageBucket{}
	for _, ev := range f.events {
		if ev.EnterpriseID != entID {
			continue
		}
		if nq.Model != "" && ev.Model != nq.Model {
			continue
		}
		if nq.KeyID != "" && ev.KeyID != nq.KeyID {
			continue
		}
		day := gatewaystore.WindowStart(ev.OccurredAt, gatewaystore.PeriodDaily)
		if day.Before(nq.Since) || !day.Before(nq.Until) {
			continue
		}
		key := gatewaystore.WindowStart(day, period)
		b := byBucket[key]
		b.TotalRequests++
		switch ev.Outcome {
		case gatewaystore.OutcomeAllow:
			b.AllowedRequests++
		case gatewaystore.OutcomeDeny:
			b.DeniedRequests++
		case gatewaystore.OutcomeError:
			b.ErrorRequests++
		}
		if ev.PricingStatus == gatewaystore.PricingUnpriced {
			b.UnpricedRequests++
		}
		b.InputTokens += ev.InputTokens
		b.OutputTokens += ev.OutputTokens
		b.CachedTokens += ev.CachedTokens
		b.TotalTokens += ev.InputTokens + ev.OutputTokens
		b.USDMicros += ev.USDMicros
		byBucket[key] = b
	}
	return gatewaystore.BuildUsageSeries(nq, byBucket), nil
}

func (f *fakeGatewayStore) ReconcileUsageDays(_ context.Context, opts gatewaystore.ReconcileUsageOptions) (gatewaystore.ReconcileUsageResult, error) {
	return gatewaystore.ReconcileUsageResult{
		SinceDay: opts.SinceDay,
		UntilDay: opts.UntilDay,
		DryRun:   opts.DryRun,
	}, nil
}

func (f *fakeGatewayStore) SweepExpiredEvents(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}

func (f *fakeGatewayStore) CreateToken(_ context.Context, tok gatewaystore.GatewayToken) (gatewaystore.GatewayToken, error) {
	if err := gatewaystore.ValidateToken(tok); err != nil {
		return gatewaystore.GatewayToken{}, err
	}
	tok.CreatedAt = time.Now().UTC()
	f.tokens = append(f.tokens, tok)
	return tok, nil
}

func (f *fakeGatewayStore) ListTokens(_ context.Context, entID string, includeRevoked bool) ([]gatewaystore.GatewayToken, error) {
	var out []gatewaystore.GatewayToken
	for _, tok := range f.tokens {
		if tok.EnterpriseID == entID && (includeRevoked || tok.RevokedAt.IsZero()) {
			out = append(out, tok)
		}
	}
	return out, nil
}

func (f *fakeGatewayStore) RevokeToken(_ context.Context, entID, tokenID string) (bool, error) {
	for i, tok := range f.tokens {
		if tok.EnterpriseID == entID && tok.TokenID == tokenID && tok.RevokedAt.IsZero() {
			f.tokens[i].RevokedAt = time.Now().UTC()
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeGatewayStore) GetTokenByHash(_ context.Context, hash string) (gatewaystore.GatewayToken, error) {
	for _, tok := range f.tokens {
		if tok.TokenHash == hash {
			return tok, nil
		}
	}
	return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
}

// TouchToken discards the write: it arrives on a background goroutine.
func (f *fakeGatewayStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}

func (f *fakeGatewayStore) SetTokenVersion(_ context.Context, entID, tokenID, version string) error {
	version = gatewaystore.NormalizeGatewayVersion(version)
	if version == "" {
		return nil
	}
	for i := range f.tokens {
		if f.tokens[i].EnterpriseID == entID && f.tokens[i].TokenID == tokenID {
			f.tokens[i].LastSeenVersion = version
		}
	}
	return nil
}

type stubStatusEventMeter struct {
	used   map[string]int64
	paused map[string]bool
	order  []string
}

func (m *stubStatusEventMeter) RecordCheck(context.Context, string, entitlements.Tier, time.Time) bool {
	return false
}

func (m *stubStatusEventMeter) AuditPaused(_ context.Context, entID string) bool {
	m.order = append(m.order, "paused")
	return m.paused[entID]
}

func (m *stubStatusEventMeter) MonthlyUsage(_ context.Context, entID string) (int64, bool) {
	m.order = append(m.order, "usage")
	u, ok := m.used[entID]
	return u, ok
}

func TestGetGatewayStatusRetentionAndEventLimits(t *testing.T) {
	reg := extension.NewRegistry()
	reg.SetGatewayRetentionResolver(func(_ context.Context, entID string) int {
		switch entID {
		case "ent-scale":
			return 90
		case "ent-team":
			return 365
		case "ent-enterprise":
			return 365
		default:
			return 30
		}
	})
	meter := &stubStatusEventMeter{
		used: map[string]int64{
			"ent-scale":      2_500_000,
			"ent-enterprise": 12_000_000,
		},
		paused: map[string]bool{
			"ent-scale":      true,
			"ent-enterprise": false,
		},
	}
	reg.SetGatewayEventMeter(meter)

	st := newFakeGatewayStore()
	cfg := app.Config{Gateway: &app.GatewayConfig{
		Enabled:            true,
		RequireAuth:        true,
		PublicOTLPHTTPURL:  "https://jennah.example.com",
		EventRetentionDays: 90,
	}}

	metered := NewGateway(context.Background(), &app.Data{
		Config:       cfg,
		GatewayStore: st,
		Extensions:   reg,
	})
	unmetered := NewGateway(context.Background(), &app.Data{
		Config:       cfg,
		GatewayStore: st,
		Extensions:   reg,
		Unmetered:    true,
	})

	ctxFor := func(entID string, tier entitlements.Tier) context.Context {
		ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-1", EnterpriseID: entID})
		state, _ := entitlements.NewState(tier, time.Time{})
		return entitlements.With(ctx, &state)
	}

	// Metered Scale enterprise: 90d retention, 2.5M limit, 2.5M used, paused.
	resp, err := metered.GetGatewayStatus(ctxFor("ent-scale", entitlements.TierScale), &gatewaypb.GetGatewayStatusRequest{})
	if err != nil {
		t.Fatalf("Scale GetGatewayStatus: %v", err)
	}
	if resp.GetEventRetentionDays() != 90 || resp.GetMonthlyGatewayEventsLimit() != 2_500_000 ||
		resp.GetMonthlyGatewayEventsUsed() != 2_500_000 || !resp.GetAuditStoragePaused() ||
		resp.GetOtlpHttpEndpoint() != "https://jennah.example.com" {
		t.Fatalf("Scale status = retention:%d limit:%d used:%d paused:%v otlp:%q",
			resp.GetEventRetentionDays(), resp.GetMonthlyGatewayEventsLimit(),
			resp.GetMonthlyGatewayEventsUsed(), resp.GetAuditStoragePaused(), resp.GetOtlpHttpEndpoint())
	}
	if len(meter.order) != 2 || meter.order[0] != "usage" || meter.order[1] != "paused" {
		t.Fatalf("meter call order = %v, want [usage paused]", meter.order)
	}

	// Metered Enterprise tier: 365d retention, Unlimited -> limit 0, usage still reported.
	resp, err = metered.GetGatewayStatus(ctxFor("ent-enterprise", entitlements.TierEnterprise), &gatewaypb.GetGatewayStatusRequest{})
	if err != nil {
		t.Fatalf("Enterprise GetGatewayStatus: %v", err)
	}
	if resp.GetEventRetentionDays() != 365 || resp.GetMonthlyGatewayEventsLimit() != 0 ||
		resp.GetMonthlyGatewayEventsUsed() != 12_000_000 || resp.GetAuditStoragePaused() {
		t.Fatalf("Enterprise status = retention:%d limit:%d used:%d paused:%v",
			resp.GetEventRetentionDays(), resp.GetMonthlyGatewayEventsLimit(),
			resp.GetMonthlyGatewayEventsUsed(), resp.GetAuditStoragePaused())
	}

	// Unmetered self-hosted server ignores commercial retention and event meter.
	resp, err = unmetered.GetGatewayStatus(ctxFor("ent-team", entitlements.TierTeam), &gatewaypb.GetGatewayStatusRequest{})
	if err != nil {
		t.Fatalf("Unmetered GetGatewayStatus: %v", err)
	}
	if resp.GetEventRetentionDays() != 90 || resp.GetMonthlyGatewayEventsLimit() != 0 ||
		resp.GetMonthlyGatewayEventsUsed() != 0 || resp.GetAuditStoragePaused() {
		t.Fatalf("Unmetered status = retention:%d limit:%d used:%d paused:%v",
			resp.GetEventRetentionDays(), resp.GetMonthlyGatewayEventsLimit(),
			resp.GetMonthlyGatewayEventsUsed(), resp.GetAuditStoragePaused())
	}
}

func TestGatewayServiceCRUDAndAPIKeyRefusal(t *testing.T) {
	st := newFakeGatewayStore()
	gwSrv, err := gateway.NewServer(gateway.Config{Store: st})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gwSrv.Close()

	svc := NewGateway(context.Background(), &app.Data{
		Config: app.Config{
			Gateway: &app.GatewayConfig{
				Enabled:              true,
				MaxRequestsPerMinute: 120,
				Policies: []app.GatewayPolicyConfig{
					{ID: "op-guard", Effect: "deny", Paths: []string{"/admin/*"}, OperatorEnforced: true},
				},
			},
		},
		GatewayStore:       st,
		GatewayServer:      gwSrv,
		GatewayOTLPEnabled: true,
	})

	adminCtx := authctx.With(context.Background(), &authctx.Identity{
		UserID:       "u-admin",
		EnterpriseID: "ent-1",
	})
	apiKeyCtx := authctx.With(context.Background(), &authctx.Identity{
		UserID:       "u-admin",
		EnterpriseID: "ent-1",
		ViaAPIKey:    true,
		APIKeyID:     "key-1",
	})

	// 1. GetGatewayStatus reports enabled, OTLP, and read-only operator guardrails.
	stResp, err := svc.GetGatewayStatus(adminCtx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil {
		t.Fatalf("GetGatewayStatus: %v", err)
	}
	if !stResp.GetEnabled() || !stResp.GetOtlpEnabled() || stResp.GetOperatorPolicyCount() != 1 || stResp.GetMaxRequestsPerMinute() != 120 {
		t.Fatalf("unexpected status: %+v", stResp)
	}

	// 2. API key callers are refused unconditionally on mutations.
	if _, err := svc.UpsertGatewayPolicy(apiKeyCtx, &gatewaypb.UpsertGatewayPolicyRequest{
		PolicyId: "p1", Effect: gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key UpsertGatewayPolicy err = %v, want PermissionDenied", err)
	}
	if _, err := svc.DeleteGatewayPolicy(apiKeyCtx, &gatewaypb.DeleteGatewayPolicyRequest{PolicyId: "p1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key DeleteGatewayPolicy err = %v, want PermissionDenied", err)
	}
	if _, err := svc.UpsertGatewayBudget(apiKeyCtx, &gatewaypb.UpsertGatewayBudgetRequest{
		BudgetId: "b1", ScopeKind: gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE,
		Period: gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY, MaxTokens: 1000,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key UpsertGatewayBudget err = %v, want PermissionDenied", err)
	}
	if _, err := svc.DeleteGatewayBudget(apiKeyCtx, &gatewaypb.DeleteGatewayBudgetRequest{BudgetId: "b1"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key DeleteGatewayBudget err = %v, want PermissionDenied", err)
	}

	// 3. Admin upserts, lists, and deletes a policy.
	upPol, err := svc.UpsertGatewayPolicy(adminCtx, &gatewaypb.UpsertGatewayPolicyRequest{
		PolicyId: "deny-opus",
		Priority: 10,
		Enabled:  true,
		Effect:   gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY,
		Models:   []string{"*opus*"},
	})
	if err != nil || upPol.GetPolicy().GetPolicyId() != "deny-opus" {
		t.Fatalf("UpsertGatewayPolicy: (%+v, %v)", upPol, err)
	}
	listPol, err := svc.ListGatewayPolicies(adminCtx, &gatewaypb.ListGatewayPoliciesRequest{})
	if err != nil || len(listPol.GetPolicies()) != 1 || len(listPol.GetOperatorPolicies()) != 1 {
		t.Fatalf("ListGatewayPolicies: (%+v, %v)", listPol, err)
	}
	delPol, err := svc.DeleteGatewayPolicy(adminCtx, &gatewaypb.DeleteGatewayPolicyRequest{PolicyId: "deny-opus"})
	if err != nil || !delPol.GetDeleted() {
		t.Fatalf("DeleteGatewayPolicy: (%+v, %v)", delPol, err)
	}

	// 4. Admin upserts budget; duplicate target+period maps to AlreadyExists.
	if _, err := svc.UpsertGatewayBudget(adminCtx, &gatewaypb.UpsertGatewayBudgetRequest{
		BudgetId:  "ent-daily",
		ScopeKind: gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE,
		Period:    gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY,
		MaxTokens: 100000,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertGatewayBudget: %v", err)
	}
	if _, err := svc.UpsertGatewayBudget(adminCtx, &gatewaypb.UpsertGatewayBudgetRequest{
		BudgetId:  "ent-daily-2",
		ScopeKind: gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE,
		Period:    gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY,
		MaxTokens: 50000,
		Enabled:   true,
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate budget err = %v, want AlreadyExists", err)
	}

	// 5. Events and usage reads return enterprise-scoped data.
	st.events = append(st.events, gatewaystore.Event{
		EnterpriseID:   "ent-1",
		EventID:        "e1",
		OccurredAt:     time.Now().UTC(),
		KeyID:          "key-1",
		Model:          "gpt-4o-mini",
		MCPTool:        "list_agents",
		GatewayTokenID: "tok-aws",
		Outcome:        gatewaystore.OutcomeAllow,
		InputTokens:    1000,
		OutputTokens:   500,
		CachedTokens:   200,
		USDMicros:      450,
		PricingStatus:  gatewaystore.PricingUnpriced,
	})
	evs, err := svc.ListGatewayEvents(adminCtx, &gatewaypb.ListGatewayEventsRequest{})
	if err != nil || len(evs.GetEvents()) != 1 {
		t.Fatalf("ListGatewayEvents: (%+v, %v)", evs, err)
	}
	usage, err := svc.GetGatewayUsage(adminCtx, &gatewaypb.GetGatewayUsageRequest{})
	if err != nil || usage.GetTotalTokens() != 1500 || usage.GetUsdMicros() != 450 {
		t.Fatalf("GetGatewayUsage: (%+v, %v)", usage, err)
	}
	if len(usage.GetByKey()) != 1 {
		t.Fatalf("GetGatewayUsage byKey = %+v", usage.GetByKey())
	}
	ku := usage.GetByKey()[0]
	if ku.GetKeyId() != "key-1" || ku.GetInputTokens() != 1000 || ku.GetOutputTokens() != 500 || ku.GetCachedTokens() != 200 || ku.GetTotalTokens() != 1500 || !ku.GetHasUnpriced() {
		t.Fatalf("GetGatewayUsage byKey[0] = %+v", ku)
	}
	if len(usage.GetByGateway()) != 1 {
		t.Fatalf("GetGatewayUsage byGateway = %+v", usage.GetByGateway())
	}
	gu := usage.GetByGateway()[0]
	if gu.GetGatewayTokenId() != "tok-aws" || gu.GetRequestCount() != 1 || gu.GetAllowedRequests() != 1 || gu.GetTotalTokens() != 1500 || gu.GetUsdMicros() != 450 || !gu.GetHasUnpriced() {
		t.Fatalf("GetGatewayUsage byGateway[0] = %+v", gu)
	}
	if len(gu.GetModels()) != 1 || gu.GetModels()[0] != "gpt-4o-mini" || len(gu.GetMcpTools()) != 1 || gu.GetMcpTools()[0] != "list_agents" || len(gu.GetKeyIds()) != 1 || gu.GetKeyIds()[0] != "key-1" {
		t.Fatalf("GetGatewayUsage byGateway[0] topology lists = %+v", gu)
	}

	// Passive OTLP actor event populates by_actor and by_gateway[].actors without touching by_key.
	_, _ = st.RecordEvent(context.Background(), gatewaystore.Event{
		EnterpriseID:   "ent-1",
		EventID:        "ev-actor",
		OccurredAt:     time.Now().UTC(),
		ActorID:        "alice@example.com",
		AuthType:       "otlp_claude_code",
		GatewayTokenID: "tok-otlp",
		Model:          "claude-sonnet",
		Outcome:        gatewaystore.OutcomeAllow,
		InputTokens:    300,
		OutputTokens:   100,
		USDMicros:      200,
		PricingStatus:  gatewaystore.PricingPriced,
	}, false)
	usageWithActor, err := svc.GetGatewayUsage(adminCtx, &gatewaypb.GetGatewayUsageRequest{BypassCache: true})
	if err != nil {
		t.Fatalf("GetGatewayUsage with actor: %v", err)
	}
	if len(usageWithActor.GetByActor()) != 1 ||
		usageWithActor.GetByActor()[0].GetActorId() != "alice@example.com" ||
		usageWithActor.GetByActor()[0].GetAuthType() != "otlp_claude_code" ||
		usageWithActor.GetByActor()[0].GetUsdMicros() != 200 {
		t.Fatalf("GetGatewayUsage byActor = %+v", usageWithActor.GetByActor())
	}
	foundOtlpActor := false
	for _, g := range usageWithActor.GetByGateway() {
		if g.GetGatewayTokenId() == "tok-otlp" && len(g.GetKeyIds()) == 0 &&
			len(g.GetActors()) == 1 && g.GetActors()[0].GetActorId() == "alice@example.com" &&
			g.GetActors()[0].GetAuthType() == "otlp_claude_code" {
			foundOtlpActor = true
		}
	}
	if !foundOtlpActor {
		t.Fatalf("missing tok-otlp actor ref in byGateway: %+v", usageWithActor.GetByGateway())
	}
}

func TestGatewayServiceTokens(t *testing.T) {
	st := newFakeGatewayStore()
	auth := gateway.NewGatewayAuthenticator(gateway.GatewayAuthConfig{RequireAuth: true, Tokens: st})
	svc := NewGateway(context.Background(), &app.Data{
		Config: app.Config{Gateway: &app.GatewayConfig{
			Enabled: true, RequireAuth: true, PublicControlPlaneURL: "https://jennah-gw.example.com/",
		}},
		GatewayStore: st,
		GatewayAuth:  auth,
	})
	as := func(ent string, viaKey bool) context.Context {
		return authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: ent, ViaAPIKey: viaKey})
	}
	admin, other, apiKey := as("ent-1", false), as("ent-2", false), as("ent-1", true)
	present := func(raw string) (gateway.GatewayAuthResult, error) {
		return auth.Authenticate(metadata.NewIncomingContext(context.Background(), metadata.Pairs(gateway.HeaderGatewaySecret, raw)))
	}

	stat, err := svc.GetGatewayStatus(admin, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || stat.GetControlPlaneEndpoint() != "https://jennah-gw.example.com" {
		t.Fatalf("control_plane_endpoint = %q (%v)", stat.GetControlPlaneEndpoint(), err)
	}

	// Created once, stored hashed, and usable at once.
	created, err := svc.CreateGatewayToken(admin, &gatewaypb.CreateGatewayTokenRequest{Name: " aws-prod "})
	if err != nil {
		t.Fatalf("CreateGatewayToken: %v", err)
	}
	raw, tok := created.GetRawToken(), created.GetToken()
	if !strings.HasPrefix(raw, token.GatewayTokenPrefix) || tok.GetName() != "aws-prod" || tok.GetCreatedBy() != "u-admin" ||
		tok.GetTokenId() == "" || !strings.HasSuffix(raw, tok.GetLast4()) || tok.GetCreatedAt() == nil {
		t.Fatalf("unexpected token: %+v", tok)
	}
	if st.tokens[0].TokenHash != token.HashGatewayToken(raw) || strings.Contains(fmt.Sprintf("%+v", st.tokens[0]), raw) {
		t.Fatal("the store must hold only the hash")
	}
	if got, err := present(raw); err != nil || got != (gateway.GatewayAuthResult{EnterpriseID: "ent-1", TokenID: tok.GetTokenId(), Kind: gatewaystore.TokenKindGateway}) {
		t.Fatalf("Authenticate = (%+v, %v)", got, err)
	}
	for _, name := range []string{"", "  ", strings.Repeat("n", 129)} {
		if _, err := svc.CreateGatewayToken(admin, &gatewaypb.CreateGatewayTokenRequest{Name: name}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("name %q err = %v, want InvalidArgument", name, err)
		}
	}

	// API keys may list tokens, but not create or revoke them.
	if _, err := svc.CreateGatewayToken(apiKey, &gatewaypb.CreateGatewayTokenRequest{Name: "x"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key create err = %v, want PermissionDenied", err)
	}
	if _, err := svc.RevokeGatewayToken(apiKey, &gatewaypb.RevokeGatewayTokenRequest{TokenId: tok.GetTokenId()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("API key revoke err = %v, want PermissionDenied", err)
	}
	list := func(ctx context.Context, all bool) []*gatewaypb.GatewayToken {
		t.Helper()
		resp, err := svc.ListGatewayTokens(ctx, &gatewaypb.ListGatewayTokensRequest{IncludeRevoked: all})
		if err != nil {
			t.Fatalf("ListGatewayTokens: %v", err)
		}
		if s := resp.String(); strings.Contains(s, raw) || strings.Contains(s, token.HashGatewayToken(raw)) {
			t.Fatalf("the list exposes the token: %s", s)
		}
		return resp.GetTokens()
	}
	if len(list(apiKey, false)) != 1 || len(list(other, true)) != 0 {
		t.Fatal("tokens must be listed for their own enterprise only")
	}
	if err := st.SetTokenVersion(context.Background(), "ent-1", tok.GetTokenId(), "1.8.1"); err != nil {
		t.Fatalf("SetTokenVersion: %v", err)
	}
	if got := list(apiKey, false); len(got) != 1 || got[0].GetLastSeenVersion() != "1.8.1" {
		t.Fatalf("ListGatewayTokens LastSeenVersion = %v, want 1.8.1", got)
	}

	// Another enterprise cannot revoke it.
	if _, err := svc.RevokeGatewayToken(admin, &gatewaypb.RevokeGatewayTokenRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty token_id err = %v, want InvalidArgument", err)
	}
	if resp, err := svc.RevokeGatewayToken(other, &gatewaypb.RevokeGatewayTokenRequest{TokenId: tok.GetTokenId()}); err != nil || resp.GetRevoked() {
		t.Fatalf("cross-enterprise revoke = (%v, %v), want revoked=false", resp, err)
	}
	if _, err := present(raw); err != nil {
		t.Fatalf("token stopped working after another enterprise's revoke: %v", err)
	}

	// A revoked token is refused on the next call, although it was cached.
	if resp, err := svc.RevokeGatewayToken(admin, &gatewaypb.RevokeGatewayTokenRequest{TokenId: tok.GetTokenId()}); err != nil || !resp.GetRevoked() {
		t.Fatalf("RevokeGatewayToken = (%v, %v)", resp, err)
	}
	if _, err := present(raw); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked token err = %v, want Unauthenticated", err)
	}
	if resp, err := svc.RevokeGatewayToken(admin, &gatewaypb.RevokeGatewayTokenRequest{TokenId: tok.GetTokenId()}); err != nil || resp.GetRevoked() {
		t.Fatalf("second revoke = (%v, %v), want revoked=false", resp, err)
	}
	if all := list(admin, true); len(list(admin, false)) != 0 || len(all) != 1 || all[0].GetRevokedAt() == nil {
		t.Fatalf("revoked token listing = %v", all)
	}

	// Events carry the token ID and filter by it.
	st.events = []gatewaystore.Event{
		{EnterpriseID: "ent-1", EventID: "e1", GatewayTokenID: "tok-aws"},
		{EnterpriseID: "ent-1", EventID: "e2", GatewayTokenID: "tok-gcp"},
	}
	evs, err := svc.ListGatewayEvents(admin, &gatewaypb.ListGatewayEventsRequest{GatewayTokenId: "tok-aws"})
	if err != nil || len(evs.GetEvents()) != 1 || evs.GetEvents()[0].GetGatewayTokenId() != "tok-aws" {
		t.Fatalf("filtered events = (%v, %v)", evs, err)
	}

	// Events filter by trimmed actor_id and keep separate page-1 read cache entries.
	st.events = []gatewaystore.Event{
		{EnterpriseID: "ent-1", EventID: "a1", ActorID: "alice@example.com", AuthType: "otlp_claude_code"},
		{EnterpriseID: "ent-1", EventID: "b1", ActorID: "bob@example.com", AuthType: "otlp_claude_code"},
	}
	allEvs, err := svc.ListGatewayEvents(admin, &gatewaypb.ListGatewayEventsRequest{})
	if err != nil || len(allEvs.GetEvents()) != 2 {
		t.Fatalf("unfiltered events = (%v, %v), want 2", allEvs, err)
	}
	aliceEvs, err := svc.ListGatewayEvents(admin, &gatewaypb.ListGatewayEventsRequest{ActorId: "  alice@example.com  "})
	if err != nil || len(aliceEvs.GetEvents()) != 1 || aliceEvs.GetEvents()[0].GetEventId() != "a1" {
		t.Fatalf("alice events = (%v, %v), want [a1]", aliceEvs, err)
	}
	bobEvs, err := svc.ListGatewayEvents(admin, &gatewaypb.ListGatewayEventsRequest{ActorId: "bob@example.com"})
	if err != nil || len(bobEvs.GetEvents()) != 1 || bobEvs.GetEvents()[0].GetEventId() != "b1" {
		t.Fatalf("bob events = (%v, %v), want [b1]", bobEvs, err)
	}
	aliceCached, err := svc.ListGatewayEvents(admin, &gatewaypb.ListGatewayEventsRequest{ActorId: "alice@example.com"})
	if err != nil || !aliceCached.GetFromCache() || len(aliceCached.GetEvents()) != 1 || aliceCached.GetEvents()[0].GetEventId() != "a1" {
		t.Fatalf("alice cached events = (%v, %v), want cached [a1]", aliceCached, err)
	}

	// With the gateway disabled there is no authenticator to notify.
	off := NewGateway(context.Background(), &app.Data{GatewayStore: st})
	if _, err := off.RevokeGatewayToken(admin, &gatewaypb.RevokeGatewayTokenRequest{TokenId: "none"}); err != nil {
		t.Fatalf("revoke with the gateway disabled: %v", err)
	}
}

func TestInvalidGatewaySettingsSayOnlyWhatToFix(t *testing.T) {
	err := mapGatewayStoreErr(fmt.Errorf("%w: name is required", gatewaystore.ErrInvalidRule))
	if s := status.Convert(err); s.Code() != codes.InvalidArgument || s.Message() != "name is required" {
		t.Errorf("got %v %q", s.Code(), s.Message())
	}
}

// Gateway tokens are limited per plan (gateway-in-trial, design D4).
func TestGatewayTokenLimit(t *testing.T) {
	st := newFakeGatewayStore()
	svc := NewGateway(context.Background(), &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore: st,
	})
	on := func(tier entitlements.Tier) context.Context {
		ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"})
		state, _ := entitlements.NewState(tier, time.Time{})
		return entitlements.With(ctx, &state)
	}
	create := func(ctx context.Context) (*gatewaypb.CreateGatewayTokenResponse, error) {
		return svc.CreateGatewayToken(ctx, &gatewaypb.CreateGatewayTokenRequest{Name: "gw"})
	}

	// Pro allows 2.
	pro := on(entitlements.TierPro)
	first, err := create(pro)
	if err != nil {
		t.Fatalf("first token: %v", err)
	}
	if _, err := create(pro); err != nil {
		t.Fatalf("second token: %v", err)
	}
	_, err = create(pro)
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(status.Convert(err).Message(), "The Pro plan allows 2 active gateway tokens") {
		t.Fatalf("third token err = %v, want the Pro limit of 2 named", err)
	}
	if n := len(st.tokens); n != 2 {
		t.Fatalf("tokens stored = %d, want 2 (nothing created on refusal)", n)
	}

	// Revoking one frees its place.
	if _, err := svc.RevokeGatewayToken(pro, &gatewaypb.RevokeGatewayTokenRequest{TokenId: first.GetToken().GetTokenId()}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := create(pro); err != nil {
		t.Fatalf("token after a revoke: %v", err)
	}

	// Scale allows 6; moving back to Pro with more keeps them all and refuses new ones.
	scale := on(entitlements.TierScale)
	for range 3 {
		if _, err := create(scale); err != nil {
			t.Fatalf("Scale token: %v", err)
		}
	}
	if _, err := create(pro); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("token on Pro with 5 active err = %v, want ResourceExhausted", err)
	}
	active, _ := st.ListTokens(context.Background(), "ent-1", false)
	if len(active) != 5 {
		t.Fatalf("active tokens after the downgrade = %d, want 5 (none revoked)", len(active))
	}
	if got, err := svc.GetGatewayStatus(pro, &gatewaypb.GetGatewayStatusRequest{}); err != nil ||
		got.GetMaxGatewayTokens() != 2 || got.GetActiveGatewayTokens() != 5 {
		t.Fatalf("status = (%d of %d, %v), want 5 of 2", got.GetActiveGatewayTokens(), got.GetMaxGatewayTokens(), err)
	}
}

// A self-hosted server has no plans, so no limit on gateway tokens.
func TestGatewayTokenLimitUnmetered(t *testing.T) {
	st := newFakeGatewayStore()
	svc := NewGateway(context.Background(), &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore: st,
		Unmetered:    true,
	})
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"})
	state, _ := entitlements.NewState(entitlements.TierEnterprise, time.Time{})
	ctx = entitlements.With(ctx, &state)
	for i := range 101 {
		if _, err := svc.CreateGatewayToken(ctx, &gatewaypb.CreateGatewayTokenRequest{Name: "gw"}); err != nil {
			t.Fatalf("token %d on a self-hosted server: %v", i+1, err)
		}
	}
	if got, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{}); err != nil ||
		got.GetMaxGatewayTokens() != 0 || got.GetActiveGatewayTokens() != 101 ||
		got.GetMaxOtlpTokens() != 0 || got.GetActiveOtlpTokens() != 0 {
		t.Fatalf("status = (gw=%d of %d, otlp=%d of %d, %v), want 101/0 and no limits",
			got.GetActiveGatewayTokens(), got.GetMaxGatewayTokens(), got.GetActiveOtlpTokens(), got.GetMaxOtlpTokens(), err)
	}
}

func TestOTLPTokenLimitIsSeparateFromGatewayTokens(t *testing.T) {
	st := newFakeGatewayStore()
	svc := NewGateway(context.Background(), &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore: st,
	})
	on := func(tier entitlements.Tier) context.Context {
		ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"})
		state, _ := entitlements.NewState(tier, time.Time{})
		return entitlements.With(ctx, &state)
	}
	pro := on(entitlements.TierPro)

	// Fill all 5 Pro OTLP sink token slots.
	var firstOTLP *gatewaypb.GatewayToken
	for i := range 5 {
		resp, err := svc.CreateGatewayToken(pro, &gatewaypb.CreateGatewayTokenRequest{
			Name: "otlp",
			Kind: gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP,
		})
		if err != nil {
			t.Fatalf("otlp token %d: %v", i+1, err)
		}
		if resp.GetToken().GetKind() != gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP {
			t.Fatalf("otlp token kind = %v, want OTLP", resp.GetToken().GetKind())
		}
		if i == 0 {
			firstOTLP = resp.GetToken()
		}
	}
	if _, err := svc.CreateGatewayToken(pro, &gatewaypb.CreateGatewayTokenRequest{
		Name: "otlp-6",
		Kind: gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP,
	}); status.Code(err) != codes.ResourceExhausted || !strings.Contains(status.Convert(err).Message(), "The Pro plan allows 5 active OTLP sink tokens") {
		t.Fatalf("6th OTLP token err = %v, want Pro limit of 5 named", err)
	}

	// Active OTLP sink tokens must not consume inline gateway slots.
	for i := range 2 {
		resp, err := svc.CreateGatewayToken(pro, &gatewaypb.CreateGatewayTokenRequest{Name: "gw"})
		if err != nil {
			t.Fatalf("gateway token %d with 5 OTLP active: %v", i+1, err)
		}
		if resp.GetToken().GetKind() != gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY {
			t.Fatalf("default token kind = %v, want GATEWAY", resp.GetToken().GetKind())
		}
	}
	if got, err := svc.GetGatewayStatus(pro, &gatewaypb.GetGatewayStatusRequest{}); err != nil ||
		got.GetMaxGatewayTokens() != 2 || got.GetActiveGatewayTokens() != 2 ||
		got.GetMaxOtlpTokens() != 5 || got.GetActiveOtlpTokens() != 5 {
		t.Fatalf("status = (gw=%d/%d, otlp=%d/%d, err=%v), want 2/2 and 5/5",
			got.GetActiveGatewayTokens(), got.GetMaxGatewayTokens(), got.GetActiveOtlpTokens(), got.GetMaxOtlpTokens(), err)
	}

	// Revoking one OTLP token frees its place.
	if _, err := svc.RevokeGatewayToken(pro, &gatewaypb.RevokeGatewayTokenRequest{TokenId: firstOTLP.GetTokenId()}); err != nil {
		t.Fatalf("revoke otlp: %v", err)
	}
	if _, err := svc.CreateGatewayToken(pro, &gatewaypb.CreateGatewayTokenRequest{
		Name: "otlp-replacement",
		Kind: gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP,
	}); err != nil {
		t.Fatalf("replacement OTLP token after revoke: %v", err)
	}
}

func TestGatewayMutationsPublishInvalidations(t *testing.T) {
	st := newFakeGatewayStore()
	var calls []string
	gwSrv, err := gateway.NewServer(gateway.Config{Store: st})
	if err != nil {
		t.Fatal(err)
	}
	defer gwSrv.Close()
	gwAuth := gateway.NewGatewayAuthenticator(gateway.GatewayAuthConfig{Tokens: st})
	svc := NewGateway(context.Background(), &app.Data{
		Config:        app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore:  st,
		GatewayServer: gwSrv,
		GatewayAuth:   gwAuth,
		GatewayInvalidatePublisher: func(kind, entID, tokID string) {
			calls = append(calls, kind+":"+entID+":"+tokID)
		},
	})

	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-admin", EnterpriseID: "ent-1"})
	state, _ := entitlements.NewState(entitlements.TierPro, time.Time{})
	ctx = entitlements.With(ctx, &state)

	if _, err := svc.UpsertGatewayPolicy(ctx, &gatewaypb.UpsertGatewayPolicyRequest{
		PolicyId: "p1",
		Priority: 1,
		Enabled:  true,
		Effect:   gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
	}); err != nil {
		t.Fatalf("UpsertGatewayPolicy: %v", err)
	}
	if _, err := svc.DeleteGatewayPolicy(ctx, &gatewaypb.DeleteGatewayPolicyRequest{PolicyId: "p1"}); err != nil {
		t.Fatalf("DeleteGatewayPolicy: %v", err)
	}
	if _, err := svc.UpsertGatewayBudget(ctx, &gatewaypb.UpsertGatewayBudgetRequest{
		BudgetId:  "b1",
		ScopeKind: gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE,
		Period:    gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY,
		MaxTokens: 1000,
		Enabled:   true,
	}); err != nil {
		t.Fatalf("UpsertGatewayBudget: %v", err)
	}
	if _, err := svc.DeleteGatewayBudget(ctx, &gatewaypb.DeleteGatewayBudgetRequest{BudgetId: "b1"}); err != nil {
		t.Fatalf("DeleteGatewayBudget: %v", err)
	}
	tok, err := svc.CreateGatewayToken(ctx, &gatewaypb.CreateGatewayTokenRequest{Name: "gw-1"})
	if err != nil {
		t.Fatalf("CreateGatewayToken: %v", err)
	}
	if _, err := svc.RevokeGatewayToken(ctx, &gatewaypb.RevokeGatewayTokenRequest{TokenId: tok.GetToken().GetTokenId()}); err != nil {
		t.Fatalf("RevokeGatewayToken: %v", err)
	}
	if _, err := svc.SetGatewayPrice(ctx, &gatewaypb.SetGatewayPriceRequest{
		Pattern: "my-model",
		Terms: &gatewaypb.GatewayPriceTerms{Rates: &gatewaypb.GatewayPriceRates{
			InputMicrosPerMillion:  new(int64(100)),
			OutputMicrosPerMillion: new(int64(200)),
		}},
	}); err != nil {
		t.Fatalf("SetGatewayPrice: %v", err)
	}
	if _, err := svc.DeleteGatewayPrice(ctx, &gatewaypb.DeleteGatewayPriceRequest{Pattern: "my-model"}); err != nil {
		t.Fatalf("DeleteGatewayPrice: %v", err)
	}

	want := []string{
		"config:ent-1:",
		"config:ent-1:",
		"config:ent-1:",
		"config:ent-1:",
		"token:ent-1:" + tok.GetToken().GetTokenId(),
		"prices:ent-1:",
		"prices:ent-1:",
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("published invalidations = %v, want %v", calls, want)
	}
}

func TestGatewayGetUsageAllTime(t *testing.T) {
	st := newFakeGatewayStore()
	until := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	st.usageAllTime = map[string]gatewaystore.UsageSummary{
		"ent-1": {
			Since:            time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Until:            until,
			TotalRequests:    42,
			AllowedRequests:  38,
			DeniedRequests:   3,
			ErrorRequests:    1,
			UnpricedRequests: 2,
			InputTokens:      10000,
			OutputTokens:     5000,
			CachedTokens:     1200,
			TotalTokens:      15000,
			USDMicros:        250000,
			ByModel:          []gatewaystore.ModelUsage{{Model: "claude-sonnet", RequestCount: 42, USDMicros: 250000, HasUnpriced: true}},
			ByKey:            []gatewaystore.KeyUsage{{KeyID: "k-1", RequestCount: 42, InputTokens: 10000, OutputTokens: 5000, CachedTokens: 1200, TotalTokens: 15000, USDMicros: 250000, HasUnpriced: true}},
			ByActor:          []gatewaystore.ActorUsage{{ActorID: "alice@example.com", AuthType: "otlp_claude_code", RequestCount: 5, InputTokens: 1000, OutputTokens: 500, TotalTokens: 1500, USDMicros: 40000, HasUnpriced: false}},
		},
		"ent-empty": {
			Until: until,
		},
	}
	svc := NewGateway(context.Background(), &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore: st,
	})
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-1", EnterpriseID: "ent-1"})

	// all_time=true delegates to GetUsageAllTime with full parity.
	resp, err := svc.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{AllTime: true})
	if err != nil {
		t.Fatalf("GetGatewayUsage all_time: %v", err)
	}
	if resp.GetTotalRequests() != 42 || resp.GetAllowedRequests() != 38 || resp.GetDeniedRequests() != 3 ||
		resp.GetErrorRequests() != 1 || resp.GetUnpricedRequests() != 2 || resp.GetUsdMicros() != 250000 {
		t.Fatalf("unexpected totals: %+v", resp)
	}
	if len(resp.GetByModel()) != 1 || !resp.GetByModel()[0].GetHasUnpriced() ||
		len(resp.GetByKey()) != 1 || !resp.GetByKey()[0].GetHasUnpriced() ||
		len(resp.GetByActor()) != 1 || resp.GetByActor()[0].GetActorId() != "alice@example.com" ||
		resp.GetByActor()[0].GetAuthType() != "otlp_claude_code" {
		t.Fatalf("unexpected breakdowns: model=%+v key=%+v actor=%+v", resp.GetByModel(), resp.GetByKey(), resp.GetByActor())
	}
	if resp.GetSince() == nil || resp.GetSince().AsTime().Year() != 2026 {
		t.Fatalf("unexpected since: %v", resp.GetSince())
	}

	// Empty all-time omits Since rather than returning year 0001.
	emptyCtx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-2", EnterpriseID: "ent-empty"})
	emptyResp, err := svc.GetGatewayUsage(emptyCtx, &gatewaypb.GetGatewayUsageRequest{AllTime: true})
	if err != nil {
		t.Fatalf("GetGatewayUsage empty all_time: %v", err)
	}
	if emptyResp.GetSince() != nil {
		t.Fatalf("expected nil Since for empty all_time, got %v", emptyResp.GetSince())
	}

	// Combining all_time=true with since or until returns InvalidArgument.
	ts := timestamppb.New(until.Add(-24 * time.Hour))
	if _, err := svc.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{AllTime: true, Since: ts}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("all_time+since code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := svc.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{AllTime: true, Until: ts}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("all_time+until code = %v, want InvalidArgument", status.Code(err))
	}

	// Omitted all_time continues using GetUsage over events.
	st.events = append(st.events, gatewaystore.Event{
		EnterpriseID: "ent-1", EventID: "e1", OccurredAt: until.Add(-time.Hour),
		KeyID: "k-1", InputTokens: 100, OutputTokens: 50, USDMicros: 500,
	})
	rolling, err := svc.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{})
	if err != nil {
		t.Fatalf("GetGatewayUsage rolling: %v", err)
	}
	if rolling.GetTotalRequests() != 1 || rolling.GetUsdMicros() != 500 {
		t.Fatalf("rolling = %+v, want 1 req / 500 usd", rolling)
	}
}

func TestGatewayUsageSeries(t *testing.T) {
	st := newFakeGatewayStore()
	now := time.Now().UTC()
	today := gatewaystore.WindowStart(now, gatewaystore.PeriodDaily)
	st.events = []gatewaystore.Event{
		{
			EnterpriseID: "ent-1", EventID: "e1", OccurredAt: today.Add(2 * time.Hour),
			KeyID: "k-1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 100, OutputTokens: 50, USDMicros: 500,
		},
		{
			EnterpriseID: "ent-1", EventID: "e2", OccurredAt: today.AddDate(0, 0, -1).Add(3 * time.Hour),
			KeyID: "k-2", Model: "claude-sonnet", Outcome: gatewaystore.OutcomeDeny,
		},
	}
	svc := NewGateway(context.Background(), &app.Data{
		Config:       app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore: st,
	})
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-1", EnterpriseID: "ent-1"})

	daily, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{})
	if err != nil {
		t.Fatalf("GetGatewayUsageSeries daily default: %v", err)
	}
	if daily.GetGranularity() != gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY || len(daily.GetBuckets()) != gatewaystore.DefaultUsageSeriesDays {
		t.Fatalf("daily = (%v, %d buckets)", daily.GetGranularity(), len(daily.GetBuckets()))
	}
	last := daily.GetBuckets()[len(daily.GetBuckets())-1]
	if last.GetTotalRequests() != 1 || last.GetUsdMicros() != 500 {
		t.Fatalf("last daily bucket = %+v", last)
	}

	filtered, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{
		Granularity: gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY,
		Model:       "gpt-4o",
		KeyId:       "k-1",
	})
	if err != nil {
		t.Fatalf("GetGatewayUsageSeries monthly filtered: %v", err)
	}
	if len(filtered.GetBuckets()) != gatewaystore.DefaultUsageSeriesMonths {
		t.Fatalf("monthly buckets = %d, want %d", len(filtered.GetBuckets()), gatewaystore.DefaultUsageSeriesMonths)
	}
	if filtered.GetBuckets()[len(filtered.GetBuckets())-1].GetTotalRequests() != 1 {
		t.Fatalf("filtered monthly last bucket = %+v", filtered.GetBuckets()[len(filtered.GetBuckets())-1])
	}

	// Bad bounds and excessive spans return InvalidArgument.
	if _, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{
		Since: timestamppb.New(today),
		Until: timestamppb.New(today),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("since==until code = %v, want InvalidArgument", status.Code(err))
	}
	if _, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{
		Granularity: gatewaypb.GatewayUsageGranularity(99),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("unknown granularity code = %v, want InvalidArgument", status.Code(err))
	}
}

func TestGatewayDashboardReadCacheAndBypass(t *testing.T) {
	st := newFakeGatewayStore()
	now := time.Now().UTC().Truncate(time.Minute)
	st.events = []gatewaystore.Event{
		{
			EnterpriseID: "ent-1", EventID: "e1", OccurredAt: now.Add(-1 * time.Minute),
			KeyID: "k-1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 100, OutputTokens: 50, USDMicros: 500,
		},
		{
			EnterpriseID: "ent-1", EventID: "e2", OccurredAt: now.Add(-2 * time.Minute),
			KeyID: "k-1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
			InputTokens: 200, OutputTokens: 50, USDMicros: 700,
		},
	}
	appdata := &app.Data{
		Config: app.Config{Gateway: &app.GatewayConfig{
			Enabled:                 true,
			DashboardUsageCacheTTL:  "60s",
			DashboardEventsCacheTTL: "15s",
			TokenCacheTTL:           "30s",
		}},
		GatewayStore: st,
	}
	svc := NewGateway(context.Background(), appdata)
	ctx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-1", EnterpriseID: "ent-1"})

	// GetGatewayUsage: miss then hit, then bypass sees new event and warms cache.
	req := &gatewaypb.GetGatewayUsageRequest{
		Since: timestamppb.New(now.Add(-1 * time.Hour)),
		Until: timestamppb.New(now),
	}
	u1, err := svc.GetGatewayUsage(ctx, req)
	if err != nil || u1.GetFromCache() || u1.GetCachedAt() == nil || u1.GetTotalRequests() != 2 {
		t.Fatalf("u1 = (req=%d, fromCache=%v, cachedAt=%v, err=%v)", u1.GetTotalRequests(), u1.GetFromCache(), u1.GetCachedAt(), err)
	}
	st.events = append(st.events, gatewaystore.Event{
		EnterpriseID: "ent-1", EventID: "e3", OccurredAt: now.Add(-3 * time.Minute),
		KeyID: "k-1", Model: "gpt-4o", Outcome: gatewaystore.OutcomeAllow,
		InputTokens: 100, OutputTokens: 50, USDMicros: 300,
	})
	u2, err := svc.GetGatewayUsage(ctx, req)
	if err != nil || !u2.GetFromCache() || u2.GetTotalRequests() != 2 || !u2.GetCachedAt().AsTime().Equal(u1.GetCachedAt().AsTime()) {
		t.Fatalf("u2 expected cached 2, got (req=%d, fromCache=%v, err=%v)", u2.GetTotalRequests(), u2.GetFromCache(), err)
	}
	u3, err := svc.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{
		Since:       req.GetSince(),
		Until:       req.GetUntil(),
		BypassCache: true,
	})
	if err != nil || u3.GetFromCache() || u3.GetTotalRequests() != 3 {
		t.Fatalf("u3 expected fresh 3, got (req=%d, fromCache=%v, err=%v)", u3.GetTotalRequests(), u3.GetFromCache(), err)
	}
	u4, err := svc.GetGatewayUsage(ctx, req)
	if err != nil || !u4.GetFromCache() || u4.GetTotalRequests() != 3 {
		t.Fatalf("u4 expected post-refresh cached 3, got (req=%d, fromCache=%v, err=%v)", u4.GetTotalRequests(), u4.GetFromCache(), err)
	}

	// GetGatewayUsageSeries: miss then hit then bypass.
	s1, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{})
	if err != nil || s1.GetFromCache() || s1.GetCachedAt() == nil {
		t.Fatalf("s1 = (fromCache=%v, cachedAt=%v, err=%v)", s1.GetFromCache(), s1.GetCachedAt(), err)
	}
	s2, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{})
	if err != nil || !s2.GetFromCache() {
		t.Fatalf("s2 expected cached hit, got (fromCache=%v, err=%v)", s2.GetFromCache(), err)
	}
	s3, err := svc.GetGatewayUsageSeries(ctx, &gatewaypb.GetGatewayUsageSeriesRequest{BypassCache: true})
	if err != nil || s3.GetFromCache() {
		t.Fatalf("s3 expected fresh, got (fromCache=%v, err=%v)", s3.GetFromCache(), err)
	}

	// ListGatewayEvents: page 1 cached, page 2 (non-empty page_token) skips LRU.
	p1, err := svc.ListGatewayEvents(ctx, &gatewaypb.ListGatewayEventsRequest{PageSize: 1})
	if err != nil || p1.GetFromCache() {
		t.Fatalf("p1 = (fromCache=%v, err=%v)", p1.GetFromCache(), err)
	}
	p1Hit, err := svc.ListGatewayEvents(ctx, &gatewaypb.ListGatewayEventsRequest{PageSize: 1})
	if err != nil || !p1Hit.GetFromCache() {
		t.Fatalf("p1Hit expected cached hit, got (fromCache=%v, err=%v)", p1Hit.GetFromCache(), err)
	}
	p2, err := svc.ListGatewayEvents(ctx, &gatewaypb.ListGatewayEventsRequest{PageSize: 1, PageToken: "cursor-page-2"})
	if err != nil || p2.GetFromCache() {
		t.Fatalf("p2 expected non-cached paginated read, got (fromCache=%v, err=%v)", p2.GetFromCache(), err)
	}
	p2Again, err := svc.ListGatewayEvents(ctx, &gatewaypb.ListGatewayEventsRequest{PageSize: 1, PageToken: "cursor-page-2"})
	if err != nil || p2Again.GetFromCache() {
		t.Fatalf("p2Again expected non-cached paginated read, got (fromCache=%v, err=%v)", p2Again.GetFromCache(), err)
	}
	p1Fresh, err := svc.ListGatewayEvents(ctx, &gatewaypb.ListGatewayEventsRequest{PageSize: 1, BypassCache: true})
	if err != nil || p1Fresh.GetFromCache() {
		t.Fatalf("p1Fresh expected fresh read, got (fromCache=%v, err=%v)", p1Fresh.GetFromCache(), err)
	}

	// GetGatewayStatus: active token count cached, invalidated on create/revoke and peer callback.
	st1, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || st1.GetFromCache() || st1.GetActiveGatewayTokens() != 0 {
		t.Fatalf("st1 = (active=%d, fromCache=%v, err=%v)", st1.GetActiveGatewayTokens(), st1.GetFromCache(), err)
	}
	st2, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || !st2.GetFromCache() || st2.GetActiveGatewayTokens() != 0 {
		t.Fatalf("st2 = (active=%d, fromCache=%v, err=%v)", st2.GetActiveGatewayTokens(), st2.GetFromCache(), err)
	}
	created, err := svc.CreateGatewayToken(ctx, &gatewaypb.CreateGatewayTokenRequest{Name: "gw-a"})
	if err != nil {
		t.Fatalf("CreateGatewayToken: %v", err)
	}
	st3, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || st3.GetFromCache() || st3.GetActiveGatewayTokens() != 1 {
		t.Fatalf("st3 after create = (active=%d, fromCache=%v, err=%v)", st3.GetActiveGatewayTokens(), st3.GetFromCache(), err)
	}
	if appdata.GatewayTokenCountInvalidator == nil {
		t.Fatal("expected GatewayTokenCountInvalidator to be registered")
	}
	appdata.GatewayTokenCountInvalidator("ent-1")
	st4, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || st4.GetFromCache() || st4.GetActiveGatewayTokens() != 1 {
		t.Fatalf("st4 after peer invalidation = (active=%d, fromCache=%v, err=%v)", st4.GetActiveGatewayTokens(), st4.GetFromCache(), err)
	}
	if _, err := svc.RevokeGatewayToken(ctx, &gatewaypb.RevokeGatewayTokenRequest{TokenId: created.GetToken().GetTokenId()}); err != nil {
		t.Fatalf("RevokeGatewayToken: %v", err)
	}
	st5, err := svc.GetGatewayStatus(ctx, &gatewaypb.GetGatewayStatusRequest{})
	if err != nil || st5.GetFromCache() || st5.GetActiveGatewayTokens() != 0 {
		t.Fatalf("st5 after revoke = (active=%d, fromCache=%v, err=%v)", st5.GetActiveGatewayTokens(), st5.GetFromCache(), err)
	}

	// Management CRUD stays strong (immediately observes direct writes).
	if _, err := st.UpsertPolicy(ctx, gatewaystore.Policy{
		EnterpriseID: "ent-1", PolicyID: "p-strong", Priority: 1, Enabled: true, Effect: gatewaystore.EffectAllow,
	}); err != nil {
		t.Fatalf("UpsertPolicy: %v", err)
	}
	pols, err := svc.ListGatewayPolicies(ctx, &gatewaypb.ListGatewayPoliciesRequest{})
	if err != nil || len(pols.GetPolicies()) != 1 || pols.GetPolicies()[0].GetPolicyId() != "p-strong" {
		t.Fatalf("ListGatewayPolicies = (%v, %v)", pols, err)
	}
}
