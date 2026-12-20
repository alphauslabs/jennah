package gateway

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

type recordingEventMeter struct {
	mu          sync.Mutex
	calls       int
	paused      bool
	byEnt       map[string]int64
	pausedByEnt map[string]bool
	lastTier    entitlements.Tier
}

func newRecordingEventMeter(paused bool) *recordingEventMeter {
	return &recordingEventMeter{
		paused:      paused,
		byEnt:       map[string]int64{},
		pausedByEnt: map[string]bool{},
	}
}

func (m *recordingEventMeter) RecordCheck(_ context.Context, enterpriseID string, tier entitlements.Tier, _ time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	m.lastTier = tier
	m.byEnt[enterpriseID]++
	if p, ok := m.pausedByEnt[enterpriseID]; ok {
		return p
	}
	return m.paused
}

func (m *recordingEventMeter) AuditPaused(_ context.Context, enterpriseID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.pausedByEnt[enterpriseID]; ok {
		return p
	}
	return m.paused
}

func (m *recordingEventMeter) MonthlyUsage(_ context.Context, enterpriseID string) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok := m.byEnt[enterpriseID]
	return u, ok
}

func (m *recordingEventMeter) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

type fakePlanLookup struct {
	start time.Time
}

func (f fakePlanLookup) GatewayGraceStart(context.Context, string) (time.Time, error) {
	return f.start, nil
}

func makeSpanReq(entID, keyID, traceID, spanID, model string, inTok, outTok int64) *coltracepb.ExportTraceServiceRequest {
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId: []byte(traceID),
					SpanId:  []byte(spanID),
					Attributes: []*commonpb.KeyValue{
						{Key: HeaderOrgID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: entID}}},
						{Key: HeaderKeyID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: keyID}}},
						{Key: "gen_ai.response.model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: model}}},
						{Key: "gen_ai.usage.input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: inTok}}},
						{Key: "gen_ai.usage.output_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: outTok}}},
						{Key: "http.response.status_code", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 200}}},
					},
				}},
			}},
		}},
	}
}

func TestEventMeterReportOnlyPersistsEventsAndCountsWithoutOTLP(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	rawKey := "jennah_sk_meter_ro"
	store := newMemGatewayStore()
	meter := newRecordingEventMeter(false)
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawKey): {KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "u-1", Tier: "pro"},
	}}
	srv, err := NewServer(Config{
		Policy:     PolicySet{DefaultEffect: EffectDeny},
		Keys:       keys,
		Roles:      keys,
		Store:      store,
		EventMeter: meter,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	req := makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer " + rawKey},
		`{"model":"gpt-4o-mini"}`)
	resp, err := srv.Check(context.Background(), req)
	if err != nil || resp.GetStatus().GetCode() != int32(codes.PermissionDenied) {
		t.Fatalf("Check = (%+v, %v), want PermissionDenied", resp, err)
	}
	srv.Close()

	if got := meter.count(); got != 1 {
		t.Fatalf("RecordCheck calls = %d, want 1 (even with no OTLPReceiver)", got)
	}
	store.mu.Lock()
	evLen := len(store.events)
	store.mu.Unlock()
	if evLen != 1 {
		t.Fatalf("recorded events = %d, want 1 in report-only mode", evLen)
	}
}

func TestEventMeterEnforcingPausesAuditAndPreservesLiveEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	rawKey := "jennah_sk_meter_enf"
	store := newMemGatewayStore()
	meter := newRecordingEventMeter(true)
	store.policies["ent-1"] = []gatewaystore.Policy{{
		EnterpriseID: "ent-1",
		PolicyID:     "deny-opus",
		Priority:     1,
		Enabled:      true,
		Effect:       gatewaystore.EffectDeny,
		Models:       []string{"*opus*"},
	}}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawKey): {KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "u-1", Tier: "pro"},
	}}
	srv, err := NewServer(Config{
		Policy:     PolicySet{DefaultEffect: EffectAllow},
		Keys:       keys,
		Roles:      keys,
		Store:      store,
		EventMeter: meter,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Allowed request passes even though audit storage is paused.
	okResp, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer " + rawKey},
		`{"model":"gpt-4o-mini"}`))
	if err != nil || okResp.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("allowed Check = (%+v, %v), want OK", okResp, err)
	}

	// Policy-denied request is still refused, but no GatewayEvents row is stored.
	denyResp, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer " + rawKey},
		`{"model":"claude-opus-4"}`))
	if err != nil || denyResp.GetStatus().GetCode() != int32(codes.PermissionDenied) {
		t.Fatalf("denied Check = (%+v, %v), want PermissionDenied", denyResp, err)
	}
	srv.Close()

	if got := meter.count(); got != 2 {
		t.Fatalf("RecordCheck calls = %d, want 2", got)
	}
	store.mu.Lock()
	evLen := len(store.events)
	store.mu.Unlock()
	if evLen != 0 {
		t.Fatalf("recorded events = %d, want 0 while paused", evLen)
	}
}

func TestEventMeterExcludesPreGovernanceDenials(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	rawEnt1 := "jennah_sk_ent1"
	rawEnt2 := "jennah_sk_ent2"
	rawFree := "jennah_sk_free"
	rawGW := "jennah_gw_testtoken_1"
	store := newMemGatewayStore()
	meter := newRecordingEventMeter(false)

	gwAuth := NewGatewayAuthenticator(GatewayAuthConfig{
		RequireAuth: true,
		Tokens: &fakeTokens{byHash: map[string]gatewaystore.GatewayToken{
			token.HashAPIKey(rawGW): {EnterpriseID: "ent-1", TokenID: "gw-1"},
		}},
	})
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawEnt1): {KeyID: "k1", EnterpriseID: "ent-1", CreatedByUserID: "u1", Tier: "pro"},
		token.HashAPIKey(rawEnt2): {KeyID: "k2", EnterpriseID: "ent-2", CreatedByUserID: "u2", Tier: "pro"},
		token.HashAPIKey(rawFree): {KeyID: "k3", EnterpriseID: "ent-1", CreatedByUserID: "u3", Tier: "free"},
	}}
	srv, err := NewServer(Config{
		Auth:                 gwAuth,
		Policy:               PolicySet{DefaultEffect: EffectAllow},
		Keys:                 keys,
		Roles:                keys,
		Store:                store,
		EventMeter:           meter,
		MaxRequestsPerMinute: 1,
		EnforcePlan:          true,
		Plans:                fakePlanLookup{start: now.Add(-30 * 24 * time.Hour)},
		Now:                  func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	gwCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, rawGW))

	// 1. missing_credentials
	if _, err := srv.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", nil, `{"model":"gpt-4o-mini"}`)); err != nil {
		t.Fatal(err)
	}
	// 2. invalid_credentials
	if _, err := srv.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer bad"}, `{"model":"gpt-4o-mini"}`)); err != nil {
		t.Fatal(err)
	}
	// 3. enterprise_mismatch
	if _, err := srv.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawEnt2}, `{"model":"gpt-4o-mini"}`)); err != nil {
		t.Fatal(err)
	}
	// 4. plan_required (consumes the 1 RPM token bucket for ent-1)
	planResp, err := srv.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawFree}, `{"model":"gpt-4o-mini"}`))
	if err != nil || planResp.GetStatus().GetCode() != int32(codes.PermissionDenied) {
		t.Fatalf("plan_required Check = (%+v, %v), want PermissionDenied", planResp, err)
	}
	// 5. rate_limited (second call within same minute for ent-1)
	rateResp, err := srv.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawEnt1}, `{"model":"gpt-4o-mini"}`))
	if err != nil || rateResp.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
		t.Fatalf("rate_limited Check = (%+v, %v), want 429", rateResp, err)
	}

	if got := meter.count(); got != 0 {
		t.Fatalf("RecordCheck calls = %d, want 0 for pre-governance denials", got)
	}
}

func TestEventMeterBudgetContinuityWhileAuditPaused(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	rawKey := "jennah_sk_budget_paused"
	store := newMemGatewayStore()
	meter := newRecordingEventMeter(true)
	store.budgets["ent-1"] = []gatewaystore.BudgetWithUsage{{
		Budget: gatewaystore.Budget{
			EnterpriseID: "ent-1",
			BudgetID:     "b-daily-tok",
			ScopeKind:    gatewaystore.ScopeEnterprise,
			Period:       gatewaystore.PeriodDaily,
			MaxTokens:    1000,
			Enabled:      true,
		},
	}}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawKey): {KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "u-1", Tier: "pro"},
	}}
	srv, err := NewServer(Config{
		Policy:     PolicySet{DefaultEffect: EffectAllow},
		Keys:       keys,
		Roles:      keys,
		Store:      store,
		EventMeter: meter,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	var invalidated []string
	rec := NewOTLPReceiver(OTLPConfig{
		Store:          store,
		Prices:         srv.Prices(),
		EventMeter:     meter,
		OnUsageUpdated: func(entID string) { invalidated = append(invalidated, entID); srv.InvalidateEnterpriseUsage(entID) },
		Now:            func() time.Time { return now },
	})

	// Before spend: allowed.
	r1, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer " + rawKey}, `{"model":"gpt-4o-mini"}`))
	if err != nil || r1.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("pre-spend Check = (%+v, %v), want OK", r1, err)
	}

	// Export OTLP span that exceeds the 1000-token budget while audit storage is paused.
	if _, err := rec.Export(context.Background(), makeSpanReq("ent-1", "key-1", "1234567890123456", "12345678", "gpt-4o-mini", 700, 400)); err != nil {
		t.Fatalf("Export: %v", err)
	}

	store.mu.Lock()
	evLen := len(store.events)
	buLen := len(store.budgetUsageEvents)
	store.mu.Unlock()
	if evLen != 0 {
		t.Fatalf("GatewayEvents inserted while paused = %d, want 0", evLen)
	}
	if buLen != 1 {
		t.Fatalf("RecordBudgetUsage calls while paused = %d, want 1", buLen)
	}
	if len(invalidated) != 1 || invalidated[0] != "ent-1" {
		t.Fatalf("OnUsageUpdated = %v, want [ent-1]", invalidated)
	}

	// After spend: fail-closed budget enforces 429 even though audit storage is paused.
	r2, err := srv.Check(context.Background(), makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer " + rawKey}, `{"model":"gpt-4o-mini"}`))
	if err != nil || r2.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
		t.Fatalf("post-spend Check = (%+v, %v), want 429 budget_exceeded", r2, err)
	}
}
