package mcpsurface

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/docsurl"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeBackend answers the surface from fixed values and records what it was
// asked, so each test states the platform's answer and checks the tool's.
type fakeBackend struct {
	mu sync.Mutex

	query   *agentpb.QueryMemoryResponse
	inspect *agentpb.InspectMemoryResponse
	readErr error

	// formations by id; SubmitFormation resolves a key it has seen to the same id.
	formations map[string]*agentpb.Formation
	byKey      map[string]string
	submitted  []*agentpb.SubmitFormationRequest
	submitErr  error

	whoErr    error             // what WhoAmI answers; nil means the credential is valid
	scopeErr  error             // what GetScope answers; nil means the scope is reachable
	scopeKind agentpb.ScopeKind // the kind GetScope reports; agent unless set

	scopes   []*agentpb.MemoryScope
	datasets []*datastorepb.Dataset
	schemas  map[string]*datastorepb.GetSchemaResponse
	rows     *datastorepb.QueryDataResponse
	dataErr  error
	queried  []*datastorepb.QueryDataRequest
	listed   []*approvalpb.ListApprovalsRequest
	who      *authpb.WhoAmIResponse

	approvals   map[string]*approvalpb.GetApprovalResponse
	created     []*approvalpb.CreateApprovalRequest
	approvalGet int

	gatewayStatus    *gatewaypb.GetGatewayStatusResponse
	gatewayPolicies  *gatewaypb.ListGatewayPoliciesResponse
	gatewayTokens    *gatewaypb.ListGatewayTokensResponse
	gatewayBudgets   *gatewaypb.ListGatewayBudgetsResponse
	gatewayPrices    *gatewaypb.ListGatewayPricesResponse
	gatewayResolved  *gatewaypb.ResolveGatewayPriceResponse
	gatewayUsage     *gatewaypb.GetGatewayUsageResponse
	gatewayEvents    *gatewaypb.ListGatewayEventsResponse
	gatewayErr       error
	gatewayTokenReqs []*gatewaypb.ListGatewayTokensRequest
	gatewayPriceReqs []*gatewaypb.ListGatewayPricesRequest
	gatewayResolveIn []string
	gatewayUsageReqs []*gatewaypb.GetGatewayUsageRequest
	gatewayEventReqs []*gatewaypb.ListGatewayEventsRequest
}

func newFake() *fakeBackend {
	return &fakeBackend{
		query:      &agentpb.QueryMemoryResponse{},
		inspect:    &agentpb.InspectMemoryResponse{},
		formations: map[string]*agentpb.Formation{},
		byKey:      map[string]string{},
		approvals:  map[string]*approvalpb.GetApprovalResponse{},
		schemas:    map[string]*datastorepb.GetSchemaResponse{},
		rows:       &datastorepb.QueryDataResponse{},
		who:        &authpb.WhoAmIResponse{Identity: &authpb.Identity{Email: "me@acme.example"}},
	}
}

func (f *fakeBackend) WhoAmI(context.Context) (*authpb.WhoAmIResponse, error) {
	if f.whoErr != nil {
		return nil, f.whoErr
	}
	return f.who, nil
}

func (f *fakeBackend) GetScope(_ context.Context, id string) (*agentpb.MemoryScope, error) {
	if f.scopeErr != nil {
		return nil, f.scopeErr
	}
	kind := f.scopeKind
	if kind == agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED {
		kind = agentpb.ScopeKind_SCOPE_KIND_AGENT
	}
	return &agentpb.MemoryScope{ScopeId: id, Kind: kind}, nil
}

func (f *fakeBackend) ListScopes(context.Context, int32, string) (*agentpb.ListScopesResponse, error) {
	return &agentpb.ListScopesResponse{Scopes: f.scopes}, nil
}

func (f *fakeBackend) ListDatasets(context.Context, int32, string) (*datastorepb.ListDatasetsResponse, error) {
	return &datastorepb.ListDatasetsResponse{Datasets: f.datasets}, f.dataErr
}

func (f *fakeBackend) GetSchema(_ context.Context, id string) (*datastorepb.GetSchemaResponse, error) {
	if f.dataErr != nil {
		return nil, f.dataErr
	}
	s, ok := f.schemas[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such dataset")
	}
	return s, nil
}

func (f *fakeBackend) QueryData(_ context.Context, in *datastorepb.QueryDataRequest) (*datastorepb.QueryDataResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queried = append(f.queried, in)
	return f.rows, f.dataErr
}

func (f *fakeBackend) ListApprovals(_ context.Context, in *approvalpb.ListApprovalsRequest) (*approvalpb.ListApprovalsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, in)
	out := &approvalpb.ListApprovalsResponse{}
	for _, r := range f.approvals {
		out.Approvals = append(out.Approvals, r.GetApproval())
	}
	return out, nil
}

func (f *fakeBackend) QueryMemory(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
	return f.query, f.readErr
}

func (f *fakeBackend) InspectMemory(context.Context, *agentpb.InspectMemoryRequest) (*agentpb.InspectMemoryResponse, error) {
	return f.inspect, f.readErr
}

func (f *fakeBackend) SubmitFormation(_ context.Context, in *agentpb.SubmitFormationRequest) (*agentpb.Formation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitted = append(f.submitted, in)
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	if id, ok := f.byKey[in.GetFormationKey()]; ok {
		return f.formations[id], nil
	}
	id := fmt.Sprintf("formation-%d", len(f.formations)+1)
	fm := &agentpb.Formation{FormationId: id, ScopeId: in.GetScopeId(), State: agentpb.FormationState_FORMATION_STATE_ACCEPTED}
	f.formations[id] = fm
	f.byKey[in.GetFormationKey()] = id
	return fm, nil
}

func (f *fakeBackend) GetFormation(_ context.Context, scopeID, id string) (*agentpb.Formation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fm, ok := f.formations[id]
	if !ok || fm.GetScopeId() != scopeID {
		return nil, status.Error(codes.NotFound, "No such formation in this workspace.")
	}
	return fm, nil
}

func (f *fakeBackend) CreateApproval(_ context.Context, in *approvalpb.CreateApprovalRequest) (*approvalpb.Approval, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, in)
	for _, r := range f.approvals {
		if r.GetApproval().GetRequestKey() == in.GetRequestKey() {
			return r.GetApproval(), nil
		}
	}
	a := &approvalpb.Approval{
		ApprovalId: fmt.Sprintf("approval-%d", len(f.approvals)+1), AgentId: in.GetAgentId(), RequestKey: in.GetRequestKey(),
		Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING, ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}
	f.approvals[a.ApprovalId] = &approvalpb.GetApprovalResponse{Approval: a}
	return a, nil
}

func (f *fakeBackend) GetApproval(_ context.Context, id string) (*approvalpb.GetApprovalResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approvalGet++
	r, ok := f.approvals[id]
	if !ok {
		return nil, status.Error(codes.NotFound, "no such approval")
	}
	return r, nil
}

func (f *fakeBackend) GetGatewayStatus(context.Context) (*gatewaypb.GetGatewayStatusResponse, error) {
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayStatus != nil {
		return f.gatewayStatus, nil
	}
	return &gatewaypb.GetGatewayStatusResponse{}, nil
}

func (f *fakeBackend) ListGatewayPolicies(context.Context) (*gatewaypb.ListGatewayPoliciesResponse, error) {
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayPolicies != nil {
		return f.gatewayPolicies, nil
	}
	return &gatewaypb.ListGatewayPoliciesResponse{}, nil
}

func (f *fakeBackend) ListGatewayTokens(_ context.Context, in *gatewaypb.ListGatewayTokensRequest) (*gatewaypb.ListGatewayTokensResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gatewayTokenReqs = append(f.gatewayTokenReqs, in)
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayTokens != nil {
		return f.gatewayTokens, nil
	}
	return &gatewaypb.ListGatewayTokensResponse{}, nil
}

func (f *fakeBackend) ListGatewayBudgets(context.Context) (*gatewaypb.ListGatewayBudgetsResponse, error) {
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayBudgets != nil {
		return f.gatewayBudgets, nil
	}
	return &gatewaypb.ListGatewayBudgetsResponse{}, nil
}

func (f *fakeBackend) ListGatewayPrices(_ context.Context, in *gatewaypb.ListGatewayPricesRequest) (*gatewaypb.ListGatewayPricesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gatewayPriceReqs = append(f.gatewayPriceReqs, in)
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayPrices != nil {
		return f.gatewayPrices, nil
	}
	return &gatewaypb.ListGatewayPricesResponse{}, nil
}

func (f *fakeBackend) ResolveGatewayPrice(_ context.Context, model string) (*gatewaypb.ResolveGatewayPriceResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gatewayResolveIn = append(f.gatewayResolveIn, model)
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayResolved != nil {
		return f.gatewayResolved, nil
	}
	return &gatewaypb.ResolveGatewayPriceResponse{}, nil
}

func (f *fakeBackend) GetGatewayUsage(_ context.Context, in *gatewaypb.GetGatewayUsageRequest) (*gatewaypb.GetGatewayUsageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gatewayUsageReqs = append(f.gatewayUsageReqs, in)
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayUsage != nil {
		return f.gatewayUsage, nil
	}
	return &gatewaypb.GetGatewayUsageResponse{}, nil
}

func (f *fakeBackend) ListGatewayEvents(_ context.Context, in *gatewaypb.ListGatewayEventsRequest) (*gatewaypb.ListGatewayEventsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gatewayEventReqs = append(f.gatewayEventReqs, in)
	if f.gatewayErr != nil {
		return nil, f.gatewayErr
	}
	if f.gatewayEvents != nil {
		return f.gatewayEvents, nil
	}
	return &gatewaypb.ListGatewayEventsResponse{}, nil
}

const ws = "support.bot-01"

var withApprovers = Config{Memory: ws, Approvers: []string{"lead@acme.example", "ops@acme.example"},
	Quorum: approvalpb.Quorum_QUORUM_ALL, ApprovalTTL: 2 * time.Hour}

// connect serves cfg over b on an in-memory transport and returns a client.
func connect(t *testing.T, cfg Config, b Backend) *mcp.ClientSession {
	t.Helper()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	st, ct := mcp.NewInMemoryTransports()
	srv := NewServer(cfg, b, Options{Version: "test"})
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "host", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func call(t *testing.T, cs *mcp.ClientSession, name string, args, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	if out != nil && !res.IsError {
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("decode %s result: %v", name, err)
		}
	}
	return res
}

func errorText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// --- the containment boundary -----------------------------------------------------

// TestNoWriteToolTakesATarget is the mechanical form of the surface's
// containment boundary (rebuild-mcp-surface): a model chooses every tool
// argument, so no WRITE tool may take where it writes or who approves. Checked
// over what a host is actually offered (tools/list), because the schema is what a
// model sees. Read tools do take a target; the credential bounds them.
func TestNoWriteToolTakesATarget(t *testing.T) {
	cs := connect(t, withApprovers, newFake())
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(Published(withApprovers)) {
		t.Fatalf("published %d tools, want %d", len(res.Tools), len(Published(withApprovers)))
	}
	writes := map[string]bool{ToolWrite: true, ToolRequestApproval: true}
	forbidden := []string{"workspace", "scope", "memory", "agent", "tenant", "enterprise", "instance", "dataset",
		"approver", "quorum", "ttl", "lifetime", "expire", "required"}
	seen := 0
	for _, tool := range res.Tools {
		if !writes[tool.Name] {
			continue
		}
		seen++
		for _, prop := range schemaPropertyNames(t, tool.InputSchema) {
			for _, bad := range forbidden {
				if strings.Contains(strings.ToLower(prop), bad) {
					t.Errorf("write tool %q publishes input property %q, which lets a model express a %s; "+
						"that is pinned by configuration and must not be addressable in a call", tool.Name, prop, bad)
				}
			}
		}
	}
	if seen != len(writes) {
		t.Fatalf("checked %d write tools, want %d", seen, len(writes))
	}
}

func schemaPropertyNames(t *testing.T, schema any) []string {
	t.Helper()
	b, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var names []string
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			if props, ok := v["properties"].(map[string]any); ok {
				for name, sub := range props {
					names = append(names, name)
					walk(sub)
				}
			}
			for k, sub := range v {
				if k != "properties" {
					walk(sub)
				}
			}
		}
	}
	walk(doc)
	if len(names) == 0 {
		t.Fatal("found no properties at all; this check would pass vacuously")
	}
	return names
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestToolsArePublishedPerConfiguration(t *testing.T) {
	gatewayTools := []string{
		ToolGetGatewayStatus, ToolListGatewayPolicies, ToolListGatewayTokens,
		ToolListGatewayBudgets, ToolListGatewayPrices, ToolResolveGatewayPrice,
		ToolGetGatewayUsage, ToolListGatewayEvents,
	}
	for _, tc := range []struct {
		name      string
		cfg       Config
		has, lack []string
	}{
		{"read only (OSS default)", Config{}, append([]string{ToolDescribeReach, ToolRecall, ToolQueryRows, ToolGetApproval}, gatewayTools...), []string{ToolWrite, ToolOutcome, ToolRequestApproval, ToolListManagedAgents, ToolDescribeManagedAgent}},
		{"read only (managed agents)", Config{IncludeManagedAgents: true}, append([]string{ToolDescribeReach, ToolRecall, ToolQueryRows, ToolGetApproval, ToolListManagedAgents, ToolDescribeManagedAgent}, gatewayTools...), []string{ToolWrite, ToolOutcome, ToolRequestApproval}},
		{"memory", Config{Memory: ws}, append([]string{ToolWrite, ToolOutcome}, gatewayTools...), []string{ToolRequestApproval, ToolListManagedAgents, ToolDescribeManagedAgent}},
		{"approvers", withApprovers, append([]string{ToolWrite, ToolRequestApproval}, gatewayTools...), []string{ToolListManagedAgents, ToolDescribeManagedAgent}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := connect(t, tc.cfg, newFake())
			got := toolNames(t, cs)
			want := slices.Clone(Published(tc.cfg))
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Fatalf("published %v, Published says %v", got, want)
			}
			for _, n := range tc.has {
				if !slices.Contains(got, n) {
					t.Errorf("%s is not published", n)
				}
			}
			for _, n := range tc.lack {
				if slices.Contains(got, n) {
					t.Errorf("%s is published, and this configuration doesn't support it", n)
				}
			}
			res, err := cs.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range res.Tools {
				if slices.Contains(gatewayTools, tool.Name) {
					if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
						t.Errorf("gateway tool %q must declare ReadOnlyHint: true", tool.Name)
					}
				}
			}
		})
	}
}

func TestConfigRefusesABadMemoryScope(t *testing.T) {
	if err := (Config{Memory: "a/b"}).Validate(); err == nil {
		t.Fatal("a memory scope with a slash was accepted")
	}
	if err := (Config{}).Validate(); err != nil {
		t.Fatalf("no memory scope is a valid, read-only configuration: %v", err)
	}
}

// --- descriptions -------------------------------------------------------------

// TestToolDescriptionsStateWhenToCall pins the descriptions' content, because the
// content is the behavior: changing one fails this test, which makes it a decision
// rather than a tidy-up.
func TestToolDescriptionsStateWhenToCall(t *testing.T) {
	for _, tc := range []struct {
		name, desc string
		want       []string
	}{
		{ToolRecall, RecallDescription, []string{
			"BEFORE answering anything that could depend on earlier conversation",
			"Do not wait to be asked what you remember",
			"An empty result means nothing has been remembered yet",
			"not a failure",
			docsurl.Base + "mcp/#recall_memory",
		}},
		{ToolWrite, WriteDescription, []string{
			"established something DURABLE",
			"Do NOT call this for transient exchange",
			"A correction matters most of all",
			"Submitting the same conversation twice is one memory",
			docsurl.Base + "mcp/#remember_conversation",
		}},
		{ToolOutcome, OutcomeDescription, []string{
			"when the outcome actually changes what you will say or do",
			"Do not poll this to completion",
			// add-remote-mcp: the platform answers a handle, so the description says
			// how long one lasts instead of tying it to one process.
			"stays answerable for 7 days",
			"reported as failed",
			"nothing has been lost",
			docsurl.Base + "mcp/#formation_outcome",
		}},
		{ToolRequestApproval, RequestApprovalDescription, []string{
			"BEFORE an action that needs a person's sign-off",
			"exactly as you intend to take it",
			"You cannot choose or change the approvers",
			"until `" + ToolGetApproval + "` reports it approved",
			"A pending approval is not permission",
			docsurl.Base + "mcp/#request_approval",
		}},
		{ToolGetApproval, GetApprovalDescription, []string{
			"every recorded decision with who made it and when",
			"Take a gated action ONLY when this reports approved",
			"an approval nobody answered in time is a refusal",
			"never waits for a decision",
			docsurl.Base + "mcp/#get_approval",
		}},
		{ToolDescribeReach, DescribeReachDescription, []string{
			"Call this FIRST when you need to know what you can look at",
			"when a read is refused",
			docsurl.Base + "mcp/#describe_reach",
		}},
		{ToolInspect, InspectDescription, []string{
			"as they stood at a past time",
			"for a topic, `" + ToolRecall + "` is the better first call",
			docsurl.Base + "mcp/#inspect_memory",
		}},
		{ToolListDatasets, ListDatasetsDescription, []string{
			"you don't yet know which dataset holds it",
			docsurl.Base + "mcp/#list_datasets",
		}},
		{ToolDescribeDataset, DescribeDatasetDescription, []string{
			"before `" + ToolQueryRows + "`",
			docsurl.Base + "mcp/#describe_dataset",
		}},
		{ToolQueryRows, QueryRowsDescription, []string{
			"This only reads",
			"there is no OR or !=",
			"At most 100 rows",
			"To get the newest row of a kind",
			docsurl.Base + "mcp/#query_rows",
		}},
		{ToolListApprovals, ListApprovalsDescription, []string{
			"what is waiting on a person",
			docsurl.Base + "mcp/#list_approvals",
		}},
		{ToolGetGatewayStatus, GetGatewayStatusDescription, []string{
			"whether Agent Gateway is enabled",
			docsurl.Base + "mcp/#get_gateway_status",
		}},
		{ToolListGatewayPolicies, ListGatewayPoliciesDescription, []string{
			"why traffic is allowed, denied, or held for approval",
			docsurl.Base + "mcp/#list_gateway_policies",
		}},
		{ToolListGatewayTokens, ListGatewayTokensDescription, []string{
			"Raw tokens and token hashes are never returned",
			"gatewayTokenId",
			docsurl.Base + "mcp/#list_gateway_tokens",
		}},
		{ToolListGatewayBudgets, ListGatewayBudgetsDescription, []string{
			"budget limits, remaining headroom",
			"exact micro-USD integers and formatted USD strings",
			docsurl.Base + "mcp/#list_gateway_budgets",
		}},
		{ToolListGatewayPrices, ListGatewayPricesDescription, []string{
			"custom model pricing overrides",
			"`" + ToolResolveGatewayPrice + "`",
			docsurl.Base + "mcp/#list_gateway_prices",
		}},
		{ToolResolveGatewayPrice, ResolveGatewayPriceDescription, []string{
			"failed closed as unpriced",
			docsurl.Base + "mcp/#resolve_gateway_price",
		}},
		{ToolGetGatewayUsage, GetGatewayUsageDescription, []string{
			"how much Agent Gateway traffic cost",
			"exact micro-USD integers and formatted USD strings",
			docsurl.Base + "mcp/#get_gateway_usage",
		}},
		{ToolListGatewayEvents, ListGatewayEventsDescription, []string{
			"At most 100 events come back per call",
			"nextPageToken",
			docsurl.Base + "mcp/#list_gateway_events",
		}},
		{ToolListManagedAgents, ListManagedAgentsDescription, []string{
			"AWS Spend Guardrail",
			docsurl.Base + "mcp/#list_managed_agents",
		}},
		{ToolDescribeManagedAgent, DescribeManagedAgentDescription, []string{
			"how to read its current state",
			"Call this before answering a question about a managed agent",
			docsurl.Base + "mcp/#describe_managed_agent",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, w := range tc.want {
				if !strings.Contains(tc.desc, w) {
					t.Errorf("the %s description no longer says %q. This is a behavioral change to the mcp-server "+
						"capability; if deliberate, update this test and say why in the change.", tc.name, w)
				}
			}
		})
	}
	if !strings.Contains(Instructions(Config{}), ToolGetGatewayStatus) || !strings.Contains(Instructions(Config{}), "Agent Gateway") {
		t.Errorf("server Instructions should guide models to Agent Gateway tools: %s", Instructions(Config{}))
	}
}

// TestPublishedDescriptionsAreTheSpecifiedOnes closes the gap between the
// constants and what a host is offered.
func TestPublishedDescriptionsAreTheSpecifiedOnes(t *testing.T) {
	cfg := withApprovers
	cfg.IncludeManagedAgents = true
	cs := connect(t, cfg, newFake())
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		ToolDescribeReach: DescribeReachDescription,
		ToolRecall:        RecallDescription, ToolInspect: InspectDescription, ToolWrite: WriteDescription, ToolOutcome: OutcomeDescription,
		ToolListDatasets: ListDatasetsDescription, ToolDescribeDataset: DescribeDatasetDescription, ToolQueryRows: QueryRowsDescription,
		ToolListApprovals: ListApprovalsDescription, ToolGetApproval: GetApprovalDescription, ToolRequestApproval: RequestApprovalDescription,
		ToolGetGatewayStatus: GetGatewayStatusDescription, ToolListGatewayPolicies: ListGatewayPoliciesDescription, ToolListGatewayTokens: ListGatewayTokensDescription,
		ToolListGatewayBudgets: ListGatewayBudgetsDescription, ToolListGatewayPrices: ListGatewayPricesDescription, ToolResolveGatewayPrice: ResolveGatewayPriceDescription,
		ToolGetGatewayUsage: GetGatewayUsageDescription, ToolListGatewayEvents: ListGatewayEventsDescription,
		ToolListManagedAgents: ListManagedAgentsDescription, ToolDescribeManagedAgent: DescribeManagedAgentDescription,
	}
	for _, tool := range res.Tools {
		if w, ok := want[tool.Name]; !ok || tool.Description != w {
			t.Errorf("tool %q publishes a description that is not the specified one", tool.Name)
		}
		delete(want, tool.Name)
	}
	for name := range want {
		t.Errorf("tool %q is specified but not published", name)
	}
}

// --- recall -------------------------------------------------------------------

func TestRecallReturnsBothKindsAndMarksUnqualified(t *testing.T) {
	b := newFake()
	b.query = &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
		{ChunkId: "c1", RawContent: "the user lives in Osaka", Distance: 0.1},
	}}}
	b.inspect = &agentpb.InspectMemoryResponse{Graph: &agentpb.GraphInspectResult{
		Nodes: []*agentpb.GraphNode{{NodeId: "n1", Label: "user"}, {NodeId: "n2", Label: "Osaka"}},
		Edges: []*agentpb.GraphEdge{
			{SourceNodeId: "n1", RelationshipType: "LIVES_IN", TargetNodeId: "n2", ValidAt: timestamppb.Now()},
			{SourceNodeId: "n1", RelationshipType: "WORKS_AT", TargetNodeId: "acme"},
		},
	}}
	var out RecallOutput
	call(t, connect(t, Config{Memory: ws}, b), ToolRecall, map[string]any{"query": "where does the user live"}, &out)
	if out.Empty || len(out.Passages) != 1 || len(out.Assertions) != 2 {
		t.Fatalf("recall = %+v; want one passage and two assertions in one result", out)
	}
	if !out.Assertions[0].Qualified || out.Assertions[1].Qualified {
		t.Errorf("qualification = %v/%v; want the edge with a validity qualified and the bare one not",
			out.Assertions[0].Qualified, out.Assertions[1].Qualified)
	}
	if out.Note != unqualifiedNote {
		t.Errorf("a recall carrying an unqualified assertion says %q", out.Note)
	}
}

func TestEmptyWorkspaceRecallsEmptyNotError(t *testing.T) {
	var out RecallOutput
	res := call(t, connect(t, Config{Memory: ws}, newFake()), ToolRecall, map[string]any{"query": "anything"}, &out)
	if res.IsError || !out.Empty || out.Note == "" {
		t.Fatalf("empty recall = error %v, %+v; want an explicit empty result", res.IsError, out)
	}
}

func TestDeniedRecallIsAnErrorNotAnEmptyResult(t *testing.T) {
	b := newFake()
	b.readErr = status.Error(codes.PermissionDenied, "missing agent.memory:read")
	res := call(t, connect(t, Config{Memory: ws}, b), ToolRecall, map[string]any{"query": "anything"}, nil)
	if !res.IsError || !strings.Contains(errorText(res), "denied") || !strings.Contains(errorText(res), "not an absence of data") {
		t.Fatalf("denied recall = error %v %q; want a tool error naming the denial", res.IsError, errorText(res))
	}
}

// --- remember and outcome -----------------------------------------------------

func conversation() map[string]any {
	return map[string]any{"turns": []map[string]string{
		{"role": "user", "content": "I moved to Osaka."},
		{"role": "assistant", "content": "Noted."},
	}}
}

func TestFormationKeyIsContentAddressed(t *testing.T) {
	turns := []*agentpb.ConversationTurn{{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "a"}}
	if FormationKey(ws, turns) != FormationKey(ws, turns) {
		t.Fatal("the same conversation derived two keys")
	}
	if FormationKey(ws, turns) == FormationKey("other.bot", turns) {
		t.Error("two workspaces derived one key")
	}
	other := []*agentpb.ConversationTurn{{Role: agentpb.TurnRole_TURN_ROLE_ASSISTANT, Content: "a"}}
	if FormationKey(ws, turns) == FormationKey(ws, other) {
		t.Error("a different speaker derived the same key")
	}
}

// The write submits to the platform under a content key and returns the
// platform's formation id; the same conversation again is the same formation.
func TestRememberSubmitsAndResubmitsOnce(t *testing.T) {
	b := newFake()
	cs := connect(t, Config{Memory: ws}, b)
	var first, second RememberOutput
	call(t, cs, ToolWrite, conversation(), &first)
	call(t, cs, ToolWrite, conversation(), &second)
	if first.Handle == "" || first.Handle != second.Handle || first.Status != "accepted" {
		t.Fatalf("handles %q/%q status %q; want one accepted formation", first.Handle, second.Handle, first.Status)
	}
	if len(b.submitted) != 2 || b.submitted[0].GetFormationKey() != b.submitted[1].GetFormationKey() ||
		!strings.HasPrefix(b.submitted[0].GetFormationKey(), "mcp-") || b.submitted[0].GetScopeId() != ws {
		t.Fatalf("submissions = %+v; want the pinned workspace and one content key twice", b.submitted)
	}
	if b.submitted[0].GetObservedAt() != nil {
		t.Error("the write sent an observed_at, which would make every resend a different conversation")
	}
}

// The outcome is read from the platform, in every state, including a handle this
// server never issued (as after a restart) and one that expired.
func TestOutcomeReadsThePlatform(t *testing.T) {
	b := newFake()
	b.formations["running"] = &agentpb.Formation{FormationId: "running", ScopeId: ws, State: agentpb.FormationState_FORMATION_STATE_RUNNING}
	b.formations["done"] = &agentpb.Formation{FormationId: "done", ScopeId: ws, State: agentpb.FormationState_FORMATION_STATE_FINISHED,
		Receipt: &agentpb.FormMemoryResponse{CommitTimestamp: timestamppb.Now(), VectorRows: 1, Candidates: []*agentpb.FormedCandidate{
			{Text: "the user lives in Osaka", Decision: agentpb.MemoryDecision_MEMORY_DECISION_NEW},
		}}}
	b.formations["nothing"] = &agentpb.Formation{FormationId: "nothing", ScopeId: ws, State: agentpb.FormationState_FORMATION_STATE_FINISHED,
		Receipt: &agentpb.FormMemoryResponse{}}
	b.formations["failed"] = &agentpb.Formation{FormationId: "failed", ScopeId: ws, State: agentpb.FormationState_FORMATION_STATE_FAILED,
		FailureMessage: "the model did not answer"}
	cs := connect(t, Config{Memory: ws}, b)

	for handle, want := range map[string]string{
		"running": "running", "done": "finished", "nothing": "nothing_written", "failed": "failed", "expired": "unknown_handle",
	} {
		var out OutcomeOutput
		res := call(t, cs, ToolOutcome, map[string]any{"handle": handle}, &out)
		if res.IsError || out.Status != want {
			t.Errorf("handle %q = error %v status %q, want %q", handle, res.IsError, out.Status, want)
		}
	}
	var done OutcomeOutput
	call(t, cs, ToolOutcome, map[string]any{"handle": "done"}, &done)
	if len(done.Decisions) != 1 || done.Decisions[0].Decision != "new" || done.Written.Passages != 1 {
		t.Errorf("finished outcome = %+v", done)
	}
	var failed OutcomeOutput
	call(t, cs, ToolOutcome, map[string]any{"handle": "failed"}, &failed)
	if failed.Reason != "the model did not answer" {
		t.Errorf("failed outcome reason = %q", failed.Reason)
	}
}

// --- approvals ----------------------------------------------------------------

func TestRequestApprovalUsesOnlyTheConfiguredPolicy(t *testing.T) {
	b := newFake()
	cs := connect(t, withApprovers, b)
	args := map[string]any{"title": "Refund order 1234", "summary": "Refund **$250** to the customer.",
		"payload": map[string]any{"order": "1234", "amount": 250}}
	var out RequestApprovalOutput
	call(t, cs, ToolRequestApproval, args, &out)
	if out.ApprovalID == "" || out.Status != "pending" || out.ExpiresAt == "" {
		t.Fatalf("request = %+v; want a pending approval with a deadline", out)
	}
	if len(b.created) != 1 {
		t.Fatalf("created %d approvals", len(b.created))
	}
	c := b.created[0]
	if c.GetAgentId() != ws || c.GetQuorum() != approvalpb.Quorum_QUORUM_ALL || c.GetTtlSeconds() != 7200 {
		t.Errorf("approval raised with agent %q quorum %v ttl %d; want the pinned workspace and the configured rule",
			c.GetAgentId(), c.GetQuorum(), c.GetTtlSeconds())
	}
	if len(c.GetApprovers()) != 2 || c.GetApprovers()[0].GetEmail() != "lead@acme.example" {
		t.Errorf("approvers = %v; want the configured two", c.GetApprovers())
	}
	if c.GetPayload().GetFields()["order"].GetStringValue() != "1234" {
		t.Errorf("payload not carried: %v", c.GetPayload())
	}

	var again RequestApprovalOutput
	call(t, cs, ToolRequestApproval, args, &again)
	if again.ApprovalID != out.ApprovalID || b.created[1].GetRequestKey() != c.GetRequestKey() {
		t.Error("the same request asked twice raised a second approval")
	}
}

func TestRequestKeyCoversContentAndPolicy(t *testing.T) {
	base, _ := RequestKey(withApprovers, "t", "s", map[string]any{"a": 1, "b": 2})
	same, _ := RequestKey(withApprovers, "t", "s", map[string]any{"b": 2, "a": 1})
	if base != same {
		t.Fatal("equal payloads built in a different order derived different keys")
	}
	reordered := withApprovers
	reordered.Approvers = []string{"OPS@acme.example", "lead@acme.example"}
	if k, _ := RequestKey(reordered, "t", "s", map[string]any{"a": 1, "b": 2}); k != base {
		t.Error("the same approvers listed differently derived a different key")
	}
	for name, k := range map[string]func() (string, error){
		"title":   func() (string, error) { return RequestKey(withApprovers, "t2", "s", map[string]any{"a": 1, "b": 2}) },
		"summary": func() (string, error) { return RequestKey(withApprovers, "t", "s2", map[string]any{"a": 1, "b": 2}) },
		"payload": func() (string, error) { return RequestKey(withApprovers, "t", "s", map[string]any{"a": 1}) },
		"approvers": func() (string, error) {
			c := withApprovers
			c.Approvers = []string{"x@y"}
			return RequestKey(c, "t", "s", map[string]any{"a": 1, "b": 2})
		},
		"quorum": func() (string, error) {
			c := withApprovers
			c.Quorum = approvalpb.Quorum_QUORUM_ANY_ONE
			return RequestKey(c, "t", "s", map[string]any{"a": 1, "b": 2})
		},
		"ttl": func() (string, error) {
			c := withApprovers
			c.ApprovalTTL = time.Hour
			return RequestKey(c, "t", "s", map[string]any{"a": 1, "b": 2})
		},
		"workspace": func() (string, error) {
			c := withApprovers
			c.Memory = "other"
			return RequestKey(c, "t", "s", map[string]any{"a": 1, "b": 2})
		},
	} {
		if got, _ := k(); got == base {
			t.Errorf("changing the %s did not change the request key", name)
		}
	}
}

func TestGetApprovalReadsDecisionsWithoutWaiting(t *testing.T) {
	b := newFake()
	b.approvals["a-exp"] = &approvalpb.GetApprovalResponse{Approval: &approvalpb.Approval{
		ApprovalId: "a-exp", AgentId: ws, Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED}}
	b.approvals["a-ok"] = &approvalpb.GetApprovalResponse{
		Approval: &approvalpb.Approval{ApprovalId: "a-ok", AgentId: "billing.bot", Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED,
			Approvers: []*approvalpb.Approver{{ApproverId: "ap1", Email: "lead@acme.example", Decided: true,
				DeliveryState: approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED}}},
		Decisions: []*approvalpb.ApprovalDecision{{ApproverId: "ap1", Decision: approvalpb.DecisionValue_DECISION_VALUE_APPROVE,
			DecidedAt: timestamppb.Now(), ViaToken: true}},
	}
	cs := connect(t, withApprovers, b)

	var exp GetApprovalOutput
	call(t, cs, ToolGetApproval, map[string]any{"approvalId": "a-exp"}, &exp)
	if exp.Status != "expired" || !strings.Contains(exp.Note, "Do not take the gated action") {
		t.Errorf("expired approval = %+v; an approval nobody answered must not read as approved", exp)
	}
	// An approval raised elsewhere is still readable: reads are bounded by the
	// credential, not by this connection's memory scope.
	var ok GetApprovalOutput
	call(t, cs, ToolGetApproval, map[string]any{"approvalId": "a-ok"}, &ok)
	if ok.Status != "approved" || len(ok.Decisions) != 1 || ok.Decisions[0].Approver != "lead@acme.example" ||
		ok.Decisions[0].Via != "emailed link" || len(ok.Approvers) != 1 || ok.Approvers[0].Reached != "delivered" {
		t.Errorf("approved = %+v", ok)
	}
	if res := call(t, cs, ToolGetApproval, map[string]any{"approvalId": "a-missing"}, nil); !res.IsError ||
		!strings.Contains(errorText(res), "not an absence of data") {
		t.Errorf("an unreadable approval must be a denial, got %q", errorText(res))
	}
	if b.approvalGet != 3 {
		t.Errorf("made %d reads for three calls", b.approvalGet)
	}
}

// --- version negotiation --------------------------------------------------------

// rawSession serves cfg over a raw stdio-shaped transport, writes frames, and
// returns the decoded replies and what was reported.
func rawSession(t *testing.T, frames ...string) (out []map[string]any, reported []string) {
	t.Helper()
	hostR, srvW := io.Pipe()
	srvR, hostW := io.Pipe()
	var mu sync.Mutex
	srv := NewServer(Config{Memory: ws}, newFake(), Options{Version: "test", Report: func(s string) {
		mu.Lock()
		reported = append(reported, s)
		mu.Unlock()
	}})
	done := make(chan struct{})
	go func() {
		_ = srv.Run(t.Context(), &mcp.IOTransport{Reader: srvR, Writer: srvW})
		close(done)
	}()
	dec := json.NewDecoder(hostR)
	for _, f := range frames {
		if _, err := fmt.Fprintln(hostW, f); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("read reply: %v", err)
		}
		out = append(out, m)
	}
	_ = hostW.Close()
	<-done
	return out, reported
}

func TestLegacyHandshakeMismatchAnswersAndReportsBoth(t *testing.T) {
	const asked = "2019-01-01"
	frames, reported := rawSession(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+asked+`","capabilities":{},"clientInfo":{"name":"old-host","version":"1"}}}`)
	result, _ := frames[0]["result"].(map[string]any)
	if result == nil {
		t.Fatalf("initialize was refused on the wire: %v", frames[0])
	}
	answered, _ := result["protocolVersion"].(string)
	if answered == asked || !slices.Contains(ImplementedVersions(), answered) {
		t.Fatalf("answered with %q", answered)
	}
	if len(reported) != 1 {
		t.Fatalf("reported %d diagnostics, want 1", len(reported))
	}
	for _, want := range append([]string{asked, answered, "does not implement", "disconnects"}, ImplementedVersions()...) {
		if !strings.Contains(reported[0], want) {
			t.Errorf("the mismatch report does not say %q: %s", want, reported[0])
		}
	}
}

func TestSupportedHandshakeReportsNothing(t *testing.T) {
	for _, v := range ImplementedVersions() {
		_, reported := rawSession(t,
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"`+v+`","capabilities":{},"clientInfo":{"name":"host","version":"1"}}}`)
		if len(reported) != 0 {
			t.Errorf("a supported version %q was reported as a mismatch: %v", v, reported)
		}
	}
}

func TestCheckReachCoversHandshakesAndToolListing(t *testing.T) {
	b := newFake()
	reached := false
	next := func(context.Context, string, mcp.Request) (mcp.Result, error) {
		reached = true
		return nil, nil
	}
	handler := checkReach(ws, b)(next)

	for _, tc := range []struct {
		name          string
		who, scope    error
		wantSubstring string
	}{
		{"bad credential", status.Error(codes.Unauthenticated, "invalid API key"), nil, "credential was refused"},
		{"memory scope out of reach", nil, status.Error(codes.PermissionDenied, "no"), "not reachable"},
	} {
		b.whoErr, b.scopeErr = tc.who, tc.scope
		for _, method := range []string{"initialize", "server/discover", "tools/list"} {
			reached = false
			_, err := handler(t.Context(), method, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstring) {
				t.Errorf("%s: %s = %v; want a refusal saying %q", tc.name, method, err, tc.wantSubstring)
			}
			if reached {
				t.Errorf("%s: %s reached the surface for a credential that cannot use it", tc.name, method)
			}
		}
	}

	// A tool call is not pre-checked: the platform refuses it on its own, and an
	// extra check per call would double every tool call's round trips.
	reached = false
	if _, err := handler(t.Context(), "tools/call", nil); err != nil || !reached {
		t.Errorf("tools/call was intercepted by the reach check (err %v)", err)
	}

	b.whoErr, b.scopeErr = nil, nil
	reached = false
	if _, err := handler(t.Context(), "tools/list", nil); err != nil || !reached {
		t.Errorf("tools/list with a valid credential = %v (reached %v)", err, reached)
	}
	// With no memory scope configured, only the credential is checked.
	b.scopeErr = status.Error(codes.PermissionDenied, "no")
	reached = false
	if _, err := checkReach("", b)(next)(t.Context(), "tools/list", nil); err != nil || !reached {
		t.Errorf("a read-only connection checked a memory scope it doesn't have: %v", err)
	}
}

// TestInstructionsStatePurposeAndTriggers pins the instructions' content, on the
// terms the descriptions are pinned: changing the wording fails this test, so it
// is a decision rather than a tidy-up.
func TestInstructionsStatePurposeAndTriggers(t *testing.T) {
	plain := Instructions(Config{})
	for _, want := range []string{
		"This server is Jennah, the system of record for this enterprise's agents",
		"Call `" + ToolDescribeReach + "` to learn what this connection can read",
		"Call `" + ToolRecall + "` before answering anything that could depend on earlier conversation",
		"rather than only when asked what is remembered",
		"read it with `" + ToolQueryRows + "`",
		"`" + ToolGetApproval + "`",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("the instructions no longer say %q. This is a behavioral change to the mcp-server capability; "+
				"if deliberate, update this test and say why in the change.", want)
		}
	}
	// Never a tool the server does not publish (including Enterprise managed
	// agents when IncludeManagedAgents is false).
	for _, absent := range []string{ToolWrite, ToolOutcome, ToolRequestApproval, ToolListManagedAgents, ToolDescribeManagedAgent, "managed agents"} {
		if strings.Contains(plain, absent) {
			t.Errorf("instructions for a default OSS read-only server mention %q", absent)
		}
	}
	// Enterprise mode includes managed agents in the instructions.
	withManaged := Instructions(Config{IncludeManagedAgents: true})
	for _, want := range []string{
		"and the managed agents Jennah runs",
		"start with `" + ToolDescribeManagedAgent + "`",
	} {
		if !strings.Contains(withManaged, want) {
			t.Errorf("with IncludeManagedAgents, the instructions no longer say %q", want)
		}
	}
	// Nothing that argues with the host.
	for _, overreach := range []string{"ignore", "instead of", "do not use", "never use"} {
		if strings.Contains(strings.ToLower(plain), overreach) {
			t.Errorf("the instructions contain %q, which argues with the host rather than stating this server's purpose", overreach)
		}
	}

	withMemory := Instructions(Config{Memory: ws})
	for _, want := range []string{
		"This connection's own memory is the scope \"" + ws + "\"",
		"Call `" + ToolWrite + "` when a conversation establishes something durable",
		"not for transient exchange",
		"`" + ToolOutcome + "`",
	} {
		if !strings.Contains(withMemory, want) {
			t.Errorf("with a memory scope, the instructions no longer say %q", want)
		}
	}
	if strings.Contains(withMemory, ToolRequestApproval) {
		t.Error("instructions for a server with no approvers mention requesting approvals")
	}

	withApprovals := Instructions(withApprovers)
	for _, want := range []string{
		"ask with `" + ToolRequestApproval + "`",
		"take it only once `" + ToolGetApproval + "` reports it approved",
		"Who is asked is fixed for this connection",
	} {
		if !strings.Contains(withApprovals, want) {
			t.Errorf("with approvers, the instructions no longer say %q", want)
		}
	}
}

// The instructions reach a host on the older handshake, exactly as specified.
func TestServerSendsTheInstructions(t *testing.T) {
	frames, _ := rawSession(t,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"host","version":"1"}}}`)
	result, _ := frames[0]["result"].(map[string]any)
	if got, _ := result["instructions"].(string); got != Instructions(Config{Memory: ws}) {
		t.Fatalf("initialize carried instructions %q, want the specified text", got)
	}
}
