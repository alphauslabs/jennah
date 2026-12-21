package extension

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"google.golang.org/grpc"
)

type stubProvider struct {
	name string
	id   *authctx.Identity
}

func (p stubProvider) Name() string { return p.name }
func (p stubProvider) Authenticate(_ context.Context, _ string) (*authctx.Identity, error) {
	return p.id, nil
}

type stubSink struct {
	name   string
	events *[]AuditEvent
	err    error
}

func (s stubSink) Name() string { return s.name }
func (s stubSink) Emit(_ context.Context, e AuditEvent) error {
	if s.err != nil {
		return s.err
	}
	*s.events = append(*s.events, e)
	return nil
}

type stubPolicy struct {
	name string
	dec  PolicyDecision
	err  error
}

func (p stubPolicy) Name() string { return p.name }
func (p stubPolicy) Evaluate(_ context.Context, _ PolicyRequest) (PolicyDecision, error) {
	return p.dec, p.err
}

func TestRegistryLifecycle(t *testing.T) {
	r := NewRegistry()
	ctx := context.Background()

	// Identity providers.
	if err := r.RegisterIdentityProvider(stubProvider{name: "saml", id: &authctx.Identity{UserID: "u1"}}); err != nil {
		t.Fatalf("RegisterIdentityProvider(saml): %v", err)
	}
	if err := r.RegisterIdentityProvider(stubProvider{name: "oidc"}); err != nil {
		t.Fatalf("RegisterIdentityProvider(oidc): %v", err)
	}
	if err := r.RegisterIdentityProvider(stubProvider{name: "saml"}); err == nil {
		t.Fatal("duplicate provider registration should fail")
	}
	if got := r.IdentityProviderNames(); !slices.Equal(got, []string{"oidc", "saml"}) {
		t.Fatalf("IdentityProviderNames() = %v, want [oidc saml]", got)
	}
	p, ok := r.IdentityProvider("saml")
	if !ok {
		t.Fatal("expected saml provider")
	}
	id, err := p.Authenticate(ctx, "assertion")
	if err != nil || id.UserID != "u1" {
		t.Fatalf("Authenticate = (%v, %v)", id, err)
	}

	// Audit sinks: one failing sink must not prevent subsequent sinks from receiving events.
	var received []AuditEvent
	_ = r.RegisterAuditSink(stubSink{name: "broken", err: errors.New("siem down")})
	_ = r.RegisterAuditSink(stubSink{name: "local", events: &received})
	if err := r.EmitAudit(ctx, AuditEvent{EnterpriseID: "e1", Action: "memory:commit"}); err == nil {
		t.Fatal("expected joined error from broken sink")
	}
	if len(received) != 1 || received[0].Action != "memory:commit" {
		t.Fatalf("expected healthy sink to receive event despite earlier sink error; got %+v", received)
	}

	// Policy evaluators: fail closed on deny or error.
	_ = r.RegisterPolicyEvaluator(stubPolicy{name: "allow", dec: PolicyDecision{Allowed: true}})
	dec, err := r.EvaluatePolicy(ctx, PolicyRequest{Method: "/jennah.agent.v1.MemoryService/QueryMemory"})
	if err != nil || !dec.Allowed {
		t.Fatalf("EvaluatePolicy(allow) = (%+v, %v)", dec, err)
	}
	_ = r.RegisterPolicyEvaluator(stubPolicy{name: "opa", dec: PolicyDecision{Allowed: false, Reason: "blocked by policy"}})
	dec, err = r.EvaluatePolicy(ctx, PolicyRequest{Method: "/jennah.agent.v1.MemoryService/QueryMemory"})
	if err != nil || dec.Allowed || dec.Reason != "blocked by policy" {
		t.Fatalf("EvaluatePolicy(deny) = (%+v, %v)", dec, err)
	}

	// Interceptors and services.
	_ = r.RegisterUnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		return handler(ctx, req)
	})
	if len(r.UnaryInterceptors()) != 1 {
		t.Fatalf("UnaryInterceptors len = %d, want 1", len(r.UnaryInterceptors()))
	}
	if err := r.RegisterService(ServiceRegistration{Desc: &grpc.ServiceDesc{ServiceName: "ext.v1.Test"}, Impl: struct{}{}}); err != nil {
		t.Fatalf("RegisterService: %v", err)
	}
	if len(r.Services()) != 1 {
		t.Fatalf("Services len = %d, want 1", len(r.Services()))
	}

	// Nil registry safety.
	var nilReg *Registry
	if dec, err := nilReg.EvaluatePolicy(ctx, PolicyRequest{}); err != nil || !dec.Allowed {
		t.Fatalf("nil EvaluatePolicy = (%+v, %v)", dec, err)
	}
	if err := nilReg.EmitAudit(ctx, AuditEvent{}); err != nil {
		t.Fatalf("nil EmitAudit = %v", err)
	}
	if err := nilReg.NotifyOnboarded(ctx, OnboardEvent{}); err != nil {
		t.Fatalf("nil NotifyOnboarded = %v", err)
	}
	if nilReg.BillingHandler() != nil || nilReg.RippleAuthHandler() != nil || len(nilReg.ReconcileHooks()) != 0 || len(nilReg.Workers()) != 0 {
		t.Fatal("nil registry returned non-empty hooks")
	}
}

type stubOnboardNotifier struct {
	name   string
	events *[]OnboardEvent
	err    error
}

func (n stubOnboardNotifier) Name() string { return n.name }
func (n stubOnboardNotifier) NotifyOnboarded(_ context.Context, e OnboardEvent) error {
	if n.err != nil {
		return n.err
	}
	*n.events = append(*n.events, e)
	return nil
}

type stubReconcileHook struct {
	name string
}

func (h stubReconcileHook) Name() string                               { return h.name }
func (h stubReconcileHook) Reconcile(context.Context, time.Time) error { return nil }

type stubBillingHandler struct {
	billingpb.UnimplementedBillingServiceServer
}

type stubRippleHandler struct {
	authpb.UnimplementedAuthServiceServer
}

type stubGatewayEventMeter struct {
	used   int64
	paused bool
}

func (m *stubGatewayEventMeter) RecordCheck(context.Context, string, entitlements.Tier, time.Time) bool {
	m.used++
	return m.paused
}

func (m *stubGatewayEventMeter) AuditPaused(context.Context, string) bool {
	return m.paused
}

func (m *stubGatewayEventMeter) MonthlyUsage(context.Context, string) (int64, bool) {
	return m.used, true
}

type stubGatewayPriceCatalog struct {
	snap GatewayPriceSnapshot
}

func (c *stubGatewayPriceCatalog) Snapshot() GatewayPriceSnapshot { return c.snap }

func TestRegistryEnterpriseHooks(t *testing.T) {
	r := NewRegistry()
	ctx := context.Background()

	var onboarded []OnboardEvent
	if err := r.RegisterOnboardNotifier(stubOnboardNotifier{name: "broken", err: errors.New("webhook down")}); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterOnboardNotifier(stubOnboardNotifier{name: "slack", events: &onboarded}); err != nil {
		t.Fatal(err)
	}
	if err := r.NotifyOnboarded(ctx, OnboardEvent{EnterpriseID: "ent-1", Email: "a@b.test"}); err == nil {
		t.Fatal("expected joined error from broken onboard notifier")
	}
	if len(onboarded) != 1 || onboarded[0].EnterpriseID != "ent-1" {
		t.Fatalf("healthy notifier did not receive event: %+v", onboarded)
	}

	bh := stubBillingHandler{}
	r.SetBillingHandler(bh)
	if r.BillingHandler() == nil {
		t.Fatal("expected billing handler")
	}
	r.SetBillingHandler(nil)
	if r.BillingHandler() != nil {
		t.Fatal("expected cleared billing handler")
	}

	rh := stubRippleHandler{}
	r.SetRippleAuthHandler(rh)
	if r.RippleAuthHandler() == nil {
		t.Fatal("expected ripple auth handler")
	}
	r.SetRippleAuthHandler(nil)
	if r.RippleAuthHandler() != nil {
		t.Fatal("expected cleared ripple auth handler")
	}

	var nilReg *Registry
	nilReg.SetGatewayRetentionResolver(func(context.Context, string) int { return 30 })
	if nilReg.GatewayRetentionResolver() != nil {
		t.Fatal("expected nil resolver from nil registry")
	}
	r.SetGatewayRetentionResolver(func(_ context.Context, entID string) int {
		if entID == "ent-team" {
			return 365
		}
		return 0
	})
	fn := r.GatewayRetentionResolver()
	if fn == nil || fn(ctx, "ent-team") != 365 || fn(ctx, "ent-other") != 0 {
		t.Fatalf("unexpected gateway retention resolver behavior")
	}
	r.SetGatewayRetentionResolver(nil)
	if r.GatewayRetentionResolver() != nil {
		t.Fatal("expected cleared gateway retention resolver")
	}

	nilReg.SetGatewayEventMeter(&stubGatewayEventMeter{used: 5})
	if nilReg.GatewayEventMeter() != nil {
		t.Fatal("expected nil event meter from nil registry")
	}
	em := &stubGatewayEventMeter{used: 42, paused: true}
	r.SetGatewayEventMeter(em)
	gotMeter := r.GatewayEventMeter()
	if gotMeter == nil {
		t.Fatal("expected registered gateway event meter")
	}
	if used, ok := gotMeter.MonthlyUsage(ctx, "ent-1"); !ok || used != 42 {
		t.Fatalf("MonthlyUsage = (%d, %v), want (42, true)", used, ok)
	}
	if !gotMeter.AuditPaused(ctx, "ent-1") {
		t.Fatal("expected AuditPaused = true")
	}
	if !gotMeter.RecordCheck(ctx, "ent-1", entitlements.TierPro, time.Time{}) {
		t.Fatal("expected RecordCheck = true")
	}
	if used, ok := gotMeter.MonthlyUsage(ctx, "ent-1"); !ok || used != 43 {
		t.Fatalf("MonthlyUsage after RecordCheck = (%d, %v), want (43, true)", used, ok)
	}
	r.SetGatewayEventMeter(nil)
	if r.GatewayEventMeter() != nil {
		t.Fatal("expected cleared gateway event meter")
	}

	cat := &stubGatewayPriceCatalog{snap: GatewayPriceSnapshot{
		Version: "v1",
		Fallbacks: []GatewayPriceEntry{{
			Pattern: "acme.extra-model",
			Terms:   gatewaystore.PriceTerms{InputMicrosPer1M: 100, OutputMicrosPer1M: 200},
		}},
	}}
	nilReg.SetGatewayPriceCatalog(cat)
	if nilReg.GatewayPriceCatalog() != nil {
		t.Fatal("expected nil price catalog from nil registry")
	}
	r.SetGatewayPriceCatalog(cat)
	gotCat := r.GatewayPriceCatalog()
	if gotCat == nil {
		t.Fatal("expected registered gateway price catalog")
	}
	if snap := gotCat.Snapshot(); snap.Version != "v1" || len(snap.Fallbacks) != 1 || snap.Fallbacks[0].Pattern != "acme.extra-model" {
		t.Fatalf("unexpected catalog snapshot: %+v", snap)
	}
	r.SetGatewayPriceCatalog(nil)
	if r.GatewayPriceCatalog() != nil {
		t.Fatal("expected cleared gateway price catalog")
	}

	if err := r.RegisterReconcileHook(stubReconcileHook{name: "dormancy"}); err != nil {
		t.Fatal(err)
	}
	if got := r.ReconcileHooks(); len(got) != 1 || got[0].Name() != "dormancy" {
		t.Fatalf("ReconcileHooks = %+v", got)
	}

	if err := r.RegisterWorker(BackgroundWorker{Name: "billing", Run: func(context.Context, chan error) {}}); err != nil {
		t.Fatal(err)
	}
	if got := r.Workers(); len(got) != 1 || got[0].Name != "billing" {
		t.Fatalf("Workers = %+v", got)
	}
}
