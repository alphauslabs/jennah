// Package extension defines server extension hooks so commercial wrappers
// (such as jennah-enterprise) and custom deployments can plug in extra identity
// providers, audit sinks, policy evaluators, interceptors, and gRPC services
// without forking Jennah's core server.
package extension

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/authctx"
	"google.golang.org/grpc"
)

// IdentityProvider authenticates or synchronizes external enterprise identities
// (for example, SAML 2.0, enterprise OIDC, SCIM directory sync, or Ripple).
type IdentityProvider interface {
	// Name returns the unique provider identifier (for example, "saml", "scim", or "ripple").
	Name() string
	// Authenticate validates a raw credential or assertion and returns the
	// resolved caller identity.
	Authenticate(ctx context.Context, credential string) (*authctx.Identity, error)
}

// AuditEvent is a structured governance or data-access audit record emitted by
// Jennah or its gateway integration.
type AuditEvent struct {
	Timestamp    time.Time
	EnterpriseID string
	ActorID      string
	Action       string
	Resource     string
	Outcome      string
	Metadata     map[string]string
}

// AuditSink persists or forwards structured audit events (for example, Postgres
// and S3 JSONL/Parquet in OSS, or SIEM and signed attestation sinks in
// jennah-enterprise).
type AuditSink interface {
	Name() string
	Emit(ctx context.Context, event AuditEvent) error
}

// PolicyRequest describes a governance action evaluated by optional external
// policy engines (for example, OPA/Rego or custom DLP evaluators).
type PolicyRequest struct {
	Identity *authctx.Identity
	Method   string
	Resource string
	Attrs    map[string]any
}

// PolicyDecision is the outcome returned by a PolicyEvaluator.
type PolicyDecision struct {
	Allowed bool
	Reason  string
}

// PolicyEvaluator performs supplemental allow/deny checks on top of Jennah's
// built-in RBAC and scoped selector enforcement.
type PolicyEvaluator interface {
	Name() string
	Evaluate(ctx context.Context, req PolicyRequest) (PolicyDecision, error)
}

// ServiceRegistration pairs a gRPC service descriptor with its implementation.
type ServiceRegistration struct {
	Desc *grpc.ServiceDesc
	Impl any
}

// Registry holds all active server extensions for a running Jennah process.
type Registry struct {
	mu                  sync.RWMutex
	providers           map[string]IdentityProvider
	auditSinks          []AuditSink
	evaluators          []PolicyEvaluator
	interceptors        []grpc.UnaryServerInterceptor
	services            []ServiceRegistration
	onboardNotifiers    []OnboardNotifier
	billingHandler      BillingHandler
	rippleAuth          RippleAuthHandler
	gatewayRetention    GatewayRetentionResolver
	gatewayEventMeter   GatewayEventMeter
	gatewayPriceCatalog GatewayPriceCatalog
	reconcileHooks      []ReconcileHook
	workers             []BackgroundWorker
}

// NewRegistry returns an empty extension Registry.
func NewRegistry() *Registry {
	return &Registry{
		providers: map[string]IdentityProvider{},
	}
}

// RegisterIdentityProvider adds an IdentityProvider keyed by Name().
func (r *Registry) RegisterIdentityProvider(p IdentityProvider) error {
	if p == nil || p.Name() == "" {
		return errors.New("extension: identity provider and name are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[p.Name()]; exists {
		return fmt.Errorf("extension: identity provider %q already registered", p.Name())
	}
	r.providers[p.Name()] = p
	return nil
}

// IdentityProvider looks up a registered IdentityProvider by name.
func (r *Registry) IdentityProvider(name string) (IdentityProvider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[name]
	return p, ok
}

// IdentityProviderNames returns the sorted list of registered provider names.
func (r *Registry) IdentityProviderNames() []string {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.providers))
	for k := range r.providers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// RegisterAuditSink appends an AuditSink to receive emitted audit events.
func (r *Registry) RegisterAuditSink(s AuditSink) error {
	if s == nil || s.Name() == "" {
		return errors.New("extension: audit sink and name are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auditSinks = append(r.auditSinks, s)
	return nil
}

// EmitAudit fans out an AuditEvent to every registered AuditSink and joins any
// sink errors so one failing sink does not suppress the rest.
func (r *Registry) EmitAudit(ctx context.Context, event AuditEvent) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	sinks := append([]AuditSink(nil), r.auditSinks...)
	r.mu.RUnlock()
	var errs []error
	for _, s := range sinks {
		if err := s.Emit(ctx, event); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// RegisterPolicyEvaluator appends a supplemental PolicyEvaluator.
func (r *Registry) RegisterPolicyEvaluator(e PolicyEvaluator) error {
	if e == nil || e.Name() == "" {
		return errors.New("extension: policy evaluator and name are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evaluators = append(r.evaluators, e)
	return nil
}

// EvaluatePolicy runs every registered PolicyEvaluator in registration order.
// It fails closed on the first denial or error and allows when no evaluators
// are registered or all allow.
func (r *Registry) EvaluatePolicy(ctx context.Context, req PolicyRequest) (PolicyDecision, error) {
	if r == nil {
		return PolicyDecision{Allowed: true}, nil
	}
	r.mu.RLock()
	evals := append([]PolicyEvaluator(nil), r.evaluators...)
	r.mu.RUnlock()
	for _, e := range evals {
		dec, err := e.Evaluate(ctx, req)
		if err != nil {
			return PolicyDecision{Allowed: false, Reason: fmt.Sprintf("policy evaluator %q failed", e.Name())}, err
		}
		if !dec.Allowed {
			return dec, nil
		}
	}
	return PolicyDecision{Allowed: true}, nil
}

// RegisterUnaryInterceptor appends a gRPC unary interceptor provided by an extension.
func (r *Registry) RegisterUnaryInterceptor(ic grpc.UnaryServerInterceptor) error {
	if ic == nil {
		return errors.New("extension: nil unary interceptor")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.interceptors = append(r.interceptors, ic)
	return nil
}

// UnaryInterceptors returns a snapshot of registered extension interceptors.
func (r *Registry) UnaryInterceptors() []grpc.UnaryServerInterceptor {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]grpc.UnaryServerInterceptor(nil), r.interceptors...)
}

// RegisterService appends an additional gRPC service registration.
func (r *Registry) RegisterService(reg ServiceRegistration) error {
	if reg.Desc == nil || reg.Impl == nil {
		return errors.New("extension: service descriptor and implementation are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.services = append(r.services, reg)
	return nil
}

// Services returns a snapshot of registered extension gRPC services.
func (r *Registry) Services() []ServiceRegistration {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ServiceRegistration(nil), r.services...)
}
