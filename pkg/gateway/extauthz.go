package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/token"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/golang/glog"
	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/time/rate"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

const defaultRateLimiterCacheSize = 4096

// RoleLookup resolves a caller's active membership role in an enterprise.
// authstore.Backend satisfies this interface.
type RoleLookup interface {
	RoleFor(ctx context.Context, userID, enterpriseID string) (string, error)
}

// ApprovalLookup loads an enterprise approval record to verify approval-gated
// gateway policies. approvals.Backend satisfies this interface.
type ApprovalLookup interface {
	Get(ctx context.Context, enterpriseID, approvalID string) (*approvals.GetResult, error)
}

// Config wires dependencies and governance rules into Server.
type Config struct {
	// SharedSecret, when non-empty, requires callers of ext_authz Check to send
	// the matching value in gRPC metadata key x-jennah-gateway-secret.
	SharedSecret string
	// Policy holds the ordered allow/deny and approval-gate rules.
	Policy PolicySet
	// StripAuthHeaders removes incoming authorization and x-api-key headers from
	// upstream requests so Jennah credentials never leak to model providers.
	StripAuthHeaders bool
	// StripAuthExcludePaths lists path prefixes or globs (for example, "/mcp")
	// where incoming authorization headers are preserved on upstream forwarding.
	StripAuthExcludePaths []string
	// MaxRequestsPerMinute caps requests per minute per enterprise (0 = unlimited).
	MaxRequestsPerMinute int

	// Dependencies.
	Signer     *token.Signer
	Keys       authmw.APIKeyResolver
	Roles      RoleLookup
	Approvals  ApprovalLookup
	Extensions *extension.Registry
	Now        func() time.Time
}

// Server implements envoy.service.auth.v3.AuthorizationServer for agentgateway.
type Server struct {
	authv3.UnimplementedAuthorizationServer

	cfg       Config
	limiterMu sync.Mutex
	limiters  *simplelru.LRU
}

var _ authv3.AuthorizationServer = (*Server)(nil)

// NewServer constructs an ext_authz Server from cfg.
func NewServer(cfg Config) (*Server, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	var lru *simplelru.LRU
	if cfg.MaxRequestsPerMinute > 0 {
		var err error
		lru, err = simplelru.NewLRU(defaultRateLimiterCacheSize, nil)
		if err != nil {
			return nil, fmt.Errorf("gateway: rate limiter cache: %w", err)
		}
	}
	return &Server{
		cfg:      cfg,
		limiters: lru,
	}, nil
}

// Check evaluates one proxied HTTP/LLM/MCP request from agentgateway.
func (s *Server) Check(ctx context.Context, req *authv3.CheckRequest) (*authv3.CheckResponse, error) {
	if err := s.verifySharedSecret(ctx); err != nil {
		return nil, err
	}

	httpReq := req.GetAttributes().GetRequest().GetHttp()
	info := ExtractRequest(httpReq)

	if info.AuthToken == "" {
		s.emitAudit(ctx, nil, info, "deny", "missing_credentials", "")
		return deniedResponse(codes.Unauthenticated, typev3.StatusCode_Unauthorized, "authentication_error", "Missing bearer token or API key.", "", false), nil
	}

	id, err := authmw.ResolveBearer(ctx, s.cfg.Signer, s.cfg.Keys, info.AuthToken)
	if err != nil {
		s.emitAudit(ctx, nil, info, "deny", "invalid_credentials", "")
		return deniedResponse(codes.Unauthenticated, typev3.StatusCode_Unauthorized, "authentication_error", "Invalid or expired Jennah credential.", "", false), nil
	}

	if !s.allowRate(id.EnterpriseID) {
		s.emitAudit(ctx, id, info, "deny", "rate_limited", "")
		return deniedResponse(codes.ResourceExhausted, typev3.StatusCode_TooManyRequests, "rate_limit_error", "Enterprise gateway request rate limit exceeded.", "", false), nil
	}

	var role string
	if s.cfg.Roles != nil && id.UserID != "" && id.EnterpriseID != "" {
		if r, rerr := s.cfg.Roles.RoleFor(ctx, id.UserID, id.EnterpriseID); rerr == nil {
			role = r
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
	dec := s.cfg.Policy.Evaluate(pIn)
	if !dec.Allowed {
		s.emitAudit(ctx, id, info, "deny", dec.Reason, dec.PolicyID)
		return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "policy_denied", dec.Reason, dec.PolicyID, false), nil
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
		if extErr != nil || !extDec.Allowed {
			reason := extDec.Reason
			if reason == "" {
				reason = "denied by extension policy evaluator"
			}
			s.emitAudit(ctx, id, info, "deny", reason, dec.PolicyID)
			return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "policy_denied", reason, dec.PolicyID, false), nil
		}
	}

	if dec.RequireApproval {
		if ok, reason := s.verifyApproval(ctx, id.EnterpriseID, info.ApprovalID); !ok {
			s.emitAudit(ctx, id, info, "deny", reason, dec.PolicyID)
			return deniedResponse(codes.PermissionDenied, typev3.StatusCode_Forbidden, "approval_required", reason, dec.PolicyID, true), nil
		}
	}

	s.emitAudit(ctx, id, info, "allow", "", dec.PolicyID)
	return s.allowResponse(id, role, info, dec), nil
}

func (s *Server) verifySharedSecret(ctx context.Context) error {
	if s.cfg.SharedSecret == "" {
		return nil
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return status.Error(codes.Unauthenticated, "missing gateway shared secret")
	}
	vals := md.Get(HeaderGatewaySecret)
	if len(vals) == 0 || subtle.ConstantTimeCompare([]byte(vals[0]), []byte(s.cfg.SharedSecret)) != 1 {
		return status.Error(codes.Unauthenticated, "invalid gateway shared secret")
	}
	return nil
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

func (s *Server) verifyApproval(ctx context.Context, enterpriseID, approvalID string) (bool, string) {
	if approvalID == "" {
		return false, "This request requires an approved Jennah approval ID in header x-jennah-approval-id."
	}
	if s.cfg.Approvals == nil {
		return false, "Approval verification is not configured on this deployment."
	}
	res, err := s.cfg.Approvals.Get(ctx, enterpriseID, approvalID)
	if err != nil || res == nil || res.Approval == nil {
		return false, fmt.Sprintf("Approval %q was not found for this enterprise.", approvalID)
	}
	if res.Approval.Status != approvals.StatusApproved {
		return false, fmt.Sprintf("Approval %q is %s, not APPROVED.", approvalID, res.Approval.Status)
	}
	if !res.Approval.ExpiresAt.IsZero() && s.cfg.Now().After(res.Approval.ExpiresAt) {
		return false, fmt.Sprintf("Approval %q has expired.", approvalID)
	}
	return true, ""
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

	if s.cfg.StripAuthHeaders && !pathExcluded(info.Path, s.cfg.StripAuthExcludePaths) {
		remove = append(remove, "authorization", "x-api-key")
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

func setHeader(key, value string) *corev3.HeaderValueOption {
	return &corev3.HeaderValueOption{
		Header:       &corev3.HeaderValue{Key: key, Value: value},
		AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
	}
}

func deniedResponse(grpcCode codes.Code, httpStatus typev3.StatusCode, errType, msg, policyID string, approvalRequired bool) *authv3.CheckResponse {
	errObj := map[string]any{
		"type":    errType,
		"message": msg,
	}
	if policyID != "" {
		errObj["policy_id"] = policyID
	}
	bodyBytes, _ := json.Marshal(map[string]any{"error": errObj})
	hdrs := []*corev3.HeaderValueOption{
		setHeader("content-type", "application/json"),
	}
	if approvalRequired {
		hdrs = append(hdrs, setHeader(HeaderApprovalRequired, "true"))
	}
	return &authv3.CheckResponse{
		Status: &rpcstatus.Status{Code: int32(grpcCode), Message: msg},
		HttpResponse: &authv3.CheckResponse_DeniedResponse{
			DeniedResponse: &authv3.DeniedHttpResponse{
				Status:  &typev3.HttpStatus{Code: httpStatus},
				Headers: hdrs,
				Body:    string(bodyBytes),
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
