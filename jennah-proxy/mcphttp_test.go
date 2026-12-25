package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/mcpsurface"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// fakePlatform is an in-process gRPC backend for the endpoint: it records the
// authorization each call carried, reaches only the agents it is told about, and
// answers memory calls with fixed values.
type fakePlatform struct {
	agentpb.UnimplementedScopeServiceServer
	agentpb.UnimplementedMemoryServiceServer
	approvalpb.UnimplementedApprovalServiceServer
	authpb.UnimplementedAuthServiceServer
	gatewaypb.UnimplementedGatewayServiceServer

	reachable map[string]bool

	mu           sync.Mutex
	auths        []string
	gatewayAuths []string
}

func (p *fakePlatform) saw(ctx context.Context) {
	md, _ := metadata.FromIncomingContext(ctx)
	p.mu.Lock()
	p.auths = append(p.auths, strings.Join(md.Get("authorization"), ","))
	p.mu.Unlock()
}

func (p *fakePlatform) WhoAmI(ctx context.Context, _ *authpb.WhoAmIRequest) (*authpb.WhoAmIResponse, error) {
	p.saw(ctx)
	return &authpb.WhoAmIResponse{}, nil
}

func (p *fakePlatform) GetScope(ctx context.Context, in *agentpb.GetScopeRequest) (*agentpb.GetScopeResponse, error) {
	p.saw(ctx)
	if !p.reachable[in.GetScopeId()] {
		return nil, status.Error(codes.NotFound, "scope not found")
	}
	return &agentpb.GetScopeResponse{Scope: &agentpb.MemoryScope{ScopeId: in.GetScopeId(), Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT}}, nil
}

func (p *fakePlatform) QueryMemory(ctx context.Context, _ *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	p.saw(ctx)
	return &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
		{ChunkId: "c1", RawContent: "the user lives in Osaka"},
	}}}, nil
}

func (p *fakePlatform) InspectMemory(ctx context.Context, _ *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error) {
	p.saw(ctx)
	return &agentpb.InspectMemoryResponse{}, nil
}

func (p *fakePlatform) GetGatewayStatus(ctx context.Context, _ *gatewaypb.GetGatewayStatusRequest) (*gatewaypb.GetGatewayStatusResponse, error) {
	p.saw(ctx)
	md, _ := metadata.FromIncomingContext(ctx)
	auth := strings.Join(md.Get("authorization"), ",")
	p.mu.Lock()
	p.gatewayAuths = append(p.gatewayAuths, auth)
	p.mu.Unlock()
	return &gatewaypb.GetGatewayStatusResponse{
		Enabled:              true,
		ControlPlaneEndpoint: auth,
	}, nil
}

func (p *fakePlatform) ListGatewayPolicies(ctx context.Context, _ *gatewaypb.ListGatewayPoliciesRequest) (*gatewaypb.ListGatewayPoliciesResponse, error) {
	p.saw(ctx)
	md, _ := metadata.FromIncomingContext(ctx)
	auth := strings.Join(md.Get("authorization"), ",")
	p.mu.Lock()
	p.gatewayAuths = append(p.gatewayAuths, auth)
	p.mu.Unlock()
	return &gatewaypb.ListGatewayPoliciesResponse{
		Policies: []*gatewaypb.GatewayPolicy{{PolicyId: auth}},
	}, nil
}

func (p *fakePlatform) authorizations() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.auths...)
}

// endpoint serves the proxy's real mux, CORS wrapper included, over a fake
// platform, and returns its base URL and the captured request log.
func endpoint(t *testing.T, p *fakePlatform) (string, *[]string) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	agentpb.RegisterScopeServiceServer(gs, p)
	authpb.RegisterAuthServiceServer(gs, p)
	agentpb.RegisterMemoryServiceServer(gs, p)
	approvalpb.RegisterApprovalServiceServer(gs, p)
	gatewaypb.RegisterGatewayServiceServer(gs, p)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	var mu sync.Mutex
	var logs []string
	h := newMCPHandler(conn, "test")
	h.logf = func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	gw := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	srv := httptest.NewServer(withCORS(newMux(&authHandlers{}, newBillingHandlers(nil), h, gw), ""))
	t.Cleanup(srv.Close)
	return srv.URL, &logs
}

// bearerTransport adds a credential to every request a client makes.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func dial(t *testing.T, url, token string) (*mcp.ClientSession, error) {
	t.Helper()
	tr := &mcp.StreamableClientTransport{Endpoint: url, HTTPClient: &http.Client{Transport: bearerTransport{token}},
		MaxRetries: 0, DisableStandaloneSSE: true}
	return mcp.NewClient(&mcp.Implementation{Name: "hosted-runtime", Version: "1"}, nil).Connect(t.Context(), tr, nil)
}

func get(t *testing.T, url string, header map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b strings.Builder
	buf := make([]byte, 4096)
	n, _ := res.Body.Read(buf)
	b.Write(buf[:n])
	return res, b.String()
}

// A hosted runtime configured with a URL and an API key attaches, lists the one
// surface, and calls a tool; every call reaches the platform with that request's
// credential and no other.
func TestMCPEndpointServesTheSurface(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{"support.bot-01": true}}
	base, logs := endpoint(t, p)

	cs, err := dial(t, base+"/mcp?memory=support.bot-01", "jennah_sk_live")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	want := slices.Clone(mcpsurface.Published(mcpsurface.Config{Memory: "support.bot-01"}))
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Errorf("published %v, want %v", names, want)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: mcpsurface.ToolRecall, Arguments: map[string]any{"query": "where does the user live"}})
	if err != nil || res.IsError {
		t.Fatalf("recall: %v %v", err, res)
	}

	auths := p.authorizations()
	if len(auths) == 0 {
		t.Fatal("no call reached the platform")
	}
	for _, a := range auths {
		if a != "Bearer jennah_sk_live" {
			t.Errorf("a platform call carried authorization %q, want exactly the request's", a)
		}
	}

	// The request log names the workspace and the tool, and carries neither the
	// credential nor the arguments.
	all := strings.Join(*logs, "\n")
	if !strings.Contains(all, `tool="recall_memory"`) || !strings.Contains(all, `memory="support.bot-01"`) {
		t.Errorf("the log does not name the memory scope and tool:\n%s", all)
	}
	for _, secret := range []string{"jennah_sk_live", "where does the user live"} {
		if strings.Contains(all, secret) {
			t.Errorf("the request log contains %q:\n%s", secret, all)
		}
	}
}

// Two consecutive connections with two credentials: neither request's credential
// reaches the platform on the other's calls.
func TestMCPEndpointKeepsCredentialsPerRequest(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{"support.bot-01": true}}
	base, _ := endpoint(t, p)
	for _, tok := range []string{"jennah_sk_a", "access-token-b"} {
		cs, err := dial(t, base+"/mcp?memory=support.bot-01", tok)
		if err != nil {
			t.Fatalf("connect with %s: %v", tok, err)
		}
		if _, err := cs.ListTools(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		cs.Close()
	}
	seen := map[string]bool{}
	for _, a := range p.authorizations() {
		seen[a] = true
	}
	if !seen["Bearer jennah_sk_a"] || !seen["Bearer access-token-b"] || len(seen) != 2 {
		t.Errorf("authorizations seen = %v; want each request's own, including a forwarded login token", seen)
	}
}

func TestMCPEndpointRefusals(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{"support.bot-01": true}}
	base, _ := endpoint(t, p)
	auth := map[string]string{"Authorization": "Bearer jennah_sk_live"}

	for name, tc := range map[string]struct {
		path   string
		header map[string]string
		code   int
		says   string
	}{
		"no credential":     {"/mcp?memory=support.bot-01", nil, http.StatusUnauthorized, "API key"},
		"old form":          {"/mcp/support.bot-01", auth, http.StatusNotFound, "/mcp?memory=support.bot-01"},
		"trailing slash":    {"/mcp/", auth, http.StatusNotFound, "The MCP endpoint is /mcp."},
		"two segments":      {"/mcp/a/b", auth, http.StatusNotFound, "The MCP endpoint is /mcp."},
		"selector metachar": {"/mcp/support.*", auth, http.StatusNotFound, "The MCP endpoint is /mcp."},
		"unknown parameter": {"/mcp?memory=support.bot-01&aprover=x@y", auth, http.StatusBadRequest, "aprover"},
		"two memories":      {"/mcp?memory=a&memory=b", auth, http.StatusBadRequest, "memory names one scope"},
		"bad quorum":        {"/mcp?approver=x@y&quorum=most", auth, http.StatusBadRequest, "quorum"},
		"bad lifetime":      {"/mcp?approver=x@y&approval_ttl=forever", auth, http.StatusBadRequest, "approval_ttl"},
		"policy, no one":    {"/mcp?quorum=all", auth, http.StatusBadRequest, "approver"},
		"from a browser": {"/mcp?memory=support.bot-01", map[string]string{"Authorization": "Bearer jennah_sk_live",
			"Origin": "http://localhost:3000"}, http.StatusForbidden, "browser"},
	} {
		t.Run(name, func(t *testing.T) {
			res, body := get(t, base+tc.path, tc.header)
			if res.StatusCode != tc.code || !strings.Contains(body, tc.says) {
				t.Errorf("%s = %d %q; want %d naming %q", tc.path, res.StatusCode, body, tc.code, tc.says)
			}
			if res.Header.Get("Access-Control-Allow-Origin") != "" {
				t.Error("the MCP endpoint answered with CORS headers")
			}
		})
	}
	if res, _ := get(t, base+"/mcp?memory=support.bot-01", nil); res.Header.Get("WWW-Authenticate") == "" {
		t.Error("an unauthenticated request was not told how to authenticate")
	}
}

// A key whose reach does not cover the URL's workspace fails at connection, naming
// the workspace, rather than connecting and denying every call.
func TestMCPEndpointUnreachableWorkspaceFailsAtInitialize(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{}}
	base, _ := endpoint(t, p)
	_, err := dial(t, base+"/mcp?memory=support.bot-01", "jennah_sk_narrow")
	if err == nil || !strings.Contains(err.Error(), "support.bot-01") || !strings.Contains(err.Error(), "not reachable") {
		t.Fatalf("connect to an unreachable workspace = %v; want a failure naming it", err)
	}
}

// The URL's approval configuration reaches the surface: approvers publish the
// approval tools.
func TestMCPEndpointApprovalConfiguration(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{"support.bot-01": true}}
	base, _ := endpoint(t, p)
	cs, err := dial(t, base+"/mcp?memory=support.bot-01&approver=lead@acme.example&quorum=all&approval_ttl=2h", "jennah_sk_live")
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hasRequest := false
	for _, tool := range tools.Tools {
		hasRequest = hasRequest || tool.Name == mcpsurface.ToolRequestApproval
	}
	if !hasRequest {
		t.Error("with an approver configured the endpoint doesn't publish request_approval")
	}
}

func TestMCPConfigOf(t *testing.T) {
	cfg, err := mcpConfigOf(map[string][]string{"memory": {"support.bot-01"}, "approver": {"a@x, b@x", "c@x"}, "quorum": {"ALL"}, "approval_ttl": {"90m"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Approvers) != 3 || cfg.Quorum != approvalpb.Quorum_QUORUM_ALL || cfg.ApprovalTTL.Minutes() != 90 {
		t.Errorf("config = %+v", cfg)
	}
}

// Hosts on the older protocol connect with `initialize` rather than discovery;
// the reach check holds on that handshake too.
func TestMCPEndpointUnreachableWorkspaceFailsLegacyInitialize(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{}}
	base, _ := endpoint(t, p)
	req, _ := http.NewRequest(http.MethodPost, base+"/mcp?memory=support.bot-01", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"old-host","version":"1"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer jennah_sk_narrow")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var reply struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(res.Body).Decode(&reply); err != nil {
		t.Fatalf("decode reply (HTTP %d): %v", res.StatusCode, err)
	}
	if reply.Error == nil || !strings.Contains(reply.Error.Message, "support.bot-01") || !strings.Contains(reply.Error.Message, "not reachable") {
		t.Fatalf("legacy initialize against an unreachable workspace = %+v; want an error naming it", reply.Error)
	}
}

// A stateless request can list tools without any handshake; with a credential
// that cannot reach the workspace (a revoked or invalid key), the listing is
// refused like the handshake is, rather than answered from the static surface.
func TestMCPEndpointToolListingChecksReach(t *testing.T) {
	list := func(base string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+"/mcp?memory=support.bot-01", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
		req.Header.Set("Authorization", "Bearer jennah_sk_revoked")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var reply map[string]any
		if err := json.NewDecoder(res.Body).Decode(&reply); err != nil {
			t.Fatalf("decode reply (HTTP %d): %v", res.StatusCode, err)
		}
		return reply
	}

	unreachable, _ := endpoint(t, &fakePlatform{reachable: map[string]bool{}})
	reply := list(unreachable)
	errObj, _ := reply["error"].(map[string]any)
	if errObj == nil || !strings.Contains(fmt.Sprint(errObj["message"]), "not reachable") {
		t.Fatalf("tools/list with an unreachable workspace = %v; want an error naming it", reply)
	}

	reachable, _ := endpoint(t, &fakePlatform{reachable: map[string]bool{"support.bot-01": true}})
	if result, _ := list(reachable)["result"].(map[string]any); result == nil {
		t.Fatal("tools/list with a reachable workspace was refused")
	}
}

// The remote endpoint sends the specified instructions on the sessionless
// handshake (server/discover), the one this SDK's client uses
// (add-mcp-server-instructions).
func TestMCPEndpointSendsInstructionsOnDiscover(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{"support.bot-01": true}}
	base, logs := endpoint(t, p)
	cs, err := dial(t, base+"/mcp?memory=support.bot-01&approver=lead@acme.example", "jennah_sk_live")
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if !strings.Contains(strings.Join(*logs, "\n"), `method="server/discover"`) {
		t.Fatalf("the client did not connect with server/discover; this test would not cover the sessionless handshake:\n%s", strings.Join(*logs, "\n"))
	}
	ir := cs.InitializeResult()
	if ir == nil {
		t.Fatal("no handshake result")
	}
	want := mcpsurface.Instructions(mcpsurface.Config{Memory: "support.bot-01", Approvers: []string{"lead@acme.example"}})
	if ir.Instructions != want {
		t.Fatalf("server/discover carried instructions %q, want the specified text for this configuration", ir.Instructions)
	}
}

func TestMCPEndpointManagedAgentsFlag(t *testing.T) {
	// Default OSS proxy hides Enterprise managed-agents tools.
	p := &fakePlatform{reachable: map[string]bool{}}
	base, _ := endpoint(t, p)
	cs, err := dial(t, base+"/mcp", "jennah_sk_live")
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == mcpsurface.ToolListManagedAgents || tool.Name == mcpsurface.ToolDescribeManagedAgent {
			t.Errorf("default OSS proxy published Enterprise tool %q", tool.Name)
		}
	}

	// Enabling managed agents publishes both tools.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	authpb.RegisterAuthServiceServer(gs, p)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	h := newMCPHandler(conn, "test")
	h.enableManagedAgents = true
	srv := httptest.NewServer(withCORS(newMux(&authHandlers{}, newBillingHandlers(nil), h, http.NotFoundHandler()), ""))
	t.Cleanup(srv.Close)

	csEnt, err := dial(t, srv.URL+"/mcp", "jennah_sk_live")
	if err != nil {
		t.Fatal(err)
	}
	defer csEnt.Close()
	resEnt, err := csEnt.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range resEnt.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, mcpsurface.ToolListManagedAgents) || !slices.Contains(names, mcpsurface.ToolDescribeManagedAgent) {
		t.Fatalf("proxy with enableManagedAgents=true published %v; want managed-agents tools included", names)
	}
}

type oauthWhoAmIPlatform struct {
	fakePlatform
	whoResp *authpb.WhoAmIResponse
	whoErr  error
}

func (p *oauthWhoAmIPlatform) WhoAmI(ctx context.Context, _ *authpb.WhoAmIRequest) (*authpb.WhoAmIResponse, error) {
	p.saw(ctx)
	if p.whoErr != nil {
		return nil, p.whoErr
	}
	return p.whoResp, nil
}

func TestMCPEndpointOAuthPinnedWriteTargetsAndChallenge(t *testing.T) {
	p := &oauthWhoAmIPlatform{
		fakePlatform: fakePlatform{reachable: map[string]bool{"support.bot-01": true}},
		whoResp: &authpb.WhoAmIResponse{
			Identity:    &authpb.Identity{Email: "alice@example.com"},
			Permissions: []string{"agent.agents:read", "agent.memory:read", "agent.memory:write"},
			OauthGrant: &authpb.OAuthGrant{
				GrantId:     "og-1",
				ClientName:  "Claude",
				Scopes:      []string{"agent.agents:read", "agent.memory:read", "agent.memory:write"},
				MemoryScope: "support.bot-01",
			},
		},
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	authpb.RegisterAuthServiceServer(gs, p)
	agentpb.RegisterScopeServiceServer(gs, p)
	agentpb.RegisterMemoryServiceServer(gs, p)
	approvalpb.RegisterApprovalServiceServer(gs, p)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	h := newMCPHandler(conn, "test")
	h.oauthEnabled = true
	h.publicBaseURL = "https://api.example.com"
	srv := httptest.NewServer(withCORS(newMux(&authHandlers{}, newBillingHandlers(nil), h, http.NotFoundHandler()), ""))
	t.Cleanup(srv.Close)

	// Unauthenticated 401 includes resource_metadata.
	unauthReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized || !strings.Contains(unauthResp.Header.Get("WWW-Authenticate"), `resource_metadata="https://api.example.com/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("unauth /mcp = (%d, %q)", unauthResp.StatusCode, unauthResp.Header.Get("WWW-Authenticate"))
	}

	// Browser Origin still returns 403.
	originReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
	originReq.Header.Set("Origin", "https://evil.example")
	originResp, err := http.DefaultClient.Do(originReq)
	if err != nil {
		t.Fatal(err)
	}
	originResp.Body.Close()
	if originResp.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin /mcp status = %d, want 403", originResp.StatusCode)
	}

	// Conflicting query param on OAuth token returns 403.
	conflictReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp?memory=other.agent", nil)
	conflictReq.Header.Set("Authorization", "Bearer jennah_oat_testtoken")
	conflictResp, err := http.DefaultClient.Do(conflictReq)
	if err != nil {
		t.Fatal(err)
	}
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusForbidden {
		t.Fatalf("conflicting query /mcp status = %d, want 403", conflictResp.StatusCode)
	}

	// Bare /mcp publishes write tools pinned to support.bot-01.
	cs, err := dial(t, srv.URL+"/mcp", "jennah_oat_testtoken")
	if err != nil {
		t.Fatalf("dial bare /mcp with oauth token: %v", err)
	}
	defer cs.Close()
	toolsRes, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range toolsRes.Tools {
		names = append(names, tool.Name)
	}
	if !slices.Contains(names, mcpsurface.ToolWrite) || !slices.Contains(names, mcpsurface.ToolOutcome) {
		t.Fatalf("expected pinned write tools on bare /mcp, got %v", names)
	}

	// Revoked/invalid OAuth token returns 401 with resource_metadata.
	p.whoErr = status.Error(codes.Unauthenticated, "revoked")
	revReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", nil)
	revReq.Header.Set("Authorization", "Bearer jennah_oat_revoked")
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil {
		t.Fatal(err)
	}
	revResp.Body.Close()
	if revResp.StatusCode != http.StatusUnauthorized || !strings.Contains(revResp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("revoked oauth /mcp = (%d, %q)", revResp.StatusCode, revResp.Header.Get("WWW-Authenticate"))
	}
}

func TestMCPEndpointGatewayToolsAndCredentialIsolation(t *testing.T) {
	p := &fakePlatform{reachable: map[string]bool{}}
	base, _ := endpoint(t, p)

	cs, err := dial(t, base+"/mcp", "jennah_sk_alpha")
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	for _, want := range []string{
		mcpsurface.ToolGetGatewayStatus,
		mcpsurface.ToolListGatewayPolicies,
		mcpsurface.ToolListGatewayTokens,
		mcpsurface.ToolListGatewayBudgets,
		mcpsurface.ToolListGatewayPrices,
		mcpsurface.ToolResolveGatewayPrice,
		mcpsurface.ToolGetGatewayUsage,
		mcpsurface.ToolListGatewayEvents,
	} {
		if !slices.Contains(names, want) {
			t.Errorf("tools/list missing gateway tool %q: %v", want, names)
		}
	}

	// Concurrent requests with distinct bearer tokens must never cross-contaminate.
	tokens := []string{"jennah_sk_alpha", "jennah_sk_beta"}
	var wg sync.WaitGroup
	errs := make(chan error, len(tokens)*20)
	for _, tok := range tokens {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			session, err := dial(t, base+"/mcp", token)
			if err != nil {
				errs <- err
				return
			}
			defer session.Close()
			wantAuth := "Bearer " + token
			for range 10 {
				res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: mcpsurface.ToolGetGatewayStatus})
				if err != nil || res.IsError {
					errs <- fmt.Errorf("status call failed: %v %v", err, res)
					return
				}
				var st mcpsurface.GatewayStatusOutput
				raw, _ := json.Marshal(res.StructuredContent)
				if err := json.Unmarshal(raw, &st); err != nil {
					errs <- err
					return
				}
				if st.ControlPlaneEndpoint != wantAuth {
					errs <- fmt.Errorf("get_gateway_status saw %q, want %q", st.ControlPlaneEndpoint, wantAuth)
					return
				}

				pres, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: mcpsurface.ToolListGatewayPolicies})
				if err != nil || pres.IsError {
					errs <- fmt.Errorf("policies call failed: %v %v", err, pres)
					return
				}
				var pol mcpsurface.ListGatewayPoliciesOutput
				praw, _ := json.Marshal(pres.StructuredContent)
				if err := json.Unmarshal(praw, &pol); err != nil {
					errs <- err
					return
				}
				if len(pol.Policies) != 1 || pol.Policies[0].PolicyID != wantAuth {
					errs <- fmt.Errorf("list_gateway_policies saw %+v, want %q", pol.Policies, wantAuth)
					return
				}
			}
		}(tok)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
