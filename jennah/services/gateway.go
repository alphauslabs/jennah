package services

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// dashboardHotReader is optionally implemented by *gatewaystore.Store to serve
// dashboard cache misses and paginated event reads with bounded staleness.
type dashboardHotReader interface {
	GetUsageHot(ctx context.Context, enterpriseID string, since, until time.Time) (gatewaystore.UsageSummary, error)
	GetUsageAllTimeHot(ctx context.Context, enterpriseID string) (gatewaystore.UsageSummary, error)
	GetUsageDailyRangeHot(ctx context.Context, enterpriseID string, since, until time.Time) (gatewaystore.UsageSummary, error)
	GetEarliestUsageMonthHot(ctx context.Context, enterpriseID string) (string, error)
	GetUsageSeriesHot(ctx context.Context, enterpriseID string, q gatewaystore.UsageSeriesQuery) (gatewaystore.UsageSeries, error)
	ListEventsHot(ctx context.Context, enterpriseID string, filter gatewaystore.EventFilter) (gatewaystore.EventPage, error)
	ListActiveTokenCountHot(ctx context.Context, enterpriseID string) (int32, error)
}

type gatewayService struct {
	gatewaypb.UnimplementedGatewayServiceServer
	appdata   *app.Data
	readCache *gatewayReadCache
}

// NewGateway constructs the gRPC GatewayService implementation.
func NewGateway(_ context.Context, appdata *app.Data) gatewaypb.GatewayServiceServer {
	s := &gatewayService{appdata: appdata}
	cfg := s.resolvedConfig()
	usageTTL := cfg.DashboardUsageCacheTTL
	eventsTTL := cfg.DashboardEventsCacheTTL
	tokenTTL := cfg.TokenCacheTTL
	if appdata == nil {
		usageTTL = 60 * time.Second
		eventsTTL = 15 * time.Second
		tokenTTL = 30 * time.Second
	}
	s.readCache = newGatewayReadCache(usageTTL, eventsTTL, tokenTTL, nil)
	if appdata != nil {
		appdata.GatewayTokenCountInvalidator = s.readCache.InvalidateTokenCount
	}
	return s
}

func (s *gatewayService) requireStore() (gatewaystore.Backend, error) {
	if s.appdata == nil || s.appdata.GatewayStore == nil {
		return nil, status.Error(codes.FailedPrecondition, "Gateway governance storage is not configured on this deployment.")
	}
	return s.appdata.GatewayStore, nil
}

func (s *gatewayService) resolvedConfig() app.ResolvedGatewayConfig {
	if s.appdata == nil {
		return app.ResolvedGatewayConfig{}
	}
	resolved, err := s.appdata.Config.ResolveGateway()
	if err != nil {
		return app.ResolvedGatewayConfig{}
	}
	return resolved
}

func (s *gatewayService) operatorPolicies(cfg app.ResolvedGatewayConfig) []*gatewaypb.GatewayPolicy {
	var out []*gatewaypb.GatewayPolicy
	for i, r := range cfg.Policy.Rules {
		if !r.OperatorEnforced {
			continue
		}
		id := r.ID
		if id == "" {
			id = "operator-rule"
		}
		out = append(out, &gatewaypb.GatewayPolicy{
			PolicyId:           id,
			Priority:           int32(i + 1),
			Enabled:            true,
			Effect:             effectToProto(gatewaystore.Effect(r.Effect)),
			Description:        r.Description,
			Roles:              r.Roles,
			KeyIds:             r.KeyIDs,
			Models:             r.Models,
			McpTools:           r.MCPTools,
			Paths:              r.Paths,
			RequireApproval:    r.RequireApproval,
			Approvers:          r.Approval.Approvers,
			ApprovalQuorum:     policyQuorumToProto(r.Approval.Quorum),
			ApprovalTtlSeconds: int32(r.Approval.TTL / time.Second),
			CaptureDataset:     r.CaptureDataset,
			CaptureBodies:      r.CaptureBodies,
			OperatorEnforced:   true,
		})
	}
	return out
}

func callerIdentity(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok || id == nil {
		return nil, status.Error(codes.Unauthenticated, "authentication required")
	}
	return id, nil
}

func (s *gatewayService) GetGatewayStatus(ctx context.Context, in *gatewaypb.GetGatewayStatusRequest) (*gatewaypb.GetGatewayStatusResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	maxTokens, activeTokens, maxOTLPTokens, activeOTLPTokens, fromCache, cachedAt := s.gatewayTokenCounts(ctx, id.EnterpriseID, in.GetBypassCache())
	cfg := s.resolvedConfig()
	retentionDays := s.eventRetentionDays(ctx, id.EnterpriseID)
	var monthlyEventsLimit, monthlyEventsUsed int64
	var auditStoragePaused bool
	if !s.unmetered() {
		if st, ok := entitlements.From(ctx); ok {
			if m := st.Ent().MaxGatewayEventsPerMonth; m > 0 {
				monthlyEventsLimit = m
			}
		}
		if s.appdata != nil && s.appdata.Extensions != nil {
			if meter := s.appdata.Extensions.GatewayEventMeter(); meter != nil {
				// Call MonthlyUsage before AuditPaused so a cold node's store
				// read warms its in-memory count before checking pause state.
				if used, ok := meter.MonthlyUsage(ctx, id.EnterpriseID); ok {
					monthlyEventsUsed = used
				}
				auditStoragePaused = meter.AuditPaused(ctx, id.EnterpriseID)
			}
		}
	}
	opPolicies := s.operatorPolicies(cfg)
	defEffect := gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW
	if cfg.Policy.DefaultEffect == gateway.EffectDeny {
		defEffect = gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY
	}
	resp := &gatewaypb.GetGatewayStatusResponse{
		Enabled:                   cfg.Enabled,
		OtlpEnabled:               s.appdata != nil && s.appdata.GatewayOTLPEnabled,
		DefaultEffect:             defEffect,
		MaxRequestsPerMinute:      int32(cfg.MaxRequestsPerMinute),
		OperatorPolicyCount:       int32(len(opPolicies)),
		EventRetentionDays:        int32(retentionDays),
		BodyRedactionActive:       s.appdata != nil && s.appdata.GatewayBodyRedaction,
		OperatorPolicies:          opPolicies,
		ControlPlaneEndpoint:      cfg.PublicControlPlaneURL,
		OtlpHttpEndpoint:          cfg.PublicOTLPHTTPURL,
		MaxGatewayTokens:          maxTokens,
		ActiveGatewayTokens:       activeTokens,
		MaxOtlpTokens:             maxOTLPTokens,
		ActiveOtlpTokens:          activeOTLPTokens,
		MonthlyGatewayEventsLimit: monthlyEventsLimit,
		MonthlyGatewayEventsUsed:  monthlyEventsUsed,
		AuditStoragePaused:        auditStoragePaused,
		FromCache:                 fromCache,
	}
	if !cachedAt.IsZero() {
		resp.CachedAt = timestamppb.New(cachedAt)
	}
	return resp, nil
}

// unmetered reports a self-hosted server, which has no plans and so no plan
// limits on gateway tokens.
func (s *gatewayService) unmetered() bool { return s.appdata != nil && s.appdata.Unmetered }

// gatewayTokenCounts returns the caller's plan limits on active inline gateway
// and OTLP sink tokens (0 when no limit applies), how many the enterprise has of
// each kind, and cache freshness metadata. A failed count is logged and shown as
// 0: the status page must not fail over a count.
func (s *gatewayService) gatewayTokenCounts(ctx context.Context, enterpriseID string, bypass bool) (maxGW, activeGW, maxOTLP, activeOTLP int32, fromCache bool, cachedAt time.Time) {
	if st, ok := entitlements.From(ctx); ok && !s.unmetered() {
		if m := st.Ent().MaxGatewayTokens; m > 0 {
			maxGW = int32(m)
		}
		if m := st.Ent().MaxOTLPTokens; m > 0 {
			maxOTLP = int32(m)
		}
	}
	store, err := s.requireStore()
	if err != nil {
		return maxGW, 0, maxOTLP, 0, false, time.Time{}
	}
	counts, fromCache, cachedAt, err := s.readCache.tokenCount.GetOrLoad(ctx, enterpriseID, bypass, func(loadCtx context.Context) (activeTokenCounts, error) {
		if !bypass {
			if hr, ok := store.(interface {
				ListActiveTokenCountsHot(ctx context.Context, enterpriseID string) (int32, int32, error)
			}); ok {
				gwCnt, otlpCnt, err := hr.ListActiveTokenCountsHot(loadCtx, enterpriseID)
				return activeTokenCounts{gateway: gwCnt, otlp: otlpCnt}, err
			}
		}
		rows, err := store.ListTokens(loadCtx, enterpriseID, false)
		if err != nil {
			return activeTokenCounts{}, err
		}
		var out activeTokenCounts
		for _, r := range rows {
			if gatewaystore.NormalizeTokenKind(r.Kind) == gatewaystore.TokenKindOTLP {
				out.otlp++
			} else {
				out.gateway++
			}
		}
		return out, nil
	})
	if err != nil {
		glog.Warningf("GetGatewayStatus: enterprise=%s: count tokens: %v", enterpriseID, err)
		return maxGW, 0, maxOTLP, 0, false, time.Time{}
	}
	return maxGW, counts.gateway, maxOTLP, counts.otlp, fromCache, cachedAt
}

func (s *gatewayService) ListGatewayPolicies(ctx context.Context, _ *gatewaypb.ListGatewayPoliciesRequest) (*gatewaypb.ListGatewayPoliciesResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	rows, err := st.ListPolicies(ctx, id.EnterpriseID)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list gateway policies: %v", err)
	}
	cfg := s.resolvedConfig()
	defEffect := gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW
	if cfg.Policy.DefaultEffect == gateway.EffectDeny {
		defEffect = gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY
	}
	out := make([]*gatewaypb.GatewayPolicy, 0, len(rows))
	for _, r := range rows {
		out = append(out, policyToProto(r))
	}
	return &gatewaypb.ListGatewayPoliciesResponse{
		Policies:         out,
		OperatorPolicies: s.operatorPolicies(cfg),
		DefaultEffect:    defEffect,
	}, nil
}

func (s *gatewayService) UpsertGatewayPolicy(ctx context.Context, in *gatewaypb.UpsertGatewayPolicyRequest) (*gatewaypb.UpsertGatewayPolicyResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot modify gateway policies.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	eff, err := effectFromProto(in.GetEffect())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	quorum, err := policyQuorumFromProto(in.GetApprovalQuorum())
	if err != nil {
		return nil, err
	}
	policy, err := gatewaystore.NormalizePolicy(gatewaystore.Policy{
		EnterpriseID:    id.EnterpriseID,
		PolicyID:        strings.TrimSpace(in.GetPolicyId()),
		Priority:        in.GetPriority(),
		Enabled:         in.GetEnabled(),
		Effect:          eff,
		Description:     strings.TrimSpace(in.GetDescription()),
		Roles:           in.GetRoles(),
		KeyIDs:          in.GetKeyIds(),
		Models:          in.GetModels(),
		MCPTools:        in.GetMcpTools(),
		Paths:           in.GetPaths(),
		RequireApproval: in.GetRequireApproval(),
		Approval: gatewaystore.ApprovalTerms{
			Approvers: in.GetApprovers(),
			Quorum:    quorum,
			TTL:       time.Duration(in.GetApprovalTtlSeconds()) * time.Second,
		},
		CaptureDataset: strings.TrimSpace(in.GetCaptureDataset()),
		CaptureBodies:  in.GetCaptureBodies(),
		CreatedBy:      id.UserID,
	})
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	if err := s.checkApprovers(ctx, id.EnterpriseID, policy.Approval.Approvers); err != nil {
		return nil, err
	}
	saved, err := st.UpsertPolicy(ctx, policy)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidateConfig(id.EnterpriseID)
	return &gatewaypb.UpsertGatewayPolicyResponse{Policy: policyToProto(saved)}, nil
}

// checkApprovers refuses a policy whose approvers the enterprise may not address
// today. Creating the approval checks again, because membership, the allowlist,
// and the plan can change after the policy is saved.
func (s *gatewayService) checkApprovers(ctx context.Context, enterpriseID string, emails []string) error {
	if len(emails) == 0 {
		return nil
	}
	if s.appdata.ApprovalStore == nil {
		return status.Error(codes.FailedPrecondition, "Approvals are not configured on this deployment.")
	}
	for _, email := range emails {
		ok, external, err := s.appdata.ApprovalStore.IsAddressable(ctx, enterpriseID, email)
		if err != nil {
			glog.Errorf("UpsertGatewayPolicy: addressability for ent=%s: %v", enterpriseID, err)
			return status.Error(codes.Internal, "The approvers could not be checked.")
		}
		if !ok {
			return approvalError(&approvals.UnaddressableError{Email: email})
		}
		if external && !externalApproversAllowed(ctx) {
			return approvalError(fmt.Errorf("%w: %s", approvals.ErrExternalApproversNotEntitled, email))
		}
	}
	return nil
}

func (s *gatewayService) DeleteGatewayPolicy(ctx context.Context, in *gatewaypb.DeleteGatewayPolicyRequest) (*gatewaypb.DeleteGatewayPolicyResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot delete gateway policies.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	pid := strings.TrimSpace(in.GetPolicyId())
	if pid == "" {
		return nil, status.Error(codes.InvalidArgument, "policy_id is required")
	}
	deleted, err := st.DeletePolicy(ctx, id.EnterpriseID, pid)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidateConfig(id.EnterpriseID)
	return &gatewaypb.DeleteGatewayPolicyResponse{Deleted: deleted}, nil
}

func (s *gatewayService) ListGatewayBudgets(ctx context.Context, _ *gatewaypb.ListGatewayBudgetsRequest) (*gatewaypb.ListGatewayBudgetsResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	rows, err := st.ListBudgets(ctx, id.EnterpriseID, time.Now().UTC())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list gateway budgets: %v", err)
	}
	out := make([]*gatewaypb.GatewayBudget, 0, len(rows))
	for _, bw := range rows {
		out = append(out, budgetWithUsageToProto(bw))
	}
	return &gatewaypb.ListGatewayBudgetsResponse{Budgets: out}, nil
}

func (s *gatewayService) UpsertGatewayBudget(ctx context.Context, in *gatewaypb.UpsertGatewayBudgetRequest) (*gatewaypb.UpsertGatewayBudgetResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot modify gateway budgets.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	sk, err := scopeFromProto(in.GetScopeKind())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	per, err := periodFromProto(in.GetPeriod())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	saved, err := st.UpsertBudget(ctx, gatewaystore.Budget{
		EnterpriseID: id.EnterpriseID,
		BudgetID:     strings.TrimSpace(in.GetBudgetId()),
		ScopeKind:    sk,
		ScopeID:      strings.TrimSpace(in.GetScopeId()),
		Period:       per,
		MaxTokens:    in.GetMaxTokens(),
		MaxUSDMicros: in.GetMaxUsdMicros(),
		Enabled:      in.GetEnabled(),
	})
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidateConfig(id.EnterpriseID)
	return &gatewaypb.UpsertGatewayBudgetResponse{Budget: budgetToProto(saved, nil)}, nil
}

func (s *gatewayService) DeleteGatewayBudget(ctx context.Context, in *gatewaypb.DeleteGatewayBudgetRequest) (*gatewaypb.DeleteGatewayBudgetResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot delete gateway budgets.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	bid := strings.TrimSpace(in.GetBudgetId())
	if bid == "" {
		return nil, status.Error(codes.InvalidArgument, "budget_id is required")
	}
	deleted, err := st.DeleteBudget(ctx, id.EnterpriseID, bid)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidateConfig(id.EnterpriseID)
	return &gatewaypb.DeleteGatewayBudgetResponse{Deleted: deleted}, nil
}

func (s *gatewayService) ListGatewayEvents(ctx context.Context, in *gatewaypb.ListGatewayEventsRequest) (*gatewaypb.ListGatewayEventsResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	f := gatewaystore.EventFilter{
		PageSize:       int(in.GetPageSize()),
		PageToken:      strings.TrimSpace(in.GetPageToken()),
		Outcome:        outcomeFromProto(in.GetOutcome()),
		Model:          strings.TrimSpace(in.GetModel()),
		MCPTool:        strings.TrimSpace(in.GetMcpTool()),
		KeyID:          strings.TrimSpace(in.GetKeyId()),
		ActorID:        strings.TrimSpace(in.GetActorId()),
		GatewayTokenID: strings.TrimSpace(in.GetGatewayTokenId()),
	}
	if in.GetSince() != nil {
		f.Since = in.GetSince().AsTime().UTC()
	}
	if in.GetUntil() != nil {
		f.Until = in.GetUntil().AsTime().UTC()
	}
	bypass := in.GetBypassCache()
	loadEvents := func(loadCtx context.Context) (*gatewaypb.ListGatewayEventsResponse, error) {
		var (
			page gatewaystore.EventPage
			lerr error
		)
		if !bypass {
			if hr, ok := st.(dashboardHotReader); ok {
				page, lerr = hr.ListEventsHot(loadCtx, id.EnterpriseID, f)
			} else {
				page, lerr = st.ListEvents(loadCtx, id.EnterpriseID, f)
			}
		} else {
			page, lerr = st.ListEvents(loadCtx, id.EnterpriseID, f)
		}
		if lerr != nil {
			return nil, mapGatewayStoreErr(lerr)
		}
		out := make([]*gatewaypb.GatewayEvent, 0, len(page.Events))
		for _, ev := range page.Events {
			out = append(out, eventToProto(ev))
		}
		return &gatewaypb.ListGatewayEventsResponse{
			Events:        out,
			NextPageToken: page.NextPageToken,
		}, nil
	}

	// Paginated calls (non-empty page_token) skip the page-1 LRU cache.
	if f.PageToken != "" {
		resp, err := loadEvents(ctx)
		if err != nil {
			return nil, err
		}
		resp.FromCache = false
		resp.CachedAt = timestamppb.New(s.readCache.now())
		return resp, nil
	}

	cacheKey := eventsCacheKey(id.EnterpriseID, f)
	resp, fromCache, cachedAt, err := s.readCache.events.GetOrLoad(ctx, cacheKey, bypass, loadEvents)
	if err != nil {
		return nil, err
	}
	resp.FromCache = fromCache
	resp.CachedAt = timestamppb.New(cachedAt)
	return resp, nil
}

func (s *gatewayService) eventRetentionDays(ctx context.Context, enterpriseID string) int {
	cfg := s.resolvedConfig()
	retentionDays := cfg.EventRetentionDays
	if !s.unmetered() && s.appdata != nil && s.appdata.Extensions != nil {
		if fn := s.appdata.Extensions.GatewayRetentionResolver(); fn != nil {
			if days := fn(ctx, enterpriseID); days > 0 {
				retentionDays = days
			}
		}
	}
	return retentionDays
}

const maxSeriesFilterItems = 100

func parseUTCMonthParam(raw string) (time.Time, time.Time, error) {
	if len(raw) != 7 || raw[4] != '-' {
		return time.Time{}, time.Time{}, status.Errorf(codes.InvalidArgument, "month %q must be in YYYY-MM format", raw)
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6} {
		if raw[i] < '0' || raw[i] > '9' {
			return time.Time{}, time.Time{}, status.Errorf(codes.InvalidArgument, "month %q must be in YYYY-MM format", raw)
		}
	}
	t, err := time.Parse("2006-01", raw)
	if err != nil {
		return time.Time{}, time.Time{}, status.Errorf(codes.InvalidArgument, "month %q must be a valid UTC calendar month (YYYY-MM)", raw)
	}
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0), nil
}

func shortCallerID(id string) string {
	s := strings.TrimSpace(id)
	if len(s) <= 12 {
		return s
	}
	return s[:8] + "..."
}

func (s *gatewayService) loadIdentityMaps(ctx context.Context, enterpriseID string) (map[string]*authstore.Member, map[string]*authstore.Member, map[string]*authstore.APIKey, bool) {
	if s.appdata == nil || s.appdata.AuthStore == nil {
		return nil, nil, nil, false
	}
	members, merr := s.appdata.AuthStore.ListMembers(ctx, enterpriseID)
	if merr != nil {
		glog.Warningf("gateway usage: list members enterprise=%s: %v", enterpriseID, merr)
	}
	keys, kerr := s.appdata.AuthStore.ListAPIKeys(ctx, enterpriseID)
	if kerr != nil {
		glog.Warningf("gateway usage: list api keys enterprise=%s: %v", enterpriseID, kerr)
	}
	if merr != nil && kerr != nil {
		return nil, nil, nil, false
	}
	memberByID := make(map[string]*authstore.Member, len(members))
	memberByEmail := make(map[string]*authstore.Member, len(members))
	for _, m := range members {
		if m == nil {
			continue
		}
		memberByID[m.UserID] = m
		if em := strings.ToLower(strings.TrimSpace(m.Email)); em != "" {
			memberByEmail[em] = m
		}
	}
	keyByID := make(map[string]*authstore.APIKey, len(keys))
	for _, k := range keys {
		if k == nil {
			continue
		}
		keyByID[k.KeyID] = k
	}
	return memberByID, memberByEmail, keyByID, true
}

func (s *gatewayService) buildUserUsage(ctx context.Context, enterpriseID string, byKey []gatewaystore.KeyUsage, byActor []gatewaystore.ActorUsage) []*gatewaypb.GatewayUserUsage {
	if len(byKey) == 0 && len(byActor) == 0 {
		return nil
	}
	memberByID, memberByEmail, keyByID, _ := s.loadIdentityMaps(ctx, enterpriseID)

	users := map[string]*gatewaypb.GatewayUserUsage{}
	getOrCreate := func(userKey, userID, displayName, kind string) *gatewaypb.GatewayUserUsage {
		u := users[userKey]
		if u == nil {
			u = &gatewaypb.GatewayUserUsage{
				UserKey:     userKey,
				UserId:      userID,
				DisplayName: displayName,
				Kind:        kind,
			}
			users[userKey] = u
		}
		return u
	}
	addSource := func(u *gatewaypb.GatewayUserUsage, src *gatewaypb.GatewayUserUsageSource, unpricedReqs int64) {
		u.RequestCount += src.RequestCount
		u.InputTokens += src.InputTokens
		u.OutputTokens += src.OutputTokens
		u.CachedTokens += src.CachedTokens
		u.CacheWriteTokens += src.CacheWriteTokens
		u.TotalTokens += src.TotalTokens
		u.UsdMicros += src.UsdMicros
		u.UnpricedRequests += unpricedReqs
		if src.HasUnpriced {
			u.HasUnpriced = true
		}
		u.Sources = append(u.Sources, src)
	}

	for _, k := range byKey {
		var (
			userKey, userID, displayName, kind, keyLabel string
			keyRevoked                                   bool
		)
		meta := keyByID[k.KeyID]
		if meta != nil {
			keyLabel = meta.Label
			keyRevoked = !meta.RevokedAt.IsZero()
		}
		if meta != nil && strings.TrimSpace(meta.CreatedByUserID) != "" {
			creator := strings.TrimSpace(meta.CreatedByUserID)
			userKey = "user:" + creator
			userID = creator
			if m := memberByID[creator]; m != nil {
				kind = "member"
				displayName = strings.TrimSpace(m.Email)
				if displayName == "" {
					displayName = shortCallerID(creator)
				}
			} else {
				kind = "former_member"
				displayName = shortCallerID(creator)
			}
		} else {
			userKey = "key:" + k.KeyID
			kind = "unattributed_key"
			if strings.TrimSpace(keyLabel) != "" {
				displayName = strings.TrimSpace(keyLabel)
			} else {
				displayName = shortCallerID(k.KeyID)
			}
		}
		u := getOrCreate(userKey, userID, displayName, kind)
		addSource(u, &gatewaypb.GatewayUserUsageSource{
			Kind:             "api_key",
			KeyId:            k.KeyID,
			KeyLabel:         keyLabel,
			KeyRevoked:       keyRevoked,
			RequestCount:     k.RequestCount,
			InputTokens:      k.InputTokens,
			OutputTokens:     k.OutputTokens,
			CachedTokens:     k.CachedTokens,
			CacheWriteTokens: k.CacheWriteTokens,
			TotalTokens:      k.TotalTokens,
			UsdMicros:        k.USDMicros,
			HasUnpriced:      k.HasUnpriced,
		}, k.UnpricedRequests)
	}

	for _, a := range byActor {
		var userKey, userID, displayName, kind string
		m := memberByID[a.ActorID]
		if m == nil {
			m = memberByEmail[strings.ToLower(strings.TrimSpace(a.ActorID))]
		}
		if m != nil {
			userKey = "user:" + m.UserID
			userID = m.UserID
			kind = "member"
			displayName = strings.TrimSpace(m.Email)
			if displayName == "" {
				displayName = shortCallerID(m.UserID)
			}
		} else {
			userKey = "actor:" + strings.ToLower(strings.TrimSpace(a.ActorID))
			kind = "external_actor"
			displayName = a.ActorID
		}
		u := getOrCreate(userKey, userID, displayName, kind)
		addSource(u, &gatewaypb.GatewayUserUsageSource{
			Kind:             "actor",
			ActorId:          a.ActorID,
			AuthType:         a.AuthType,
			RequestCount:     a.RequestCount,
			InputTokens:      a.InputTokens,
			OutputTokens:     a.OutputTokens,
			CachedTokens:     a.CachedTokens,
			CacheWriteTokens: a.CacheWriteTokens,
			TotalTokens:      a.TotalTokens,
			UsdMicros:        a.USDMicros,
			HasUnpriced:      a.HasUnpriced,
		}, a.UnpricedRequests)
	}

	out := make([]*gatewaypb.GatewayUserUsage, 0, len(users))
	for _, u := range users {
		sort.Slice(u.Sources, func(i, j int) bool {
			si, sj := u.Sources[i], u.Sources[j]
			if si.UsdMicros != sj.UsdMicros {
				return si.UsdMicros > sj.UsdMicros
			}
			if si.TotalTokens != sj.TotalTokens {
				return si.TotalTokens > sj.TotalTokens
			}
			if si.Kind != sj.Kind {
				return si.Kind < sj.Kind
			}
			if si.Kind == "api_key" {
				return si.KeyId < sj.KeyId
			}
			if si.ActorId != sj.ActorId {
				return si.ActorId < sj.ActorId
			}
			return si.AuthType < sj.AuthType
		})
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool {
		ui, uj := out[i], out[j]
		if ui.UsdMicros != uj.UsdMicros {
			return ui.UsdMicros > uj.UsdMicros
		}
		if ui.TotalTokens != uj.TotalTokens {
			return ui.TotalTokens > uj.TotalTokens
		}
		if ui.DisplayName != uj.DisplayName {
			return ui.DisplayName < uj.DisplayName
		}
		return ui.UserKey < uj.UserKey
	})
	return out
}

func (s *gatewayService) GetGatewayUsage(ctx context.Context, in *gatewaypb.GetGatewayUsageRequest) (*gatewaypb.GetGatewayUsageResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	allTime := in.GetAllTime()
	month := strings.TrimSpace(in.GetMonth())
	var since, until, monthSince, monthUntil time.Time
	switch {
	case month != "":
		if allTime || in.GetSince() != nil || in.GetUntil() != nil {
			return nil, status.Error(codes.InvalidArgument, "month cannot be combined with all_time, since, or until")
		}
		monthSince, monthUntil, err = parseUTCMonthParam(month)
		if err != nil {
			return nil, err
		}
	case allTime:
		if in.GetSince() != nil || in.GetUntil() != nil {
			return nil, status.Error(codes.InvalidArgument, "all_time cannot be combined with since or until")
		}
	default:
		if in.GetSince() != nil {
			since = in.GetSince().AsTime().UTC()
		}
		if in.GetUntil() != nil {
			until = in.GetUntil().AsTime().UTC()
		}
		if !since.IsZero() && !until.IsZero() && !since.Before(until) {
			return nil, status.Error(codes.InvalidArgument, "since must be before until")
		}
	}
	now := s.readCache.now().UTC()
	retDays := s.eventRetentionDays(ctx, id.EnterpriseID)
	if retDays <= 0 {
		retDays = gatewaystore.DefaultEventRetentionDays
	}
	retentionCutoff := now.AddDate(0, 0, -retDays)
	useDailyRange := !allTime && month == "" &&
		!since.IsZero() &&
		since.Equal(gatewaystore.WindowStart(since, gatewaystore.PeriodDaily)) &&
		(until.IsZero() || until.Equal(gatewaystore.WindowStart(until, gatewaystore.PeriodDaily))) &&
		since.Before(retentionCutoff)

	bypass := in.GetBypassCache()
	cacheKey := usageCacheKey(id.EnterpriseID, allTime, month, since, until, now)
	resp, fromCache, cachedAt, err := s.readCache.usage.GetOrLoad(ctx, cacheKey, bypass, func(loadCtx context.Context) (*gatewaypb.GetGatewayUsageResponse, error) {
		var (
			sum           gatewaystore.UsageSummary
			earliestMonth string
			lerr          error
		)
		hr, isHot := st.(dashboardHotReader)
		switch {
		case allTime:
			if !bypass && isHot {
				sum, lerr = hr.GetUsageAllTimeHot(loadCtx, id.EnterpriseID)
			} else {
				sum, lerr = st.GetUsageAllTime(loadCtx, id.EnterpriseID)
			}
		case month != "":
			if !bypass && isHot {
				sum, lerr = hr.GetUsageDailyRangeHot(loadCtx, id.EnterpriseID, monthSince, monthUntil)
			} else {
				sum, lerr = st.GetUsageDailyRange(loadCtx, id.EnterpriseID, monthSince, monthUntil)
			}
		case useDailyRange:
			if !bypass && isHot {
				sum, lerr = hr.GetUsageDailyRangeHot(loadCtx, id.EnterpriseID, since, until)
			} else {
				sum, lerr = st.GetUsageDailyRange(loadCtx, id.EnterpriseID, since, until)
			}
		default:
			if !bypass && isHot {
				sum, lerr = hr.GetUsageHot(loadCtx, id.EnterpriseID, since, until)
			} else {
				sum, lerr = st.GetUsage(loadCtx, id.EnterpriseID, since, until)
			}
		}
		if lerr != nil {
			return nil, mapGatewayStoreErr(lerr)
		}
		if !bypass && isHot {
			earliestMonth, lerr = hr.GetEarliestUsageMonthHot(loadCtx, id.EnterpriseID)
		} else {
			earliestMonth, lerr = st.GetEarliestUsageMonth(loadCtx, id.EnterpriseID)
		}
		if lerr != nil {
			return nil, mapGatewayStoreErr(lerr)
		}
		byModel := make([]*gatewaypb.GatewayModelUsage, 0, len(sum.ByModel))
		for _, m := range sum.ByModel {
			byModel = append(byModel, &gatewaypb.GatewayModelUsage{
				Model:            m.Model,
				RequestCount:     m.RequestCount,
				InputTokens:      m.InputTokens,
				OutputTokens:     m.OutputTokens,
				CachedTokens:     m.CachedTokens,
				CacheWriteTokens: m.CacheWriteTokens,
				UsdMicros:        m.USDMicros,
				HasUnpriced:      m.HasUnpriced,
			})
		}
		byKey := make([]*gatewaypb.GatewayKeyUsage, 0, len(sum.ByKey))
		for _, k := range sum.ByKey {
			byKey = append(byKey, &gatewaypb.GatewayKeyUsage{
				KeyId:            k.KeyID,
				RequestCount:     k.RequestCount,
				TotalTokens:      k.TotalTokens,
				UsdMicros:        k.USDMicros,
				InputTokens:      k.InputTokens,
				OutputTokens:     k.OutputTokens,
				CachedTokens:     k.CachedTokens,
				CacheWriteTokens: k.CacheWriteTokens,
				HasUnpriced:      k.HasUnpriced,
			})
		}
		byActor := make([]*gatewaypb.GatewayActorUsage, 0, len(sum.ByActor))
		for _, a := range sum.ByActor {
			byActor = append(byActor, &gatewaypb.GatewayActorUsage{
				ActorId:          a.ActorID,
				AuthType:         a.AuthType,
				RequestCount:     a.RequestCount,
				TotalTokens:      a.TotalTokens,
				UsdMicros:        a.USDMicros,
				InputTokens:      a.InputTokens,
				OutputTokens:     a.OutputTokens,
				CachedTokens:     a.CachedTokens,
				CacheWriteTokens: a.CacheWriteTokens,
				HasUnpriced:      a.HasUnpriced,
			})
		}
		byGateway := make([]*gatewaypb.GatewayTokenUsage, 0, len(sum.ByGateway))
		for _, g := range sum.ByGateway {
			actors := make([]*gatewaypb.GatewayTokenActorRef, 0, len(g.Actors))
			for _, ref := range g.Actors {
				actors = append(actors, &gatewaypb.GatewayTokenActorRef{
					ActorId:  ref.ActorID,
					AuthType: ref.AuthType,
				})
			}
			byGateway = append(byGateway, &gatewaypb.GatewayTokenUsage{
				GatewayTokenId:   g.GatewayTokenID,
				RequestCount:     g.RequestCount,
				AllowedRequests:  g.AllowedRequests,
				DeniedRequests:   g.DeniedRequests,
				ErrorRequests:    g.ErrorRequests,
				InputTokens:      g.InputTokens,
				OutputTokens:     g.OutputTokens,
				CachedTokens:     g.CachedTokens,
				CacheWriteTokens: g.CacheWriteTokens,
				TotalTokens:      g.TotalTokens,
				UsdMicros:        g.USDMicros,
				HasUnpriced:      g.HasUnpriced,
				Models:           g.Models,
				McpTools:         g.MCPTools,
				KeyIds:           g.KeyIDs,
				Actors:           actors,
			})
		}
		byUser := s.buildUserUsage(loadCtx, id.EnterpriseID, sum.ByKey, sum.ByActor)
		out := &gatewaypb.GetGatewayUsageResponse{
			TotalRequests:    sum.TotalRequests,
			AllowedRequests:  sum.AllowedRequests,
			DeniedRequests:   sum.DeniedRequests,
			ErrorRequests:    sum.ErrorRequests,
			InputTokens:      sum.InputTokens,
			OutputTokens:     sum.OutputTokens,
			CachedTokens:     sum.CachedTokens,
			CacheWriteTokens: sum.CacheWriteTokens,
			TotalTokens:      sum.TotalTokens,
			UsdMicros:        sum.USDMicros,
			UnpricedRequests: sum.UnpricedRequests,
			ByModel:          byModel,
			ByKey:            byKey,
			ByActor:          byActor,
			ByGateway:        byGateway,
			ByUser:           byUser,
			EarliestMonth:    earliestMonth,
		}
		if !sum.Since.IsZero() {
			out.Since = timestamppb.New(sum.Since)
		}
		if !sum.Until.IsZero() {
			out.Until = timestamppb.New(sum.Until)
		}
		return out, nil
	})
	if err != nil {
		return nil, err
	}
	resp.FromCache = fromCache
	resp.CachedAt = timestamppb.New(cachedAt)
	return resp, nil
}

func (s *gatewayService) GetGatewayUsageSeries(ctx context.Context, in *gatewaypb.GetGatewayUsageSeriesRequest) (*gatewaypb.GetGatewayUsageSeriesResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	var gran gatewaystore.UsageGranularity
	var pbGran gatewaypb.GatewayUsageGranularity
	switch in.GetGranularity() {
	case gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_UNSPECIFIED,
		gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY:
		gran = gatewaystore.GranularityDaily
		pbGran = gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY
	case gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY:
		gran = gatewaystore.GranularityMonthly
		pbGran = gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY
	default:
		return nil, status.Errorf(codes.InvalidArgument, "unsupported granularity: %v", in.GetGranularity())
	}
	if len(in.GetKeyIds()) > maxSeriesFilterItems {
		return nil, status.Errorf(codes.InvalidArgument, "key_ids cannot exceed %d entries", maxSeriesFilterItems)
	}
	if len(in.GetActorIds()) > maxSeriesFilterItems {
		return nil, status.Errorf(codes.InvalidArgument, "actor_ids cannot exceed %d entries", maxSeriesFilterItems)
	}
	userID := strings.TrimSpace(in.GetUserId())
	model := strings.TrimSpace(in.GetModel())
	keyID := strings.TrimSpace(in.GetKeyId())
	actorID := strings.TrimSpace(in.GetActorId())
	hasExplicitCaller := keyID != "" || len(in.GetKeyIds()) > 0 || actorID != "" || len(in.GetActorIds()) > 0
	if userID != "" && hasExplicitCaller {
		return nil, status.Error(codes.InvalidArgument, "user_id cannot be combined with key_id, key_ids, actor_id, or actor_ids")
	}
	if model != "" && (actorID != "" || len(in.GetActorIds()) > 0 || userID != "") {
		return nil, status.Error(codes.InvalidArgument, "model filter cannot be combined with actor or user filters")
	}
	var since, until time.Time
	if in.GetSince() != nil {
		since = in.GetSince().AsTime().UTC()
	}
	if in.GetUntil() != nil {
		until = in.GetUntil().AsTime().UTC()
	}
	callerKeyIDs := canonicalizeCacheList(keyID, in.GetKeyIds(), false)
	callerActorIDs := canonicalizeCacheList(actorID, in.GetActorIds(), true)
	bypass := in.GetBypassCache()
	cacheKey := usageSeriesCacheKey(id.EnterpriseID, gran, since, until, model, userID, callerKeyIDs, callerActorIDs, s.readCache.now())
	resp, fromCache, cachedAt, err := s.readCache.series.GetOrLoad(ctx, cacheKey, bypass, func(loadCtx context.Context) (*gatewaypb.GetGatewayUsageSeriesResponse, error) {
		q := gatewaystore.UsageSeriesQuery{
			Granularity: gran,
			Since:       since,
			Until:       until,
			Model:       model,
			KeyIDs:      callerKeyIDs,
			ActorIDs:    callerActorIDs,
		}
		if userID != "" {
			memberByID, _, keyByID, _ := s.loadIdentityMaps(loadCtx, id.EnterpriseID)
			var resolvedKeys []string
			for _, k := range keyByID {
				if k != nil && strings.TrimSpace(k.CreatedByUserID) == userID {
					resolvedKeys = append(resolvedKeys, k.KeyID)
				}
			}
			resolvedActors := []string{strings.ToLower(userID)}
			if m := memberByID[userID]; m != nil {
				if em := strings.ToLower(strings.TrimSpace(m.Email)); em != "" {
					resolvedActors = append(resolvedActors, em)
				}
			}
			q.KeyIDs = resolvedKeys
			q.ActorIDs = resolvedActors
		}
		var (
			series gatewaystore.UsageSeries
			lerr   error
		)
		if !bypass {
			if hr, ok := st.(dashboardHotReader); ok {
				series, lerr = hr.GetUsageSeriesHot(loadCtx, id.EnterpriseID, q)
			} else {
				series, lerr = st.GetUsageSeries(loadCtx, id.EnterpriseID, q)
			}
		} else {
			series, lerr = st.GetUsageSeries(loadCtx, id.EnterpriseID, q)
		}
		if lerr != nil {
			return nil, mapGatewayStoreErr(lerr)
		}
		buckets := make([]*gatewaypb.GatewayUsageBucket, 0, len(series.Buckets))
		for _, b := range series.Buckets {
			buckets = append(buckets, &gatewaypb.GatewayUsageBucket{
				BucketStart:      timestamppb.New(b.BucketStart),
				TotalRequests:    b.TotalRequests,
				AllowedRequests:  b.AllowedRequests,
				DeniedRequests:   b.DeniedRequests,
				ErrorRequests:    b.ErrorRequests,
				UnpricedRequests: b.UnpricedRequests,
				InputTokens:      b.InputTokens,
				OutputTokens:     b.OutputTokens,
				CachedTokens:     b.CachedTokens,
				CacheWriteTokens: b.CacheWriteTokens,
				TotalTokens:      b.TotalTokens,
				UsdMicros:        b.USDMicros,
			})
		}
		return &gatewaypb.GetGatewayUsageSeriesResponse{
			Granularity: pbGran,
			Since:       timestamppb.New(series.Since),
			Until:       timestamppb.New(series.Until),
			Buckets:     buckets,
		}, nil
	})
	if err != nil {
		return nil, err
	}
	resp.FromCache = fromCache
	resp.CachedAt = timestamppb.New(cachedAt)
	return resp, nil
}

// CreateGatewayToken mints a token for one remote agentgateway. The raw token is
// returned here and never again: only its hash is stored.
func (s *gatewayService) CreateGatewayToken(ctx context.Context, in *gatewaypb.CreateGatewayTokenRequest) (*gatewaypb.CreateGatewayTokenResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot create gateway tokens.")
	}
	kind, err := tokenKindFromProto(in.GetKind())
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if !s.unmetered() {
		if err := checkGatewayTokenLimit(ctx, st, id.EnterpriseID, kind); err != nil {
			return nil, err
		}
	}
	raw, hash, last4, err := token.GenerateGatewayToken()
	if err != nil {
		glog.Errorf("CreateGatewayToken: enterprise=%s: generate: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to create the gateway token.")
	}
	saved, err := st.CreateToken(ctx, gatewaystore.GatewayToken{
		EnterpriseID: id.EnterpriseID,
		TokenID:      uuid.NewString(),
		Name:         strings.TrimSpace(in.GetName()),
		TokenHash:    hash,
		Last4:        last4,
		Kind:         kind,
		CreatedBy:    id.UserID,
	})
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.readCache.InvalidateTokenCount(id.EnterpriseID)
	glog.Infof("CreateGatewayToken: enterprise=%s token=%s kind=%s by=%s", id.EnterpriseID, saved.TokenID, saved.Kind, id.UserID)
	return &gatewaypb.CreateGatewayTokenResponse{Token: gatewayTokenToProto(saved), RawToken: raw}, nil
}

// ListGatewayTokens returns the enterprise's gateway tokens as metadata, never the
// raw token or its hash.
func (s *gatewayService) ListGatewayTokens(ctx context.Context, in *gatewaypb.ListGatewayTokensRequest) (*gatewaypb.ListGatewayTokensResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	rows, err := st.ListTokens(ctx, id.EnterpriseID, in.GetIncludeRevoked())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list gateway tokens: %v", err)
	}
	out := make([]*gatewaypb.GatewayToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, gatewayTokenToProto(r))
	}
	return &gatewaypb.ListGatewayTokensResponse{Tokens: out}, nil
}

// RevokeGatewayToken revokes a token of the caller's enterprise. It applies to the
// next call on this node, and on other nodes once their cached copy expires.
// Revoked is false when the token is unknown or was already revoked.
func (s *gatewayService) RevokeGatewayToken(ctx context.Context, in *gatewaypb.RevokeGatewayTokenRequest) (*gatewaypb.RevokeGatewayTokenResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot revoke gateway tokens.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	tid := strings.TrimSpace(in.GetTokenId())
	if tid == "" {
		return nil, status.Error(codes.InvalidArgument, "token_id is required")
	}
	revoked, err := st.RevokeToken(ctx, id.EnterpriseID, tid)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	// Even when already revoked: another node may have done it.
	s.invalidateToken(id.EnterpriseID, tid)
	if revoked {
		glog.Infof("RevokeGatewayToken: enterprise=%s token=%s by=%s", id.EnterpriseID, tid, id.UserID)
	}
	return &gatewaypb.RevokeGatewayTokenResponse{Revoked: revoked}, nil
}

func (s *gatewayService) invalidateConfig(enterpriseID string) {
	if s.appdata == nil {
		return
	}
	if s.appdata.GatewayServer != nil {
		s.appdata.GatewayServer.InvalidateEnterpriseConfig(enterpriseID)
	}
	s.publishInvalidation("config", enterpriseID, "")
}

func (s *gatewayService) invalidateToken(enterpriseID, tokenID string) {
	s.readCache.InvalidateTokenCount(enterpriseID)
	if s.appdata == nil {
		return
	}
	if s.appdata.GatewayAuth != nil {
		s.appdata.GatewayAuth.InvalidateToken(enterpriseID, tokenID)
	}
	s.publishInvalidation("token", enterpriseID, tokenID)
}

func (s *gatewayService) publishInvalidation(kind, enterpriseID, tokenID string) {
	if s.appdata != nil && s.appdata.GatewayInvalidatePublisher != nil {
		s.appdata.GatewayInvalidatePublisher(kind, enterpriseID, tokenID)
	}
}

func tokenKindFromProto(k gatewaypb.GatewayTokenKind) (string, error) {
	switch k {
	case gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_UNSPECIFIED,
		gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY:
		return gatewaystore.TokenKindGateway, nil
	case gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP:
		return gatewaystore.TokenKindOTLP, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "unknown gateway token kind %v", k)
	}
}

func tokenKindToProto(raw string) gatewaypb.GatewayTokenKind {
	if gatewaystore.NormalizeTokenKind(raw) == gatewaystore.TokenKindOTLP {
		return gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP
	}
	return gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY
}

func gatewayTokenToProto(t gatewaystore.GatewayToken) *gatewaypb.GatewayToken {
	out := &gatewaypb.GatewayToken{
		TokenId:         t.TokenID,
		Name:            t.Name,
		Last4:           t.Last4,
		Kind:            tokenKindToProto(t.Kind),
		CreatedBy:       t.CreatedBy,
		LastSeenVersion: t.LastSeenVersion,
	}
	if !t.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(t.CreatedAt)
	}
	if !t.LastUsedAt.IsZero() {
		out.LastUsedAt = timestamppb.New(t.LastUsedAt)
	}
	if !t.RevokedAt.IsZero() {
		out.RevokedAt = timestamppb.New(t.RevokedAt)
	}
	return out
}

func mapGatewayStoreErr(err error) error {
	switch {
	case errors.Is(err, gatewaystore.ErrInvalidRule):
		// The console and CLI show this, so keep only the part that says what to fix.
		return status.Error(codes.InvalidArgument, strings.TrimPrefix(err.Error(), gatewaystore.ErrInvalidRule.Error()+": "))
	case errors.Is(err, gatewaystore.ErrPriceLimit):
		return status.Errorf(codes.FailedPrecondition, "This enterprise already has %d prices. Delete one, or use a pattern that covers several models.", gatewaystore.MaxPricesPerEnterprise)
	case errors.Is(err, gatewaystore.ErrBudgetConflict):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, gatewaystore.ErrPolicyNotFound), errors.Is(err, gatewaystore.ErrBudgetNotFound):
		return status.Error(codes.NotFound, err.Error())
	default:
		return status.Errorf(codes.Internal, "%v", err)
	}
}

func effectToProto(e gatewaystore.Effect) gatewaypb.GatewayEffect {
	switch e {
	case gatewaystore.EffectAllow:
		return gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW
	case gatewaystore.EffectDeny:
		return gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY
	default:
		return gatewaypb.GatewayEffect_GATEWAY_EFFECT_UNSPECIFIED
	}
}

func effectFromProto(e gatewaypb.GatewayEffect) (gatewaystore.Effect, error) {
	switch e {
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW:
		return gatewaystore.EffectAllow, nil
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY:
		return gatewaystore.EffectDeny, nil
	default:
		return "", errors.New("effect must be GATEWAY_EFFECT_ALLOW or GATEWAY_EFFECT_DENY")
	}
}

func scopeFromProto(sk gatewaypb.GatewayBudgetScope) (gatewaystore.BudgetScope, error) {
	switch sk {
	case gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE:
		return gatewaystore.ScopeEnterprise, nil
	case gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY:
		return gatewaystore.ScopeAPIKey, nil
	default:
		return "", errors.New("scope_kind must be ENTERPRISE or API_KEY")
	}
}

func scopeToProto(sk gatewaystore.BudgetScope) gatewaypb.GatewayBudgetScope {
	switch sk {
	case gatewaystore.ScopeEnterprise:
		return gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE
	case gatewaystore.ScopeAPIKey:
		return gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY
	default:
		return gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_UNSPECIFIED
	}
}

func periodFromProto(p gatewaypb.GatewayBudgetPeriod) (gatewaystore.BudgetPeriod, error) {
	switch p {
	case gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY:
		return gatewaystore.PeriodDaily, nil
	case gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY:
		return gatewaystore.PeriodMonthly, nil
	default:
		return "", errors.New("period must be DAILY or MONTHLY")
	}
}

func periodToProto(p gatewaystore.BudgetPeriod) gatewaypb.GatewayBudgetPeriod {
	switch p {
	case gatewaystore.PeriodDaily:
		return gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY
	case gatewaystore.PeriodMonthly:
		return gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY
	default:
		return gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_UNSPECIFIED
	}
}

func outcomeFromProto(o gatewaypb.GatewayOutcome) gatewaystore.Outcome {
	switch o {
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW:
		return gatewaystore.OutcomeAllow
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY:
		return gatewaystore.OutcomeDeny
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR:
		return gatewaystore.OutcomeError
	default:
		return ""
	}
}

func outcomeToProto(o gatewaystore.Outcome) gatewaypb.GatewayOutcome {
	switch o {
	case gatewaystore.OutcomeAllow:
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW
	case gatewaystore.OutcomeDeny:
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY
	case gatewaystore.OutcomeError:
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR
	default:
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_UNSPECIFIED
	}
}

func pricingStatusToProto(p gatewaystore.PricingStatus) gatewaypb.GatewayPricingStatus {
	switch p {
	case gatewaystore.PricingPriced:
		return gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_PRICED
	case gatewaystore.PricingUnpriced:
		return gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_UNPRICED
	case gatewaystore.PricingNotApplicable:
		return gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_NOT_APPLICABLE
	default:
		return gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_UNSPECIFIED
	}
}

// policyQuorumFromProto refuses a rule this build does not know, so that it is
// never saved as any one.
func policyQuorumFromProto(q gatewaypb.GatewayApprovalQuorum) (string, error) {
	switch q {
	case gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_UNSPECIFIED:
		return "", nil
	case gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ANY_ONE:
		return approvals.QuorumAnyOne, nil
	case gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL:
		return approvals.QuorumAll, nil
	default:
		return "", status.Errorf(codes.InvalidArgument, "Approval quorum %v is not one this platform accepts.", q)
	}
}

func policyQuorumToProto(q string) gatewaypb.GatewayApprovalQuorum {
	switch q {
	case approvals.QuorumAnyOne:
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ANY_ONE
	case approvals.QuorumAll:
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL
	default:
		return gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_UNSPECIFIED
	}
}

func policyToProto(p gatewaystore.Policy) *gatewaypb.GatewayPolicy {
	out := &gatewaypb.GatewayPolicy{
		PolicyId:           p.PolicyID,
		Priority:           p.Priority,
		Enabled:            p.Enabled,
		Effect:             effectToProto(p.Effect),
		Description:        p.Description,
		Roles:              p.Roles,
		KeyIds:             p.KeyIDs,
		Models:             p.Models,
		McpTools:           p.MCPTools,
		Paths:              p.Paths,
		RequireApproval:    p.RequireApproval,
		Approvers:          p.Approval.Approvers,
		ApprovalQuorum:     policyQuorumToProto(p.Approval.Quorum),
		ApprovalTtlSeconds: int32(p.Approval.TTL / time.Second),
		CaptureDataset:     p.CaptureDataset,
		CaptureBodies:      p.CaptureBodies,
		CreatedBy:          p.CreatedBy,
	}
	if !p.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(p.CreatedAt)
	}
	if !p.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(p.UpdatedAt)
	}
	return out
}

func budgetWithUsageToProto(bw gatewaystore.BudgetWithUsage) *gatewaypb.GatewayBudget {
	return budgetToProto(bw.Budget, &bw.Usage)
}

func budgetToProto(b gatewaystore.Budget, u *gatewaystore.BudgetUsage) *gatewaypb.GatewayBudget {
	out := &gatewaypb.GatewayBudget{
		BudgetId:     b.BudgetID,
		ScopeKind:    scopeToProto(b.ScopeKind),
		ScopeId:      b.ScopeID,
		Period:       periodToProto(b.Period),
		MaxTokens:    b.MaxTokens,
		MaxUsdMicros: b.MaxUSDMicros,
		Enabled:      b.Enabled,
	}
	if u != nil {
		pu := &gatewaypb.GatewayBudgetUsage{
			InputTokens:      u.InputTokens,
			OutputTokens:     u.OutputTokens,
			CachedTokens:     u.CachedTokens,
			CacheWriteTokens: u.CacheWriteTokens,
			TotalTokens:      u.TotalTokens,
			UsdMicros:        u.USDMicros,
			RequestCount:     u.RequestCount,
		}
		if !u.WindowStart.IsZero() {
			pu.WindowStart = timestamppb.New(u.WindowStart)
		}
		if !u.UpdatedAt.IsZero() {
			pu.UpdatedAt = timestamppb.New(u.UpdatedAt)
		}
		out.CurrentUsage = pu
	}
	if !b.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(b.CreatedAt)
	}
	if !b.UpdatedAt.IsZero() {
		out.UpdatedAt = timestamppb.New(b.UpdatedAt)
	}
	return out
}

func eventToProto(ev gatewaystore.Event) *gatewaypb.GatewayEvent {
	out := &gatewaypb.GatewayEvent{
		EventId:          ev.EventID,
		TraceId:          ev.TraceID,
		SpanId:           ev.SpanID,
		ActorId:          ev.ActorID,
		AuthType:         ev.AuthType,
		KeyId:            ev.KeyID,
		Role:             ev.Role,
		Method:           ev.Method,
		Path:             ev.Path,
		Model:            ev.Model,
		McpMethod:        ev.MCPMethod,
		McpTool:          ev.MCPTool,
		PolicyId:         ev.PolicyID,
		Outcome:          outcomeToProto(ev.Outcome),
		Reason:           ev.Reason,
		HttpStatus:       ev.HTTPStatus,
		LatencyMs:        ev.LatencyMS,
		InputTokens:      ev.InputTokens,
		OutputTokens:     ev.OutputTokens,
		CachedTokens:     ev.CachedTokens,
		CacheWriteTokens: ev.CacheWriteTokens,
		UsdMicros:        ev.USDMicros,
		PricingStatus:    pricingStatusToProto(ev.PricingStatus),
		CaptureDataset:   ev.CaptureDataset,
		GatewayTokenId:   ev.GatewayTokenID,
	}
	if !ev.OccurredAt.IsZero() {
		out.OccurredAt = timestamppb.New(ev.OccurredAt)
	}
	return out
}

// checkGatewayTokenLimit refuses a new token when the enterprise already has as
// many active (not revoked) tokens of that kind as its plan allows. Revoking one
// frees its place. Two creates racing past the count can pass the limit by one,
// which is accepted: the limit is commercial, not a safety bound.
func checkGatewayTokenLimit(ctx context.Context, st gatewaystore.Backend, enterpriseID, kind string) error {
	normKind := gatewaystore.NormalizeTokenKind(kind)
	limitKey := entitlements.LimitGatewayTokens
	label := "gateway tokens"
	limitFn := func(e entitlements.Entitlements) int64 { return e.MaxGatewayTokens }
	if normKind == gatewaystore.TokenKindOTLP {
		limitKey = entitlements.LimitOTLPTokens
		label = "OTLP sink tokens"
		limitFn = func(e entitlements.Entitlements) int64 { return e.MaxOTLPTokens }
	}
	err := checkCeiling(ctx, limitKey, limitFn,
		func(ctx context.Context) (int64, error) {
			active, err := st.ListTokens(ctx, enterpriseID, false)
			if err != nil {
				return 0, err
			}
			var count int64
			for _, t := range active {
				if gatewaystore.NormalizeTokenKind(t.Kind) == normKind {
					count++
				}
			}
			return count, nil
		}, label)
	if err == nil {
		return nil
	}
	// Named with the plan, so that the console and jnh can say which plan to move to.
	state, _ := entitlements.From(ctx)
	return status.Errorf(codes.ResourceExhausted,
		"The %s plan allows %d active %s. Revoke one, or move to a plan with more.",
		planName(state.Tier), limitFn(state.Ent()), label)
}

// planName is a tier as the pricing page names it.
func planName(t entitlements.Tier) string {
	s := string(t)
	if s == "" {
		return "current"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
