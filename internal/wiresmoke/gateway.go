package wiresmoke

// The gateway category: GatewayService REST governance RPCs, OTLP/HTTP empty-batch
// ingress checks, and optional ext_authz plus OTLP/gRPC probes against the
// control-plane endpoint.
//
// Every write case is scoped to run-unique, disabled, or non-matching resources
// and cleans up on exit. Token minting always registers revocation via
// DeferAlways so --keep never leaves live gateway credentials behind.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/otlphttp"
	"github.com/alphauslabs/jennah/pkg/token"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	fixtureGatewayStatus = "gateway.status"

	invalidGatewayTokenProbe = token.GatewayTokenPrefix + "invalid-wire-smoke-token"
	knownBuiltInModel        = "claude-sonnet-4-6"
)

func init() {
	Register(
		Case{
			ID:       "gateway-status",
			Category: CategoryGateway,
			Title:    "GetGatewayStatus reports gateway configuration (fresh and cached)",
			Covers:   []string{gatewaypb.GatewayService_GetGatewayStatus_FullMethodName},
			Run:      caseGatewayStatus,
		},
		Case{
			ID:       "gateway-policy-lifecycle",
			Category: CategoryGateway,
			Title:    "Upsert, list, update, delete a disabled gateway policy, and refuse delegated writes",
			Covers: []string{
				gatewaypb.GatewayService_ListGatewayPolicies_FullMethodName,
				gatewaypb.GatewayService_UpsertGatewayPolicy_FullMethodName,
				gatewaypb.GatewayService_DeleteGatewayPolicy_FullMethodName,
			},
			Precondition: preGatewayWrite,
			Run:          caseGatewayPolicyLifecycle,
		},
		Case{
			ID:       "gateway-budget-lifecycle",
			Category: CategoryGateway,
			Title:    "Upsert, list, and delete a disabled API-key-scoped gateway budget",
			Covers: []string{
				gatewaypb.GatewayService_ListGatewayBudgets_FullMethodName,
				gatewaypb.GatewayService_UpsertGatewayBudget_FullMethodName,
				gatewaypb.GatewayService_DeleteGatewayBudget_FullMethodName,
			},
			Precondition: preGatewayWrite,
			Run:          caseGatewayBudgetLifecycle,
		},
		Case{
			ID:       "gateway-price-lifecycle",
			Category: CategoryGateway,
			Title:    "Set, list (with history), resolve, and delete a synthetic model price, plus built-in resolution",
			Covers: []string{
				gatewaypb.GatewayService_ListGatewayPrices_FullMethodName,
				gatewaypb.GatewayService_SetGatewayPrice_FullMethodName,
				gatewaypb.GatewayService_DeleteGatewayPrice_FullMethodName,
				gatewaypb.GatewayService_ResolveGatewayPrice_FullMethodName,
			},
			Precondition: preGatewayWrite,
			Run:          caseGatewayPriceLifecycle,
		},
		Case{
			ID:       "gateway-token-lifecycle",
			Category: CategoryGateway,
			Title:    "Create, list (secret withheld), and revoke gateway and OTLP sink tokens",
			Covers: []string{
				gatewaypb.GatewayService_CreateGatewayToken_FullMethodName,
				gatewaypb.GatewayService_ListGatewayTokens_FullMethodName,
				gatewaypb.GatewayService_RevokeGatewayToken_FullMethodName,
			},
			Precondition: preGatewayTokenLifecycle,
			Run:          caseGatewayTokenLifecycle,
		},
		Case{
			ID:       "gateway-telemetry-reads",
			Category: CategoryGateway,
			Title:    "ListGatewayEvents, GetGatewayUsage, and GetGatewayUsageSeries (daily and monthly)",
			Covers: []string{
				gatewaypb.GatewayService_ListGatewayEvents_FullMethodName,
				gatewaypb.GatewayService_GetGatewayUsage_FullMethodName,
				gatewaypb.GatewayService_GetGatewayUsageSeries_FullMethodName,
			},
			Precondition: preGatewayEnabled,
			Run:          caseGatewayTelemetryReads,
		},
		Case{
			ID:       "gateway-otlp-http",
			Category: CategoryGateway,
			Title:    "OTLP/HTTP rejects invalid tokens and accepts empty JSON, protobuf, and gzip batches",
			Covers: []string{
				gatewaypb.GatewayService_GetGatewayStatus_FullMethodName,
				gatewaypb.GatewayService_CreateGatewayToken_FullMethodName,
				gatewaypb.GatewayService_RevokeGatewayToken_FullMethodName,
			},
			Precondition: preGatewayOTLPHTTP,
			Run:          caseGatewayOTLPHTTP,
		},
		Case{
			ID:       "gateway-ext-authz-grpc",
			Category: CategoryGateway,
			Title:    "Gateway gRPC ext_authz and OTLP reject invalid or wrong-kind tokens and handle empty/unauthenticated probes",
			Covers: []string{
				gatewaypb.GatewayService_GetGatewayStatus_FullMethodName,
				gatewaypb.GatewayService_CreateGatewayToken_FullMethodName,
				gatewaypb.GatewayService_RevokeGatewayToken_FullMethodName,
			},
			Precondition: preGatewayGRPC,
			Run:          caseGatewayExtAuthzGRPC,
		},
	)
}

// -- fixtures ---------------------------------------------------------------

func gwStatus(ctx context.Context, e *Env) (*gatewaypb.GetGatewayStatusResponse, error) {
	v, err := e.Once(ctx, fixtureGatewayStatus, func(ctx context.Context) (any, error) {
		var st gatewaypb.GetGatewayStatusResponse
		if _, err := e.Client.Do(ctx, http.MethodGet, GatewayStatusPath+"?bypassCache=true", nil, &st); err != nil {
			return nil, Fail("GetGatewayStatus", err)
		}
		return &st, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*gatewaypb.GetGatewayStatusResponse), nil
}

func hasGatewayTokenSlot(st *gatewaypb.GetGatewayStatusResponse) bool {
	return st.GetMaxGatewayTokens() == 0 || st.GetActiveGatewayTokens() < st.GetMaxGatewayTokens()
}

func hasOTLPTokenSlot(st *gatewaypb.GetGatewayStatusResponse) bool {
	return st.GetMaxOtlpTokens() == 0 || st.GetActiveOtlpTokens() < st.GetMaxOtlpTokens()
}

func gatewayGRPCTarget(e *Env, st *gatewaypb.GetGatewayStatusResponse) string {
	if s := strings.TrimSpace(e.Cfg.GatewayEndpoint); s != "" {
		return s
	}
	return strings.TrimSpace(st.GetControlPlaneEndpoint())
}

// -- preconditions ----------------------------------------------------------

func preGatewayEnabled(ctx context.Context, e *Env) (bool, string) {
	st, err := gwStatus(ctx, e)
	if err != nil {
		return false, ""
	}
	if !st.GetEnabled() {
		return true, "gateway governance is disabled on this deployment"
	}
	return false, ""
}

func preGatewayWrite(ctx context.Context, e *Env) (bool, string) {
	if skip, reason := preCanMintKey(ctx, e); skip {
		return true, reason
	}
	return preGatewayEnabled(ctx, e)
}

func preGatewayTokenLifecycle(ctx context.Context, e *Env) (bool, string) {
	if skip, reason := preGatewayWrite(ctx, e); skip {
		return true, reason
	}
	st, err := gwStatus(ctx, e)
	if err != nil {
		return false, ""
	}
	if !hasGatewayTokenSlot(st) {
		return true, fmt.Sprintf("active gateway tokens (%d) reached plan limit (%d)", st.GetActiveGatewayTokens(), st.GetMaxGatewayTokens())
	}
	return false, ""
}

func preGatewayOTLPHTTP(ctx context.Context, e *Env) (bool, string) {
	if skip, reason := preGatewayWrite(ctx, e); skip {
		return true, reason
	}
	st, err := gwStatus(ctx, e)
	if err != nil {
		return false, ""
	}
	if !st.GetOtlpEnabled() {
		return true, "OTLP ingestion is disabled on this deployment"
	}
	if !hasOTLPTokenSlot(st) {
		return true, fmt.Sprintf("active OTLP tokens (%d) reached plan limit (%d)", st.GetActiveOtlpTokens(), st.GetMaxOtlpTokens())
	}
	return false, ""
}

func preGatewayGRPC(ctx context.Context, e *Env) (bool, string) {
	if skip, reason := preGatewayWrite(ctx, e); skip {
		return true, reason
	}
	st, err := gwStatus(ctx, e)
	if err != nil {
		return false, ""
	}
	if gatewayGRPCTarget(e, st) == "" {
		return true, "no gateway control-plane endpoint advertised (pass --gateway-endpoint)"
	}
	if !hasGatewayTokenSlot(st) {
		return true, fmt.Sprintf("active gateway tokens (%d) reached plan limit (%d)", st.GetActiveGatewayTokens(), st.GetMaxGatewayTokens())
	}
	if !hasOTLPTokenSlot(st) {
		return true, fmt.Sprintf("active OTLP tokens (%d) reached plan limit (%d)", st.GetActiveOtlpTokens(), st.GetMaxOtlpTokens())
	}
	return false, ""
}

// -- helpers ----------------------------------------------------------------

type mintedGatewayToken struct {
	tok     *gatewaypb.GatewayToken
	raw     string
	revoked bool
}

func (m *mintedGatewayToken) revoke(ctx context.Context, e *Env) (bool, error) {
	if m.revoked {
		return false, nil
	}
	var resp gatewaypb.RevokeGatewayTokenResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayTokenPath(m.tok.GetTokenId()), nil, &resp); err != nil {
		return false, err
	}
	m.revoked = true
	return resp.GetRevoked(), nil
}

func mintGatewayToken(ctx context.Context, e *Env, kind gatewaypb.GatewayTokenKind, suffix string) (*mintedGatewayToken, error) {
	var created gatewaypb.CreateGatewayTokenResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, GatewayTokensPath, &gatewaypb.CreateGatewayTokenRequest{
		Name: e.Name(suffix),
		Kind: kind,
	}, &created); err != nil {
		return nil, Fail("CreateGatewayToken("+suffix+")", err)
	}
	tok := created.GetToken()
	raw := created.GetRawToken()
	if tok == nil || tok.GetTokenId() == "" {
		return nil, fmt.Errorf("FAIL: CreateGatewayToken(%s) returned no token id", suffix)
	}
	if !strings.HasPrefix(raw, token.GatewayTokenPrefix) {
		return nil, fmt.Errorf("FAIL: CreateGatewayToken(%s) returned token without %q prefix", suffix, token.GatewayTokenPrefix)
	}
	m := &mintedGatewayToken{tok: tok, raw: raw}
	tokID := tok.GetTokenId()
	e.DeferAlways("gateway token "+tokID, func(ctx context.Context) error {
		if m.revoked {
			return ErrAlreadyGone
		}
		if _, err := m.revoke(ctx, e); err != nil {
			return fmt.Errorf("STILL ACTIVE: %w", err)
		}
		return nil
	})
	return m, nil
}

func findPolicy(policies []*gatewaypb.GatewayPolicy, id string) *gatewaypb.GatewayPolicy {
	for _, p := range policies {
		if p.GetPolicyId() == id {
			return p
		}
	}
	return nil
}

func findBudget(budgets []*gatewaypb.GatewayBudget, id string) *gatewaypb.GatewayBudget {
	for _, b := range budgets {
		if b.GetBudgetId() == id {
			return b
		}
	}
	return nil
}

func findPrice(prices []*gatewaypb.GatewayPrice, pattern string) *gatewaypb.GatewayPrice {
	for _, p := range prices {
		if p.GetPattern() == pattern {
			return p
		}
	}
	return nil
}

func findGatewayToken(tokens []*gatewaypb.GatewayToken, id string) *gatewaypb.GatewayToken {
	for _, t := range tokens {
		if t.GetTokenId() == id {
			return t
		}
	}
	return nil
}

func int64Ptr(v int64) *int64 { return &v }

// parseGatewayGRPCTarget parses an HTTP(S) URL or bare host:port into a gRPC
// dial address and TLS mode.
func parseGatewayGRPCTarget(raw string) (addr string, useTLS bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false, fmt.Errorf("empty gateway gRPC target")
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", false, fmt.Errorf("parse gateway gRPC target %q: %w", raw, err)
		}
		host := u.Hostname()
		if host == "" {
			return "", false, fmt.Errorf("gateway gRPC target %q has no host", raw)
		}
		port := u.Port()
		switch strings.ToLower(u.Scheme) {
		case "https":
			if port == "" {
				port = "443"
			}
			return net.JoinHostPort(host, port), true, nil
		case "http":
			if port == "" {
				port = "80"
			}
			return net.JoinHostPort(host, port), false, nil
		default:
			return "", false, fmt.Errorf("unsupported scheme %q in gateway gRPC target %q", u.Scheme, raw)
		}
	}
	host, port, err := net.SplitHostPort(s)
	if err != nil || host == "" || port == "" {
		return "", false, fmt.Errorf("gateway gRPC target %q must be an http/https URL or host:port", raw)
	}
	return net.JoinHostPort(host, port), false, nil
}

func postOTLP(ctx context.Context, client *http.Client, urlStr, contentType, contentEncoding, bearer string, body []byte) (int, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, urlStr, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", contentType)
	if contentEncoding != "" {
		req.Header.Set("Content-Encoding", contentEncoding)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, strings.TrimSpace(string(raw)), nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(data); err != nil {
		_ = gw.Close()
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// -- cases ------------------------------------------------------------------

func caseGatewayStatus(ctx context.Context, e *Env) error {
	fresh, err := gwStatus(ctx, e)
	if err != nil {
		return err
	}
	var cached gatewaypb.GetGatewayStatusResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayStatusPath, nil, &cached); err != nil {
		return Fail("GetGatewayStatus(cached)", err)
	}
	if fresh.GetEnabled() {
		switch fresh.GetDefaultEffect() {
		case gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW, gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY:
		default:
			return fmt.Errorf("FAIL: GetGatewayStatus returned unexpected defaultEffect %s", fresh.GetDefaultEffect())
		}
	}
	Note(fmt.Sprintf("enabled=%v otlpEnabled=%v defaultEffect=%s controlPlaneEndpoint=%q otlpHttpEndpoint=%q eventRetentionDays=%d",
		fresh.GetEnabled(), fresh.GetOtlpEnabled(), fresh.GetDefaultEffect(),
		fresh.GetControlPlaneEndpoint(), fresh.GetOtlpHttpEndpoint(), fresh.GetEventRetentionDays()))
	OK("GetGatewayStatus answered fresh and cached reads")
	return nil
}

func caseGatewayPolicyLifecycle(ctx context.Context, e *Env) error {
	pid := e.Name("pol")
	unusedKey := e.Name("unused-key")
	upsertReq := &gatewaypb.UpsertGatewayPolicyRequest{
		PolicyId:    pid,
		Priority:    999999,
		Enabled:     false,
		Effect:      gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
		Description: "wire-smoke probe",
		KeyIds:      []string{unusedKey},
	}
	var created gatewaypb.UpsertGatewayPolicyResponse
	if _, err := e.Client.Do(ctx, http.MethodPut, GatewayPolicyPath(pid), upsertReq, &created); err != nil {
		return Fail("UpsertGatewayPolicy(create)", err)
	}
	deleted := false
	e.Defer("gateway policy "+pid, func(ctx context.Context) error {
		if deleted {
			return ErrAlreadyGone
		}
		_, err := e.Client.Do(ctx, http.MethodDelete, GatewayPolicyPath(pid), nil, nil)
		return err
	})
	if created.GetPolicy().GetPolicyId() != pid || created.GetPolicy().GetEnabled() {
		return fmt.Errorf("FAIL: UpsertGatewayPolicy returned policy=%+v, want id=%s enabled=false", created.GetPolicy(), pid)
	}

	var listed gatewaypb.ListGatewayPoliciesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPoliciesPath, nil, &listed); err != nil {
		return Fail("ListGatewayPolicies", err)
	}
	if findPolicy(listed.GetPolicies(), pid) == nil {
		return fmt.Errorf("FAIL: policy %s missing from ListGatewayPolicies after create", pid)
	}

	upsertReq.Description = "wire-smoke probe updated"
	var updated gatewaypb.UpsertGatewayPolicyResponse
	if _, err := e.Client.Do(ctx, http.MethodPut, GatewayPolicyPath(pid), upsertReq, &updated); err != nil {
		return Fail("UpsertGatewayPolicy(update)", err)
	}
	if updated.GetPolicy().GetDescription() != upsertReq.Description {
		return fmt.Errorf("FAIL: updated policy description = %q, want %q", updated.GetPolicy().GetDescription(), upsertReq.Description)
	}

	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label:  "gw-delegated-refusal",
		Scopes: []string{string(authz.GatewayPoliciesRead)},
	})
	if err != nil {
		return err
	}
	code, derr := minted.Client.Do(ctx, http.MethodPut, GatewayPolicyPath(pid), upsertReq, nil)
	if derr == nil {
		return fmt.Errorf("FAIL: delegated API key was allowed to mutate gateway policy %s", pid)
	}
	if code != http.StatusForbidden {
		return fmt.Errorf("FAIL: delegated API key UpsertGatewayPolicy returned HTTP %d, want 403: %v", code, derr)
	}
	OK("delegated API key refused UpsertGatewayPolicy with HTTP 403")

	var delResp gatewaypb.DeleteGatewayPolicyResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayPolicyPath(pid), nil, &delResp); err != nil {
		return Fail("DeleteGatewayPolicy", err)
	}
	if !delResp.GetDeleted() {
		return fmt.Errorf("FAIL: DeleteGatewayPolicy(%s) returned deleted=false", pid)
	}
	deleted = true

	var after gatewaypb.ListGatewayPoliciesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPoliciesPath, nil, &after); err != nil {
		return Fail("ListGatewayPolicies(after delete)", err)
	}
	if findPolicy(after.GetPolicies(), pid) != nil {
		return fmt.Errorf("FAIL: policy %s still present in ListGatewayPolicies after delete", pid)
	}

	var delAgain gatewaypb.DeleteGatewayPolicyResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayPolicyPath(pid), nil, &delAgain); err != nil {
		return Fail("DeleteGatewayPolicy(idempotent)", err)
	}
	if delAgain.GetDeleted() {
		return fmt.Errorf("FAIL: second DeleteGatewayPolicy(%s) returned deleted=true, want false", pid)
	}
	OK(fmt.Sprintf("policy %s created, listed, updated, and deleted", pid))
	return nil
}

func caseGatewayBudgetLifecycle(ctx context.Context, e *Env) error {
	bid := e.Name("bdg")
	scopeID := e.Name("unused-key")
	upsertReq := &gatewaypb.UpsertGatewayBudgetRequest{
		BudgetId:     bid,
		ScopeKind:    gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY,
		ScopeId:      scopeID,
		Period:       gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY,
		MaxTokens:    1000000,
		MaxUsdMicros: 5000000,
		Enabled:      false,
	}
	var created gatewaypb.UpsertGatewayBudgetResponse
	if _, err := e.Client.Do(ctx, http.MethodPut, GatewayBudgetPath(bid), upsertReq, &created); err != nil {
		return Fail("UpsertGatewayBudget", err)
	}
	deleted := false
	e.Defer("gateway budget "+bid, func(ctx context.Context) error {
		if deleted {
			return ErrAlreadyGone
		}
		_, err := e.Client.Do(ctx, http.MethodDelete, GatewayBudgetPath(bid), nil, nil)
		return err
	})

	var listed gatewaypb.ListGatewayBudgetsResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayBudgetsPath, nil, &listed); err != nil {
		return Fail("ListGatewayBudgets", err)
	}
	got := findBudget(listed.GetBudgets(), bid)
	if got == nil {
		return fmt.Errorf("FAIL: budget %s missing from ListGatewayBudgets after create", bid)
	}
	if got.GetScopeKind() != gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY ||
		got.GetScopeId() != scopeID ||
		got.GetPeriod() != gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY ||
		got.GetMaxTokens() != 1000000 ||
		got.GetMaxUsdMicros() != 5000000 ||
		got.GetEnabled() {
		return fmt.Errorf("FAIL: budget %s read back with unexpected fields: %+v", bid, got)
	}

	var delResp gatewaypb.DeleteGatewayBudgetResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayBudgetPath(bid), nil, &delResp); err != nil {
		return Fail("DeleteGatewayBudget", err)
	}
	if !delResp.GetDeleted() {
		return fmt.Errorf("FAIL: DeleteGatewayBudget(%s) returned deleted=false", bid)
	}
	deleted = true

	var after gatewaypb.ListGatewayBudgetsResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayBudgetsPath, nil, &after); err != nil {
		return Fail("ListGatewayBudgets(after delete)", err)
	}
	if findBudget(after.GetBudgets(), bid) != nil {
		return fmt.Errorf("FAIL: budget %s still present in ListGatewayBudgets after delete", bid)
	}

	var delAgain gatewaypb.DeleteGatewayBudgetResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayBudgetPath(bid), nil, &delAgain); err != nil {
		return Fail("DeleteGatewayBudget(idempotent)", err)
	}
	if delAgain.GetDeleted() {
		return fmt.Errorf("FAIL: second DeleteGatewayBudget(%s) returned deleted=true, want false", bid)
	}
	OK(fmt.Sprintf("budget %s created, listed, and deleted", bid))
	return nil
}

func caseGatewayPriceLifecycle(ctx context.Context, e *Env) error {
	pattern := strings.ToLower(e.Name("model"))

	var before gatewaypb.ResolveGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPriceResolvePath(pattern), nil, &before); err != nil {
		return Fail("ResolveGatewayPrice(before)", err)
	}
	if before.GetPriced() {
		return fmt.Errorf("FAIL: synthetic model %q resolved as priced before SetGatewayPrice", pattern)
	}

	const (
		inputMicros  int64 = 1_230_000
		outputMicros int64 = 4_560_000
	)
	var setResp gatewaypb.SetGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodPut, GatewayPricesPath, &gatewaypb.SetGatewayPriceRequest{
		Pattern: pattern,
		Terms: &gatewaypb.GatewayPriceTerms{
			Rates: &gatewaypb.GatewayPriceRates{
				InputMicrosPerMillion:  int64Ptr(inputMicros),
				OutputMicrosPerMillion: int64Ptr(outputMicros),
			},
		},
	}, &setResp); err != nil {
		return Fail("SetGatewayPrice", err)
	}
	deleted := false
	e.Defer("gateway price "+pattern, func(ctx context.Context) error {
		if deleted {
			return ErrAlreadyGone
		}
		_, err := e.Client.Do(ctx, http.MethodDelete, GatewayPriceDeletePath(pattern), nil, nil)
		return err
	})

	var listed gatewaypb.ListGatewayPricesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPricesPath+"?includeHistory=true", nil, &listed); err != nil {
		return Fail("ListGatewayPrices", err)
	}
	if findPrice(listed.GetPrices(), pattern) == nil {
		return fmt.Errorf("FAIL: price %q missing from ListGatewayPrices", pattern)
	}
	foundHistory := false
	for _, h := range listed.GetHistory() {
		if h.GetPattern() == pattern {
			foundHistory = true
			break
		}
	}
	if !foundHistory {
		return fmt.Errorf("FAIL: price %q missing from ListGatewayPrices(includeHistory=true) history", pattern)
	}

	var resolved gatewaypb.ResolveGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPriceResolvePath(pattern), nil, &resolved); err != nil {
		return Fail("ResolveGatewayPrice(override)", err)
	}
	if !resolved.GetPriced() || resolved.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE {
		return fmt.Errorf("FAIL: ResolveGatewayPrice(%q) = priced:%v source:%s, want true ENTERPRISE",
			pattern, resolved.GetPriced(), resolved.GetSource())
	}
	rates := resolved.GetTerms().GetRates()
	if rates == nil || rates.GetInputMicrosPerMillion() != inputMicros || rates.GetOutputMicrosPerMillion() != outputMicros {
		return fmt.Errorf("FAIL: ResolveGatewayPrice(%q) returned rates %+v, want input=%d output=%d",
			pattern, rates, inputMicros, outputMicros)
	}

	var delResp gatewaypb.DeleteGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodDelete, GatewayPriceDeletePath(pattern), nil, &delResp); err != nil {
		return Fail("DeleteGatewayPrice", err)
	}
	if !delResp.GetDeleted() {
		return fmt.Errorf("FAIL: DeleteGatewayPrice(%q) returned deleted=false", pattern)
	}
	deleted = true

	var after gatewaypb.ResolveGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPriceResolvePath(pattern), nil, &after); err != nil {
		return Fail("ResolveGatewayPrice(after delete)", err)
	}
	if after.GetPriced() {
		return fmt.Errorf("FAIL: synthetic model %q still resolves as priced after DeleteGatewayPrice", pattern)
	}

	var builtIn gatewaypb.ResolveGatewayPriceResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayPriceResolvePath(knownBuiltInModel), nil, &builtIn); err != nil {
		return Fail("ResolveGatewayPrice(built-in)", err)
	}
	if !builtIn.GetPriced() {
		return fmt.Errorf("FAIL: known model %q resolved as unpriced", knownBuiltInModel)
	}
	OK(fmt.Sprintf("price %s set, listed with history, resolved, and deleted; %s resolved from %s",
		pattern, knownBuiltInModel, builtIn.GetSource()))
	return nil
}

func caseGatewayTokenLifecycle(ctx context.Context, e *Env) error {
	if err := exerciseGatewayTokenKind(ctx, e, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY, "gw-tok"); err != nil {
		return err
	}
	st, err := gwStatus(ctx, e)
	if err != nil {
		return err
	}
	if hasOTLPTokenSlot(st) {
		if err := exerciseGatewayTokenKind(ctx, e, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP, "otlp-tok"); err != nil {
			return err
		}
	} else {
		Note(fmt.Sprintf("skipping OTLP token sub-check: active=%d limit=%d", st.GetActiveOtlpTokens(), st.GetMaxOtlpTokens()))
	}
	return nil
}

func exerciseGatewayTokenKind(ctx context.Context, e *Env, kind gatewaypb.GatewayTokenKind, suffix string) error {
	m, err := mintGatewayToken(ctx, e, kind, suffix)
	if err != nil {
		return err
	}
	if m.tok.GetKind() != kind {
		return fmt.Errorf("FAIL: minted token kind = %s, want %s", m.tok.GetKind(), kind)
	}
	if m.tok.GetLast4() == "" {
		return fmt.Errorf("FAIL: minted token %s has empty last4", m.tok.GetTokenId())
	}

	var listed gatewaypb.ListGatewayTokensResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayTokensPath, nil, &listed); err != nil {
		return Fail("ListGatewayTokens", err)
	}
	if findGatewayToken(listed.GetTokens(), m.tok.GetTokenId()) == nil {
		return fmt.Errorf("FAIL: token %s missing from ListGatewayTokens", m.tok.GetTokenId())
	}
	rawJSON, _ := protojson.Marshal(&listed)
	if strings.Contains(string(rawJSON), m.raw) {
		return fmt.Errorf("FAIL: ListGatewayTokens leaked raw secret for token %s", m.tok.GetTokenId())
	}

	revoked, err := m.revoke(ctx, e)
	if err != nil {
		return Fail("RevokeGatewayToken", err)
	}
	if !revoked {
		return fmt.Errorf("FAIL: RevokeGatewayToken(%s) returned revoked=false", m.tok.GetTokenId())
	}

	var withRevoked gatewaypb.ListGatewayTokensResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayTokensPath+"?includeRevoked=true", nil, &withRevoked); err != nil {
		return Fail("ListGatewayTokens(includeRevoked)", err)
	}
	got := findGatewayToken(withRevoked.GetTokens(), m.tok.GetTokenId())
	if got == nil || got.GetRevokedAt() == nil {
		return fmt.Errorf("FAIL: revoked token %s not marked revoked in includeRevoked listing", m.tok.GetTokenId())
	}
	OK(fmt.Sprintf("gateway token %s (%s) created, listed without secret, and revoked", m.tok.GetTokenId(), kind))
	return nil
}

func caseGatewayTelemetryReads(ctx context.Context, e *Env) error {
	var events gatewaypb.ListGatewayEventsResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayEventsPath+"?pageSize=5&bypassCache=true", nil, &events); err != nil {
		return Fail("ListGatewayEvents", err)
	}
	if len(events.GetEvents()) > 5 {
		return fmt.Errorf("FAIL: ListGatewayEvents(pageSize=5) returned %d events", len(events.GetEvents()))
	}

	var usage gatewaypb.GetGatewayUsageResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, GatewayUsagePath+"?bypassCache=true", nil, &usage); err != nil {
		return Fail("GetGatewayUsage", err)
	}
	if usage.GetTotalRequests() < 0 {
		return fmt.Errorf("FAIL: GetGatewayUsage returned negative totalRequests=%d", usage.GetTotalRequests())
	}

	var daily gatewaypb.GetGatewayUsageSeriesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet,
		GatewayUsageSeriesPath+"?granularity=GATEWAY_USAGE_GRANULARITY_DAILY&bypassCache=true", nil, &daily); err != nil {
		return Fail("GetGatewayUsageSeries(daily)", err)
	}
	if daily.GetGranularity() != gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_DAILY {
		return fmt.Errorf("FAIL: daily usage series returned granularity %s", daily.GetGranularity())
	}

	var monthly gatewaypb.GetGatewayUsageSeriesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet,
		GatewayUsageSeriesPath+"?granularity=GATEWAY_USAGE_GRANULARITY_MONTHLY&bypassCache=true", nil, &monthly); err != nil {
		return Fail("GetGatewayUsageSeries(monthly)", err)
	}
	if monthly.GetGranularity() != gatewaypb.GatewayUsageGranularity_GATEWAY_USAGE_GRANULARITY_MONTHLY {
		return fmt.Errorf("FAIL: monthly usage series returned granularity %s", monthly.GetGranularity())
	}
	OK(fmt.Sprintf("telemetry reads ok (events=%d totalRequests=%d dailyBuckets=%d monthlyBuckets=%d)",
		len(events.GetEvents()), usage.GetTotalRequests(), len(daily.GetBuckets()), len(monthly.GetBuckets())))
	return nil
}

func caseGatewayOTLPHTTP(ctx context.Context, e *Env) error {
	st, err := gwStatus(ctx, e)
	if err != nil {
		return err
	}
	base := strings.TrimRight(strings.TrimSpace(st.GetOtlpHttpEndpoint()), "/")
	if base == "" {
		base = e.Client.Endpoint()
	}

	httpClient := &http.Client{}
	code, msg, err := postOTLP(ctx, httpClient, base+OTLPTracesPath, "application/json", "", invalidGatewayTokenProbe, []byte("{}"))
	if err != nil {
		return Fail("OTLP/HTTP invalid-token probe", err)
	}
	if code == http.StatusNotImplemented {
		return fmt.Errorf("FAIL: POST %s%s returned HTTP 501 (jennah-proxy -otlp-endpoint is not configured): %s", base, OTLPTracesPath, msg)
	}
	if code != http.StatusUnauthorized {
		return fmt.Errorf("FAIL: POST %s%s with invalid token returned HTTP %d, want 401: %s", base, OTLPTracesPath, code, msg)
	}
	OK("OTLP/HTTP rejected invalid gateway token with HTTP 401")

	m, err := mintGatewayToken(ctx, e, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP, "otlp-http")
	if err != nil {
		return err
	}

	emptyProto, err := proto.Marshal(&coltracepb.ExportTraceServiceRequest{})
	if err != nil {
		return Fail("marshal empty OTLP traces", err)
	}
	gzipJSON, err := gzipBytes([]byte("{}"))
	if err != nil {
		return Fail("gzip empty OTLP JSON", err)
	}

	probes := []struct {
		name     string
		path     string
		ctype    string
		encoding string
		body     []byte
	}{
		{"traces json", OTLPTracesPath, "application/json", "", []byte("{}")},
		{"traces protobuf", OTLPTracesPath, "application/x-protobuf", "", emptyProto},
		{"traces json gzip", OTLPTracesPath, "application/json", "gzip", gzipJSON},
		{"logs json", OTLPLogsPath, "application/json", "", []byte("{}")},
		{"metrics json", OTLPMetricsPath, "application/json", "", []byte("{}")},
	}
	for _, p := range probes {
		statusCode, respBody, err := postOTLP(ctx, httpClient, base+p.path, p.ctype, p.encoding, m.raw, p.body)
		if err != nil {
			return Fail("OTLP/HTTP "+p.name, err)
		}
		if statusCode != http.StatusOK {
			return fmt.Errorf("FAIL: OTLP/HTTP %s (%s%s) returned HTTP %d, want 200: %s", p.name, base, p.path, statusCode, respBody)
		}
	}
	OK(fmt.Sprintf("OTLP/HTTP accepted empty batches across traces, logs, and metrics at %s", base))

	if revoked, err := m.revoke(ctx, e); err != nil || !revoked {
		return fmt.Errorf("FAIL: revoke OTLP HTTP token %s: revoked=%v err=%v", m.tok.GetTokenId(), revoked, err)
	}
	return nil
}

func caseGatewayExtAuthzGRPC(ctx context.Context, e *Env) error {
	st, err := gwStatus(ctx, e)
	if err != nil {
		return err
	}
	rawTarget := gatewayGRPCTarget(e, st)
	addr, useTLS, err := parseGatewayGRPCTarget(rawTarget)
	if err != nil {
		return Fail("parse gateway gRPC target", err)
	}
	creds := insecure.NewCredentials()
	if useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return Fail("dial gateway gRPC "+addr, err)
	}
	defer conn.Close()

	authClient := authv3.NewAuthorizationClient(conn)
	traceClient := coltracepb.NewTraceServiceClient(conn)
	withSecret := func(parent context.Context, secret string) context.Context {
		return metadata.NewOutgoingContext(parent, metadata.Pairs(otlphttp.HeaderGatewaySecret, secret))
	}

	// 1. Invalid token -> Unauthenticated.
	callCtx, cancel := context.WithTimeout(withSecret(ctx, invalidGatewayTokenProbe), requestTimeout)
	_, err = authClient.Check(callCtx, &authv3.CheckRequest{})
	cancel()
	if status.Code(err) != codes.Unauthenticated {
		return fmt.Errorf("FAIL: ext_authz Check with invalid token returned %v (%v), want Unauthenticated", status.Code(err), err)
	}
	OK(fmt.Sprintf("ext_authz (%s) rejected invalid token with Unauthenticated", addr))

	// 2. OTLP token: refused on ext_authz Check, accepted on empty OTLP/gRPC Export.
	otlpTok, err := mintGatewayToken(ctx, e, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_OTLP, "grpc-otlp")
	if err != nil {
		return err
	}
	callCtx, cancel = context.WithTimeout(withSecret(ctx, otlpTok.raw), requestTimeout)
	_, err = authClient.Check(callCtx, &authv3.CheckRequest{})
	cancel()
	if status.Code(err) != codes.PermissionDenied {
		return fmt.Errorf("FAIL: ext_authz Check with OTLP token returned %v (%v), want PermissionDenied", status.Code(err), err)
	}
	callCtx, cancel = context.WithTimeout(withSecret(ctx, otlpTok.raw), requestTimeout)
	_, err = traceClient.Export(callCtx, &coltracepb.ExportTraceServiceRequest{})
	cancel()
	if err != nil {
		return Fail("OTLP/gRPC Export(empty)", err)
	}
	if revoked, err := otlpTok.revoke(ctx, e); err != nil || !revoked {
		return fmt.Errorf("FAIL: revoke OTLP gRPC token %s: revoked=%v err=%v", otlpTok.tok.GetTokenId(), revoked, err)
	}
	OK("OTLP token refused on ext_authz Check (PermissionDenied) and accepted on empty OTLP/gRPC Export")

	// 3. Inline gateway token + missing caller credential -> denied CheckResponse (HTTP 401).
	// Returns before EventMeter.RecordCheck and enqueueDenial, so zero DB rows are written.
	gwTok, err := mintGatewayToken(ctx, e, gatewaypb.GatewayTokenKind_GATEWAY_TOKEN_KIND_GATEWAY, "grpc-gw")
	if err != nil {
		return err
	}
	callCtx, cancel = context.WithTimeout(withSecret(ctx, gwTok.raw), requestTimeout)
	checkResp, err := authClient.Check(callCtx, &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method: http.MethodPost,
					Path:   "/v1/messages",
				},
			},
		},
	})
	cancel()
	if err != nil {
		return Fail("ext_authz Check(missing caller auth)", err)
	}
	if checkResp.GetStatus().GetCode() != int32(codes.Unauthenticated) {
		return fmt.Errorf("FAIL: ext_authz Check(missing caller auth) status code = %d, want %d (Unauthenticated)",
			checkResp.GetStatus().GetCode(), codes.Unauthenticated)
	}
	if checkResp.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
		return fmt.Errorf("FAIL: ext_authz Check(missing caller auth) HTTP status = %v, want Unauthorized (401)",
			checkResp.GetDeniedResponse().GetStatus().GetCode())
	}
	if revoked, err := gwTok.revoke(ctx, e); err != nil || !revoked {
		return fmt.Errorf("FAIL: revoke gateway gRPC token %s: revoked=%v err=%v", gwTok.tok.GetTokenId(), revoked, err)
	}
	OK("inline gateway token admitted to ext_authz and denied missing caller credential with HTTP 401")
	return nil
}
