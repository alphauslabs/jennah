package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

type memGatewayStore struct {
	mu                sync.Mutex
	policies          map[string][]gatewaystore.Policy
	budgets           map[string][]gatewaystore.BudgetWithUsage
	events            []gatewaystore.Event
	budgetUsageEvents []gatewaystore.Event
	listErr           error
	usageErr          error
	listCalls         int
	budgetCalls       int
	budgetDefCalls    int
	budgetUsageCalls  int
	prices            map[string][]gatewaystore.Price
	priceErr          error
	priceCalls        int
	tokens            []gatewaystore.GatewayToken
	setVersionCalls   int
	setVersionErr     error
	onSetVersion      func(entID, tokenID, version string, err error)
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
	err := m.usageErr
	if err == nil {
		err = m.listErr
	}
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
func (m *memGatewayStore) GetUsageAllTime(_ context.Context, _ string) (gatewaystore.UsageSummary, error) {
	return gatewaystore.UsageSummary{}, nil
}
func (m *memGatewayStore) GetUsageDailyRange(_ context.Context, _ string, _, _ time.Time) (gatewaystore.UsageSummary, error) {
	return gatewaystore.UsageSummary{}, nil
}
func (m *memGatewayStore) GetEarliestUsageMonth(_ context.Context, _ string) (string, error) {
	return "", nil
}
func (m *memGatewayStore) GetUsageSeries(_ context.Context, _ string, _ gatewaystore.UsageSeriesQuery) (gatewaystore.UsageSeries, error) {
	return gatewaystore.UsageSeries{}, nil
}
func (m *memGatewayStore) ReconcileUsageDays(_ context.Context, _ gatewaystore.ReconcileUsageOptions) (gatewaystore.ReconcileUsageResult, error) {
	return gatewaystore.ReconcileUsageResult{}, nil
}
func (m *memGatewayStore) SweepExpiredEvents(_ context.Context, _ time.Time) (int64, error) {
	return 0, nil
}
func (m *memGatewayStore) CreateToken(_ context.Context, tok gatewaystore.GatewayToken) (gatewaystore.GatewayToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens = append(m.tokens, tok)
	return tok, nil
}
func (m *memGatewayStore) ListTokens(_ context.Context, entID string, includeRevoked bool) ([]gatewaystore.GatewayToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []gatewaystore.GatewayToken
	for _, tok := range m.tokens {
		if tok.EnterpriseID == entID && (includeRevoked || tok.RevokedAt.IsZero()) {
			out = append(out, tok)
		}
	}
	return out, nil
}
func (m *memGatewayStore) RevokeToken(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}
func (m *memGatewayStore) GetTokenByHash(_ context.Context, hash string) (gatewaystore.GatewayToken, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tok := range m.tokens {
		if tok.TokenHash == hash {
			return tok, nil
		}
	}
	return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
}
func (m *memGatewayStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}
func (m *memGatewayStore) SetTokenVersion(_ context.Context, entID, tokenID, version string) error {
	m.mu.Lock()
	m.setVersionCalls++
	err := m.setVersionErr
	cb := m.onSetVersion
	if err == nil {
		version = gatewaystore.NormalizeGatewayVersion(version)
		for i := range m.tokens {
			if m.tokens[i].EnterpriseID == entID && m.tokens[i].TokenID == tokenID && version != "" {
				m.tokens[i].LastSeenVersion = version
			}
		}
	}
	m.mu.Unlock()
	if cb != nil {
		cb(entID, tokenID, version, err)
	}
	return err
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

type failingExtPolicy struct {
	err    error
	denied bool
	reason string
}

func (p failingExtPolicy) Name() string { return "failing-test-ext-policy" }
func (p failingExtPolicy) Evaluate(_ context.Context, _ extension.PolicyRequest) (extension.PolicyDecision, error) {
	if p.err != nil {
		return extension.PolicyDecision{}, p.err
	}
	return extension.PolicyDecision{Allowed: !p.denied, Reason: p.reason}, nil
}

func TestFailureModeAllowAndDenyControlPlanePaths(t *testing.T) {
	signer := testSigner(t)
	jwtTok, err := signer.Mint("u-1", "u1@example.com", "oidc", "ent-1", "paid", time.Time{})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	otherTok, err := signer.Mint("u-2", "u2@example.com", "oidc", "ent-2", "paid", time.Time{})
	if err != nil {
		t.Fatalf("Mint other: %v", err)
	}

	t.Run("config store error in allow mode admits, strips headers, and enforces static guardrails", func(t *testing.T) {
		st := newMemGatewayStore()
		st.listErr = errors.New("db down")
		audit := &recordingAuditSink{}
		ext := extension.NewRegistry()
		_ = ext.RegisterAuditSink(audit)

		srv, err := NewServer(Config{
			Signer:           signer,
			Store:            st,
			Extensions:       ext,
			FailureMode:      FailureModeAllow,
			StripAuthHeaders: true,
			Policy: PolicySet{
				DefaultEffect: EffectAllow,
				Rules: []Rule{
					{ID: "op-deny-admin", Effect: EffectDeny, Paths: []string{"/v1/admin/*"}, OperatorEnforced: true},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		// Allowed request degrades with fail_open_store_unavailable and strips auth headers.
		resp, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || resp.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("expected 200 in allow mode, got (%+v, %v)", resp, err)
		}
		removed := resp.GetOkResponse().GetHeadersToRemove()
		if !slices.Contains(removed, "authorization") || !slices.Contains(removed, "x-api-key") {
			t.Fatalf("expected auth headers to be stripped, got HeadersToRemove=%v", removed)
		}
		last := audit.events[len(audit.events)-1]
		if last.Outcome != "allow" || last.Metadata["reason"] != ReasonFailOpenStoreUnavailable {
			t.Fatalf("expected allow audit with %q, got %+v", ReasonFailOpenStoreUnavailable, last)
		}

		// Operator-enforced static YAML rule still denies with 403.
		respAdmin, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/admin/reset", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{}`))
		if err != nil || respAdmin.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
			t.Fatalf("expected 403 for operator guardrail, got (%+v, %v)", respAdmin, err)
		}

		srv.Close()
		st.mu.Lock()
		for _, ev := range st.events {
			if ev.Outcome == gatewaystore.OutcomeAllow {
				t.Fatalf("fail-open allow event must not be enqueued to store: %+v", ev)
			}
		}
		st.mu.Unlock()
	})

	t.Run("config store error in allow mode still enforces defaultEffect deny", func(t *testing.T) {
		st := newMemGatewayStore()
		st.listErr = errors.New("db down")
		srv, err := NewServer(Config{
			Signer:      signer,
			Store:       st,
			FailureMode: FailureModeAllow,
			Policy:      PolicySet{DefaultEffect: EffectDeny},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		resp, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || resp.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
			t.Fatalf("expected 403 for defaultEffect deny, got (%+v, %v)", resp, err)
		}
	})

	t.Run("budget usage error fails closed in deny mode and degrades in allow mode while checking pricing", func(t *testing.T) {
		newSrv := func(mode FailureMode) (*Server, *recordingAuditSink) {
			st := newMemGatewayStore()
			st.usageErr = errors.New("usage query failed")
			st.budgets["ent-1"] = []gatewaystore.BudgetWithUsage{
				{
					Budget: gatewaystore.Budget{
						EnterpriseID: "ent-1",
						BudgetID:     "ent-usd",
						ScopeKind:    gatewaystore.ScopeEnterprise,
						Period:       gatewaystore.PeriodMonthly,
						MaxUSDMicros: 10_000_000,
						Enabled:      true,
					},
				},
			}
			audit := &recordingAuditSink{}
			ext := extension.NewRegistry()
			_ = ext.RegisterAuditSink(audit)
			srv, err := NewServer(Config{
				Signer:      signer,
				Store:       st,
				Extensions:  ext,
				FailureMode: mode,
				Policy:      PolicySet{DefaultEffect: EffectAllow},
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			t.Cleanup(srv.Close)
			return srv, audit
		}

		denySrv, _ := newSrv(FailureModeDeny)
		rDeny, err := denySrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gemini-3.8-flash"}`))
		if err != nil || rDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable {
			t.Fatalf("deny mode usage error: got (%+v, %v), want 503", rDeny, err)
		}

		allowSrv, audit := newSrv(FailureModeAllow)
		rAllow, err := allowSrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gemini-3.8-flash"}`))
		if err != nil || rAllow.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("allow mode usage error (priced model): got (%+v, %v), want OK", rAllow, err)
		}
		if last := audit.events[len(audit.events)-1]; last.Outcome != "allow" || last.Metadata["reason"] != ReasonFailOpenStoreUnavailable {
			t.Fatalf("allow mode usage error audit = %+v, want %q", last, ReasonFailOpenStoreUnavailable)
		}

		// Even when usage fails, checkPriced still runs against loaded USD budgets.
		rUnpriced, err := allowSrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"unknown-unpriced-model"}`))
		if err != nil || rUnpriced.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
			t.Fatalf("allow mode usage error (unpriced model): got (%+v, %v), want 403", rUnpriced, err)
		}
		if !strings.Contains(rUnpriced.GetDeniedResponse().GetBody(), `"model_unpriced"`) {
			t.Fatalf("expected model_unpriced body, got %s", rUnpriced.GetDeniedResponse().GetBody())
		}
	})

	t.Run("extension evaluator errors degrade in allow mode while explicit denials stay 403", func(t *testing.T) {
		newSrv := func(mode FailureMode, pol failingExtPolicy, listErr error) (*Server, *recordingAuditSink) {
			st := newMemGatewayStore()
			st.listErr = listErr
			audit := &recordingAuditSink{}
			ext := extension.NewRegistry()
			_ = ext.RegisterAuditSink(audit)
			_ = ext.RegisterPolicyEvaluator(pol)
			srv, err := NewServer(Config{
				Signer:      signer,
				Store:       st,
				Extensions:  ext,
				FailureMode: mode,
				Policy:      PolicySet{DefaultEffect: EffectAllow},
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			t.Cleanup(srv.Close)
			return srv, audit
		}

		// Deny mode: extErr returns 403.
		denySrv, _ := newSrv(FailureModeDeny, failingExtPolicy{err: errors.New("opa down")}, nil)
		rDeny, err := denySrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || rDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
			t.Fatalf("deny mode extErr: got (%+v, %v), want 403", rDeny, err)
		}

		// Allow mode: extErr admits with fail_open_extension_error.
		allowSrv, audit := newSrv(FailureModeAllow, failingExtPolicy{err: errors.New("opa down")}, nil)
		rAllow, err := allowSrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || rAllow.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("allow mode extErr: got (%+v, %v), want OK", rAllow, err)
		}
		if last := audit.events[len(audit.events)-1]; last.Outcome != "allow" || last.Metadata["reason"] != ReasonFailOpenExtensionError {
			t.Fatalf("allow mode extErr audit = %+v, want %q", last, ReasonFailOpenExtensionError)
		}

		// Allow mode: explicit denial (extErr == nil && !Allowed) still returns 403.
		explicitSrv, _ := newSrv(FailureModeAllow, failingExtPolicy{denied: true, reason: "blocked explicitly"}, nil)
		rExplicit, err := explicitSrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || rExplicit.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
			t.Fatalf("allow mode explicit ext deny: got (%+v, %v), want 403", rExplicit, err)
		}

		// Multi-fault: first fail-open reason (store unavailable) is preserved.
		multiSrv, multiAudit := newSrv(FailureModeAllow, failingExtPolicy{err: errors.New("opa down")}, errors.New("db down"))
		rMulti, err := multiSrv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || rMulti.GetStatus().GetCode() != int32(codes.OK) {
			t.Fatalf("allow mode multi-fault: got (%+v, %v), want OK", rMulti, err)
		}
		if last := multiAudit.events[len(multiAudit.events)-1]; last.Metadata["reason"] != ReasonFailOpenStoreUnavailable {
			t.Fatalf("multi-fault audit reason = %q, want first reason %q", last.Metadata["reason"], ReasonFailOpenStoreUnavailable)
		}
	})

	t.Run("auth, enterprise mismatch, rate limits, and malformed body stay fail-closed in allow mode", func(t *testing.T) {
		srv, err := NewServer(Config{
			Auth:                 NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-secret"}),
			Signer:               signer,
			FailureMode:          FailureModeAllow,
			MaxRequestsPerMinute: 1,
			Policy:               PolicySet{DefaultEffect: EffectAllow},
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		defer srv.Close()

		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-jennah-gateway-secret", "gw-secret"))

		// Unauthenticated caller -> 401.
		r401, err := srv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", nil, `{"model":"gpt-4o-mini"}`))
		if err != nil || r401.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
			t.Fatalf("expected 401, got (%+v, %v)", r401, err)
		}

		// Malformed body -> 400 (and consumes the single rate-limit token).
		r400, err := srv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `not-json`))
		if err != nil || r400.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_BadRequest {
			t.Fatalf("expected 400, got (%+v, %v)", r400, err)
		}

		// Rate limit exceeded -> 429.
		r429, err := srv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + jwtTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || r429.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
			t.Fatalf("expected 429, got (%+v, %v)", r429, err)
		}

		// Cross-enterprise mismatch -> 403 using a per-enterprise gateway token.
		gwTokRaw := "jennah_gw_test_mismatch"
		entAuth := NewGatewayAuthenticator(GatewayAuthConfig{
			RequireAuth: true,
			Tokens: &staticGatewayTokenStore{
				tok: gatewaystore.GatewayToken{
					TokenID:      "gt-1",
					EnterpriseID: "ent-1",
					Name:         "gw",
				},
				hash: token.HashAPIKey(gwTokRaw),
			},
		})
		mismatchSrv, err := NewServer(Config{
			Auth:        entAuth,
			Signer:      signer,
			FailureMode: FailureModeAllow,
			Policy:      PolicySet{DefaultEffect: EffectAllow},
		})
		if err != nil {
			t.Fatalf("NewServer mismatch: %v", err)
		}
		defer mismatchSrv.Close()
		entCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-jennah-gateway-secret", gwTokRaw))
		rMismatch, err := mismatchSrv.Check(entCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
			"authorization": "Bearer " + otherTok,
		}, `{"model":"gpt-4o-mini"}`))
		if err != nil || rMismatch.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden ||
			!strings.Contains(rMismatch.GetDeniedResponse().GetBody(), `"enterprise_mismatch"`) {
			t.Fatalf("expected 403 enterprise_mismatch, got (%+v, %v)", rMismatch, err)
		}
	})
}

type staticGatewayTokenStore struct {
	hash string
	tok  gatewaystore.GatewayToken
}

func (s *staticGatewayTokenStore) GetTokenByHash(_ context.Context, h string) (gatewaystore.GatewayToken, error) {
	if h == s.hash {
		return s.tok, nil
	}
	return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
}

func (s *staticGatewayTokenStore) TouchToken(_ context.Context, _, _ string, _ time.Time) error {
	return nil
}
