package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"slices"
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
		return nil, errors.New("not found")
	}
	return &approvals.GetResult{Approval: a}, nil
}

type recordingAuditSink struct {
	events []extension.AuditEvent
}

func (s *recordingAuditSink) Name() string { return "test-audit" }
func (s *recordingAuditSink) Emit(_ context.Context, ev extension.AuditEvent) error {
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
	r1 := ExtractRequest(&authv3.AttributeContext_HttpRequest{
		Method:  "POST",
		Path:    "/v1/chat/completions",
		Headers: map[string]string{"Authorization": "Bearer tok-1"},
		RawBody: []byte(`{"model":"gpt-4.1-mini","messages":[]}`),
	})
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
	if r2.AuthToken != "jennah_sk_abc" || r2.Model != "anthropic.claude-sonnet-4" || r2.Path != "/model/anthropic.claude-sonnet-4/converse" {
		t.Fatalf("r2 = %+v", r2)
	}

	// MCP JSON-RPC tool extraction.
	r3 := ExtractRequest(&authv3.AttributeContext_HttpRequest{
		Method:  "POST",
		Path:    "/mcp",
		Headers: map[string]string{"authorization": "Bearer tok-mcp"},
		Body:    `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"datasets:write","arguments":{}}}`,
	})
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
		SharedSecret:          "gw-shared-secret",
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
