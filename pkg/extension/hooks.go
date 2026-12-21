package extension

import (
	"context"
	"errors"
	"fmt"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// OnboardEvent describes a newly created enterprise triggered by first sign-in.
type OnboardEvent struct {
	EnterpriseID string
	Email        string
	Provider     string
	Region       string
}

// OnboardNotifier receives best-effort notifications when a new enterprise is
// onboarded (for example, Slack webhook alerts in hosted SaaS deployments).
type OnboardNotifier interface {
	Name() string
	NotifyOnboarded(ctx context.Context, event OnboardEvent) error
}

// BillingHandler handles hosted commercial billing RPCs on BillingService.
// When unset, BillingService answers codes.Unimplemented for these RPCs while
// continuing to serve GetFormationTokenUsage in OSS mode.
type BillingHandler interface {
	ResolveMarketplaceRegistration(ctx context.Context, in *billingpb.ResolveMarketplaceRegistrationRequest) (*billingpb.ResolveMarketplaceRegistrationResponse, error)
	BindMarketplaceRegistration(ctx context.Context, in *billingpb.BindMarketplaceRegistrationRequest) (*billingpb.BindMarketplaceRegistrationResponse, error)
	SetFormationOverageCap(ctx context.Context, in *billingpb.SetFormationOverageCapRequest) (*billingpb.SetFormationOverageCapResponse, error)
	GetBillingState(ctx context.Context, in *billingpb.GetBillingStateRequest) (*billingpb.GetBillingStateResponse, error)
}

// RippleAuthHandler handles optional Ripple password sign-in RPCs on
// AuthService. When unset, AuthService answers codes.Unimplemented for them.
type RippleAuthHandler interface {
	RipplePasswordLogin(ctx context.Context, in *authpb.RipplePasswordLoginRequest) (*authpb.RipplePasswordLoginResponse, error)
	RequestRippleEmailCode(ctx context.Context, in *authpb.RequestRippleEmailCodeRequest) (*authpb.RequestRippleEmailCodeResponse, error)
}

// GatewayRetentionResolver returns the audit event retention window in days for
// enterpriseID. Returning <= 0 falls back to the server's configured
// gateway.eventRetentionDays.
type GatewayRetentionResolver func(ctx context.Context, enterpriseID string) int

// GatewayEventMeter counts monthly governed gateway events per enterprise and
// reports whether persisting new GatewayEvents audit rows is currently paused.
type GatewayEventMeter interface {
	// RecordCheck increments the enterprise's current UTC-month governed event
	// count in process and reports whether persisting new GatewayEvents audit
	// rows is currently paused for that enterprise.
	RecordCheck(ctx context.Context, enterpriseID string, tier entitlements.Tier, trialEndsAt time.Time) (auditPaused bool)

	// AuditPaused reports whether persisting new GatewayEvents audit rows is
	// currently paused for the enterprise (used by OTLPReceiver and status).
	AuditPaused(ctx context.Context, enterpriseID string) bool

	// MonthlyUsage returns the current UTC-month governed event count for the
	// enterprise if known.
	MonthlyUsage(ctx context.Context, enterpriseID string) (used int64, ok bool)
}

// GatewayPriceEntry is one server-level model price supplied by an extension.
type GatewayPriceEntry struct {
	Pattern string
	Terms   gatewaystore.PriceTerms
}

// GatewayPriceSnapshot is an immutable versioned view of extension-supplied
// server-level gateway prices. Overrides apply ahead of built-in defaults
// (and after gateway.modelPricing and enterprise prices). Fallbacks apply
// only when neither enterprise, gateway.modelPricing, nor built-in defaults
// match the requested model.
type GatewayPriceSnapshot struct {
	Version   string
	Overrides []GatewayPriceEntry
	Fallbacks []GatewayPriceEntry
}

// GatewayPriceCatalog supplies optional server-level model prices to the
// gateway. Implementations should return a pre-built immutable snapshot and
// advance Version whenever entries change.
type GatewayPriceCatalog interface {
	Snapshot() GatewayPriceSnapshot
}

// ReconcileHook runs supplemental repair work on each designated lifecycle
// reconciliation sweep tick (for example, finishing overdue enterprise dormancy
// erasures in hosted SaaS deployments).
type ReconcileHook interface {
	Name() string
	Reconcile(ctx context.Context, now time.Time) error
}

// BackgroundWorker is a long-running background loop registered by an extension
// and launched by the server alongside core fleet loops.
type BackgroundWorker struct {
	Name string
	Run  func(ctx context.Context, done chan error)
}

// RegisterOnboardNotifier appends an OnboardNotifier to receive enterprise
// onboarding events.
func (r *Registry) RegisterOnboardNotifier(n OnboardNotifier) error {
	if n == nil || n.Name() == "" {
		return errors.New("extension: onboard notifier and name are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onboardNotifiers = append(r.onboardNotifiers, n)
	return nil
}

// NotifyOnboarded fans out an OnboardEvent to every registered OnboardNotifier
// and joins any errors so one failing notifier does not suppress the rest.
func (r *Registry) NotifyOnboarded(ctx context.Context, event OnboardEvent) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	notifiers := append([]OnboardNotifier(nil), r.onboardNotifiers...)
	r.mu.RUnlock()
	var errs []error
	for _, n := range notifiers {
		if err := n.NotifyOnboarded(ctx, event); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// SetBillingHandler installs or clears the commercial BillingHandler used by
// BillingService. Passing nil resets to the unconfigured OSS default.
func (r *Registry) SetBillingHandler(h BillingHandler) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.billingHandler = h
}

// BillingHandler returns the registered BillingHandler, or nil when none is
// configured.
func (r *Registry) BillingHandler() BillingHandler {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.billingHandler
}

// SetRippleAuthHandler installs or clears the RippleAuthHandler used by
// AuthService. Passing nil resets to the unconfigured OSS default.
func (r *Registry) SetRippleAuthHandler(h RippleAuthHandler) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rippleAuth = h
}

// RippleAuthHandler returns the registered RippleAuthHandler, or nil when none
// is configured.
func (r *Registry) RippleAuthHandler() RippleAuthHandler {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.rippleAuth
}

// SetGatewayRetentionResolver installs or clears the per-enterprise gateway
// audit event retention resolver. Passing nil falls back to the server default.
func (r *Registry) SetGatewayRetentionResolver(fn GatewayRetentionResolver) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gatewayRetention = fn
}

// GatewayRetentionResolver returns the registered GatewayRetentionResolver, or
// nil when none is configured.
func (r *Registry) GatewayRetentionResolver() GatewayRetentionResolver {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.gatewayRetention
}

// SetGatewayEventMeter installs or clears the monthly governed gateway event
// meter. Passing nil disables event metering (used by self-hosted servers).
func (r *Registry) SetGatewayEventMeter(m GatewayEventMeter) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gatewayEventMeter = m
}

// GatewayEventMeter returns the registered GatewayEventMeter, or nil when none
// is configured.
func (r *Registry) GatewayEventMeter() GatewayEventMeter {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.gatewayEventMeter
}

// SetGatewayPriceCatalog installs or clears the extension gateway price
// catalog. Passing nil resets to built-in and configured server prices only.
func (r *Registry) SetGatewayPriceCatalog(c GatewayPriceCatalog) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gatewayPriceCatalog = c
}

// GatewayPriceCatalog returns the registered GatewayPriceCatalog, or nil when
// none is configured.
func (r *Registry) GatewayPriceCatalog() GatewayPriceCatalog {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.gatewayPriceCatalog
}

// RegisterReconcileHook appends a supplemental lifecycle reconciliation hook.
func (r *Registry) RegisterReconcileHook(h ReconcileHook) error {
	if h == nil || h.Name() == "" {
		return errors.New("extension: reconcile hook and name are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reconcileHooks = append(r.reconcileHooks, h)
	return nil
}

// ReconcileHooks returns a snapshot of registered lifecycle reconciliation hooks.
func (r *Registry) ReconcileHooks() []ReconcileHook {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]ReconcileHook(nil), r.reconcileHooks...)
}

// RegisterWorker appends a background worker to be launched during server run.
func (r *Registry) RegisterWorker(w BackgroundWorker) error {
	if w.Name == "" || w.Run == nil {
		return errors.New("extension: worker name and run function are required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workers = append(r.workers, w)
	return nil
}

// Workers returns a snapshot of registered background workers.
func (r *Registry) Workers() []BackgroundWorker {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]BackgroundWorker(nil), r.workers...)
}
