package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/token"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func testSigner(t *testing.T) *token.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	signer, err := token.NewSigner(pemBytes, "https://jennah.example.com", "jennah", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

type fakeKeys struct {
	byHash map[string]*authstore.ResolvedAPIKey
	roles  map[string]string
}

func (f *fakeKeys) ResolveAPIKey(_ context.Context, keyHash string, _ time.Time) (*authstore.ResolvedAPIKey, error) {
	rk, ok := f.byHash[keyHash]
	if !ok {
		return nil, authstore.ErrAPIKeyNotFound
	}
	return rk, nil
}
func (f *fakeKeys) TouchAPIKey(context.Context, string)          {}
func (f *fakeKeys) AccessTokenSuperseded(string, time.Time) bool { return false }
func (f *fakeKeys) RoleFor(_ context.Context, userID, entID string) (string, error) {
	if r, ok := f.roles[entID+"/"+userID]; ok {
		return r, nil
	}
	return "", authstore.ErrNotMember
}

type fakeApprovals struct {
	items map[string]*approvals.Approval
}

func (f *fakeApprovals) Get(_ context.Context, entID, appID string) (*approvals.GetResult, error) {
	a, ok := f.items[entID+"/"+appID]
	if !ok {
		return nil, approvals.ErrNotFound
	}
	return &approvals.GetResult{Approval: a}, nil
}
func (f *fakeApprovals) LatestByGatewayAction(context.Context, string, string) (*approvals.GatewayApproval, error) {
	return nil, nil
}
func (f *fakeApprovals) UseGatewayApproval(context.Context, string, string, string) error {
	return approvals.ErrNotFound
}

type recordingAuditSink struct {
	mu     sync.Mutex
	events []extension.AuditEvent
}

func (s *recordingAuditSink) Name() string { return "test-audit" }
func (s *recordingAuditSink) Emit(_ context.Context, ev extension.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

type denyModelExtPolicy struct {
	denyModel string
}

func (p denyModelExtPolicy) Name() string { return "test-ext-policy" }
func (p denyModelExtPolicy) Evaluate(_ context.Context, req extension.PolicyRequest) (extension.PolicyDecision, error) {
	if req.Attrs["model"] == p.denyModel {
		return extension.PolicyDecision{Allowed: false, Reason: "blocked by external OPA policy"}, nil
	}
	return extension.PolicyDecision{Allowed: true}, nil
}

func makeCheckReq(method, path string, headers map[string]string, body string) *authv3.CheckRequest {
	return &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method:  method,
					Path:    path,
					Headers: headers,
					RawBody: []byte(body),
				},
			},
		},
	}
}

func headerMap(opts []*corev3.HeaderValueOption) map[string]string {
	out := make(map[string]string, len(opts))
	for _, o := range opts {
		out[o.GetHeader().GetKey()] = o.GetHeader().GetValue()
	}
	return out
}

func TestGlobMatchAndExtractRequest(t *testing.T) {
	if !GlobMatch("bedrock/*claude*", "bedrock/anthropic.claude-sonnet-4") {
		t.Fatal("expected wildcard match")
	}
	if GlobMatch("bedrock/*opus*", "bedrock/anthropic.claude-sonnet-4") {
		t.Fatal("unexpected wildcard match")
	}

	// OpenAI JSON body extraction.
	req1 := &authv3.AttributeContext_HttpRequest{
		Method:  "POST",
		Path:    "/v1/chat/completions",
		Headers: map[string]string{"Authorization": "Bearer tok-1"},
		RawBody: []byte(`{"model":"gpt-4.1-mini","messages":[]}`),
	}
	r1 := ExtractRequest(req1)
	ParseBody(req1, &r1)
	if r1.AuthToken != "tok-1" || r1.Model != "gpt-4.1-mini" {
		t.Fatalf("r1 = %+v", r1)
	}

	// Anthropic x-api-key + Bedrock path extraction.
	r2 := ExtractRequest(&authv3.AttributeContext_HttpRequest{
		Method: "POST",
		Path:   "/model/anthropic.claude-sonnet-4/converse?trace=1",
		HeaderMap: &corev3.HeaderMap{
			Headers: []*corev3.HeaderValue{{Key: "x-api-key", RawValue: []byte("jennah_sk_abc")}},
		},
	})
	if r2.AuthToken != "jennah_sk_abc" || r2.Model != "anthropic.claude-sonnet-4" || r2.PathForm != PathFormBedrock || r2.Path != "/model/anthropic.claude-sonnet-4/converse" {
		t.Fatalf("r2 = %+v", r2)
	}

	// MCP JSON-RPC tool extraction.
	req3 := &authv3.AttributeContext_HttpRequest{
		Method:  "POST",
		Path:    "/mcp",
		Headers: map[string]string{"authorization": "Bearer tok-mcp"},
		Body:    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"datasets:write","arguments":{}}}`,
	}
	r3 := ExtractRequest(req3)
	ParseBody(req3, &r3)
	if r3.MCPMethod != "tools/call" || r3.MCPTool != "datasets:write" {
		t.Fatalf("r3 = %+v", r3)
	}
}

func TestExtAuthzEndToEndPoliciesApprovalsAndRateLimit(t *testing.T) {
	ctx := context.Background()
	signer := testSigner(t)
	now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)

	rawAPIKey := "jennah_sk_gateway_test_secret_1234567890"
	keys := &fakeKeys{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(rawAPIKey): {
				KeyID:           "key-1",
				EnterpriseID:    "ent-1",
				CreatedByUserID: "user-1",
				Tier:            "paid",
			},
		},
		roles: map[string]string{
			"ent-1/user-1": authstore.RoleAdmin,
		},
	}
	apprStore := &fakeApprovals{
		items: map[string]*approvals.Approval{
			"ent-1/app-ok": {
				EnterpriseID: "ent-1",
				ApprovalID:   "app-ok",
				Status:       approvals.StatusApproved,
				ExpiresAt:    now.Add(time.Hour),
			},
			"ent-1/app-pending": {
				EnterpriseID: "ent-1",
				ApprovalID:   "app-pending",
				Status:       approvals.StatusPending,
				ExpiresAt:    now.Add(time.Hour),
			},
			"ent-1/app-expired": {
				EnterpriseID: "ent-1",
				ApprovalID:   "app-expired",
				Status:       approvals.StatusApproved,
				ExpiresAt:    now.Add(-time.Minute),
			},
		},
	}

	extReg := extension.NewRegistry()
	auditSink := &recordingAuditSink{}
	_ = extReg.RegisterAuditSink(auditSink)
	_ = extReg.RegisterPolicyEvaluator(denyModelExtPolicy{denyModel: "opa-blocked-model"})

	srv, err := NewServer(Config{
		Auth:                  NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-shared-secret"}),
		StripAuthHeaders:      true,
		StripAuthExcludePaths: []string{"/mcp"},
		Policy: PolicySet{
			DefaultEffect: EffectDeny,
			Rules: []Rule{
				{
					ID:     "deny-bad-tool",
					Effect: EffectDeny,
					MCPTools: []string{
						"shell:*",
					},
				},
				{
					ID:              "approve-opus",
					Effect:          EffectAllow,
					Models:          []string{"*claude-opus*"},
					RequireApproval: true,
					CaptureDataset:  "ds-opus",
				},
				{
					ID:             "allow-sonnet",
					Effect:         EffectAllow,
					Roles:          []string{"admin", "root"},
					Models:         []string{"*claude-sonnet*", "opa-blocked-model"},
					CaptureDataset: "ds-sonnet",
				},
				{
					ID:     "allow-mcp-read",
					Effect: EffectAllow,
					Paths:  []string{"/mcp"},
				},
			},
		},
		Signer:     signer,
		Keys:       keys,
		Roles:      keys,
		Approvals:  apprStore,
		Extensions: extReg,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// Serve over real gRPC to verify wire protocol compatibility.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	authv3.RegisterAuthorizationServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := authv3.NewAuthorizationClient(conn)

	// 1. Missing shared secret fails at gRPC transport level.
	if _, err := client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", nil, `{}`)); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing shared secret: got %v, want Unauthenticated", err)
	}

	gwCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(HeaderGatewaySecret, "gw-shared-secret"))

	// 2. Missing bearer token returns Envoy 401 DeniedHttpResponse.
	rMissing, err := client.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", nil, `{"model":"claude-sonnet-4"}`))
	if err != nil {
		t.Fatalf("Check(missing bearer): %v", err)
	}
	if rMissing.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
		t.Fatalf("missing bearer status = %v, want 401", rMissing.GetDeniedResponse().GetStatus())
	}

	// 3. Allowed LLM request with API key injects x-jennah-* headers and strips authorization.
	rOK, err := client.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawAPIKey,
	}, `{"model":"anthropic.claude-sonnet-4"}`))
	if err != nil {
		t.Fatalf("Check(allowed sonnet): %v", err)
	}
	if rOK.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("expected OK, got %+v", rOK)
	}
	hdrs := headerMap(rOK.GetOkResponse().GetHeaders())
	if hdrs[HeaderOrgID] != "ent-1" || hdrs[HeaderActorID] != "user-1" ||
		hdrs[HeaderKeyID] != "key-1" || hdrs[HeaderRole] != "admin" ||
		hdrs[HeaderPolicyID] != "allow-sonnet" || hdrs[HeaderModel] != "anthropic.claude-sonnet-4" ||
		hdrs[HeaderCaptureDataset] != "ds-sonnet" {
		t.Fatalf("unexpected injected headers: %+v", hdrs)
	}
	removed := rOK.GetOkResponse().GetHeadersToRemove()
	if !slices.Contains(removed, "authorization") || !slices.Contains(removed, "x-api-key") {
		t.Fatalf("expected auth headers removed on LLM route, got %v", removed)
	}
	if rOK.GetDynamicMetadata().GetFields()["org_id"].GetStringValue() != "ent-1" {
		t.Fatalf("unexpected dynamic metadata: %+v", rOK.GetDynamicMetadata())
	}

	// 4. MCP route preserves authorization header (excluded via StripAuthExcludePaths) and enforces MCP tool deny.
	jwtTok, err := signer.Mint("user-1", "a@example.com", "oidc", "ent-1", "paid", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	rMCPAllow, err := client.Check(gwCtx, makeCheckReq("POST", "/mcp", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"memory:query"}}`))
	if err != nil || rMCPAllow.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("Check(mcp allow) = (%+v, %v)", rMCPAllow, err)
	}
	if slices.Contains(rMCPAllow.GetOkResponse().GetHeadersToRemove(), "authorization") {
		t.Fatalf("MCP route should preserve authorization header, got removed=%v", rMCPAllow.GetOkResponse().GetHeadersToRemove())
	}
	if !slices.Contains(rMCPAllow.GetOkResponse().GetHeadersToRemove(), HeaderKeyID) {
		t.Fatalf("JWT request must scrub client-spoofable x-jennah-key-id header")
	}

	rMCPDeny, err := client.Check(gwCtx, makeCheckReq("POST", "/mcp", map[string]string{
		"authorization": "Bearer " + jwtTok,
	}, `{"jsonrpc":"2.0","method":"tools/call","params":{"name":"shell:exec"}}`))
	if err != nil || rMCPDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("Check(mcp deny) = (%+v, %v), want 403", rMCPDeny, err)
	}

	// 5. Extension PolicyEvaluator denies opa-blocked-model even though static rule allowed it.
	rExtDeny, err := client.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawAPIKey,
	}, `{"model":"opa-blocked-model"}`))
	if err != nil || rExtDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("Check(ext deny) = (%+v, %v), want 403", rExtDeny, err)
	}

	// 6. Approval-gated model: missing, pending, expired -> 403 approval_required; approved -> 200 OK.
	for _, tc := range []struct {
		name       string
		approvalID string
		wantOK     bool
	}{
		{"missing", "", false},
		{"pending", "app-pending", false},
		{"expired", "app-expired", false},
		{"approved", "app-ok", true},
	} {
		h := map[string]string{"authorization": "Bearer " + rawAPIKey}
		if tc.approvalID != "" {
			h[HeaderApprovalID] = tc.approvalID
		}
		resp, err := client.Check(gwCtx, makeCheckReq("POST", "/v1/chat/completions", h, `{"model":"anthropic.claude-opus-4"}`))
		if err != nil {
			t.Fatalf("approval %s: %v", tc.name, err)
		}
		if tc.wantOK {
			if resp.GetStatus().GetCode() != int32(codes.OK) {
				t.Fatalf("approval %s: got %+v, want OK", tc.name, resp)
			}
		} else {
			if resp.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
				t.Fatalf("approval %s: got %+v, want 403", tc.name, resp)
			}
			var body struct {
				Error struct {
					Type string `json:"type"`
				} `json:"error"`
			}
			_ = json.Unmarshal([]byte(resp.GetDeniedResponse().GetBody()), &body)
			if body.Error.Type != "approval_required" {
				t.Fatalf("approval %s: error.type = %q, want approval_required", tc.name, body.Error.Type)
			}
		}
	}

	if len(auditSink.events) == 0 {
		t.Fatal("expected audit events emitted to extension AuditSink")
	}

	// 7. Per-enterprise rate limit triggers 429 TooManyRequests.
	rlSrv, err := NewServer(Config{
		MaxRequestsPerMinute: 1,
		Policy:               PolicySet{DefaultEffect: EffectAllow},
		Signer:               signer,
		Keys:                 keys,
	})
	if err != nil {
		t.Fatal(err)
	}
	req1, err := rlSrv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawAPIKey}, `{}`))
	if err != nil || req1.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("first rate-limited request failed: (%+v, %v)", req1, err)
	}
	req2, err := rlSrv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawAPIKey}, `{}`))
	if err != nil || req2.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
		t.Fatalf("second request should be 429, got (%+v, %v)", req2, err)
	}
}

// startExtAuthz serves cfg over real gRPC; the context carries the shared secret.
func startExtAuthz(t *testing.T, cfg Config) (authv3.AuthorizationClient, context.Context) {
	t.Helper()
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(grpc.MaxRecvMsgSize(8 << 20)) // as runExtAuthzGrpc
	authv3.RegisterAuthorizationServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, cfg.Auth.cfg.SharedSecret))
	return authv3.NewAuthorizationClient(conn), ctx
}

// extractionTestKeys returns one admin API key (key-1, ent-1).
func extractionTestKeys(rawAPIKey string) *fakeKeys {
	return &fakeKeys{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(rawAPIKey): {
				KeyID:           "key-1",
				EnterpriseID:    "ent-1",
				CreatedByUserID: "user-1",
				Tier:            "paid",
			},
		},
		roles: map[string]string{"ent-1/user-1": authstore.RoleAdmin},
	}
}

// extractAndParse runs the two extraction steps Check runs, in order.
func extractAndParse(req *authv3.CheckRequest) RequestInfo {
	h := req.GetAttributes().GetRequest().GetHttp()
	info := ExtractRequest(h)
	ParseBody(h, &info)
	return info
}

func TestExtractRequestIgnoresClientModelHeader(t *testing.T) {
	// Header names an allowed model, body names another. Policy must see the
	// body model, the one the provider runs.
	got := extractAndParse(makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		HeaderModel: "allowed-cheap-model",
	}, `{"model":"denied-expensive-model"}`))
	if got.Model != "denied-expensive-model" || got.Invalid != "" {
		t.Fatalf("header must not override body model: got model=%q invalid=%q", got.Model, got.Invalid)
	}
	if !slices.Contains(got.ClientHeaders, HeaderModel) {
		t.Fatalf("client x-jennah-* header names must be recorded, got %v", got.ClientHeaders)
	}

	// Bedrock-style path with no body: the header must not win over the path.
	got = extractAndParse(makeCheckReq("POST", "/model/anthropic.claude-sonnet-4/converse", map[string]string{
		HeaderModel: "allowed-cheap-model",
	}, ""))
	if got.Model != "anthropic.claude-sonnet-4" || got.Invalid != "" {
		t.Fatalf("header must not override path model: got model=%q invalid=%q", got.Model, got.Invalid)
	}

	// Path and body agree: fine. Disagree: invalid.
	got = extractAndParse(makeCheckReq("POST", "/model/m-1/invoke", nil, `{"model":"m-1"}`))
	if got.Model != "m-1" || got.Invalid != "" {
		t.Fatalf("matching path and body model: got model=%q invalid=%q", got.Model, got.Invalid)
	}
	got = extractAndParse(makeCheckReq("POST", "/model/m-1/invoke", nil, `{"model":"m-2"}`))
	if got.Invalid != InvalidModelMismatch || got.Model != "m-1" || got.PathForm != PathFormBedrock {
		t.Fatalf("path versus body mismatch: got model=%q form=%q invalid=%q", got.Model, got.PathForm, got.Invalid)
	}
	// The Bedrock form compares byte for byte: a case-only difference is a mismatch.
	got = extractAndParse(makeCheckReq("POST", "/model/anthropic.claude-sonnet-4/converse", nil, `{"model":"Anthropic.Claude-Sonnet-4"}`))
	if got.Invalid != InvalidModelMismatch {
		t.Fatalf("case-only difference: got invalid=%q, want %q", got.Invalid, InvalidModelMismatch)
	}

	// A body that is not a JSON object is invalid, an empty body is not.
	got = extractAndParse(makeCheckReq("POST", "/v1/chat/completions", nil, `{"model":"den`))
	if got.Invalid != InvalidBody {
		t.Fatalf("truncated body: got invalid=%q, want %q", got.Invalid, InvalidBody)
	}
	got = extractAndParse(makeCheckReq("GET", "/v1/models", nil, ""))
	if got.Invalid != "" {
		t.Fatalf("empty body must stay evaluable, got invalid=%q", got.Invalid)
	}
	// No path model and no body: the header is still not a fallback.
	got = extractAndParse(makeCheckReq("GET", "/v1/models", map[string]string{HeaderModel: "allowed-cheap-model"}, ""))
	if got.Model != "" || got.PathForm != "" || got.Invalid != "" {
		t.Fatalf("header-only request must have no model: got %+v", got)
	}
}

func TestParseBodyRejectsAmbiguousBodies(t *testing.T) {
	extract := func(body string) RequestInfo {
		return extractAndParse(makeCheckReq("POST", "/v1/chat/completions", nil, body))
	}
	// Exact key only, in either order: a differently cased key is not the model,
	// because the provider reads the exact one.
	for _, body := range []string{
		`{"model":"denied-expensive-model","MODEL":"allowed-cheap-model"}`,
		`{"MODEL":"allowed-cheap-model","model":"denied-expensive-model"}`,
	} {
		if got := extract(body); got.Model != "denied-expensive-model" || got.Invalid != "" {
			t.Fatalf("%s: got model=%q invalid=%q", body, got.Model, got.Invalid)
		}
	}
	if got := extract(`{"MODEL":"allowed-cheap-model"}`); got.Model != "" || got.Invalid != "" {
		t.Fatalf("case-variant key alone must not name a model: got model=%q invalid=%q", got.Model, got.Invalid)
	}
	// Anything but one object with unique keys and string envelope fields: invalid.
	for _, body := range []string{
		`{"model":"allowed-cheap-model","model":"denied-expensive-model"}`,
		`null`, `"x"`, `[{"model":"x"}]`, `{"model":"x"} {}`, `{"model":5}`, `{"model":null}`,
		`{"jsonrpc":2,"method":"tools/call"}`, `{"jsonrpc":"2.0","method":123}`,
	} {
		if got := extract(body); got.Invalid != InvalidBody {
			t.Fatalf("%s: got invalid=%q, want %q", body, got.Invalid, InvalidBody)
		}
	}
	// Whitespace only is an empty body.
	if got := extract(" \n"); got.Invalid != "" || got.Model != "" {
		t.Fatalf("whitespace body: got model=%q invalid=%q", got.Model, got.Invalid)
	}
	// The MCP tool name still comes from params.
	got := extractAndParse(makeCheckReq("POST", "/mcp", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_search"}}`))
	if got.MCPMethod != "tools/call" || got.MCPTool != "memory_search" || got.Invalid != "" {
		t.Fatalf("mcp: got method=%q tool=%q invalid=%q", got.MCPMethod, got.MCPTool, got.Invalid)
	}
	// params follow the same rule: exact name key, no repeats, string name.
	mcp := func(params string) RequestInfo {
		return extractAndParse(makeCheckReq("POST", "/mcp", nil, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}`))
	}
	if got := mcp(`{"name":"shell:exec","NAME":"memory:query"}`); got.MCPTool != "shell:exec" || got.Invalid != "" {
		t.Fatalf("case-variant name key: got tool=%q invalid=%q", got.MCPTool, got.Invalid)
	}
	for _, params := range []string{`{"name":"a","name":"b"}`, `{"name":5}`, `{"name":null}`, `["shell:exec"]`, `null`} {
		if got := mcp(params); got.Invalid != InvalidBody {
			t.Fatalf("params %s: got invalid=%q, want %q", params, got.Invalid, InvalidBody)
		}
	}
}

func TestExtAuthzDeniesTruncatedBodyBeforePolicy(t *testing.T) {
	rawAPIKey := "jennah_sk_gateway_test_secret_trunc_1234"
	extReg := extension.NewRegistry()
	auditSink := &recordingAuditSink{}
	_ = extReg.RegisterAuditSink(auditSink)
	client, ctx := startExtAuthz(t, Config{
		Auth: NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-shared-secret"}),
		Policy: PolicySet{
			DefaultEffect: EffectAllow,
			Rules: []Rule{{
				ID:     "deny-expensive",
				Effect: EffectDeny,
				Models: []string{"denied-expensive-model"},
			}, {
				ID:       "deny-shell",
				Effect:   EffectDeny,
				MCPTools: []string{"shell:*"},
			}},
		},
		Keys:       extractionTestKeys(rawAPIKey),
		Roles:      extractionTestKeys(rawAPIKey),
		Extensions: extReg,
		Now:        time.Now,
	})
	auth := map[string]string{"authorization": "Bearer " + rawAPIKey}

	// A long prompt whose model field sits past the proxy's old 64 KiB body cap.
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "user", "content": strings.Repeat("x", 70000)}},
		"model":    "denied-expensive-model",
	})

	// Intact body: the deny rule fires.
	r, err := client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", auth, string(body)))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("intact body: got (%+v, %v), want 403 policy_denied", r.GetDeniedResponse().GetStatus(), err)
	}

	// Cut at 64 KiB, as allowPartialMessage: true forwarded it: reject, do not
	// evaluate with an empty model.
	r, err = client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", auth, string(body[:65536])))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_BadRequest {
		t.Fatalf("truncated body: got (%+v, %v), want 400", r.GetDeniedResponse().GetStatus(), err)
	}
	if !strings.Contains(r.GetDeniedResponse().GetBody(), `"invalid_request_error"`) {
		t.Fatalf("truncated body: unexpected error body %s", r.GetDeniedResponse().GetBody())
	}
	last := auditSink.events[len(auditSink.events)-1]
	if last.Outcome != "deny" || last.Metadata["reason"] != InvalidBody {
		t.Fatalf("truncated body audit = %+v, want deny/%s", last, InvalidBody)
	}

	// A whole body just over the 4 MiB proxy limit still fits the 8 MiB server limit.
	big, _ := json.Marshal(map[string]any{
		"messages": []map[string]string{{"role": "user", "content": strings.Repeat("y", 4500000)}},
		"model":    "allowed-cheap-model",
	})
	if r, err := client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", auth, string(big))); err != nil || r.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("4.5 MiB body: got (%v, %v), want OK", r.GetStatus(), err)
	}

	// Unauthenticated: 401, not 400, so probes learn nothing about body handling.
	r, err = client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", nil, string(body[:65536])))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
		t.Fatalf("unauthenticated truncated body: got (%+v, %v), want 401", r.GetDeniedResponse().GetStatus(), err)
	}

	// Path model and body model disagree, or differ only in case: rejected the same way.
	for name, req := range map[string]*authv3.CheckRequest{
		"mismatch":  makeCheckReq("POST", "/model/allowed-cheap-model/converse", auth, `{"model":"denied-expensive-model"}`),
		"case-only": makeCheckReq("POST", "/model/anthropic.claude-sonnet-4/converse", auth, `{"model":"Anthropic.Claude-Sonnet-4"}`),
	} {
		r, err = client.Check(ctx, req)
		if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_BadRequest {
			t.Fatalf("%s: got (%+v, %v), want 400", name, r.GetDeniedResponse().GetStatus(), err)
		}
		if !strings.Contains(r.GetDeniedResponse().GetBody(), `"invalid_request_error"`) {
			t.Fatalf("%s: unexpected error body %s", name, r.GetDeniedResponse().GetBody())
		}
		if last := auditSink.events[len(auditSink.events)-1]; last.Metadata["reason"] != InvalidModelMismatch {
			t.Fatalf("%s audit reason = %q, want %s", name, last.Metadata["reason"], InvalidModelMismatch)
		}
	}

	// A non-string model and a repeated model key are unparseable, not "no model".
	for name, body := range map[string]string{
		"non-string model": `{"model":123}`,
		"repeated key":     `{"model":"allowed-cheap-model","model":"denied-expensive-model"}`,
	} {
		r, err = client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", auth, body))
		if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_BadRequest {
			t.Fatalf("%s: got (%+v, %v), want 400", name, r.GetDeniedResponse().GetStatus(), err)
		}
		if last := auditSink.events[len(auditSink.events)-1]; last.Metadata["reason"] != InvalidBody {
			t.Fatalf("%s audit reason = %q, want %s", name, last.Metadata["reason"], InvalidBody)
		}
	}

	// A differently cased key beside the real one does not change what policy sees.
	r, err = client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", auth, `{"model":"denied-expensive-model","MODEL":"allowed-cheap-model"}`))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden || !strings.Contains(r.GetDeniedResponse().GetBody(), `"policy_denied"`) {
		t.Fatalf("cased model key: got (%+v, %v), want 403 policy_denied", r.GetDeniedResponse(), err)
	}
	r, err = client.Check(ctx, makeCheckReq("POST", "/mcp", auth, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"shell:exec","NAME":"memory:query"}}`))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden || !strings.Contains(r.GetDeniedResponse().GetBody(), `"policy_denied"`) {
		t.Fatalf("cased tool name: got (%+v, %v), want 403 policy_denied", r.GetDeniedResponse(), err)
	}
}

func TestExtAuthzClientHeadersCannotSpoofPolicyOrUpstream(t *testing.T) {
	rawAPIKey := "jennah_sk_gateway_test_secret_spoof_1234"
	client, ctx := startExtAuthz(t, Config{
		Auth: NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-shared-secret"}),
		Policy: PolicySet{
			DefaultEffect: EffectDeny,
			Rules: []Rule{{
				ID:     "allow-cheap",
				Effect: EffectAllow,
				Models: []string{"allowed-cheap-model"},
			}},
		},
		Keys:  extractionTestKeys(rawAPIKey),
		Roles: extractionTestKeys(rawAPIKey),
		Now:   time.Now,
	})

	// Header alone, no path model, no body model: nothing to allow, so denied.
	r0, err := client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawAPIKey,
		HeaderModel:     "allowed-cheap-model",
	}, `{}`))
	if err != nil || r0.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden {
		t.Fatalf("header-only request: got (%+v, %v), want 403", r0.GetDeniedResponse(), err)
	}

	// Allowed model in the header, denied model in the body: denied.
	r, err := client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization": "Bearer " + rawAPIKey,
		HeaderModel:     "allowed-cheap-model",
	}, `{"model":"denied-expensive-model"}`))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Forbidden || !strings.Contains(r.GetDeniedResponse().GetBody(), `"policy_denied"`) {
		t.Fatalf("spoofed model header: got (%+v, %v), want 403 policy_denied", r.GetDeniedResponse(), err)
	}

	// Forged governance headers on an allowed request: Jennah overwrites the ones
	// it sets and removes the rest.
	r, err = client.Check(ctx, makeCheckReq("POST", "/v1/chat/completions", map[string]string{
		"authorization":  "Bearer " + rawAPIKey,
		HeaderModel:      "denied-expensive-model",
		HeaderRole:       "root",
		HeaderPolicyID:   "forged",
		HeaderApprovalID: "apr-1",
		"x-jennah-extra": "forged",
	}, `{"model":"allowed-cheap-model"}`))
	if err != nil || r.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("allowed request: got (%+v, %v), want OK", r, err)
	}
	hdrs := headerMap(r.GetOkResponse().GetHeaders())
	if hdrs[HeaderModel] != "allowed-cheap-model" || hdrs[HeaderRole] != "admin" || hdrs[HeaderPolicyID] != "allow-cheap" {
		t.Fatalf("injected headers must come from Jennah, got %+v", hdrs)
	}
	for _, h := range r.GetOkResponse().GetHeaders() {
		if h.GetAppendAction() != corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD {
			t.Fatalf("header %s must overwrite the client copy, got %v", h.GetHeader().GetKey(), h.GetAppendAction())
		}
	}
	if removed := r.GetOkResponse().GetHeadersToRemove(); !slices.Contains(removed, "x-jennah-extra") || !slices.Contains(removed, HeaderApprovalID) {
		t.Fatalf("unknown client x-jennah-* headers and the approval id must be stripped, got removed=%v", removed)
	}
}

// 3.5: the body is parsed after authentication and before the rate limiter, so
// a throttled call still records its model, and no credential means no parse.
func TestExtAuthzRateLimitedDenialKeepsModel(t *testing.T) {
	rawAPIKey := "jennah_sk_gateway_test_secret_rate_1234"
	extReg := extension.NewRegistry()
	auditSink := &recordingAuditSink{}
	_ = extReg.RegisterAuditSink(auditSink)
	client, ctx := startExtAuthz(t, Config{
		Auth:                 NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-shared-secret"}),
		Policy:               PolicySet{DefaultEffect: EffectAllow},
		MaxRequestsPerMinute: 1,
		Keys:                 extractionTestKeys(rawAPIKey),
		Roles:                extractionTestKeys(rawAPIKey),
		Extensions:           extReg,
		Now:                  time.Now,
	})
	auth := map[string]string{"authorization": "Bearer " + rawAPIKey}
	body := `{"model":"m-1","jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_search"}}`
	if r, err := client.Check(ctx, makeCheckReq("POST", "/mcp", auth, body)); err != nil || r.GetStatus().GetCode() != int32(codes.OK) {
		t.Fatalf("first call: got (%+v, %v), want OK", r, err)
	}
	r, err := client.Check(ctx, makeCheckReq("POST", "/mcp", auth, body))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_TooManyRequests {
		t.Fatalf("second call: got (%+v, %v), want 429", r, err)
	}
	last := auditSink.events[len(auditSink.events)-1]
	if last.Metadata["reason"] != "rate_limited" || last.Metadata["model"] != "m-1" || last.Metadata["mcp_tool"] != "memory_search" {
		t.Fatalf("rate-limited audit must keep model and tool: got %+v", last.Metadata)
	}
	// No credential: 401 and nothing parsed, so the audit carries no tool.
	r, err = client.Check(ctx, makeCheckReq("POST", "/mcp", nil, body))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
		t.Fatalf("unauthenticated: got (%+v, %v), want 401", r, err)
	}
	last = auditSink.events[len(auditSink.events)-1]
	if _, parsed := last.Metadata["mcp_tool"]; parsed || last.Metadata["reason"] != "missing_credentials" {
		t.Fatalf("unauthenticated audit must not carry body fields: got %+v", last.Metadata)
	}
	r, err = client.Check(ctx, makeCheckReq("POST", "/mcp", map[string]string{"authorization": "Bearer jennah_sk_gateway_test_secret_bad_0000"}, body))
	if err != nil || r.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_Unauthorized {
		t.Fatalf("bad credential: got (%+v, %v), want 401", r, err)
	}
	last = auditSink.events[len(auditSink.events)-1]
	if _, parsed := last.Metadata["mcp_tool"]; parsed || last.Metadata["reason"] != "invalid_credentials" {
		t.Fatalf("bad-credential audit must not carry body fields: got %+v", last.Metadata)
	}
}

func TestParseFailureMode(t *testing.T) {
	var zero FailureMode
	if zero.IsAllow() {
		t.Fatal("zero FailureMode must fail closed (IsAllow() == false)")
	}
	for raw, want := range map[string]FailureMode{
		"":        FailureModeDeny,
		"deny":    FailureModeDeny,
		" DENY ":  FailureModeDeny,
		"allow":   FailureModeAllow,
		" Allow ": FailureModeAllow,
	} {
		got, err := ParseFailureMode(raw)
		if err != nil {
			t.Fatalf("ParseFailureMode(%q): unexpected error %v", raw, err)
		}
		if got != want {
			t.Errorf("ParseFailureMode(%q) = %q, want %q", raw, got, want)
		}
		if got.IsAllow() != (want == FailureModeAllow) {
			t.Errorf("(%q).IsAllow() = %v, want %v", got, got.IsAllow(), want == FailureModeAllow)
		}
	}
	for _, bad := range []string{"maybe", "open", "fail-open"} {
		if _, err := ParseFailureMode(bad); err == nil {
			t.Errorf("ParseFailureMode(%q): expected error, got nil", bad)
		}
	}
}
