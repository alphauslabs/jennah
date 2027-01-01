package subcmds

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/alphauslabs/jennah-sdk-go/credentials"
	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/alphauslabs/jennah/pkg/mcpsurface"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

// The bridge against a platform serving the REAL surface (internal/mcpsurface)
// over the SDK's streamable HTTP handler, as jennah-proxy does, so what a stdio
// host sees through `jnh mcp` is compared with the one implementation rather
// than with a copy of it.

const bridgeWS = "test.agent"

// surfaceBackend answers the surface with fixed memory, and nothing else.
type surfaceBackend struct{}

func (surfaceBackend) WhoAmI(context.Context) (*authpb.WhoAmIResponse, error) {
	return &authpb.WhoAmIResponse{}, nil
}
func (surfaceBackend) GetScope(_ context.Context, id string) (*agentpb.MemoryScope, error) {
	return &agentpb.MemoryScope{ScopeId: id, Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT}, nil
}
func (surfaceBackend) ListScopes(context.Context, int32, string) (*agentpb.ListScopesResponse, error) {
	return &agentpb.ListScopesResponse{}, nil
}
func (surfaceBackend) ListDatasets(context.Context, int32, string) (*datastorepb.ListDatasetsResponse, error) {
	return &datastorepb.ListDatasetsResponse{}, nil
}
func (surfaceBackend) GetSchema(context.Context, string) (*datastorepb.GetSchemaResponse, error) {
	return nil, status.Error(codes.NotFound, "no such dataset")
}
func (surfaceBackend) QueryData(context.Context, *datastorepb.QueryDataRequest) (*datastorepb.QueryDataResponse, error) {
	return &datastorepb.QueryDataResponse{}, nil
}
func (surfaceBackend) ListApprovals(context.Context, *approvalpb.ListApprovalsRequest) (*approvalpb.ListApprovalsResponse, error) {
	return &approvalpb.ListApprovalsResponse{}, nil
}
func (surfaceBackend) QueryMemory(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	return &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
		{ChunkId: "c1", RawContent: "the user lives in Osaka"}}}}, nil
}
func (surfaceBackend) InspectMemory(context.Context, *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error) {
	return &agentpb.InspectMemoryResponse{}, nil
}
func (surfaceBackend) SubmitFormation(_ context.Context, in *agentpb.SubmitFormationRequest) (*agentpb.Formation, error) {
	return &agentpb.Formation{FormationId: "f-1", ScopeId: in.GetScopeId(), State: agentpb.FormationState_FORMATION_STATE_ACCEPTED}, nil
}
func (surfaceBackend) GetFormation(context.Context, string, string) (*agentpb.Formation, error) {
	return nil, status.Error(codes.NotFound, "no such formation")
}
func (surfaceBackend) CreateApproval(context.Context, *approvalpb.CreateApprovalRequest) (*approvalpb.Approval, error) {
	return &approvalpb.Approval{ApprovalId: "a-1", Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING}, nil
}
func (surfaceBackend) GetApproval(context.Context, string) (*approvalpb.GetApprovalResponse, error) {
	return nil, status.Error(codes.NotFound, "no such approval")
}
func (surfaceBackend) GetGatewayStatus(context.Context) (*gatewaypb.GetGatewayStatusResponse, error) {
	return &gatewaypb.GetGatewayStatusResponse{}, nil
}
func (surfaceBackend) ListGatewayPolicies(context.Context) (*gatewaypb.ListGatewayPoliciesResponse, error) {
	return &gatewaypb.ListGatewayPoliciesResponse{}, nil
}
func (surfaceBackend) ListGatewayTokens(context.Context, *gatewaypb.ListGatewayTokensRequest) (*gatewaypb.ListGatewayTokensResponse, error) {
	return &gatewaypb.ListGatewayTokensResponse{}, nil
}
func (surfaceBackend) ListGatewayBudgets(context.Context) (*gatewaypb.ListGatewayBudgetsResponse, error) {
	return &gatewaypb.ListGatewayBudgetsResponse{}, nil
}
func (surfaceBackend) ListGatewayPrices(context.Context, *gatewaypb.ListGatewayPricesRequest) (*gatewaypb.ListGatewayPricesResponse, error) {
	return &gatewaypb.ListGatewayPricesResponse{}, nil
}
func (surfaceBackend) ResolveGatewayPrice(context.Context, string) (*gatewaypb.ResolveGatewayPriceResponse, error) {
	return &gatewaypb.ResolveGatewayPriceResponse{}, nil
}
func (surfaceBackend) GetGatewayUsage(context.Context, *gatewaypb.GetGatewayUsageRequest) (*gatewaypb.GetGatewayUsageResponse, error) {
	return &gatewaypb.GetGatewayUsageResponse{}, nil
}
func (surfaceBackend) ListGatewayEvents(context.Context, *gatewaypb.ListGatewayEventsRequest) (*gatewaypb.ListGatewayEventsResponse, error) {
	return &gatewaypb.ListGatewayEventsResponse{}, nil
}

// bridgePlatform is the platform the bridge relays to.
type bridgePlatform struct {
	*httptest.Server
	mu         sync.Mutex
	valid      map[string]bool // access tokens /mcp accepts
	queries    []url.Values
	refreshed  int
	noEndpoint bool
}

func newBridgePlatform(t *testing.T, valid ...string) *bridgePlatform {
	t.Helper()
	p := &bridgePlatform{valid: map[string]bool{}}
	for _, v := range valid {
		p.valid[v] = true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.refreshed++
		p.valid["fresh-access"] = true
		p.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fresh-access", "refresh_token": "rotated", "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("/v1/scopes/"+bridgeWS, func(w http.ResponseWriter, r *http.Request) {
		writeProto(w, &agentpb.GetScopeResponse{Scope: &agentpb.MemoryScope{ScopeId: bridgeWS, Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT}})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if p.noEndpoint {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		p.mu.Lock()
		ok := p.valid[tok]
		p.queries = append(p.queries, r.URL.Query())
		p.mu.Unlock()
		if !ok {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		cfg := mcpsurface.Config{Memory: r.URL.Query().Get("memory"), Approvers: r.URL.Query()["approver"]}
		mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			return mcpsurface.NewServer(cfg, surfaceBackend{}, mcpsurface.Options{Version: "test"})
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}).ServeHTTP(w, r)
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// newTestBridge builds a bridge against p with an API key, writing to out.
func newTestBridge(t *testing.T, p *bridgePlatform, o mcpOptions, out io.Writer) (*mcpBridge, *bytes.Buffer) {
	t.Helper()
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, p.URL)
	defer restore()
	if o.memory == "" {
		o.memory = bridgeWS
	}
	b, err := newMCPBridge(t.Context(), o, out)
	if err != nil {
		t.Fatalf("newMCPBridge: %v", err)
	}
	var stderr bytes.Buffer
	b.stderr = &stderr
	return b, &stderr
}

// hostOver connects an MCP client to the bridge through stdio-shaped pipes, as a
// local host launching `jnh mcp` would.
func hostOver(t *testing.T, b *mcpBridge) *mcp.ClientSession {
	t.Helper()
	hostR, bridgeW := io.Pipe()
	bridgeR, hostW := io.Pipe()
	b.out = bridgeW
	go func() {
		_ = b.run(context.Background(), bridgeR)
		_ = bridgeW.Close()
	}()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "local-host", Version: "1"}, nil).
		Connect(t.Context(), &mcp.IOTransport{Reader: hostR, Writer: hostW}, nil)
	if err != nil {
		t.Fatalf("connect through the bridge: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// What a host lists through the bridge is what the endpoint publishes, because
// the bridge publishes nothing of its own.
func TestBridgeListsTheEndpointsSurface(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, _ := newTestBridge(t, p, mcpOptions{}, io.Discard)
	cs := hostOver(t, b)

	got, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("list tools through the bridge: %v", err)
	}
	st, ct := mcp.NewInMemoryTransports()
	direct := mcpsurface.NewServer(mcpsurface.Config{Memory: bridgeWS}, surfaceBackend{}, mcpsurface.Options{Version: "test"})
	if _, err := direct.Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	dcs, err := mcp.NewClient(&mcp.Implementation{Name: "direct"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer dcs.Close()
	want, err := dcs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(got.Tools)
	wb, _ := json.Marshal(want.Tools)
	if !bytes.Equal(gb, wb) {
		t.Fatalf("the bridge lists a different surface from the endpoint:\nbridge: %s\nendpoint: %s", gb, wb)
	}

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: mcpsurface.ToolRecall, Arguments: map[string]any{"query": "where"}})
	if err != nil || res.IsError {
		t.Fatalf("recall through the bridge: %v %v", err, res)
	}
}

// An access token that expires mid-session is renewed and the refused message is
// sent once more, so the host sees the result and not the refusal.
func TestBridgeRenewsAnExpiredSession(t *testing.T) {
	isolateConfigDir(t)
	t.Setenv("JENNAH_API_KEY", "")
	p := newBridgePlatform(t) // /mcp accepts only a token issued by its refresh
	if err := saveCredentials(&Credentials{Session: credentials.Session{
		Endpoint: p.URL, AccessToken: "stale-access", RefreshToken: "original-refresh", TokenType: "Bearer",
	}}); err != nil {
		t.Fatal(err)
	}
	restore := setEndpoint(t, p.URL)
	b, err := newMCPBridge(t.Context(), mcpOptions{memory: bridgeWS}, io.Discard)
	restore()
	if err != nil {
		t.Fatalf("newMCPBridge: %v", err)
	}
	cs := hostOver(t, b)
	if _, err := cs.ListTools(t.Context(), nil); err != nil {
		t.Fatalf("list tools after the session expired: %v", err)
	}
	if p.refreshed != 1 {
		t.Errorf("the session was renewed %d times, want once", p.refreshed)
	}
	stored, err := loadCredentials()
	if err != nil || stored.AccessToken != "fresh-access" || stored.RefreshToken != "rotated" {
		t.Errorf("the renewed session was not written back for the other clients: %+v %v", stored, err)
	}
}

// rawBridge runs the bridge over raw frames and returns every line it wrote.
func rawBridge(t *testing.T, b *mcpBridge, frames ...string) []string {
	t.Helper()
	var out bytes.Buffer
	b.out = &out
	if err := b.run(t.Context(), strings.NewReader(strings.Join(frames, "\n")+"\n")); err != nil {
		t.Fatalf("run: %v", err)
	}
	var lines []string
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return lines
}

func TestBridgeWritesOnlyProtocolLines(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, _ := newTestBridge(t, p, mcpOptions{}, io.Discard)
	lines := rawBridge(t, b,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"old-host","version":"1"}}}`)
	if len(lines) != 1 {
		t.Fatalf("the bridge wrote %d lines for one request: %q", len(lines), lines)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &m); err != nil || m["result"] == nil {
		t.Fatalf("the bridge wrote %q, which is not the protocol's answer", lines[0])
	}
}

// A notification is answered by the endpoint with 202 and no body, and the bridge
// writes nothing for it.
func TestBridgeNotificationWritesNothing(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, _ := newTestBridge(t, p, mcpOptions{}, io.Discard)
	lines := rawBridge(t, b, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if len(lines) != 0 {
		t.Fatalf("a notification produced output: %q", lines)
	}
}

// On the older handshake the endpoint answers a version it does not implement
// with one it does; the bridge relays the answer and reports the mismatch where
// the host's server log will show it.
func TestBridgeReportsALegacyVersionMismatch(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, stderr := newTestBridge(t, p, mcpOptions{}, io.Discard)
	const asked = "2019-01-01"
	lines := rawBridge(t, b,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`","capabilities":{},"clientInfo":{"name":"old-host","version":"1"}}}`)
	if len(lines) != 1 || !strings.Contains(lines[0], `"result"`) {
		t.Fatalf("the initialize answer was not relayed: %q", lines)
	}
	for _, want := range []string{asked, "does not implement", "disconnects"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the mismatch report does not say %q: %s", want, stderr.String())
		}
	}

	b2, stderr2 := newTestBridge(t, p, mcpOptions{}, io.Discard)
	rawBridge(t, b2, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"host","version":"1"}}}`)
	if stderr2.Len() != 0 {
		t.Errorf("a supported version was reported: %s", stderr2.String())
	}
}

// A platform without the endpoint is named as such, rather than becoming a
// session with no tools.
func TestBridgeNamesAPlatformWithoutTheEndpoint(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	p.noEndpoint = true
	b, _ := newTestBridge(t, p, mcpOptions{}, io.Discard)
	b.out = io.Discard
	err := b.run(t.Context(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"))
	if err == nil || !strings.Contains(err.Error(), "does not serve MCP yet") {
		t.Fatalf("run against a platform without the endpoint = %v", err)
	}
}

// The approval flags become the endpoint's query parameters, the one form the
// platform parses.
func TestBridgeForwardsTheApprovalConfiguration(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, _ := newTestBridge(t, p, mcpOptions{approvers: []string{"lead@acme.example", "ops@acme.example"}, quorum: "ALL", approvalTTL: "2h"}, io.Discard)
	cs := hostOver(t, b)
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	hasRequest := false
	for _, tool := range tools.Tools {
		hasRequest = hasRequest || tool.Name == mcpsurface.ToolRequestApproval
	}
	if !hasRequest {
		t.Error("with approvers the host doesn't see request_approval")
	}
	p.mu.Lock()
	q := p.queries[len(p.queries)-1]
	p.mu.Unlock()
	if fmt.Sprint(q["approver"]) != "[lead@acme.example ops@acme.example]" || q.Get("quorum") != "all" || q.Get("approval_ttl") != "2h" ||
		q.Get("memory") != bridgeWS {
		t.Errorf("forwarded query = %v", q)
	}
}

func TestBridgeApprovalFlagRefusals(t *testing.T) {
	t.Setenv(mcpApproversEnv, "")
	t.Setenv(mcpQuorumEnv, "")
	t.Setenv(mcpApprovalTTLEnv, "")
	for name, o := range map[string]mcpOptions{
		"unknown quorum":   {approvers: []string{"a@x"}, quorum: "most"},
		"bad lifetime":     {approvers: []string{"a@x"}, approvalTTL: "soon"},
		"policy, no one":   {quorum: "all"},
		"lifetime, no one": {approvalTTL: "2h"},
	} {
		if _, err := o.query(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	t.Setenv(mcpApproversEnv, "a@x, b@x")
	t.Setenv(mcpQuorumEnv, "any")
	q, err := mcpOptions{}.query()
	if err != nil || fmt.Sprint(q["approver"]) != "[a@x b@x]" || q.Get("quorum") != "any" {
		t.Errorf("environment fallback = %v %v", q, err)
	}
}

func TestBridgeWithoutMemoryIsReadOnly(t *testing.T) {
	t.Setenv(mcpMemoryEnv, "")
	p := newBridgePlatform(t, "jennah_sk_l_test")
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, p.URL)
	defer restore()
	b, err := newMCPBridge(t.Context(), mcpOptions{}, io.Discard)
	if err != nil {
		t.Fatalf("a bridge with no memory scope = %v; it should start read-only", err)
	}
	if strings.Contains(b.url, "memory=") || !strings.HasSuffix(strings.Split(b.url, "?")[0], "/mcp") {
		t.Errorf("relay URL = %s", b.url)
	}
}

// The bridge relays the endpoint's instructions to a stdio host unchanged
// (add-mcp-server-instructions): the host connecting through `jnh mcp` sees the
// same text a remote host does, with no jnh release when it changes.
func TestBridgeRelaysTheInstructions(t *testing.T) {
	p := newBridgePlatform(t, "jennah_sk_l_test")
	b, _ := newTestBridge(t, p, mcpOptions{}, io.Discard)
	cs := hostOver(t, b)
	ir := cs.InitializeResult()
	if ir == nil || ir.Instructions != mcpsurface.Instructions(mcpsurface.Config{Memory: bridgeWS}) {
		t.Fatalf("the host received instructions %v through the bridge, want the endpoint's text", ir)
	}
}

func TestSelectorMatches(t *testing.T) {
	for _, tc := range []struct {
		sel, id string
		want    bool
	}{
		{"*", "support.bot", true},
		{"*", "anything", true},
		{"support.*", "support", true},
		{"support.*", "support.bot", true},
		{"support.*", "support.bot.v2", true},
		{"support.*", "supportive.bot", false},
		{"support.bot", "support.bot", true},
		{"support.bot", "support.bot.v2", false},
		{".*", "support", false},
		{"", "support", false},
		{"*", "", false},
	} {
		if got := selectorMatches(tc.sel, tc.id); got != tc.want {
			t.Errorf("selectorMatches(%q, %q) = %v, want %v", tc.sel, tc.id, got, tc.want)
		}
	}
}

func TestMCPConnectScopesAndURL(t *testing.T) {
	got := mcpConnectScopes([]string{"support.bot"}, nil, []string{"orders"}, []string{"ops@example.com"}, "support.bot")
	want := []string{
		"agent.agents:read", "agent.memory:read",
		"agent.memory:write",
		"datastore.datasets:read", "datastore.schema:read", "datastore.data:read",
		"approval.requests:create", "approval.requests:read",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("mcpConnectScopes(all) = %v, want %v", got, want)
	}

	dsOnly := mcpConnectScopes(nil, nil, []string{"orders"}, nil, "")
	wantDS := []string{"datastore.datasets:read", "datastore.schema:read", "datastore.data:read"}
	if !slices.Equal(dsOnly, wantDS) {
		t.Fatalf("mcpConnectScopes(datasets only) = %v, want %v", dsOnly, wantDS)
	}

	subjOnly := mcpConnectScopes(nil, []string{"user.1"}, nil, nil, "")
	wantSubj := []string{"agent.agents:read", "agent.memory:read"}
	if !slices.Equal(subjOnly, wantSubj) {
		t.Fatalf("mcpConnectScopes(subjects only) = %v, want %v", subjOnly, wantSubj)
	}

	u := buildMCPEndpointURL("https://jennah.example.com/", "support.bot", []string{"ops@example.com"}, "all")
	if u != "https://jennah.example.com/mcp?approver=ops%40example.com&memory=support.bot&quorum=all" {
		t.Fatalf("buildMCPEndpointURL = %q", u)
	}
	uDefaultQuorum := buildMCPEndpointURL("https://jennah.example.com", "", []string{"ops@example.com"}, "")
	if uDefaultQuorum != "https://jennah.example.com/mcp?approver=ops%40example.com&quorum=any" {
		t.Fatalf("buildMCPEndpointURL default quorum = %q", uDefaultQuorum)
	}
	uBare := buildMCPEndpointURL("https://jennah.example.com", "", nil, "")
	if uBare != "https://jennah.example.com/mcp" {
		t.Fatalf("buildMCPEndpointURL bare = %q", uBare)
	}
}

func TestMCPConnectCommand(t *testing.T) {
	var (
		mu       sync.Mutex
		calls    int
		lastBody authpb.CreateApiKeyRequest
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/apikeys" {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		lastBody = authpb.CreateApiKeyRequest{}
		_ = protojson.Unmarshal(b, &lastBody)
		mu.Unlock()
		writeProto(w, &authpb.CreateApiKeyResponse{
			Key:    &authpb.ApiKey{KeyId: "k-mcp-1", Label: lastBody.GetLabel(), Last4: "test"},
			Secret: "jennah_sk_test",
		})
	}))
	defer srv.Close()

	run := func(apiKey string, format Format, fields []string, args ...string) (string, error) {
		t.Helper()
		resetPresentation(t)
		pres = presentation{format: format, fields: fields}
		t.Setenv("JENNAH_API_KEY", apiKey)
		defer setEndpoint(t, srv.URL)()
		path := isolateCredentials(t)
		writeFixture(t, path, `{"endpoint":"`+srv.URL+`","access_token":"at_test","refresh_token":"rt_test","token_type":"Bearer","expires_at":4102444800}`)
		var err error
		out := captureStdout(t, func() {
			cmd := MCPCmd()
			cmd.SetArgs(append([]string{"connect"}, args...))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		return out, err
	}

	// Happy path: table output with memory, datasets, and approver/quorum.
	out, err := run("", FormatTable, nil,
		"--agents", "support.bot",
		"--memory", "support.bot",
		"--datasets", "orders",
		"--approver", "ops@example.com",
		"--quorum", "all",
		"--expires-in", "90d",
	)
	if err != nil {
		t.Fatalf("mcp connect table: %v", err)
	}
	wantScopes := []string{
		"agent.agents:read", "agent.memory:read", "agent.memory:write",
		"datastore.datasets:read", "datastore.schema:read", "datastore.data:read",
		"approval.requests:create", "approval.requests:read",
	}
	if !slices.Equal(lastBody.GetScopes(), wantScopes) {
		t.Fatalf("minted scopes = %v, want %v", lastBody.GetScopes(), wantScopes)
	}
	if lastBody.GetExpiresAt() == nil {
		t.Fatal("expected ExpiresAt to be set for --expires-in 90d")
	}
	wantURL := srv.URL + "/mcp?approver=ops%40example.com&memory=support.bot&quorum=all"
	for _, want := range []string{wantURL, "Authorization: Bearer jennah_sk_test", "k-mcp-1", "shown exactly once"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}

	// Happy path: -o json emits {url, secret, key} with protojson key metadata.
	jsonOut, err := run("", FormatJSON, nil, "--agents", "support.*", "--memory", "support.bot", "--label", "custom-mcp")
	if err != nil {
		t.Fatalf("mcp connect json: %v", err)
	}
	var got struct {
		URL    string          `json:"url"`
		Secret string          `json:"secret"`
		Key    json.RawMessage `json:"key"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &got); err != nil {
		t.Fatalf("json unmarshal: %v (%s)", err, jsonOut)
	}
	if got.URL != srv.URL+"/mcp?memory=support.bot" || got.Secret != "jennah_sk_test" {
		t.Fatalf("json output unexpected: %+v", got)
	}
	var keyObj map[string]any
	if err := json.Unmarshal(got.Key, &keyObj); err != nil || keyObj["keyId"] != "k-mcp-1" || keyObj["label"] != "custom-mcp" {
		t.Fatalf("json key unexpected: %s", string(got.Key))
	}

	// Local refusals: NONE of these may call CreateApiKey.
	before := calls
	for _, tc := range []struct {
		name   string
		apiKey string
		format Format
		fields []string
		args   []string
	}{
		{name: "no selectors", format: FormatTable, args: nil},
		{name: "uncovered memory", format: FormatTable, args: []string{"--agents", "support.bot", "--memory", "other.agent"}},
		{name: "quorum without approver", format: FormatTable, args: []string{"--agents", "support.bot", "--quorum", "all"}},
		{name: "invalid quorum", format: FormatTable, args: []string{"--agents", "support.bot", "--approver", "a@x.com", "--quorum", "majority"}},
		{name: "fields projection", format: FormatTable, fields: []string{"keyId"}, args: []string{"--agents", "support.bot"}},
		{name: "name projection", format: FormatName, args: []string{"--agents", "support.bot"}},
		{name: "API key caller", apiKey: "jennah_sk_l_existing", format: FormatTable, args: []string{"--agents", "support.bot"}},
		{name: "conflicting expiry", format: FormatTable, args: []string{"--agents", "support.bot", "--expires-in", "1d", "--expires-at", "2099-01-01"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := run(tc.apiKey, tc.format, tc.fields, tc.args...); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		})
	}
	if calls != before {
		t.Fatalf("local refusals made %d CreateApiKey call(s), want 0", calls-before)
	}

	// --dry-run prints request without calling CreateApiKey.
	params.DryRun = true
	defer func() { params.DryRun = false }()
	dryOut, dryErr := run("", FormatTable, nil, "--agents", "support.bot", "--datasets", "orders")
	if !errors.Is(dryErr, ErrDryRun) || calls != before || !strings.Contains(dryOut, "/v1/apikeys") {
		t.Fatalf("dry run = out:%q err:%v calls:%d", dryOut, dryErr, calls-before)
	}
}
