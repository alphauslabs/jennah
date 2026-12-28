package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const (
	defaultRateLimiterCacheSize       = 4096
	defaultEnterpriseCacheSize        = 4096
	defaultPolicyCacheTTL             = 5 * time.Second
	defaultBudgetHighWaterRatio       = 0.8
	defaultBudgetInvalidationDebounce = 300 * time.Millisecond
	defaultDenialQueueSize            = 1024
	singleflightLoadTimeout           = 15 * time.Second
)

// hotStoreReader is optionally implemented by *gatewaystore.Store to serve
// hot-path cache misses with bounded staleness.
type hotStoreReader interface {
	ListPoliciesHot(ctx context.Context, enterpriseID string) ([]gatewaystore.Policy, error)
	ListBudgetDefsHot(ctx context.Context, enterpriseID string) ([]gatewaystore.Budget, error)
	ListBudgetUsageHot(ctx context.Context, enterpriseID string, now time.Time) ([]gatewaystore.BudgetUsage, error)
}

// RoleLookup resolves a caller's active membership role in an enterprise.
// authstore.Backend satisfies this interface.
type RoleLookup interface {
	RoleFor(ctx context.Context, userID, enterpriseID string) (string, error)
}

// ApprovalLookup finds and uses the approvals that approval-gated gateway
// policies need. approvals.Backend satisfies this interface.
type ApprovalLookup interface {
	Get(ctx context.Context, enterpriseID, approvalID string) (*approvals.GetResult, error)
	LatestByGatewayAction(ctx context.Context, enterpriseID, digest string) (*approvals.GatewayApproval, error)
	UseGatewayApproval(ctx context.Context, enterpriseID, approvalID, digest string) error
}

// Config wires dependencies and governance rules into Server.
type Config struct {
	// Auth authenticates the calling agentgateway. Nil accepts any caller, for
	// local development only.
	Auth *GatewayAuthenticator
	// Policy holds the static ordered allow/deny and approval-gate rules.
	Policy PolicySet
	// FailureMode controls how ext_authz handles transient storage and extension
	// policy evaluator errors. The zero value and FailureModeDeny fail closed
	// (HTTP 503 on store errors, HTTP 403 on extension errors). FailureModeAllow
	// degrades those errors while keeping auth, cross-enterprise checks, rate
	// limits, static YAML guardrails, header stripping, explicit extension
	// denials, and requireApproval holds enforced.
	FailureMode FailureMode
	// StripAuthHeaders removes incoming authorization and x-api-key headers, and
	// x-goog-api-key when it holds the Jennah credential, from upstream requests
	// so Jennah credentials never leak to model providers.
	StripAuthHeaders bool
	// StripAuthExcludePaths lists path prefixes or globs (for example, "/mcp")
	// where incoming authorization headers are preserved on upstream forwarding.
	StripAuthExcludePaths []string
	// MaxRequestsPerMinute caps requests per minute per enterprise (0 = unlimited).
	MaxRequestsPerMinute int
	// PolicyCacheTTL bounds how long per-enterprise budget usage snapshots stay
	// cached in memory (default 5s). It also serves as the fallback TTL for
	// ConfigCacheTTL when ConfigCacheTTL is unset.
	PolicyCacheTTL time.Duration
	// ConfigCacheTTL bounds how long per-enterprise DB policies and budget
	// definitions stay cached in memory. Defaults to PolicyCacheTTL when <= 0.
	ConfigCacheTTL time.Duration
	// BudgetHighWaterRatio is the budget utilization threshold in (0, 1] at or
	// above which ext_authz bypasses bounded-staleness usage reads. Values out of
	// range default to 0.8.
	BudgetHighWaterRatio float64
	// TelemetryGap tracks node-local allowed LLM calls against ingested OTLP LLM
	// spans and optionally refuses LLM calls under telemetryGapAction: "deny".
	TelemetryGap *TelemetryGapTracker
	// EventRetentionDays controls ExpiresAt stamped on denied audit events
	// (default 90 days).
	EventRetentionDays int
	// EventRetentionDaysFor optionally resolves a per-enterprise audit event
	// retention window in days. When nil or returning <= 0, EventRetentionDays
	// is used.
	EventRetentionDaysFor func(ctx context.Context, enterpriseID string) int
	// EventMeter counts monthly governed gateway events and reports whether
	// storing new GatewayEvents audit rows is currently paused. Nil disables
	// event metering (used by self-hosted servers).
	EventMeter extension.GatewayEventMeter
	// DenialQueueSize bounds the async non-blocking queue that persists denied
	// ext_authz decisions into Store (default 1024).
	DenialQueueSize int

	// Dependencies.
	Signer    *token.Signer
	Keys      authmw.APIKeyResolver
	Roles     RoleLookup
	Approvals ApprovalLookup
	// Requester asks the approvers of a policy about a held tool call. Without it
	// such calls are refused.
	Requester ApprovalRequester
	// MaxApprovalRequestsPerHour limits the approvals each caller causes to be
	// created (0 = unlimited).
	MaxApprovalRequestsPerHour int
	Store                      gatewaystore.Backend
	Extensions                 *extension.Registry
	// Prices tells which models have a price. Nil uses the enterprises' prices in
	// Store, then the built-in table.
	Prices *PriceSource
	// AllowUnpricedModels lets callers covered by a USD budget use models that
	// have no price. Their spend counts as zero, so the budget never stops them.
	AllowUnpricedModels bool
	// EnforcePlan refuses the traffic of an enterprise whose plan stopped
	// including the gateway more than entitlements.GatewayGrace ago, with
	// plan_required (gateway-in-trial). Metered servers only: a self-hosted server
	// has no plans. Plans must be set when it is true.
	EnforcePlan bool
	// Plans tells when an enterprise's plan stopped including the gateway.
	// authstore.Backend satisfies it.
	Plans GatewayPlanLookup
	Now   func() time.Time
}

// GatewayPlanLookup tells when an enterprise's plan stopped including the
// gateway, or the zero time when that is unknown.
type GatewayPlanLookup interface {
	GatewayGraceStart(ctx context.Context, enterpriseID string) (time.Time, error)
}

type usageKey struct {
	scopeKind gatewaystore.BudgetScope
	scopeID   string
	period    gatewaystore.BudgetPeriod
}

type enterpriseConfig struct {
	loadedAt         time.Time
	policies         []Rule
	budgets          []gatewaystore.Budget
	hasEnabledBudget bool
}

type enterpriseUsage struct {
	loadedAt   time.Time
	dayStart   time.Time
	monthStart time.Time
	byKey      map[usageKey]gatewaystore.BudgetUsage
}

type strongUsageState struct {
	highWater     bool
	pendingStrong bool
}

// Server implements envoy.service.auth.v3.AuthorizationServer for agentgateway.
type Server struct {
	authv3.UnimplementedAuthorizationServer

	cfg       Config
	limiterMu sync.Mutex
	limiters  *simplelru.LRU

	asks *askLimiter

	cacheMu     sync.Mutex
	configCache *simplelru.LRU // enterpriseID -> *enterpriseConfig
	usageCache  *simplelru.LRU // enterpriseID -> *enterpriseUsage
	strongUsage *simplelru.LRU // enterpriseID -> strongUsageState
	configGen   uint64
	usageGen    uint64
	configSF    singleflight.Group
	usageSF     singleflight.Group

	denials        chan gatewaystore.Event
	denialDone     chan struct{}
	closeOnce      sync.Once
	droppedDenials atomic.Int64
}

var _ authv3.AuthorizationServer = (*Server)(nil)

// NewServer constructs an ext_authz Server from cfg.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Auth == nil {
		cfg.Auth = NewGatewayAuthenticator(GatewayAuthConfig{})
	}
	if cfg.PolicyCacheTTL <= 0 {
		cfg.PolicyCacheTTL = defaultPolicyCacheTTL
	}
	if cfg.ConfigCacheTTL <= 0 {
		cfg.ConfigCacheTTL = cfg.PolicyCacheTTL
	}
	if math.IsNaN(cfg.BudgetHighWaterRatio) || math.IsInf(cfg.BudgetHighWaterRatio, 0) ||
		cfg.BudgetHighWaterRatio <= 0 || cfg.BudgetHighWaterRatio > 1 {
		cfg.BudgetHighWaterRatio = defaultBudgetHighWaterRatio
	}
	if cfg.Prices == nil {
		cfg.Prices = NewPriceSource(PriceSourceConfig{Store: cfg.Store, CacheTTL: cfg.PolicyCacheTTL, Now: cfg.Now})
	}
	if cfg.EventRetentionDays <= 0 {
		cfg.EventRetentionDays = gatewaystore.DefaultEventRetentionDays
	}
	if cfg.DenialQueueSize <= 0 {
		cfg.DenialQueueSize = defaultDenialQueueSize
	}
	var lru *simplelru.LRU
	if cfg.MaxRequestsPerMinute > 0 {
		var err error
		lru, err = simplelru.NewLRU(defaultRateLimiterCacheSize, nil)
		if err != nil {
			return nil, fmt.Errorf("gateway: rate limiter cache: %w", err)
		}
	}
	configLRU, err := simplelru.NewLRU(defaultEnterpriseCacheSize, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: enterprise config cache: %w", err)
	}
	usageLRU, err := simplelru.NewLRU(defaultEnterpriseCacheSize, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: enterprise usage cache: %w", err)
	}
	strongLRU, err := simplelru.NewLRU(defaultEnterpriseCacheSize, nil)
	if err != nil {
		return nil, fmt.Errorf("gateway: enterprise strong-usage cache: %w", err)
	}
	if cfg.EnforcePlan && cfg.Plans == nil {
		return nil, errors.New("gateway: EnforcePlan needs Plans")
	}
	asks, err := newAskLimiter(cfg.MaxApprovalRequestsPerHour)
	if err != nil {
		return nil, fmt.Errorf("gateway: approval limiter cache: %w", err)
	}
	s := &Server{
		cfg:         cfg,
		asks:        asks,
		limiters:    lru,
		configCache: configLRU,
		usageCache:  usageLRU,
		strongUsage: strongLRU,
	}
	if cfg.Store != nil {
		s.denials = make(chan gatewaystore.Event, cfg.DenialQueueSize)
		s.denialDone = make(chan struct{})
		go s.runDenialWorker()
	}
	return s, nil
}

// Close stops the background denial-logging worker and drains queued events.
// Safe to call multiple times.
func (s *Server) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		if s.denials != nil {
			close(s.denials)
			<-s.denialDone
		}
	})
}

// DroppedDenials returns the number of denied ext_authz audit events dropped
// because the async writer queue was full.
func (s *Server) DroppedDenials() int64 {
	return s.droppedDenials.Load()
}

// InvalidateEnterprise evicts both cached config (policies and budget
// definitions) and cached budget usage for enterpriseID immediately.
func (s *Server) InvalidateEnterprise(enterpriseID string) {
	if s == nil || enterpriseID == "" {
		return
	}
	s.InvalidateEnterpriseConfig(enterpriseID)
	s.InvalidateEnterpriseUsage(enterpriseID)
}

// InvalidateEnterpriseConfig evicts enterpriseID's cached policies and budget
// definitions immediately without disturbing cached budget usage.
func (s *Server) InvalidateEnterpriseConfig(enterpriseID string) {
	if s == nil || s.configCache == nil || enterpriseID == "" {
		return
	}
	s.cacheMu.Lock()
	s.configGen++
	s.configCache.Remove(enterpriseID)
	s.configSF.Forget(enterpriseID)
	s.cacheMu.Unlock()
}

// InvalidateEnterpriseUsage evicts enterpriseID's cached budget usage
// immediately without disturbing cached policies or budget definitions.
func (s *Server) InvalidateEnterpriseUsage(enterpriseID string) {
	if s == nil || s.usageCache == nil || enterpriseID == "" {
		return
	}
	s.cacheMu.Lock()
	s.usageGen++
	s.usageCache.Remove(enterpriseID)
	s.usageSF.Forget(enterpriseID)
	s.cacheMu.Unlock()
}

// InvalidateEnterpriseUsageStrong evicts enterpriseID's cached budget usage
// immediately and marks the next reload to use a strong store read instead of
// bounded staleness, without disturbing cached policies or model prices.
func (s *Server) InvalidateEnterpriseUsageStrong(enterpriseID string) {
	if s == nil || s.usageCache == nil || enterpriseID == "" {
		return
	}
	s.cacheMu.Lock()
	s.usageGen++
	s.usageCache.Remove(enterpriseID)
	s.usageSF.Forget(enterpriseID)
	if s.strongUsage != nil {
		var st strongUsageState
		if v, ok := s.strongUsage.Get(enterpriseID); ok {
			st = v.(strongUsageState)
		}
		st.pendingStrong = true
		s.strongUsage.Add(enterpriseID, st)
	}
	s.cacheMu.Unlock()
}

// Prices returns the price source shared with OTLP ingestion.
func (s *Server) Prices() *PriceSource { return s.cfg.Prices }

// Check evaluates one proxied HTTP/LLM/MCP request from agentgateway.
func (s *Server) Check(ctx context.Context, req *authv3.CheckRequest) (*authv3.CheckResponse, error) {
	gw, err := s.cfg.Auth.Authenticate(ctx)
	if err != nil {
		return nil, err
	}
	if gw.Kind == gatewaystore.TokenKindOTLP {
		return nil, status.Error(codes.PermissionDenied, "OTLP-only tokens cannot authorize inline gateway requests")
	}

	httpReq := req.GetAttributes().GetRequest().GetHttp()
	info := ExtractRequest(httpReq)
	info.GatewayTokenID = gw.TokenID

	if info.AuthToken == "" {
		s.emitAudit(ctx, nil, info, "deny", "missing_credentials", "")
		return deniedResponse(codes.Unauthenticated, typev3.StatusCode_Unauthorized, "authentication_error", "Missing bearer token or API key.", "", ""), nil
	}

	id, err := authmw.ResolveBearer(ctx, s.cfg.Signer, s.cfg.Keys, info.AuthToken)
	if err != nil {
		s.emitAudit(ctx, nil, info, "deny", "invalid_credentials", "")
		return deniedResponse(codes.Unauthenticated, typev3.StatusCode_Unauthorized, "authentication_error", "Invalid or expired Jennah credential.", "", ""), nil
	}

	// Checked before anything of the caller's enterprise is read, spent, or
	// recorded: this gateway has no standing there.
	if gw.EnterpriseID != "" && id.EnterpriseID != gw.EnterpriseID {
		glog.Warningf("gateway ext_authz: gateway token %s of enterprise %s presented a caller of another enterprise", gw.TokenID, gw.EnterpriseID)
		s.emitAudit(ctx, nil, info, "deny", "enterprise_mismatch", "")
		return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "enterprise_mismatch", "The caller credential does not belong to this gateway's enterprise.", "", ""), nil
	}

	// Parsed only now, so an unauthenticated caller never costs a body walk and
	// a rate-limited denial still records the model and tool it was throttled on.
	resolveRequestFacts(req.GetAttributes(), gw.EnterpriseID != "", &info)

	if !s.allowRate(id.EnterpriseID) {
		s.emitAudit(ctx, id, info, "deny", "rate_limited", "")
		if !s.auditPaused(ctx, id.EnterpriseID) {
			s.enqueueDenial(ctx, id, "", info, "", "rate_limited", int32(typev3.StatusCode_TooManyRequests))
		}
		return deniedResponse(codes.ResourceExhausted, typev3.StatusCode_TooManyRequests, "rate_limit_error", "Enterprise gateway request rate limit exceeded.", "", ""), nil
	}

	var failOpenReason string
	recordFailOpen := func(reason string) {
		if failOpenReason == "" {
			failOpenReason = reason
		}
	}

	// After the rate limit, so that an enterprise refused here records at most
	// its rate of refusals.
	if s.cfg.EnforcePlan {
		stopped, err := s.planStopped(ctx, id)
		if err != nil {
			if !s.cfg.FailureMode.IsAllow() {
				return s.storeUnavailable(ctx, id, info, err), nil
			}
			glog.Warningf("gateway ext_authz: fail-open on plan lookup error for enterprise %s: %v", id.EnterpriseID, err)
			recordFailOpen(ReasonFailOpenStoreUnavailable)
		} else if stopped {
			s.emitAudit(ctx, id, info, "deny", ReasonPlanRequired, "")
			if !s.auditPaused(ctx, id.EnterpriseID) {
				s.enqueueDenial(ctx, id, "", info, "", ReasonPlanRequired, int32(typev3.StatusCode_Forbidden))
			}
			return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, ReasonPlanRequired,
				"This enterprise's plan no longer includes the agent gateway. Move to a plan that includes it to restore the gateway.", "", ""), nil
		}
	}

	// Count every authenticated, enterprise-matched check that reached governance
	// evaluation (excluding missing/invalid credentials, enterprise_mismatch,
	// rate_limited, and plan_required).
	var auditPaused bool
	if s.cfg.EventMeter != nil {
		auditPaused = s.cfg.EventMeter.RecordCheck(ctx, id.EnterpriseID, entitlements.Tier(id.Tier), id.TrialEndsAt)
	}

	if info.Invalid != "" {
		s.emitAudit(ctx, id, info, "deny", info.Invalid, "")
		if !auditPaused {
			s.enqueueDenial(ctx, id, "", info, "", info.Invalid, int32(typev3.StatusCode_BadRequest))
		}
		return deniedResponse(codes.InvalidArgument, typev3.StatusCode_BadRequest, "invalid_request_error", invalidRequestMessage(info.Invalid), "", ""), nil
	}

	var role string
	if s.cfg.Roles != nil && id.UserID != "" && id.EnterpriseID != "" {
		if r, rerr := s.cfg.Roles.RoleFor(ctx, id.UserID, id.EnterpriseID); rerr == nil {
			role = r
		}
	}

	var entCfg *enterpriseConfig
	if s.cfg.Store != nil {
		entCfg, err = s.loadEnterpriseConfig(ctx, id.EnterpriseID)
		if err != nil {
			if !s.cfg.FailureMode.IsAllow() {
				return s.storeUnavailable(ctx, id, info, err), nil
			}
			glog.Warningf("gateway ext_authz: fail-open on policy/budget config lookup error for enterprise %s: %v", id.EnterpriseID, err)
			recordFailOpen(ReasonFailOpenStoreUnavailable)
			entCfg = nil
		}
	}

	pIn := PolicyInput{
		EnterpriseID: id.EnterpriseID,
		UserID:       id.UserID,
		Role:         role,
		KeyID:        id.APIKeyID,
		ViaAPIKey:    id.ViaAPIKey,
		Method:       info.Method,
		Path:         info.Path,
		Model:        info.Model,
		MCPMethod:    info.MCPMethod,
		MCPTool:      info.MCPTool,
	}
	var entRules []Rule
	if entCfg != nil {
		entRules = entCfg.policies
	}
	dec := s.cfg.Policy.EvaluateWithDynamic(pIn, entRules)
	if !dec.Allowed {
		s.emitAudit(ctx, id, info, "deny", dec.Reason, dec.PolicyID)
		if !auditPaused {
			s.enqueueDenial(ctx, id, role, info, dec.PolicyID, "policy_denied", int32(typev3.StatusCode_Forbidden))
		}
		return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "policy_denied", dec.Reason, dec.PolicyID, ""), nil
	}

	if s.cfg.Extensions != nil {
		extDec, extErr := s.cfg.Extensions.EvaluatePolicy(ctx, extension.PolicyRequest{
			Identity: id,
			Method:   info.Method,
			Resource: info.Path,
			Attrs: map[string]any{
				"role":       role,
				"model":      info.Model,
				"mcp_method": info.MCPMethod,
				"mcp_tool":   info.MCPTool,
				"policy_id":  dec.PolicyID,
			},
		})
		if extErr != nil {
			if !s.cfg.FailureMode.IsAllow() {
				reason := extDec.Reason
				if reason == "" {
					reason = "denied by extension policy evaluator"
				}
				s.emitAudit(ctx, id, info, "deny", reason, dec.PolicyID)
				if !auditPaused {
					s.enqueueDenial(ctx, id, role, info, dec.PolicyID, reason, int32(typev3.StatusCode_Forbidden))
				}
				return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "policy_denied", reason, dec.PolicyID, ""), nil
			}
			glog.Warningf("gateway ext_authz: fail-open on extension policy evaluator error for enterprise %s: %v", id.EnterpriseID, extErr)
			recordFailOpen(ReasonFailOpenExtensionError)
		} else if !extDec.Allowed {
			reason := extDec.Reason
			if reason == "" {
				reason = "denied by extension policy evaluator"
			}
			s.emitAudit(ctx, id, info, "deny", reason, dec.PolicyID)
			if !auditPaused {
				s.enqueueDenial(ctx, id, role, info, dec.PolicyID, reason, int32(typev3.StatusCode_Forbidden))
			}
			return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "policy_denied", reason, dec.PolicyID, ""), nil
		}
	}

	// Fail-closed token and USD budget check before forwarding upstream.
	if entCfg != nil && entCfg.hasEnabledBudget {
		now := s.cfg.Now().UTC()
		usage, err := s.loadEnterpriseUsage(ctx, id.EnterpriseID, now)
		if err != nil {
			if !s.cfg.FailureMode.IsAllow() {
				return s.storeUnavailable(ctx, id, info, err), nil
			}
			glog.Warningf("gateway ext_authz: fail-open on budget usage lookup error for enterprise %s: %v", id.EnterpriseID, err)
			recordFailOpen(ReasonFailOpenStoreUnavailable)
		} else {
			budgetsWithUsage := assembleBudgetsWithUsage(id.EnterpriseID, entCfg.budgets, usage.byKey, now)
			s.updateHighWater(id.EnterpriseID, budgetsWithUsage)
			if exceeded, msg := checkBudgets(budgetsWithUsage, id); exceeded != nil {
				s.emitAudit(ctx, id, info, "deny", "budget_exceeded", dec.PolicyID)
				if !auditPaused {
					s.enqueueDenial(ctx, id, role, info, dec.PolicyID, "budget_exceeded", int32(typev3.StatusCode_TooManyRequests))
				}
				return deniedResponse(codes.ResourceExhausted, typev3.StatusCode_TooManyRequests, "budget_exceeded", msg, dec.PolicyID, exceeded.BudgetID), nil
			}
		}
		b, msg, err := s.checkPriced(ctx, entCfg.budgets, id, info.Model)
		if err != nil {
			if !s.cfg.FailureMode.IsAllow() {
				return s.storeUnavailable(ctx, id, info, err), nil
			}
			glog.Warningf("gateway ext_authz: fail-open on model price lookup error for enterprise %s: %v", id.EnterpriseID, err)
			recordFailOpen(ReasonFailOpenStoreUnavailable)
		} else if b != nil {
			s.emitAudit(ctx, id, info, "deny", "model_unpriced", dec.PolicyID)
			if !auditPaused {
				s.enqueueDenial(ctx, id, role, info, dec.PolicyID, "model_unpriced", int32(typev3.StatusCode_Forbidden))
			}
			return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "model_unpriced", msg, dec.PolicyID, b.BudgetID), nil
		}
	}

	// Refuse LLM calls before asking approvers when telemetryGapAction is "deny"
	// and this gateway token has prolonged OTLP silence. Non-LLM MCP calls are
	// unaffected.
	if info.Model != "" && s.cfg.TelemetryGap != nil && s.cfg.TelemetryGap.ShouldDenyLLM(id.EnterpriseID, info.GatewayTokenID) {
		s.emitAudit(ctx, id, info, "deny", ReasonTelemetryUnavailable, dec.PolicyID)
		if !auditPaused {
			s.enqueueDenial(ctx, id, role, info, dec.PolicyID, ReasonTelemetryUnavailable, int32(typev3.StatusCode_ServiceUnavailable))
		}
		return deniedResponse(codes.Unavailable, typev3.StatusCode_ServiceUnavailable, ReasonTelemetryUnavailable,
			"OTLP usage telemetry for this gateway is unavailable; refusing new LLM requests until telemetry resumes.", dec.PolicyID, ""), nil
	}

	// Last, so that a call refused for another reason neither asks anyone nor uses
	// an approval.
	if dec.RequireApproval {
		h, admittedBy, err := s.checkApproval(ctx, id, dec, info)
		if err != nil {
			if !auditPaused {
				s.enqueueDenial(ctx, id, role, info, dec.PolicyID, "gateway_store_unavailable", int32(typev3.StatusCode_ServiceUnavailable))
			}
			return s.storeUnavailable(ctx, id, info, err), nil
		}
		if h != nil {
			resp, recorded := holdResponse(h, dec, info)
			s.emitAudit(ctx, id, info, "deny", h.reason, dec.PolicyID)
			if !auditPaused {
				s.enqueueDenial(ctx, id, role, info, dec.PolicyID, h.reason, int32(recorded))
			}
			return resp, nil
		}
		// Recorded here, not left to the gateway's trace, so that an approved call
		// shows in the traffic log even when it fails after this answer or no trace
		// arrives.
		if !auditPaused {
			s.enqueueAdmission(ctx, id, role, info, dec.PolicyID, admittedBy)
		}
	}

	if s.cfg.TelemetryGap != nil && info.Model != "" {
		s.cfg.TelemetryGap.RecordAllowedLLMCall(id.EnterpriseID, info.GatewayTokenID)
	}
	s.emitAudit(ctx, id, info, "allow", failOpenReason, dec.PolicyID)
	return s.allowResponse(id, role, info, dec), nil
}

// ReasonPlanRequired is the reason a call is refused because its enterprise's
// plan stopped including the gateway more than entitlements.GatewayGrace ago.
const ReasonPlanRequired = "plan_required"

// ReasonTelemetryUnavailable is the reason an LLM call is refused when
// gateway.telemetryGapAction is "deny" and OTLP spans have stopped arriving.
const ReasonTelemetryUnavailable = "telemetry_unavailable"

// Audit reasons recorded on allow events when gateway.failureMode: "allow"
// degrades a transient error.
const (
	ReasonFailOpenStoreUnavailable = "fail_open_store_unavailable"
	ReasonFailOpenExtensionError   = "fail_open_extension_error"
)

// planStopped reports whether id's enterprise's gateway traffic is refused for
// its plan. The plan comes from the caller's credential; the grace start is read
// only when the plan lacks the gateway, and served from cpcache when enabled in
// authstore, so an entitled caller costs no read.
func (s *Server) planStopped(ctx context.Context, id *authctx.Identity) (bool, error) {
	st, _ := entitlements.NewState(entitlements.Tier(id.Tier), id.TrialEndsAt)
	if st.Ent().GatewayGovernance {
		return false, nil
	}
	start, err := s.cfg.Plans.GatewayGraceStart(ctx, id.EnterpriseID)
	if err != nil {
		return false, err
	}
	return entitlements.GatewayStopped(st, start, s.cfg.Now()), nil
}

// storeUnavailable fails closed when what the gateway store holds for the
// caller's enterprise cannot be read.
func (s *Server) storeUnavailable(ctx context.Context, id *authctx.Identity, info RequestInfo, err error) *authv3.CheckResponse {
	glog.Errorf("gateway ext_authz: store lookup failed for enterprise %s: %v", id.EnterpriseID, err)
	s.emitAudit(ctx, id, info, "deny", "gateway_store_unavailable", "")
	return deniedResponse(codes.Unavailable, typev3.StatusCode_ServiceUnavailable, "gateway_store_unavailable", "Gateway policy store is temporarily unavailable.", "", "")
}

func (s *Server) listPoliciesForCheck(ctx context.Context, enterpriseID string) ([]gatewaystore.Policy, error) {
	if hr, ok := s.cfg.Store.(hotStoreReader); ok {
		return hr.ListPoliciesHot(ctx, enterpriseID)
	}
	return s.cfg.Store.ListPolicies(ctx, enterpriseID)
}

func (s *Server) listBudgetDefsForCheck(ctx context.Context, enterpriseID string) ([]gatewaystore.Budget, error) {
	if hr, ok := s.cfg.Store.(hotStoreReader); ok {
		return hr.ListBudgetDefsHot(ctx, enterpriseID)
	}
	return s.cfg.Store.ListBudgetDefs(ctx, enterpriseID)
}

func (s *Server) listBudgetUsageForCheck(ctx context.Context, enterpriseID string, now time.Time, strong bool) ([]gatewaystore.BudgetUsage, error) {
	if !strong {
		if hr, ok := s.cfg.Store.(hotStoreReader); ok {
			return hr.ListBudgetUsageHot(ctx, enterpriseID, now)
		}
	}
	return s.cfg.Store.ListBudgetUsage(ctx, enterpriseID, now)
}

func (s *Server) loadEnterpriseConfig(ctx context.Context, enterpriseID string) (*enterpriseConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.cfg.Now().UTC()
	s.cacheMu.Lock()
	if v, ok := s.configCache.Get(enterpriseID); ok {
		ec := v.(*enterpriseConfig)
		if now.Sub(ec.loadedAt) < s.cfg.ConfigCacheTTL {
			s.cacheMu.Unlock()
			return ec, nil
		}
	}
	gen := s.configGen
	s.cacheMu.Unlock()

	ch := s.configSF.DoChan(enterpriseID, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		defer cancel()
		policies, err := s.listPoliciesForCheck(loadCtx, enterpriseID)
		if err != nil {
			return nil, err
		}
		budgets, err := s.listBudgetDefsForCheck(loadCtx, enterpriseID)
		if err != nil {
			return nil, err
		}

		rules := make([]Rule, 0, len(policies))
		for _, p := range policies {
			if !p.Enabled {
				continue
			}
			eff := EffectAllow
			if p.Effect == gatewaystore.EffectDeny {
				eff = EffectDeny
			}
			rules = append(rules, Rule{
				ID:              p.PolicyID,
				Effect:          eff,
				Description:     p.Description,
				Roles:           p.Roles,
				KeyIDs:          p.KeyIDs,
				Models:          p.Models,
				MCPTools:        p.MCPTools,
				Paths:           p.Paths,
				RequireApproval: p.RequireApproval,
				Approval:        p.Approval,
				CaptureDataset:  p.CaptureDataset,
				CaptureBodies:   p.CaptureBodies,
			})
		}

		hasEnabled := false
		for i := range budgets {
			if budgets[i].Enabled {
				hasEnabled = true
				break
			}
		}

		ec := &enterpriseConfig{
			loadedAt:         s.cfg.Now().UTC(),
			policies:         rules,
			budgets:          budgets,
			hasEnabledBudget: hasEnabled,
		}
		s.cacheMu.Lock()
		if s.configGen == gen {
			s.configCache.Add(enterpriseID, ec)
		}
		s.cacheMu.Unlock()
		return ec, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*enterpriseConfig), nil
	}
}

func (s *Server) loadEnterpriseUsage(ctx context.Context, enterpriseID string, now time.Time) (*enterpriseUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dayStart := gatewaystore.WindowStart(now, gatewaystore.PeriodDaily)
	monthStart := gatewaystore.WindowStart(now, gatewaystore.PeriodMonthly)

	s.cacheMu.Lock()
	if v, ok := s.usageCache.Get(enterpriseID); ok {
		eu := v.(*enterpriseUsage)
		if now.Sub(eu.loadedAt) < s.cfg.PolicyCacheTTL &&
			eu.dayStart.Equal(dayStart) &&
			eu.monthStart.Equal(monthStart) {
			s.cacheMu.Unlock()
			return eu, nil
		}
	}
	gen := s.usageGen
	useStrong := false
	if s.strongUsage != nil {
		if v, ok := s.strongUsage.Get(enterpriseID); ok {
			st := v.(strongUsageState)
			useStrong = st.highWater || st.pendingStrong
		}
	}
	s.cacheMu.Unlock()

	ch := s.usageSF.DoChan(enterpriseID, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		defer cancel()
		loadNow := s.cfg.Now().UTC()
		loadDay := gatewaystore.WindowStart(loadNow, gatewaystore.PeriodDaily)
		loadMonth := gatewaystore.WindowStart(loadNow, gatewaystore.PeriodMonthly)
		usages, err := s.listBudgetUsageForCheck(loadCtx, enterpriseID, loadNow, useStrong)
		if err != nil {
			return nil, err
		}
		byKey := make(map[usageKey]gatewaystore.BudgetUsage, len(usages))
		for _, u := range usages {
			byKey[usageKey{u.ScopeKind, u.ScopeID, u.Period}] = u
		}
		eu := &enterpriseUsage{
			loadedAt:   loadNow,
			dayStart:   loadDay,
			monthStart: loadMonth,
			byKey:      byKey,
		}
		s.cacheMu.Lock()
		if s.usageGen == gen {
			s.usageCache.Add(enterpriseID, eu)
			if s.strongUsage != nil {
				if v, ok := s.strongUsage.Get(enterpriseID); ok {
					st := v.(strongUsageState)
					if st.pendingStrong {
						st.pendingStrong = false
						if st.highWater {
							s.strongUsage.Add(enterpriseID, st)
						} else {
							s.strongUsage.Remove(enterpriseID)
						}
					}
				}
			}
		}
		s.cacheMu.Unlock()
		return eu, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*enterpriseUsage), nil
	}
}

func assembleBudgetsWithUsage(enterpriseID string, budgets []gatewaystore.Budget, byKey map[usageKey]gatewaystore.BudgetUsage, now time.Time) []gatewaystore.BudgetWithUsage {
	out := make([]gatewaystore.BudgetWithUsage, 0, len(budgets))
	for _, b := range budgets {
		u, ok := byKey[usageKey{b.ScopeKind, b.ScopeID, b.Period}]
		if !ok {
			u = gatewaystore.BudgetUsage{
				EnterpriseID: enterpriseID,
				ScopeKind:    b.ScopeKind,
				ScopeID:      b.ScopeID,
				Period:       b.Period,
				WindowStart:  gatewaystore.WindowStart(now, b.Period),
			}
		}
		out = append(out, gatewaystore.BudgetWithUsage{Budget: b, Usage: u})
	}
	return out
}

// maxBudgetUtilization returns the highest utilization ratio across all enabled
// budgets in budgets and whether at least one enabled budget was present.
func maxBudgetUtilization(budgets []gatewaystore.BudgetWithUsage) (float64, bool) {
	var maxRatio float64
	var hasEnabled bool
	for i := range budgets {
		bw := &budgets[i]
		b := &bw.Budget
		if !b.Enabled {
			continue
		}
		hasEnabled = true
		if b.MaxTokens > 0 {
			if r := float64(bw.Usage.TotalTokens) / float64(b.MaxTokens); r > maxRatio {
				maxRatio = r
			}
		}
		if b.MaxUSDMicros > 0 {
			if r := float64(bw.Usage.USDMicros) / float64(b.MaxUSDMicros); r > maxRatio {
				maxRatio = r
			}
		}
	}
	return maxRatio, hasEnabled
}

func (s *Server) updateHighWater(enterpriseID string, budgets []gatewaystore.BudgetWithUsage) float64 {
	maxRatio, _ := maxBudgetUtilization(budgets)
	if s == nil || s.strongUsage == nil || enterpriseID == "" {
		return maxRatio
	}
	hw := maxRatio >= s.cfg.BudgetHighWaterRatio
	s.cacheMu.Lock()
	var st strongUsageState
	if v, ok := s.strongUsage.Get(enterpriseID); ok {
		st = v.(strongUsageState)
	}
	st.highWater = hw
	if st.highWater || st.pendingStrong {
		s.strongUsage.Add(enterpriseID, st)
	} else {
		s.strongUsage.Remove(enterpriseID)
	}
	s.cacheMu.Unlock()
	return maxRatio
}

// EvaluateBudgetUtilization computes the maximum utilization ratio across
// enterpriseID's enabled budgets using a strong usage read and updates its
// local high-water tracking. Enterprises without enabled budgets skip usage reads.
func (s *Server) EvaluateBudgetUtilization(ctx context.Context, enterpriseID string) (float64, bool, error) {
	if s == nil || s.cfg.Store == nil || enterpriseID == "" {
		return 0, false, nil
	}
	entCfg, err := s.loadEnterpriseConfig(ctx, enterpriseID)
	if err != nil {
		return 0, false, err
	}
	if !entCfg.hasEnabledBudget {
		s.updateHighWater(enterpriseID, nil)
		return 0, false, nil
	}
	now := s.cfg.Now().UTC()
	usages, err := s.cfg.Store.ListBudgetUsage(ctx, enterpriseID, now)
	if err != nil {
		return 0, false, err
	}
	byKey := make(map[usageKey]gatewaystore.BudgetUsage, len(usages))
	for _, u := range usages {
		byKey[usageKey{u.ScopeKind, u.ScopeID, u.Period}] = u
	}
	budgetsWithUsage := assembleBudgetsWithUsage(enterpriseID, entCfg.budgets, byKey, now)
	maxRatio := s.updateHighWater(enterpriseID, budgetsWithUsage)
	return maxRatio, true, nil
}

func checkBudgets(budgets []gatewaystore.BudgetWithUsage, id *authctx.Identity) (*gatewaystore.Budget, string) {
	for i := range budgets {
		bw := &budgets[i]
		b := &bw.Budget
		if !budgetCovers(b, id) {
			continue
		}
		if b.MaxTokens > 0 && bw.Usage.TotalTokens >= b.MaxTokens {
			return b, fmt.Sprintf("Gateway %s %s token budget %q exhausted (%d / %d tokens).",
				b.ScopeKind, b.Period, b.BudgetID, bw.Usage.TotalTokens, b.MaxTokens)
		}
		if b.MaxUSDMicros > 0 && bw.Usage.USDMicros >= b.MaxUSDMicros {
			return b, fmt.Sprintf("Gateway %s %s USD budget %q exhausted ($%.4f / $%.4f).",
				b.ScopeKind, b.Period, b.BudgetID, float64(bw.Usage.USDMicros)/1e6, float64(b.MaxUSDMicros)/1e6)
		}
	}
	return nil, ""
}

// budgetCovers reports whether an enabled budget applies to the caller.
func budgetCovers(b *gatewaystore.Budget, id *authctx.Identity) bool {
	if !b.Enabled {
		return false
	}
	switch b.ScopeKind {
	case gatewaystore.ScopeEnterprise:
		return true
	case gatewaystore.ScopeAPIKey:
		return id.ViaAPIKey && id.APIKeyID == b.ScopeID
	default:
		return false
	}
}

// checkPriced returns the USD budget that makes a model without a price
// refused, or nil. Such a model's spend would count as zero, so the budget
// could never stop it.
func (s *Server) checkPriced(ctx context.Context, budgets []gatewaystore.Budget, id *authctx.Identity, model string) (*gatewaystore.Budget, string, error) {
	if s.cfg.AllowUnpricedModels || model == "" {
		return nil, "", nil
	}
	for i := range budgets {
		b := &budgets[i]
		if b.MaxUSDMicros <= 0 || !budgetCovers(b, id) {
			continue
		}
		prices, err := s.cfg.Prices.For(ctx, id.EnterpriseID)
		if err != nil {
			return nil, "", err
		}
		if _, origin := prices.Lookup(model); origin != PriceOriginNone {
			return nil, "", nil
		}
		return b, fmt.Sprintf("Model %q has no price in Jennah, so USD budget %q cannot limit it. Use a priced model, or ask an enterprise admin to add its price in the Jennah console or with \"jnh gateway prices set\".",
			model, b.BudgetID), nil
	}
	return nil, "", nil
}

func (s *Server) auditPaused(ctx context.Context, enterpriseID string) bool {
	return s.cfg.EventMeter != nil && enterpriseID != "" && s.cfg.EventMeter.AuditPaused(ctx, enterpriseID)
}

func (s *Server) retentionDays(ctx context.Context, enterpriseID string) int {
	if s.cfg.EventRetentionDaysFor != nil && enterpriseID != "" {
		if days := s.cfg.EventRetentionDaysFor(ctx, enterpriseID); days > 0 {
			return days
		}
	}
	return s.cfg.EventRetentionDays
}

func (s *Server) enqueueDenial(ctx context.Context, id *authctx.Identity, role string, info RequestInfo, policyID, reason string, httpStatus int32) {
	s.enqueueEvent(ctx, id, role, info, policyID, gatewaystore.OutcomeDeny, reason, httpStatus)
}

// enqueueAdmission records that approval approvalID admitted a request. The event
// has no HTTP status, tokens, or cost: the gateway's trace of the call records
// its result, and usage summaries count that one.
func (s *Server) enqueueAdmission(ctx context.Context, id *authctx.Identity, role string, info RequestInfo, policyID, approvalID string) {
	if approvalID == "" {
		return
	}
	s.enqueueEvent(ctx, id, role, info, policyID, gatewaystore.OutcomeAllow, gatewaystore.AdmissionReasonPrefix+approvalID, 0)
}

// enqueueEvent queues an event ext_authz records itself, without blocking the
// check. The queue is bounded; when it is full the event is dropped and counted.
func (s *Server) enqueueEvent(ctx context.Context, id *authctx.Identity, role string, info RequestInfo, policyID string, outcome gatewaystore.Outcome, reason string, httpStatus int32) {
	if s.denials == nil || id == nil || id.EnterpriseID == "" {
		return
	}
	now := s.cfg.Now().UTC()
	authType := "jwt"
	if id.ViaAPIKey {
		authType = "api_key"
	}
	ev := gatewaystore.Event{
		EnterpriseID:   id.EnterpriseID,
		EventID:        uuid.NewString(),
		OccurredAt:     now,
		ActorID:        id.UserID,
		AuthType:       authType,
		KeyID:          id.APIKeyID,
		Role:           role,
		Method:         info.Method,
		Path:           info.Path,
		Model:          info.Model,
		MCPMethod:      info.MCPMethod,
		MCPTool:        info.MCPTool,
		PolicyID:       policyID,
		Outcome:        outcome,
		Reason:         reason,
		HTTPStatus:     httpStatus,
		PricingStatus:  gatewaystore.PricingNotApplicable,
		GatewayTokenID: info.GatewayTokenID,
		ExpiresAt:      now.Add(time.Duration(s.retentionDays(ctx, id.EnterpriseID)) * 24 * time.Hour),
	}
	select {
	case s.denials <- ev:
	default:
		s.droppedDenials.Add(1)
		glog.Warningf("gateway ext_authz: audit queue full; dropped %s event for enterprise %s", outcome, id.EnterpriseID)
	}
}

func (s *Server) runDenialWorker() {
	defer close(s.denialDone)
	for ev := range s.denials {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if _, err := s.cfg.Store.RecordEvent(ctx, ev, false); err != nil {
			glog.Warningf("gateway ext_authz: record denial event failed for enterprise %s: %v", ev.EnterpriseID, err)
		}
		cancel()
	}
}

func (s *Server) allowRate(enterpriseID string) bool {
	if s.limiters == nil || s.cfg.MaxRequestsPerMinute <= 0 {
		return true
	}
	s.limiterMu.Lock()
	defer s.limiterMu.Unlock()
	if v, ok := s.limiters.Get(enterpriseID); ok {
		return v.(*rate.Limiter).Allow()
	}
	perSec := rate.Limit(float64(s.cfg.MaxRequestsPerMinute) / 60.0)
	burst := s.cfg.MaxRequestsPerMinute
	if burst < 1 {
		burst = 1
	}
	lim := rate.NewLimiter(perSec, burst)
	s.limiters.Add(enterpriseID, lim)
	return lim.Allow()
}

func (s *Server) allowResponse(id *authctx.Identity, role string, info RequestInfo, dec Decision) *authv3.CheckResponse {
	authType := "jwt"
	if id.ViaAPIKey {
		authType = "api_key"
	}

	headers := []*corev3.HeaderValueOption{
		setHeader(HeaderOrgID, id.EnterpriseID),
		setHeader(HeaderActorID, id.UserID),
		setHeader(HeaderAuthType, authType),
	}
	remove := []string{
		HeaderApprovalRequired,
	}

	if id.APIKeyID != "" {
		headers = append(headers, setHeader(HeaderKeyID, id.APIKeyID))
	} else {
		remove = append(remove, HeaderKeyID)
	}
	if role != "" {
		headers = append(headers, setHeader(HeaderRole, role))
	} else {
		remove = append(remove, HeaderRole)
	}
	if dec.PolicyID != "" {
		headers = append(headers, setHeader(HeaderPolicyID, dec.PolicyID))
	} else {
		remove = append(remove, HeaderPolicyID)
	}
	if info.Model != "" {
		headers = append(headers, setHeader(HeaderModel, info.Model))
	} else {
		remove = append(remove, HeaderModel)
	}
	if info.MCPTool != "" {
		headers = append(headers, setHeader(HeaderMCPTool, info.MCPTool))
	} else {
		remove = append(remove, HeaderMCPTool)
	}
	if dec.CaptureDataset != "" {
		headers = append(headers, setHeader(HeaderCaptureDataset, dec.CaptureDataset))
	} else {
		remove = append(remove, HeaderCaptureDataset)
	}

	// Client x-jennah-* headers Jennah does not set must not reach upstream.
	injected := make(map[string]bool, len(headers))
	for _, h := range headers {
		injected[h.GetHeader().GetKey()] = true
	}
	for _, name := range info.ClientHeaders {
		if !injected[name] && !slices.Contains(remove, name) {
			remove = append(remove, name)
		}
	}

	if s.cfg.StripAuthHeaders && !pathExcluded(info.Path, s.cfg.StripAuthExcludePaths) {
		remove = append(remove, "authorization", "x-api-key")
		if info.googKeyIsCredential {
			remove = append(remove, headerGoogAPIKey)
		}
	}

	dynMeta, _ := structpb.NewStruct(map[string]any{
		"org_id":          id.EnterpriseID,
		"actor_id":        id.UserID,
		"auth_type":       authType,
		"key_id":          id.APIKeyID,
		"role":            role,
		"policy_id":       dec.PolicyID,
		"model":           info.Model,
		"mcp_tool":        info.MCPTool,
		"capture_dataset": dec.CaptureDataset,
		"capture_bodies":  dec.CaptureBodies,
	})

	return &authv3.CheckResponse{
		Status: &rpcstatus.Status{Code: int32(codes.OK)},
		HttpResponse: &authv3.CheckResponse_OkResponse{
			OkResponse: &authv3.OkHttpResponse{
				Headers:         headers,
				HeadersToRemove: remove,
			},
		},
		DynamicMetadata: dynMeta,
	}
}

// invalidRequestMessage is the client-facing text for a RequestInfo.Invalid reason.
func invalidRequestMessage(reason string) string {
	switch reason {
	case InvalidBody:
		return "Request body is not a single JSON object the gateway can evaluate: it may exceed the proxy's includeRequestBody or maxBufferSize limit, be a batch, or repeat a top-level key."
	case InvalidSourceMissing:
		return "The gateway sent no request information: configure its extAuthz policy with the jennah.request metadata and jennah.request_source context, or with includeRequestBody."
	case InvalidModelMismatch:
		return "The model in the request path does not match the model in the request body."
	default:
		return "Request cannot be evaluated by the gateway."
	}
}

func setHeader(key, value string) *corev3.HeaderValueOption {
	return &corev3.HeaderValueOption{
		Header:       &corev3.HeaderValue{Key: key, Value: value},
		AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
	}
}

func deniedResponse(grpcCode codes.Code, httpStatus typev3.StatusCode, errType, msg, policyID, budgetID string) *authv3.CheckResponse {
	errObj := map[string]any{
		"type":    errType,
		"message": msg,
	}
	if policyID != "" {
		errObj["policy_id"] = policyID
	}
	if budgetID != "" {
		errObj["budget_id"] = budgetID
	}
	return deniedJSON(grpcCode, httpStatus, msg, map[string]any{"error": errObj})
}

// deniedJSON stops a request and answers it with body. It never carries dynamic
// metadata: OTLP ingestion would record the span of a call that was answered with
// HTTP 200 as an allowed one.
func deniedJSON(grpcCode codes.Code, httpStatus typev3.StatusCode, msg string, body any, extra ...*corev3.HeaderValueOption) *authv3.CheckResponse {
	return &authv3.CheckResponse{
		Status: &rpcstatus.Status{Code: int32(grpcCode), Message: msg},
		HttpResponse: &authv3.CheckResponse_DeniedResponse{
			DeniedResponse: &authv3.DeniedHttpResponse{
				Status:  &typev3.HttpStatus{Code: httpStatus},
				Headers: append([]*corev3.HeaderValueOption{setHeader("content-type", "application/json")}, extra...),
				Body:    compactJSON(body),
			},
		},
	}
}

func (s *Server) emitAudit(ctx context.Context, id *authctx.Identity, info RequestInfo, outcome, reason, policyID string) {
	var entID, actorID, keyID string
	if id != nil {
		entID = id.EnterpriseID
		actorID = id.UserID
		keyID = id.APIKeyID
	}
	glog.V(1).Infof("gateway ext_authz: outcome=%s ent=%s actor=%s key=%s method=%s path=%s model=%s mcp_tool=%s policy=%s reason=%q",
		outcome, entID, actorID, keyID, info.Method, info.Path, info.Model, info.MCPTool, policyID, reason)
	if s.cfg.Extensions == nil {
		return
	}
	meta := map[string]string{
		"method": info.Method,
		"path":   info.Path,
	}
	if keyID != "" {
		meta["key_id"] = keyID
	}
	if info.Model != "" {
		meta["model"] = info.Model
	}
	if info.MCPMethod != "" {
		meta["mcp_method"] = info.MCPMethod
	}
	if info.MCPTool != "" {
		meta["mcp_tool"] = info.MCPTool
	}
	if policyID != "" {
		meta["policy_id"] = policyID
	}
	if reason != "" {
		meta["reason"] = reason
	}
	if err := s.cfg.Extensions.EmitAudit(ctx, extension.AuditEvent{
		Timestamp:    s.cfg.Now().UTC(),
		EnterpriseID: entID,
		ActorID:      actorID,
		Action:       "gateway.ext_authz",
		Resource:     info.Path,
		Outcome:      outcome,
		Metadata:     meta,
	}); err != nil {
		glog.Warningf("gateway ext_authz: emit audit failed: %v", err)
	}
}
