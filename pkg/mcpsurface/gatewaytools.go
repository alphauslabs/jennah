package mcpsurface

// Read-only Agent Gateway tools: status, governance policies, remote gateway
// token metadata, token and USD budgets, model pricing, usage analytics, and
// audit events. Every gateway tool is read-only and authorized server-side by
// the caller's credential (gateway.policies:read, gateway.budgets:read, and
// gateway.events:read). No gateway mutation tool is published on MCP.

import (
	"context"
	"fmt"
	"strings"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultGatewayEventsLimit = 20
	maxGatewayEventsLimit     = 100
	defaultGatewayUsageTop    = 20
	maxGatewayUsageTop        = 100
)

func formatUSDMicros(micros int64) string {
	return fmt.Sprintf("$%.4f", float64(micros)/1_000_000)
}

func parseRFC3339Opt(field, raw string) (*timestamppb.Timestamp, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return nil, fmt.Errorf("%s %q must be an RFC 3339 timestamp (for example 2026-11-01T00:00:00Z)", field, v)
	}
	return timestamppb.New(t), nil
}

func gatewayEffectLabel(e gatewaypb.GatewayEffect) string {
	switch e {
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW:
		return "allow"
	case gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY:
		return "deny"
	default:
		return ""
	}
}

func gatewayApprovalQuorumLabel(q gatewaypb.GatewayApprovalQuorum) string {
	switch q {
	case gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ANY_ONE:
		return "any_one"
	case gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL:
		return "all"
	default:
		return ""
	}
}

func gatewayBudgetScopeLabel(s gatewaypb.GatewayBudgetScope) string {
	switch s {
	case gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE:
		return "enterprise"
	case gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY:
		return "api_key"
	default:
		return "unknown"
	}
}

func gatewayBudgetPeriodLabel(p gatewaypb.GatewayBudgetPeriod) string {
	switch p {
	case gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY:
		return "daily"
	case gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY:
		return "monthly"
	default:
		return "unknown"
	}
}

func gatewayPriceSourceLabel(s gatewaypb.GatewayPriceSource) string {
	switch s {
	case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE:
		return "enterprise"
	case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER:
		return "server"
	case gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_BUILT_IN:
		return "built_in"
	default:
		return ""
	}
}

func gatewayOutcomeLabel(o gatewaypb.GatewayOutcome) string {
	switch o {
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW:
		return "allow"
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY:
		return "deny"
	case gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR:
		return "error"
	default:
		return "unknown"
	}
}

func gatewayOutcomeOf(s string) (gatewaypb.GatewayOutcome, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "allow":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ALLOW, true
	case "deny":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY, true
	case "error":
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_ERROR, true
	default:
		return gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_UNSPECIFIED, false
	}
}

func gatewayPricingStatusLabel(s gatewaypb.GatewayPricingStatus) string {
	switch s {
	case gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_PRICED:
		return "priced"
	case gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_UNPRICED:
		return "unpriced"
	case gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_NOT_APPLICABLE:
		return "not_applicable"
	default:
		return ""
	}
}

// --- status -----------------------------------------------------------------

type GatewayStatusOutput struct {
	Enabled                   bool   `json:"enabled"`
	OTLPEnabled               bool   `json:"otlpEnabled"`
	DefaultEffect             string `json:"defaultEffect,omitempty"`
	MaxRequestsPerMinute      int32  `json:"maxRequestsPerMinute"`
	OperatorPolicyCount       int32  `json:"operatorPolicyCount"`
	EventRetentionDays        int32  `json:"eventRetentionDays"`
	BodyRedactionActive       bool   `json:"bodyRedactionActive"`
	ControlPlaneEndpoint      string `json:"controlPlaneEndpoint,omitempty"`
	ActiveGatewayTokens       int32  `json:"activeGatewayTokens"`
	MaxGatewayTokens          int32  `json:"maxGatewayTokens"`
	MonthlyGatewayEventsUsed  int64  `json:"monthlyGatewayEventsUsed"`
	MonthlyGatewayEventsLimit int64  `json:"monthlyGatewayEventsLimit"`
	AuditStoragePaused        bool   `json:"auditStoragePaused"`
}

func (s *surface) getGatewayStatus(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, GatewayStatusOutput, error) {
	r, err := s.b.GetGatewayStatus(ctx)
	if err != nil {
		return nil, GatewayStatusOutput{}, toolError("get gateway status", err)
	}
	return nil, GatewayStatusOutput{
		Enabled:                   r.GetEnabled(),
		OTLPEnabled:               r.GetOtlpEnabled(),
		DefaultEffect:             gatewayEffectLabel(r.GetDefaultEffect()),
		MaxRequestsPerMinute:      r.GetMaxRequestsPerMinute(),
		OperatorPolicyCount:       r.GetOperatorPolicyCount(),
		EventRetentionDays:        r.GetEventRetentionDays(),
		BodyRedactionActive:       r.GetBodyRedactionActive(),
		ControlPlaneEndpoint:      r.GetControlPlaneEndpoint(),
		ActiveGatewayTokens:       r.GetActiveGatewayTokens(),
		MaxGatewayTokens:          r.GetMaxGatewayTokens(),
		MonthlyGatewayEventsUsed:  r.GetMonthlyGatewayEventsUsed(),
		MonthlyGatewayEventsLimit: r.GetMonthlyGatewayEventsLimit(),
		AuditStoragePaused:        r.GetAuditStoragePaused(),
	}, nil
}

// --- policies ---------------------------------------------------------------

type GatewayPolicyInfo struct {
	PolicyID           string   `json:"policyId"`
	Priority           int32    `json:"priority"`
	Enabled            bool     `json:"enabled"`
	Effect             string   `json:"effect"`
	Description        string   `json:"description,omitempty"`
	Roles              []string `json:"roles,omitempty"`
	KeyIDs             []string `json:"keyIds,omitempty"`
	Models             []string `json:"models,omitempty"`
	MCPTools           []string `json:"mcpTools,omitempty"`
	Paths              []string `json:"paths,omitempty"`
	RequireApproval    bool     `json:"requireApproval"`
	Approvers          []string `json:"approvers,omitempty"`
	ApprovalQuorum     string   `json:"approvalQuorum,omitempty"`
	ApprovalTTLSeconds int32    `json:"approvalTtlSeconds,omitempty"`
	CaptureDataset     string   `json:"captureDataset,omitempty"`
	CaptureBodies      bool     `json:"captureBodies"`
	OperatorEnforced   bool     `json:"operatorEnforced"`
}

type ListGatewayPoliciesOutput struct {
	DefaultEffect    string              `json:"defaultEffect,omitempty"`
	OperatorPolicies []GatewayPolicyInfo `json:"operatorPolicies"`
	Policies         []GatewayPolicyInfo `json:"policies"`
}

func gatewayPolicyFromProto(p *gatewaypb.GatewayPolicy) GatewayPolicyInfo {
	return GatewayPolicyInfo{
		PolicyID:           p.GetPolicyId(),
		Priority:           p.GetPriority(),
		Enabled:            p.GetEnabled(),
		Effect:             gatewayEffectLabel(p.GetEffect()),
		Description:        p.GetDescription(),
		Roles:              p.GetRoles(),
		KeyIDs:             p.GetKeyIds(),
		Models:             p.GetModels(),
		MCPTools:           p.GetMcpTools(),
		Paths:              p.GetPaths(),
		RequireApproval:    p.GetRequireApproval(),
		Approvers:          p.GetApprovers(),
		ApprovalQuorum:     gatewayApprovalQuorumLabel(p.GetApprovalQuorum()),
		ApprovalTTLSeconds: p.GetApprovalTtlSeconds(),
		CaptureDataset:     p.GetCaptureDataset(),
		CaptureBodies:      p.GetCaptureBodies(),
		OperatorEnforced:   p.GetOperatorEnforced(),
	}
}

func (s *surface) listGatewayPolicies(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListGatewayPoliciesOutput, error) {
	r, err := s.b.ListGatewayPolicies(ctx)
	if err != nil {
		return nil, ListGatewayPoliciesOutput{}, toolError("list gateway policies", err)
	}
	out := ListGatewayPoliciesOutput{
		DefaultEffect:    gatewayEffectLabel(r.GetDefaultEffect()),
		OperatorPolicies: make([]GatewayPolicyInfo, 0, len(r.GetOperatorPolicies())),
		Policies:         make([]GatewayPolicyInfo, 0, len(r.GetPolicies())),
	}
	for _, p := range r.GetOperatorPolicies() {
		info := gatewayPolicyFromProto(p)
		info.OperatorEnforced = true
		out.OperatorPolicies = append(out.OperatorPolicies, info)
	}
	for _, p := range r.GetPolicies() {
		out.Policies = append(out.Policies, gatewayPolicyFromProto(p))
	}
	return nil, out, nil
}

// --- tokens -----------------------------------------------------------------

type ListGatewayTokensInput struct {
	IncludeRevoked bool `json:"includeRevoked,omitempty" jsonschema:"include revoked remote gateway tokens; defaults to false"`
}

type GatewayTokenInfo struct {
	TokenID    string `json:"tokenId"`
	Name       string `json:"name"`
	Last4      string `json:"last4"`
	CreatedBy  string `json:"createdBy,omitempty"`
	CreatedAt  string `json:"createdAt,omitempty"`
	LastUsedAt string `json:"lastUsedAt,omitempty"`
	RevokedAt  string `json:"revokedAt,omitempty"`
}

type ListGatewayTokensOutput struct {
	Tokens []GatewayTokenInfo `json:"tokens"`
}

func (s *surface) listGatewayTokens(ctx context.Context, _ *mcp.CallToolRequest, in ListGatewayTokensInput) (*mcp.CallToolResult, ListGatewayTokensOutput, error) {
	r, err := s.b.ListGatewayTokens(ctx, &gatewaypb.ListGatewayTokensRequest{
		IncludeRevoked: in.IncludeRevoked,
	})
	if err != nil {
		return nil, ListGatewayTokensOutput{}, toolError("list gateway tokens", err)
	}
	out := ListGatewayTokensOutput{Tokens: make([]GatewayTokenInfo, 0, len(r.GetTokens()))}
	for _, t := range r.GetTokens() {
		out.Tokens = append(out.Tokens, GatewayTokenInfo{
			TokenID:    t.GetTokenId(),
			Name:       t.GetName(),
			Last4:      t.GetLast4(),
			CreatedBy:  t.GetCreatedBy(),
			CreatedAt:  formatTimestamp(t.GetCreatedAt()),
			LastUsedAt: formatTimestamp(t.GetLastUsedAt()),
			RevokedAt:  formatTimestamp(t.GetRevokedAt()),
		})
	}
	return nil, out, nil
}

// --- budgets ----------------------------------------------------------------

type GatewayBudgetUsageInfo struct {
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CachedTokens int64  `json:"cachedTokens"`
	TotalTokens  int64  `json:"totalTokens"`
	USDMicros    int64  `json:"usdMicros"`
	USD          string `json:"usd"`
	RequestCount int64  `json:"requestCount"`
	WindowStart  string `json:"windowStart,omitempty"`
	UpdatedAt    string `json:"updatedAt,omitempty"`
}

type GatewayBudgetInfo struct {
	BudgetID     string                  `json:"budgetId"`
	ScopeKind    string                  `json:"scopeKind"`
	ScopeID      string                  `json:"scopeId,omitempty"`
	Period       string                  `json:"period"`
	MaxTokens    int64                   `json:"maxTokens"`
	MaxUSDMicros int64                   `json:"maxUsdMicros"`
	MaxUSD       string                  `json:"maxUsd,omitempty"`
	Enabled      bool                    `json:"enabled"`
	CurrentUsage *GatewayBudgetUsageInfo `json:"currentUsage,omitempty"`
}

type ListGatewayBudgetsOutput struct {
	Budgets []GatewayBudgetInfo `json:"budgets"`
}

func (s *surface) listGatewayBudgets(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListGatewayBudgetsOutput, error) {
	r, err := s.b.ListGatewayBudgets(ctx)
	if err != nil {
		return nil, ListGatewayBudgetsOutput{}, toolError("list gateway budgets", err)
	}
	out := ListGatewayBudgetsOutput{Budgets: make([]GatewayBudgetInfo, 0, len(r.GetBudgets()))}
	for _, b := range r.GetBudgets() {
		info := GatewayBudgetInfo{
			BudgetID:     b.GetBudgetId(),
			ScopeKind:    gatewayBudgetScopeLabel(b.GetScopeKind()),
			ScopeID:      b.GetScopeId(),
			Period:       gatewayBudgetPeriodLabel(b.GetPeriod()),
			MaxTokens:    b.GetMaxTokens(),
			MaxUSDMicros: b.GetMaxUsdMicros(),
			Enabled:      b.GetEnabled(),
		}
		if b.GetMaxUsdMicros() > 0 {
			info.MaxUSD = formatUSDMicros(b.GetMaxUsdMicros())
		}
		if u := b.GetCurrentUsage(); u != nil {
			info.CurrentUsage = &GatewayBudgetUsageInfo{
				InputTokens:  u.GetInputTokens(),
				OutputTokens: u.GetOutputTokens(),
				CachedTokens: u.GetCachedTokens(),
				TotalTokens:  u.GetTotalTokens(),
				USDMicros:    u.GetUsdMicros(),
				USD:          formatUSDMicros(u.GetUsdMicros()),
				RequestCount: u.GetRequestCount(),
				WindowStart:  formatTimestamp(u.GetWindowStart()),
				UpdatedAt:    formatTimestamp(u.GetUpdatedAt()),
			}
		}
		out.Budgets = append(out.Budgets, info)
	}
	return nil, out, nil
}

// --- prices -----------------------------------------------------------------

type GatewayPriceRatesInfo struct {
	InputMicrosPerMillion           int64  `json:"inputMicrosPerMillion"`
	InputUSDPerMillion              string `json:"inputUsdPerMillion"`
	OutputMicrosPerMillion          int64  `json:"outputMicrosPerMillion"`
	OutputUSDPerMillion             string `json:"outputUsdPerMillion"`
	CachedInputMicrosPerMillion     int64  `json:"cachedInputMicrosPerMillion"`
	CachedInputUSDPerMillion        string `json:"cachedInputUsdPerMillion"`
	CacheWriteInputMicrosPerMillion int64  `json:"cacheWriteInputMicrosPerMillion"`
	CacheWriteInputUSDPerMillion    string `json:"cacheWriteInputUsdPerMillion"`
}

type GatewayPriceTermsInfo struct {
	Rates                  *GatewayPriceRatesInfo `json:"rates,omitempty"`
	LongContextAboveTokens int64                  `json:"longContextAboveTokens,omitempty"`
	LongContextRates       *GatewayPriceRatesInfo `json:"longContextRates,omitempty"`
}

func gatewayPriceRatesFromProto(r *gatewaypb.GatewayPriceRates) *GatewayPriceRatesInfo {
	if r == nil {
		return nil
	}
	return &GatewayPriceRatesInfo{
		InputMicrosPerMillion:           r.GetInputMicrosPerMillion(),
		InputUSDPerMillion:              formatUSDMicros(r.GetInputMicrosPerMillion()),
		OutputMicrosPerMillion:          r.GetOutputMicrosPerMillion(),
		OutputUSDPerMillion:             formatUSDMicros(r.GetOutputMicrosPerMillion()),
		CachedInputMicrosPerMillion:     r.GetCachedInputMicrosPerMillion(),
		CachedInputUSDPerMillion:        formatUSDMicros(r.GetCachedInputMicrosPerMillion()),
		CacheWriteInputMicrosPerMillion: r.GetCacheWriteInputMicrosPerMillion(),
		CacheWriteInputUSDPerMillion:    formatUSDMicros(r.GetCacheWriteInputMicrosPerMillion()),
	}
}

func gatewayPriceTermsFromProto(t *gatewaypb.GatewayPriceTerms) *GatewayPriceTermsInfo {
	if t == nil {
		return nil
	}
	return &GatewayPriceTermsInfo{
		Rates:                  gatewayPriceRatesFromProto(t.GetRates()),
		LongContextAboveTokens: t.GetLongContextAboveTokens(),
		LongContextRates:       gatewayPriceRatesFromProto(t.GetLongContextRates()),
	}
}

type ListGatewayPricesInput struct {
	IncludeHistory bool `json:"includeHistory,omitempty" jsonschema:"include recent enterprise price change records; defaults to false"`
}

type GatewayPriceInfo struct {
	Pattern   string                 `json:"pattern"`
	Terms     *GatewayPriceTermsInfo `json:"terms,omitempty"`
	UpdatedBy string                 `json:"updatedBy,omitempty"`
	CreatedAt string                 `json:"createdAt,omitempty"`
	UpdatedAt string                 `json:"updatedAt,omitempty"`
}

type GatewayPriceChangeInfo struct {
	ChangeID  string                 `json:"changeId"`
	Pattern   string                 `json:"pattern"`
	Before    *GatewayPriceTermsInfo `json:"before,omitempty"`
	After     *GatewayPriceTermsInfo `json:"after,omitempty"`
	ChangedBy string                 `json:"changedBy,omitempty"`
	ChangedAt string                 `json:"changedAt,omitempty"`
}

type ListGatewayPricesOutput struct {
	Prices  []GatewayPriceInfo       `json:"prices"`
	History []GatewayPriceChangeInfo `json:"history,omitempty"`
}

func (s *surface) listGatewayPrices(ctx context.Context, _ *mcp.CallToolRequest, in ListGatewayPricesInput) (*mcp.CallToolResult, ListGatewayPricesOutput, error) {
	r, err := s.b.ListGatewayPrices(ctx, &gatewaypb.ListGatewayPricesRequest{
		IncludeHistory: in.IncludeHistory,
	})
	if err != nil {
		return nil, ListGatewayPricesOutput{}, toolError("list gateway prices", err)
	}
	out := ListGatewayPricesOutput{
		Prices: make([]GatewayPriceInfo, 0, len(r.GetPrices())),
	}
	for _, p := range r.GetPrices() {
		out.Prices = append(out.Prices, GatewayPriceInfo{
			Pattern:   p.GetPattern(),
			Terms:     gatewayPriceTermsFromProto(p.GetTerms()),
			UpdatedBy: p.GetUpdatedBy(),
			CreatedAt: formatTimestamp(p.GetCreatedAt()),
			UpdatedAt: formatTimestamp(p.GetUpdatedAt()),
		})
	}
	if len(r.GetHistory()) > 0 {
		out.History = make([]GatewayPriceChangeInfo, 0, len(r.GetHistory()))
		for _, h := range r.GetHistory() {
			out.History = append(out.History, GatewayPriceChangeInfo{
				ChangeID:  h.GetChangeId(),
				Pattern:   h.GetPattern(),
				Before:    gatewayPriceTermsFromProto(h.GetBefore()),
				After:     gatewayPriceTermsFromProto(h.GetAfter()),
				ChangedBy: h.GetChangedBy(),
				ChangedAt: formatTimestamp(h.GetChangedAt()),
			})
		}
	}
	return nil, out, nil
}

// --- resolve price ----------------------------------------------------------

type ResolveGatewayPriceInput struct {
	Model string `json:"model" jsonschema:"the model name to resolve pricing for (required)"`
}

type ResolveGatewayPriceOutput struct {
	Model       string                 `json:"model"`
	Priced      bool                   `json:"priced"`
	Source      string                 `json:"source,omitempty"`
	Pattern     string                 `json:"pattern,omitempty"`
	Terms       *GatewayPriceTermsInfo `json:"terms,omitempty"`
	ServerTerms *GatewayPriceTermsInfo `json:"serverTerms,omitempty"`
	Note        string                 `json:"note,omitempty"`
}

func (s *surface) resolveGatewayPrice(ctx context.Context, _ *mcp.CallToolRequest, in ResolveGatewayPriceInput) (*mcp.CallToolResult, ResolveGatewayPriceOutput, error) {
	model := strings.TrimSpace(in.Model)
	if model == "" {
		return nil, ResolveGatewayPriceOutput{}, fmt.Errorf("model is required")
	}
	r, err := s.b.ResolveGatewayPrice(ctx, model)
	if err != nil {
		return nil, ResolveGatewayPriceOutput{}, toolError("resolve gateway price", err)
	}
	out := ResolveGatewayPriceOutput{
		Model:       model,
		Priced:      r.GetPriced(),
		Source:      gatewayPriceSourceLabel(r.GetSource()),
		Pattern:     r.GetPattern(),
		Terms:       gatewayPriceTermsFromProto(r.GetTerms()),
		ServerTerms: gatewayPriceTermsFromProto(r.GetServerTerms()),
	}
	if !out.Priced {
		out.Note = "No enterprise, server, or built-in price matches this model. USD budgets fail closed on unpriced models."
	}
	return nil, out, nil
}

// --- usage ------------------------------------------------------------------

type GetGatewayUsageInput struct {
	AllTime bool   `json:"allTime,omitempty" jsonschema:"return all-time rollup totals instead of a bounded window; cannot be combined with month, since, or until"`
	Month   string `json:"month,omitempty" jsonschema:"return rollup totals for one UTC calendar month (YYYY-MM); cannot be combined with allTime, since, or until"`
	Since   string `json:"since,omitempty" jsonschema:"start of window as an RFC 3339 timestamp; defaults to the backend 24-hour window when omitted"`
	Until   string `json:"until,omitempty" jsonschema:"end of window as an RFC 3339 timestamp"`
	Top     int    `json:"top,omitempty" jsonschema:"maximum entries returned in byKey, byActor, byUser, and byModel; defaults to 20, capped at 100"`
}

type GatewayUserUsageSourceInfo struct {
	Kind             string `json:"kind"`
	KeyID            string `json:"keyId,omitempty"`
	KeyLabel         string `json:"keyLabel,omitempty"`
	KeyRevoked       bool   `json:"keyRevoked,omitempty"`
	ActorID          string `json:"actorId,omitempty"`
	AuthType         string `json:"authType,omitempty"`
	RequestCount     int64  `json:"requestCount"`
	InputTokens      int64  `json:"inputTokens"`
	OutputTokens     int64  `json:"outputTokens"`
	CachedTokens     int64  `json:"cachedTokens"`
	CacheWriteTokens int64  `json:"cacheWriteTokens"`
	TotalTokens      int64  `json:"totalTokens"`
	USDMicros        int64  `json:"usdMicros"`
	USD              string `json:"usd"`
	HasUnpriced      bool   `json:"hasUnpriced"`
}

type GatewayUserUsageInfo struct {
	UserKey          string                       `json:"userKey"`
	UserID           string                       `json:"userId,omitempty"`
	DisplayName      string                       `json:"displayName"`
	Kind             string                       `json:"kind"`
	RequestCount     int64                        `json:"requestCount"`
	InputTokens      int64                        `json:"inputTokens"`
	OutputTokens     int64                        `json:"outputTokens"`
	CachedTokens     int64                        `json:"cachedTokens"`
	CacheWriteTokens int64                        `json:"cacheWriteTokens"`
	TotalTokens      int64                        `json:"totalTokens"`
	USDMicros        int64                        `json:"usdMicros"`
	USD              string                       `json:"usd"`
	UnpricedRequests int64                        `json:"unpricedRequests"`
	HasUnpriced      bool                         `json:"hasUnpriced"`
	Sources          []GatewayUserUsageSourceInfo `json:"sources"`
}

type GatewayKeyUsageInfo struct {
	KeyID        string `json:"keyId"`
	RequestCount int64  `json:"requestCount"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CachedTokens int64  `json:"cachedTokens"`
	TotalTokens  int64  `json:"totalTokens"`
	USDMicros    int64  `json:"usdMicros"`
	USD          string `json:"usd"`
	HasUnpriced  bool   `json:"hasUnpriced"`
}

type GatewayActorUsageInfo struct {
	ActorID          string `json:"actorId"`
	AuthType         string `json:"authType"`
	RequestCount     int64  `json:"requestCount"`
	InputTokens      int64  `json:"inputTokens"`
	OutputTokens     int64  `json:"outputTokens"`
	CachedTokens     int64  `json:"cachedTokens"`
	CacheWriteTokens int64  `json:"cacheWriteTokens"`
	TotalTokens      int64  `json:"totalTokens"`
	USDMicros        int64  `json:"usdMicros"`
	USD              string `json:"usd"`
	HasUnpriced      bool   `json:"hasUnpriced"`
}

type GatewayModelUsageInfo struct {
	Model        string `json:"model"`
	RequestCount int64  `json:"requestCount"`
	InputTokens  int64  `json:"inputTokens"`
	OutputTokens int64  `json:"outputTokens"`
	CachedTokens int64  `json:"cachedTokens"`
	USDMicros    int64  `json:"usdMicros"`
	USD          string `json:"usd"`
	HasUnpriced  bool   `json:"hasUnpriced"`
}

type GetGatewayUsageOutput struct {
	Since            string                  `json:"since,omitempty"`
	Until            string                  `json:"until,omitempty"`
	AllTime          bool                    `json:"allTime"`
	TotalRequests    int64                   `json:"totalRequests"`
	AllowedRequests  int64                   `json:"allowedRequests"`
	DeniedRequests   int64                   `json:"deniedRequests"`
	ErrorRequests    int64                   `json:"errorRequests"`
	UnpricedRequests int64                   `json:"unpricedRequests"`
	InputTokens      int64                   `json:"inputTokens"`
	OutputTokens     int64                   `json:"outputTokens"`
	CachedTokens     int64                   `json:"cachedTokens"`
	TotalTokens      int64                   `json:"totalTokens"`
	USDMicros        int64                   `json:"usdMicros"`
	USD              string                  `json:"usd"`
	ByKey            []GatewayKeyUsageInfo   `json:"byKey"`
	MoreKeys         bool                    `json:"moreKeys,omitempty"`
	ByActor          []GatewayActorUsageInfo `json:"byActor"`
	MoreActors       bool                    `json:"moreActors,omitempty"`
	ByUser           []GatewayUserUsageInfo  `json:"byUser"`
	MoreUsers        bool                    `json:"moreUsers,omitempty"`
	ByModel          []GatewayModelUsageInfo `json:"byModel"`
	MoreModels       bool                    `json:"moreModels,omitempty"`
	EarliestMonth    string                  `json:"earliestMonth,omitempty"`
}

func (s *surface) getGatewayUsage(ctx context.Context, _ *mcp.CallToolRequest, in GetGatewayUsageInput) (*mcp.CallToolResult, GetGatewayUsageOutput, error) {
	month := strings.TrimSpace(in.Month)
	if month != "" && (in.AllTime || strings.TrimSpace(in.Since) != "" || strings.TrimSpace(in.Until) != "") {
		return nil, GetGatewayUsageOutput{}, fmt.Errorf("month cannot be combined with allTime, since, or until")
	}
	if in.AllTime && (strings.TrimSpace(in.Since) != "" || strings.TrimSpace(in.Until) != "") {
		return nil, GetGatewayUsageOutput{}, fmt.Errorf("allTime cannot be combined with since or until")
	}
	since, err := parseRFC3339Opt("since", in.Since)
	if err != nil {
		return nil, GetGatewayUsageOutput{}, err
	}
	until, err := parseRFC3339Opt("until", in.Until)
	if err != nil {
		return nil, GetGatewayUsageOutput{}, err
	}
	top := in.Top
	switch {
	case top <= 0:
		top = defaultGatewayUsageTop
	case top > maxGatewayUsageTop:
		top = maxGatewayUsageTop
	}
	r, err := s.b.GetGatewayUsage(ctx, &gatewaypb.GetGatewayUsageRequest{
		AllTime: in.AllTime,
		Month:   month,
		Since:   since,
		Until:   until,
	})
	if err != nil {
		return nil, GetGatewayUsageOutput{}, toolError("get gateway usage", err)
	}
	out := GetGatewayUsageOutput{
		Since:            formatTimestamp(r.GetSince()),
		Until:            formatTimestamp(r.GetUntil()),
		AllTime:          in.AllTime,
		TotalRequests:    r.GetTotalRequests(),
		AllowedRequests:  r.GetAllowedRequests(),
		DeniedRequests:   r.GetDeniedRequests(),
		ErrorRequests:    r.GetErrorRequests(),
		UnpricedRequests: r.GetUnpricedRequests(),
		InputTokens:      r.GetInputTokens(),
		OutputTokens:     r.GetOutputTokens(),
		CachedTokens:     r.GetCachedTokens(),
		TotalTokens:      r.GetTotalTokens(),
		USDMicros:        r.GetUsdMicros(),
		USD:              formatUSDMicros(r.GetUsdMicros()),
		ByKey:            []GatewayKeyUsageInfo{},
		ByActor:          []GatewayActorUsageInfo{},
		ByUser:           []GatewayUserUsageInfo{},
		ByModel:          []GatewayModelUsageInfo{},
		EarliestMonth:    r.GetEarliestMonth(),
	}
	keys := r.GetByKey()
	if len(keys) > top {
		out.MoreKeys = true
		keys = keys[:top]
	}
	for _, k := range keys {
		out.ByKey = append(out.ByKey, GatewayKeyUsageInfo{
			KeyID:        k.GetKeyId(),
			RequestCount: k.GetRequestCount(),
			InputTokens:  k.GetInputTokens(),
			OutputTokens: k.GetOutputTokens(),
			CachedTokens: k.GetCachedTokens(),
			TotalTokens:  k.GetTotalTokens(),
			USDMicros:    k.GetUsdMicros(),
			USD:          formatUSDMicros(k.GetUsdMicros()),
			HasUnpriced:  k.GetHasUnpriced(),
		})
	}
	actors := r.GetByActor()
	if len(actors) > top {
		out.MoreActors = true
		actors = actors[:top]
	}
	for _, a := range actors {
		out.ByActor = append(out.ByActor, GatewayActorUsageInfo{
			ActorID:          a.GetActorId(),
			AuthType:         a.GetAuthType(),
			RequestCount:     a.GetRequestCount(),
			InputTokens:      a.GetInputTokens(),
			OutputTokens:     a.GetOutputTokens(),
			CachedTokens:     a.GetCachedTokens(),
			CacheWriteTokens: a.GetCacheWriteTokens(),
			TotalTokens:      a.GetTotalTokens(),
			USDMicros:        a.GetUsdMicros(),
			USD:              formatUSDMicros(a.GetUsdMicros()),
			HasUnpriced:      a.GetHasUnpriced(),
		})
	}
	users := r.GetByUser()
	if len(users) > top {
		out.MoreUsers = true
		users = users[:top]
	}
	for _, u := range users {
		srcs := make([]GatewayUserUsageSourceInfo, 0, len(u.GetSources()))
		for _, src := range u.GetSources() {
			srcs = append(srcs, GatewayUserUsageSourceInfo{
				Kind:             src.GetKind(),
				KeyID:            src.GetKeyId(),
				KeyLabel:         src.GetKeyLabel(),
				KeyRevoked:       src.GetKeyRevoked(),
				ActorID:          src.GetActorId(),
				AuthType:         src.GetAuthType(),
				RequestCount:     src.GetRequestCount(),
				InputTokens:      src.GetInputTokens(),
				OutputTokens:     src.GetOutputTokens(),
				CachedTokens:     src.GetCachedTokens(),
				CacheWriteTokens: src.GetCacheWriteTokens(),
				TotalTokens:      src.GetTotalTokens(),
				USDMicros:        src.GetUsdMicros(),
				USD:              formatUSDMicros(src.GetUsdMicros()),
				HasUnpriced:      src.GetHasUnpriced(),
			})
		}
		out.ByUser = append(out.ByUser, GatewayUserUsageInfo{
			UserKey:          u.GetUserKey(),
			UserID:           u.GetUserId(),
			DisplayName:      u.GetDisplayName(),
			Kind:             u.GetKind(),
			RequestCount:     u.GetRequestCount(),
			InputTokens:      u.GetInputTokens(),
			OutputTokens:     u.GetOutputTokens(),
			CachedTokens:     u.GetCachedTokens(),
			CacheWriteTokens: u.GetCacheWriteTokens(),
			TotalTokens:      u.GetTotalTokens(),
			USDMicros:        u.GetUsdMicros(),
			USD:              formatUSDMicros(u.GetUsdMicros()),
			UnpricedRequests: u.GetUnpricedRequests(),
			HasUnpriced:      u.GetHasUnpriced(),
			Sources:          srcs,
		})
	}
	models := r.GetByModel()
	if len(models) > top {
		out.MoreModels = true
		models = models[:top]
	}
	for _, m := range models {
		out.ByModel = append(out.ByModel, GatewayModelUsageInfo{
			Model:        m.GetModel(),
			RequestCount: m.GetRequestCount(),
			InputTokens:  m.GetInputTokens(),
			OutputTokens: m.GetOutputTokens(),
			CachedTokens: m.GetCachedTokens(),
			USDMicros:    m.GetUsdMicros(),
			USD:          formatUSDMicros(m.GetUsdMicros()),
			HasUnpriced:  m.GetHasUnpriced(),
		})
	}
	return nil, out, nil
}

// --- events -----------------------------------------------------------------

type ListGatewayEventsInput struct {
	Outcome        string `json:"outcome,omitempty" jsonschema:"only events with this outcome: allow, deny, or error"`
	Model          string `json:"model,omitempty" jsonschema:"filter by model name"`
	MCPTool        string `json:"mcpTool,omitempty" jsonschema:"filter by MCP tool name or pattern"`
	KeyID          string `json:"keyId,omitempty" jsonschema:"filter by API key ID"`
	ActorID        string `json:"actorId,omitempty" jsonschema:"filter by caller actor ID (for example, passive OTLP email or JWT subject)"`
	GatewayTokenID string `json:"gatewayTokenId,omitempty" jsonschema:"filter by remote gateway token ID"`
	Since          string `json:"since,omitempty" jsonschema:"only events at or after this RFC 3339 timestamp"`
	Until          string `json:"until,omitempty" jsonschema:"only events at or before this RFC 3339 timestamp"`
	Limit          int    `json:"limit,omitempty" jsonschema:"events to return, at most 100; defaults to 20"`
	PageToken      string `json:"pageToken,omitempty" jsonschema:"the nextPageToken of an earlier call with the same filters"`
}

type GatewayEventInfo struct {
	EventID        string `json:"eventId"`
	OccurredAt     string `json:"occurredAt,omitempty"`
	TraceID        string `json:"traceId,omitempty"`
	SpanID         string `json:"spanId,omitempty"`
	ActorID        string `json:"actorId,omitempty"`
	AuthType       string `json:"authType,omitempty"`
	KeyID          string `json:"keyId,omitempty"`
	Role           string `json:"role,omitempty"`
	Method         string `json:"method,omitempty"`
	Path           string `json:"path,omitempty"`
	Model          string `json:"model,omitempty"`
	MCPMethod      string `json:"mcpMethod,omitempty"`
	MCPTool        string `json:"mcpTool,omitempty"`
	PolicyID       string `json:"policyId,omitempty"`
	Outcome        string `json:"outcome"`
	Reason         string `json:"reason,omitempty"`
	HTTPStatus     int32  `json:"httpStatus,omitempty"`
	LatencyMs      int32  `json:"latencyMs,omitempty"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	CachedTokens   int64  `json:"cachedTokens"`
	USDMicros      int64  `json:"usdMicros"`
	USD            string `json:"usd"`
	PricingStatus  string `json:"pricingStatus,omitempty"`
	CaptureDataset string `json:"captureDataset,omitempty"`
	GatewayTokenID string `json:"gatewayTokenId,omitempty"`
}

type ListGatewayEventsOutput struct {
	Events        []GatewayEventInfo `json:"events" jsonschema:"newest first"`
	More          bool               `json:"more" jsonschema:"true when more matching events exist"`
	NextPageToken string             `json:"nextPageToken,omitempty" jsonschema:"pass back with the same filters for the next page"`
}

func (s *surface) listGatewayEvents(ctx context.Context, _ *mcp.CallToolRequest, in ListGatewayEventsInput) (*mcp.CallToolResult, ListGatewayEventsOutput, error) {
	req := &gatewaypb.ListGatewayEventsRequest{
		Model:          strings.TrimSpace(in.Model),
		McpTool:        strings.TrimSpace(in.MCPTool),
		KeyId:          strings.TrimSpace(in.KeyID),
		ActorId:        strings.TrimSpace(in.ActorID),
		GatewayTokenId: strings.TrimSpace(in.GatewayTokenID),
		PageToken:      strings.TrimSpace(in.PageToken),
	}
	if v := strings.TrimSpace(in.Outcome); v != "" {
		o, ok := gatewayOutcomeOf(v)
		if !ok {
			return nil, ListGatewayEventsOutput{}, fmt.Errorf("outcome %q is not one of allow, deny, or error", v)
		}
		req.Outcome = o
	}
	since, err := parseRFC3339Opt("since", in.Since)
	if err != nil {
		return nil, ListGatewayEventsOutput{}, err
	}
	until, err := parseRFC3339Opt("until", in.Until)
	if err != nil {
		return nil, ListGatewayEventsOutput{}, err
	}
	req.Since = since
	req.Until = until

	limit := in.Limit
	switch {
	case limit <= 0:
		limit = defaultGatewayEventsLimit
	case limit > maxGatewayEventsLimit:
		limit = maxGatewayEventsLimit
	}
	req.PageSize = int32(limit)

	r, err := s.b.ListGatewayEvents(ctx, req)
	if err != nil {
		return nil, ListGatewayEventsOutput{}, toolError("list gateway events", err)
	}
	out := ListGatewayEventsOutput{
		Events:        make([]GatewayEventInfo, 0, len(r.GetEvents())),
		NextPageToken: r.GetNextPageToken(),
		More:          r.GetNextPageToken() != "",
	}
	for _, e := range r.GetEvents() {
		out.Events = append(out.Events, GatewayEventInfo{
			EventID:        e.GetEventId(),
			OccurredAt:     formatTimestamp(e.GetOccurredAt()),
			TraceID:        e.GetTraceId(),
			SpanID:         e.GetSpanId(),
			ActorID:        e.GetActorId(),
			AuthType:       e.GetAuthType(),
			KeyID:          e.GetKeyId(),
			Role:           e.GetRole(),
			Method:         e.GetMethod(),
			Path:           e.GetPath(),
			Model:          e.GetModel(),
			MCPMethod:      e.GetMcpMethod(),
			MCPTool:        e.GetMcpTool(),
			PolicyID:       e.GetPolicyId(),
			Outcome:        gatewayOutcomeLabel(e.GetOutcome()),
			Reason:         e.GetReason(),
			HTTPStatus:     e.GetHttpStatus(),
			LatencyMs:      e.GetLatencyMs(),
			InputTokens:    e.GetInputTokens(),
			OutputTokens:   e.GetOutputTokens(),
			CachedTokens:   e.GetCachedTokens(),
			USDMicros:      e.GetUsdMicros(),
			USD:            formatUSDMicros(e.GetUsdMicros()),
			PricingStatus:  gatewayPricingStatusLabel(e.GetPricingStatus()),
			CaptureDataset: e.GetCaptureDataset(),
			GatewayTokenID: e.GetGatewayTokenId(),
		})
	}
	return nil, out, nil
}
