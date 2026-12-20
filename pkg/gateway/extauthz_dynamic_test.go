package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/codes"
)

type memGatewayStore struct {
	mu                sync.Mutex
	policies          map[string][]gatewaystore.Policy
	budgets           map[string][]gatewaystore.BudgetWithUsage
	events            []gatewaystore.Event
	budgetUsageEvents []gatewaystore.Event
	listErr           error
	listCalls         int
	budgetCalls       int
	budgetDefCalls    int
	budgetUsageCalls  int
	prices            map[string][]gatewaystore.Price
	priceErr          error
	priceCalls        int
	onListPolicies    func()
	onListBudgetDefs  func()
	onListUsage       func()
	onListPrices      func()
}

func newMemGatewayStore() *memGatewayStore {
	return &memGatewayStore{
		policies: map[string][]gatewaystore.Policy{},
		budgets:  map[string][]gatewaystore.BudgetWithUsage{},
		prices:   map[string][]gatewaystore.Price{},
	}
}

func (m *memGatewayStore) ListPolicies(_ context.Context, entID string) ([]gatewaystore.Policy, error) {
	m.mu.Lock()
	m.listCalls++
	cb := m.onListPolicies
	err := m.listErr
	out := append([]gatewaystore.Policy(nil), m.policies[entID]...)
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *memGatewayStore) UpsertPolicy(_ context.Context, p gatewaystore.Policy) (gatewaystore.Policy, error) {
	return p, nil
}
func (m *memGatewayStore) DeletePolicy(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (m *memGatewayStore) ListBudgets(_ context.Context, entID string, _ time.Time) ([]gatewaystore.BudgetWithUsage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.budgetCalls++
	if m.listErr != nil {
		return nil, m.listErr
	}
	return append([]gatewaystore.BudgetWithUsage(nil), m.budgets[entID]...), nil
}

func (m *memGatewayStore) ListBudgetDefs(_ context.Context, entID string) ([]gatewaystore.Budget, error) {
	m.mu.Lock()
	m.budgetDefCalls++
	cb := m.onListBudgetDefs
	err := m.listErr
	out := make([]gatewaystore.Budget, 0, len(m.budgets[entID]))
	for _, bw := range m.budgets[entID] {
		out = append(out, bw.Budget)
	}
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *memGatewayStore) ListBudgetUsage(_ context.Context, entID string, now time.Time) ([]gatewaystore.BudgetUsage, error) {
	m.mu.Lock()
	m.budgetUsageCalls++
	cb := m.onListUsage
	err := m.listErr
	out := make([]gatewaystore.BudgetUsage, 0, len(m.budgets[entID]))
	for _, bw := range m.budgets[entID] {
		u := bw.Usage
		if u.WindowStart.IsZero() {
			u.WindowStart = gatewaystore.WindowStart(now, bw.Budget.Period)
		}
		if u.ScopeKind == "" {
			u.ScopeKind = bw.Budget.ScopeKind
			u.ScopeID = bw.Budget.ScopeID
			u.Period = bw.Budget.Period
			u.EnterpriseID = entID
		}
		out = append(out, u)
	}
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (m *memGatewayStore) UpsertBudget(_ context.Context, b gatewaystore.Budget) (gatewaystore.Budget, error) {
	return b, nil
}
func (m *memGatewayStore) DeleteBudget(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (m *memGatewayStore) ListPrices(_ context.Context, entID string) ([]gatewaystore.Price, error) {
	m.mu.Lock()
	m.priceCalls++
	cb := m.onListPrices
	err := m.priceErr
	out := append([]gatewaystore.Price(nil), m.prices[entID]...)
	m.mu.Unlock()
	if cb != nil {
		cb()
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (m *memGatewayStore) SetPrice(_ context.Context, p gatewaystore.Price) (gatewaystore.Price, error) {
	return p, nil
}
func (m *memGatewayStore) DeletePrice(_ context.Context, _, _, _ string) (bool, error) {
	return false, nil
}
func (m *memGatewayStore) ListPriceChanges(_ context.Context, _ string, _ int) ([]gatewaystore.PriceChange, error) {
	return nil, nil
}

func (m *memGatewayStore) RecordEvent(_ context.Context, ev gatewaystore.Event, _ bool) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = append(m.events, ev)
	return true, nil
}

func (m *memGatewayStore) RecordBudgetUsage(_ context.Context, ev gatewaystore.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.budgetUsageEvents = append(m.budgetUsageEvents, ev)
	totalTok := ev.InputTokens + ev.OutputTokens
	for i := range m.budgets[ev.EnterpriseID] {
		bw := &m.budgets[ev.EnterpriseID][i]
		if bw.Budget.ScopeKind == gatewaystore.ScopeAPIKey && bw.Budget.ScopeID != ev.KeyID {
			continue
		}
		bw.Usage.InputTokens += ev.InputTokens
		bw.Usage.OutputTokens += ev.OutputTokens
		bw.Usage.CachedTokens += ev.CachedTokens
		bw.Usage.TotalTokens += totalTok
		bw.Usage.USDMicros += ev.USDMicros
		bw.Usage.RequestCount++
	}
	return nil
}

func (m *memGatewayStore) ListEvents(_ context.Context, _ string, _ gatewaystore.EventFilter) (gatewaystore.EventPage, error) {
	return gatewaystore.EventPage{}, nil
}
func (m *memGatewayStore) GetUsage(_ context.Context, _ string, _, _ time.Time) (gatewaystore.UsageSummary, error) {
	return gatewaystore.UsageSummary{}, nil
}
func (m *memGatewayStore) SweepExpiredEvents(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}
func (m *memGatewayStore) CreateToken(_ context.Context, tok gatewaystore.GatewayToken) (gatewaystore.GatewayToken, error) {
	return tok, nil
}
func (m *memGatewayStore) ListTokens(_ context.Context, _ string, _ bool) ([]gatewaystore.GatewayToken, error) {
	return nil, nil
}
func (m *memGatewayStore) RevokeToken(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (m *memGatewayStore) GetTokenByHash(_ context.Context, _ string) (gatewaystore.GatewayToken, error) {
	return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
}
func (m *memGatewayStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}

func TestDynamicPolicyPrecedenceCacheAndFailClosed(t *testing.T) {
	signer := testSigner(t)
	st := newMemGatewayStore()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	st.policies["ent-1"] = []gatewaystore.Policy{
		{
			EnterpriseID: "ent-1",
			PolicyID:     "ent-allow-all",
			Priority:     1,
			Enabled:      true,
			Effect:       gatewaystore.EffectAllow,
			Paths:        []string{"/v1/admin/*"},
		},
		{
			EnterpriseID: "ent-1",
			PolicyID:     "ent-deny-opus",
			Priority:     10,
			Enabled:      true,
			Effect:       gatewaystore.EffectDeny,
			Models:       []string{"*opus*"},
		},
	}

	srv, err := NewServer(Config{
		Signer: signer,
		Store:  st,
		Policy: PolicySet{
			DefaultEffect: EffectAllow,
			Rules: []Rule{
				{
					ID:               "op-block-admin",
					Effect:           EffectDeny,
					Paths:            []string{"/v1/admin/*"},
					OperatorEnforced: true,
				},
			},
		},
		PolicyCacheTTL: 5 * time.Second,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	jwtTok, err := signer.Mint("u-1", "u1@example.com", "oidc", "ent-1", "paid", time.Time{})
	if err != nil {
		t.Fatalf("MintAccess: %v", err)
	}

	// 1. Operator-enforced guardrail beats priority-1 enterprise allow rule.
	resp, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/admin/reset", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{}`))
	if err != nil {
		t.Fatalf("Check admin: %v", err)
	}
	if resp.GetStatus().GetCode() != int32(codes.PermissionDenied) ||
		resp.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("expected 403 for operator guardrail, got %+v", resp)
	}

	// 2. Enterprise deny rule overrides default allow on *opus*, while *sonnet* passes.
	respOpus, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"model":"anthropic.claude-opus-4"}`))
	if err != nil || respOpus.GetStatus().GetCode() != int32(codes.PermissionDenied) {
		t.Fatalf("expected 403 for opus, got (%+v, %v)", respOpus, err)
	}
	respSonnet, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"model":"anthropic.claude-sonnet-4"}`))
	if err != nil || respSonnet.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("expected 200 for sonnet, got (%+v, %v)", respSonnet, err)
	}

	// 3. Cache served all 3 calls from a single store load.
	st.mu.Lock()
	calls := st.listCalls
	st.mu.Unlock()
	if calls != 1 {
		t.Fatalf("ListPolicies calls = %d, want 1 (cached)", calls)
	}

	// 4. Removing deny rule + InvalidateEnterprise immediately allows opus.
	st.mu.Lock()
	st.policies["ent-1"] = nil
	st.mu.Unlock()
	srv.InvalidateEnterprise("ent-1")

	respAfter, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"model":"anthropic.claude-opus-4"}`))
	if err != nil || respAfter.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("expected 200 after invalidation, got (%+v, %v)", respAfter, err)
	}

	// 5. Store failure on cache miss fails closed with HTTP 503.
	st.mu.Lock()
	st.listErr = errors.New("postgres down")
	st.mu.Unlock()
	srv.InvalidateEnterprise("ent-1")

	resp503, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"model":"anthropic.claude-sonnet-4"}`))
	if err != nil {
		t.Fatalf("Check store err: %v", err)
	}
	if resp503.GetStatus().GetCode() != int32(codes.Unavailable) ||
		resp503.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable {
		t.Fatalf("expected 503 fail-closed on store error, got %+v", resp503)
	}

	// 6. Close flushes async denial events into store (op-block-admin + ent-deny-opus = 2).
	srv.Close()
	st.mu.Lock()
	evCount := len(st.events)
	st.mu.Unlock()
	if evCount != 2 {
		t.Fatalf("recorded denial events = %d, want 2", evCount)
	}
}

func TestBudgetGateFailClosed429(t *testing.T) {
	signer := testSigner(t)
	st := newMemGatewayStore()

	rawKey1 := "jennah_sk_testkey_budget_1"
	rawKey2 := "jennah_sk_testkey_budget_2"
	keys := &fakeKeys{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(rawKey1): {
				KeyID:           "key-1",
				EnterpriseID:    "ent-b",
				CreatedByUserID: "u-1",
				Tier:            "paid",
			},
			token.HashAPIKey(rawKey2): {
				KeyID:           "key-2",
				EnterpriseID:    "ent-b",
				CreatedByUserID: "u-2",
				Tier:            "paid",
			},
		},
	}

	// API-key daily token budget exhausted for key-1, while key-2 remains unaffected.
	st.budgets["ent-b"] = []gatewaystore.BudgetWithUsage{
		{
			Budget: gatewaystore.Budget{
				EnterpriseID: "ent-b",
				BudgetID:     "key1-daily-tok",
				ScopeKind:    gatewaystore.ScopeAPIKey,
				ScopeID:      "key-1",
				Period:       gatewaystore.PeriodDaily,
				MaxTokens:    100000,
				Enabled:      true,
			},
			Usage: gatewaystore.BudgetUsage{
				TotalTokens: 100500,
			},
		},
	}

	srv, err := NewServer(Config{
		Signer: signer,
		Keys:   keys,
		Store:  st,
		Policy: PolicySet{DefaultEffect: EffectAllow},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()

	// key-1 is blocked with 429 and budget_id in JSON body.
	r1, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawKey1,
	}, `{"model":"gpt-4o-mini"}`))
	if err != nil {
		t.Fatalf("Check key-1: %v", err)
	}
	if r1.GetStatus().GetCode() != int32(codes.ResourceExhausted) ||
		r1.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
		t.Fatalf("expected 429 for key-1, got %+v", r1)
	}
	var errBody struct {
		Error struct {
			Type     string `json:"type"`
			BudgetID string `json:"budget_id"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(r1.GetDeniedResponse().GetBody()), &errBody); err != nil {
		t.Fatalf("unmarshal 429 body: %v", err)
	}
	if errBody.Error.Type != "budget_exceeded" || errBody.Error.BudgetID != "key1-daily-tok" {
		t.Fatalf("unexpected 429 body: %+v", errBody)
	}

	// key-2 is unaffected.
	r2, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawKey2,
	}, `{"model":"gpt-4o-mini"}`))
	if err != nil || r2.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("expected 200 for key-2, got (%+v, %v)", r2, err)
	}

	// Enterprise monthly USD cap blocks every caller (including key-2).
	st.mu.Lock()
	st.budgets["ent-b"] = append(st.budgets["ent-b"], gatewaystore.BudgetWithUsage{
		Budget: gatewaystore.Budget{
			EnterpriseID: "ent-b",
			BudgetID:     "ent-monthly-usd",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodMonthly,
			MaxUSDMicros: 50_000_000,
			Enabled:      true,
		},
		Usage: gatewaystore.BudgetUsage{
			USDMicros: 50_000_000,
		},
	})
	st.mu.Unlock()
	srv.InvalidateEnterprise("ent-b")

	r3, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawKey2,
	}, `{"model":"gpt-4o-mini"}`))
	if err != nil || r3.GetStatus().GetCode() != int32(codes.ResourceExhausted) {
		t.Fatalf("expected 429 for enterprise USD cap, got (%+v, %v)", r3, err)
	}

	srv.Close()
	st.mu.Lock()
	var budgetDenials int
	for _, ev := range st.events {
		if ev.Reason == "budget_exceeded" && ev.HTTPStatus == 429 {
			budgetDenials++
		}
	}
	st.mu.Unlock()
	if budgetDenials != 2 {
		t.Fatalf("recorded budget_exceeded denial events = %d, want 2", budgetDenials)
	}
}
