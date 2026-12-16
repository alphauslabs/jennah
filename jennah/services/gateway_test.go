package services

import (
	"context"
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeGatewayStore struct {
	policies map[string]map[string]gatewaystore.Policy
	budgets  map[string]map[string]gatewaystore.Budget
	events   []gatewaystore.Event
}

func newFakeGatewayStore() *fakeGatewayStore {
	return &fakeGatewayStore{
		policies: map[string]map[string]gatewaystore.Policy{},
		budgets:  map[string]map[string]gatewaystore.Budget{},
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
	if err := gatewaystore.ValidatePolicy(p); err != nil {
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

func (f *fakeGatewayStore) RecordEvent(_ context.Context, ev gatewaystore.Event, _ bool) (bool, error) {
	f.events = append(f.events, ev)
	return true, nil
}

func (f *fakeGatewayStore) ListEvents(_ context.Context, entID string, _ gatewaystore.EventFilter) (gatewaystore.EventPage, error) {
	var out []gatewaystore.Event
	for _, ev := range f.events {
		if ev.EnterpriseID == entID {
			out = append(out, ev)
		}
	}
	return gatewaystore.EventPage{Events: out}, nil
}

func (f *fakeGatewayStore) GetUsage(_ context.Context, entID string, since, until time.Time) (gatewaystore.UsageSummary, error) {
	sum := gatewaystore.UsageSummary{Since: since, Until: until}
	for _, ev := range f.events {
		if ev.EnterpriseID != entID {
			continue
		}
		sum.TotalRequests++
		sum.InputTokens += ev.InputTokens
		sum.OutputTokens += ev.OutputTokens
		sum.TotalTokens += ev.InputTokens + ev.OutputTokens
		sum.USDMicros += ev.USDMicros
	}
	return sum, nil
}

func (f *fakeGatewayStore) SweepExpiredEvents(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}

func (f *fakeGatewayStore) CreateToken(_ context.Context, tok gatewaystore.GatewayToken) (gatewaystore.GatewayToken, error) {
	return tok, nil
}

func (f *fakeGatewayStore) ListTokens(_ context.Context, _ string, _ bool) ([]gatewaystore.GatewayToken, error) {
	return nil, nil
}

func (f *fakeGatewayStore) RevokeToken(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (f *fakeGatewayStore) GetTokenByHash(_ context.Context, _ string) (gatewaystore.GatewayToken, error) {
	return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
}

func (f *fakeGatewayStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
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
		EnterpriseID: "ent-1",
		EventID:      "e1",
		OccurredAt:   time.Now().UTC(),
		Model:        "gpt-4o-mini",
		Outcome:      gatewaystore.OutcomeAllow,
		InputTokens:  1000,
		OutputTokens: 500,
		USDMicros:    450,
	})
	evs, err := svc.ListGatewayEvents(adminCtx, &gatewaypb.ListGatewayEventsRequest{})
	if err != nil || len(evs.GetEvents()) != 1 {
		t.Fatalf("ListGatewayEvents: (%+v, %v)", evs, err)
	}
	usage, err := svc.GetGatewayUsage(adminCtx, &gatewaypb.GetGatewayUsageRequest{})
	if err != nil || usage.GetTotalTokens() != 1500 || usage.GetUsdMicros() != 450 {
		t.Fatalf("GetGatewayUsage: (%+v, %v)", usage, err)
	}
}
