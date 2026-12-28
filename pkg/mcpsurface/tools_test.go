package mcpsurface

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const inbox = "guardrail.e2e.339712710400.inbox"

func guardrailFake() *fakeBackend {
	b := newFake()
	b.datasets = []*datastorepb.Dataset{
		{DatasetId: "guardrail.e2e.339712710400.config"}, {DatasetId: inbox}, {DatasetId: "guardrail.prices"}, {DatasetId: "crm.accounts"},
	}
	b.schemas[inbox] = &datastorepb.GetSchemaResponse{Tables: []*datastorepb.TableSchema{{
		Name: "events", PrimaryKey: []string{"event_id"}, Status: datastorepb.SchemaStatus_SCHEMA_STATUS_READY,
		Retention: &datastorepb.RowRetention{Column: "occurred_at", Days: 400},
		Columns: []*datastorepb.ColumnSchema{
			{Name: "event_id", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
			{Name: "occurred_at", Type: datastorepb.ColumnType_COLUMN_TYPE_TIMESTAMP},
			{Name: "kind", Type: datastorepb.ColumnType_COLUMN_TYPE_STRING},
			{Name: "config_version", Type: datastorepb.ColumnType_COLUMN_TYPE_INT64, Nullable: true},
			{Name: "detail", Type: datastorepb.ColumnType_COLUMN_TYPE_JSON, Nullable: true},
		},
	}}}
	return b
}

func TestRecallNamesAScopeOrUsesTheConfiguredOne(t *testing.T) {
	b := newFake()
	var out RecallOutput
	call(t, connect(t, Config{}, b), ToolRecall, map[string]any{"query": "x", "scope": "subject.alice"}, &out)
	call(t, connect(t, Config{Memory: ws}, b), ToolRecall, map[string]any{"query": "x"}, &out)
	if res := call(t, connect(t, Config{}, b), ToolRecall, map[string]any{"query": "x"}, nil); !res.IsError ||
		!strings.Contains(errorText(res), "describe_reach") {
		t.Errorf("a read-only connection recalled with no scope: %q", errorText(res))
	}
}

func TestInspectReadsAsOf(t *testing.T) {
	b := newFake()
	b.inspect = &agentpb.InspectMemoryResponse{Graph: &agentpb.GraphInspectResult{
		Nodes: []*agentpb.GraphNode{{NodeId: "n1", Label: "user"}, {NodeId: "n2", Label: "Osaka"}},
		Edges: []*agentpb.GraphEdge{{SourceNodeId: "n1", RelationshipType: "LIVES_IN", TargetNodeId: "n2", ValidAt: timestamppb.Now()}},
	}}
	var out InspectOutput
	call(t, connect(t, Config{Memory: ws}, b), ToolInspect, map[string]any{"asOf": "2026-11-01T00:00:00Z"}, &out)
	if out.Scope != ws || out.AsOf != "2026-11-01T00:00:00Z" || len(out.Assertions) != 1 || out.Assertions[0].Statement != "user LIVES_IN Osaka" {
		t.Fatalf("inspect = %+v", out)
	}
	if res := call(t, connect(t, Config{Memory: ws}, b), ToolInspect, map[string]any{"asOf": "yesterday"}, nil); !res.IsError {
		t.Error("a non-RFC 3339 asOf was accepted")
	}
}

func TestDatasetToolsDescribeAndQuery(t *testing.T) {
	b := guardrailFake()
	cs := connect(t, Config{}, b)

	var list ListDatasetsOutput
	call(t, cs, ToolListDatasets, map[string]any{"prefix": "guardrail."}, &list)
	if len(list.Datasets) != 3 {
		t.Fatalf("prefix filter: %+v", list)
	}

	var desc DescribeDatasetOutput
	call(t, cs, ToolDescribeDataset, map[string]any{"datasetId": inbox}, &desc)
	if len(desc.Tables) != 1 || desc.Tables[0].RetentionDays != 400 || !desc.Tables[0].Ready || desc.Tables[0].Columns[1].Type != "timestamp" {
		t.Fatalf("describe = %+v", desc)
	}

	b.rows = &datastorepb.QueryDataResponse{NextPageToken: "p2", Relational: &datastorepb.RelationalResult{Rows: []*datastorepb.Row{{Columns: map[string]*datastorepb.Value{
		"kind":        {Kind: &datastorepb.Value_StringValue{StringValue: "heartbeat"}},
		"occurred_at": {Kind: &datastorepb.Value_TimestampValue{TimestampValue: timestamppb.Now()}},
		"detail":      {Kind: &datastorepb.Value_JsonValue{JsonValue: `{"state_layout":1}`}},
	}}}}}
	var rows QueryRowsOutput
	call(t, cs, ToolQueryRows, map[string]any{"datasetId": inbox, "table": "events",
		"where": []string{"kind=heartbeat", "occurred_at>=2026-11-01T00:00:00Z"}, "orderBy": []string{"occurred_at:desc"}, "limit": 500}, &rows)
	q := b.queried[len(b.queried)-1].GetRelational()
	if q.GetLimit() != 100 {
		t.Errorf("limit %d, want capped at 100", q.GetLimit())
	}
	if len(q.GetWhere()) != 2 || q.GetWhere()[1].GetValue().GetTimestampValue() == nil || !q.GetOrderBy()[0].GetDescending() {
		t.Errorf("the query wasn't bound by column type: %v", q)
	}
	detail, _ := rows.Rows[0]["detail"].(map[string]any)
	if len(rows.Rows) != 1 || !rows.More || rows.NextPageToken != "p2" || detail["state_layout"] != float64(1) {
		t.Errorf("rows = %+v", rows)
	}

	for _, bad := range []map[string]any{
		{"datasetId": inbox, "table": "events", "where": []string{"kind!=heartbeat"}},
		{"datasetId": inbox, "table": "events", "where": []string{"nope=1"}},
		{"datasetId": inbox, "table": "events", "where": []string{"occurred_at>=yesterday"}},
		{"datasetId": inbox, "table": "missing"},
	} {
		n := len(b.queried)
		if res := call(t, cs, ToolQueryRows, bad, nil); !res.IsError || len(b.queried) != n {
			t.Errorf("%v was sent or accepted", bad)
		}
	}
}

func TestADatasetOutOfReachIsADenialNotEmpty(t *testing.T) {
	b := guardrailFake()
	b.dataErr = status.Error(codes.PermissionDenied, "dataset is outside this key's reach")
	res := call(t, connect(t, Config{}, b), ToolQueryRows, map[string]any{"datasetId": "hr.salaries", "table": "t"}, nil)
	if !res.IsError || !strings.Contains(errorText(res), "denied") || !strings.Contains(errorText(res), "not an absence of data") {
		t.Fatalf("out of reach = %q", errorText(res))
	}
}

func TestDescribeReachSaysWhatIsAndIsNotAvailable(t *testing.T) {
	b := guardrailFake()
	b.scopes = []*agentpb.MemoryScope{{ScopeId: ws, Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT}}
	b.who = &authpb.WhoAmIResponse{Permissions: []string{"approval.requests:read"},
		ApiKey: &authpb.ApiKey{Label: "mcp-key", Last4: "abcd", Scopes: []string{"datastore.data:read"}}}

	// OSS default omits Enterprise managed-agent reach and tools.
	var ossOut ReachOutput
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &ossOut)
	if len(ossOut.ManagedAgents) != 0 {
		t.Errorf("OSS default should not report managed agents: %v", ossOut.ManagedAgents)
	}
	if slices.Contains(ossOut.Tools, ToolListManagedAgents) || slices.Contains(ossOut.Tools, ToolDescribeManagedAgent) {
		t.Errorf("OSS default tools should not include managed agents: %v", ossOut.Tools)
	}

	// Enterprise mode (IncludeManagedAgents: true) recognizes managed-agent installs.
	var out ReachOutput
	call(t, connect(t, Config{IncludeManagedAgents: true}, b), ToolDescribeReach, map[string]any{}, &out)
	if !strings.Contains(out.Caller, "mcp-key") || len(out.MemoryScopes) != 1 || len(out.Datasets) != 4 {
		t.Fatalf("reach = %+v", out)
	}
	if !slices.Contains(out.ManagedAgents, "aws-spend-guardrail") {
		t.Errorf("the guardrail install was not recognized: %v", out.ManagedAgents)
	}
	if !strings.HasPrefix(out.Approvals, "none") || out.RemembersTo != "" || len(out.Notes) != 4 {
		t.Errorf("a key without approval reads, gateway reads, and no write target should say so: %+v", out)
	}
	if len(out.Gateway) != 0 {
		t.Errorf("expected empty gateway reach, got %v", out.Gateway)
	}
	notes := strings.Join(out.Notes, "\n")
	for _, perm := range []string{gatewayPoliciesReadPermission, gatewayBudgetsReadPermission, gatewayEventsReadPermission} {
		if !strings.Contains(notes, perm) {
			t.Errorf("expected missing gateway permission note to name %s: %s", perm, notes)
		}
	}
	if slices.Contains(out.Tools, ToolWrite) || !slices.Contains(out.Tools, ToolQueryRows) {
		t.Errorf("tools = %v", out.Tools)
	}
}

func TestDescribeReachGatewayFullAndPartial(t *testing.T) {
	b := newFake()
	b.who = &authpb.WhoAmIResponse{
		Identity:    &authpb.Identity{Email: "admin@example.com"},
		Permissions: []string{gatewayPoliciesReadPermission, gatewayBudgetsReadPermission, gatewayEventsReadPermission},
	}
	var full ReachOutput
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &full)
	if !slices.Equal(full.Gateway, []string{"policies", "budgets", "events"}) {
		t.Fatalf("full gateway reach = %v, want [policies budgets events]", full.Gateway)
	}
	for _, n := range full.Notes {
		if strings.Contains(n, "gateway.") {
			t.Errorf("unexpected missing gateway note when all permissions held: %q", n)
		}
	}

	b.who = &authpb.WhoAmIResponse{
		Permissions: []string{gatewayPoliciesReadPermission, gatewayBudgetsReadPermission, gatewayEventsReadPermission},
		ApiKey: &authpb.ApiKey{
			Label:  "events-only",
			Last4:  "9999",
			Scopes: []string{gatewayEventsReadPermission},
		},
	}
	var partial ReachOutput
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &partial)
	if !slices.Equal(partial.Gateway, []string{"events"}) {
		t.Fatalf("partial gateway reach = %v, want [events]", partial.Gateway)
	}
	var gwNote string
	for _, n := range partial.Notes {
		if strings.Contains(n, "Agent Gateway") {
			gwNote = n
		}
	}
	if !strings.Contains(gwNote, gatewayPoliciesReadPermission) || !strings.Contains(gwNote, gatewayBudgetsReadPermission) || strings.Contains(gwNote, gatewayEventsReadPermission) {
		t.Fatalf("partial gateway note = %q, want missing policies and budgets only", gwNote)
	}
}

func TestManagedAgentsAreDescribedWithTheirInstallations(t *testing.T) {
	cs := connect(t, Config{IncludeManagedAgents: true}, guardrailFake())
	var list ListManagedAgentsOutput
	call(t, cs, ToolListManagedAgents, map[string]any{}, &list)
	if len(list.Agents) != 1 || len(list.Agents[0].Installations) != 1 || list.Agents[0].Installations[0].Key != "e2e/339712710400" ||
		len(list.Agents[0].Installations[0].Datasets) != 2 {
		t.Fatalf("list = %+v", list)
	}
	var d DescribeManagedAgentOutput
	call(t, cs, ToolDescribeManagedAgent, map[string]any{"id": "aws-spend-guardrail"}, &d)
	if !strings.Contains(d.ReadState, "newest `heartbeat`") || d.Events["freeze"] == "" || len(d.Installations) != 1 {
		t.Fatalf("describe = %+v", d)
	}
	if res := call(t, cs, ToolDescribeManagedAgent, map[string]any{"id": "nope"}, nil); !res.IsError ||
		!strings.Contains(errorText(res), "aws-spend-guardrail") {
		t.Errorf("an unknown agent should name the known ones: %q", errorText(res))
	}
}

func TestListApprovalsFiltersByStatus(t *testing.T) {
	b := newFake()
	b.approvals["a1"] = &approvalpb.GetApprovalResponse{Approval: &approvalpb.Approval{ApprovalId: "a1", Title: "t",
		Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING}}
	cs := connect(t, Config{}, b)
	var out ListApprovalsOutput
	call(t, cs, ToolListApprovals, map[string]any{"status": "pending"}, &out)
	if len(out.Approvals) != 1 || b.listed[0].GetStatus() != approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING || b.listed[0].GetPageSize() != 50 {
		t.Fatalf("list = %+v, request %v", out, b.listed[0])
	}
	if res := call(t, cs, ToolListApprovals, map[string]any{"status": "maybe"}, nil); !res.IsError {
		t.Error("an unknown status was accepted")
	}
}

func TestAnApprovalOnASubjectScopeNamesNoAgent(t *testing.T) {
	b := newFake()
	b.scopeKind = agentpb.ScopeKind_SCOPE_KIND_SUBJECT
	cfg := withApprovers
	cfg.Memory = "subject.alice"
	call(t, connect(t, cfg, b), ToolRequestApproval, map[string]any{"title": "t", "summary": "s"}, nil)
	if b.created[0].GetAgentId() != "" {
		t.Fatalf("an approval was raised against subject scope %q as an agent", b.created[0].GetAgentId())
	}
}

func TestDescribeReachOAuthCaller(t *testing.T) {
	b := newFake()
	b.who = &authpb.WhoAmIResponse{
		Identity:    &authpb.Identity{Email: "alice@example.com"},
		Permissions: []string{"agent.agents:read", "approval.requests:read"},
		OauthGrant: &authpb.OAuthGrant{
			GrantId:    "og-1",
			ClientName: "Claude",
			Scopes:     []string{"agent.agents:read"},
		},
	}
	var out ReachOutput
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &out)
	if out.Caller != `OAuth app "Claude" (alice@example.com)` {
		t.Fatalf("Caller = %q, want OAuth app \"Claude\" (alice@example.com)", out.Caller)
	}
	if !strings.Contains(out.Approvals, "this OAuth grant lacks approval.requests:read") {
		t.Fatalf("Approvals = %q, want missing-scope OAuth note", out.Approvals)
	}

	b.who.OauthGrant.Scopes = []string{"agent.agents:read", "approval.requests:read", gatewayPoliciesReadPermission}
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &out)
	if out.Approvals != "every approval request in the enterprise" {
		t.Fatalf("Approvals with scope = %q, want every approval request in the enterprise", out.Approvals)
	}
	if len(out.Gateway) != 0 {
		t.Fatalf("OAuth grant without enterprise gateway permission should have empty reach, got %v", out.Gateway)
	}
	b.who.Permissions = append(b.who.Permissions, gatewayPoliciesReadPermission, gatewayEventsReadPermission)
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &out)
	if !slices.Equal(out.Gateway, []string{"policies"}) {
		t.Fatalf("OAuth grant intersected gateway reach = %v, want [policies]", out.Gateway)
	}
}

func TestGatewayStatusAndPolicies(t *testing.T) {
	b := newFake()
	b.gatewayStatus = &gatewaypb.GetGatewayStatusResponse{
		Enabled:                   true,
		OtlpEnabled:               true,
		DefaultEffect:             gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
		MaxRequestsPerMinute:      1200,
		OperatorPolicyCount:       1,
		EventRetentionDays:        30,
		BodyRedactionActive:       true,
		ControlPlaneEndpoint:      "gw.jennah.example:443",
		ActiveGatewayTokens:       2,
		MaxGatewayTokens:          5,
		MonthlyGatewayEventsUsed:  4200,
		MonthlyGatewayEventsLimit: 10000,
		AuditStoragePaused:        false,
	}
	b.gatewayPolicies = &gatewaypb.ListGatewayPoliciesResponse{
		DefaultEffect: gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
		OperatorPolicies: []*gatewaypb.GatewayPolicy{
			{
				PolicyId:    "op-deny-secrets",
				Priority:    1,
				Enabled:     true,
				Effect:      gatewaypb.GatewayEffect_GATEWAY_EFFECT_DENY,
				Description: "Operator guardrail",
				Paths:       []string{"/admin/*"},
			},
		},
		Policies: []*gatewaypb.GatewayPolicy{
			{
				PolicyId:           "pol-approve-delete",
				Priority:           10,
				Enabled:            true,
				Effect:             gatewaypb.GatewayEffect_GATEWAY_EFFECT_ALLOW,
				Roles:              []string{"ROLE_MEMBER"},
				KeyIds:             []string{"k-1"},
				Models:             []string{"gpt-*"},
				McpTools:           []string{"delete_*"},
				Paths:              []string{"/mcp"},
				RequireApproval:    true,
				Approvers:          []string{"lead@acme.example"},
				ApprovalQuorum:     gatewaypb.GatewayApprovalQuorum_GATEWAY_APPROVAL_QUORUM_ALL,
				ApprovalTtlSeconds: 3600,
				CaptureDataset:     "audit.gw",
				CaptureBodies:      true,
			},
		},
	}
	cs := connect(t, Config{}, b)

	var st GatewayStatusOutput
	call(t, cs, ToolGetGatewayStatus, map[string]any{}, &st)
	if !st.Enabled || !st.OTLPEnabled || st.DefaultEffect != "allow" || st.MaxRequestsPerMinute != 1200 ||
		st.OperatorPolicyCount != 1 || st.EventRetentionDays != 30 || !st.BodyRedactionActive ||
		st.ControlPlaneEndpoint != "gw.jennah.example:443" || st.ActiveGatewayTokens != 2 ||
		st.MaxGatewayTokens != 5 || st.MonthlyGatewayEventsUsed != 4200 || st.MonthlyGatewayEventsLimit != 10000 {
		t.Fatalf("status = %+v", st)
	}

	b.gatewayStatus = &gatewaypb.GetGatewayStatusResponse{Enabled: false}
	var off GatewayStatusOutput
	res := call(t, cs, ToolGetGatewayStatus, map[string]any{}, &off)
	if res.IsError || off.Enabled {
		t.Fatalf("unconfigured status = err %v, %+v", res.IsError, off)
	}

	var pol ListGatewayPoliciesOutput
	call(t, cs, ToolListGatewayPolicies, map[string]any{}, &pol)
	if pol.DefaultEffect != "allow" || len(pol.OperatorPolicies) != 1 || !pol.OperatorPolicies[0].OperatorEnforced {
		t.Fatalf("operator policies = %+v", pol)
	}
	if len(pol.Policies) != 1 || pol.Policies[0].ApprovalQuorum != "all" || pol.Policies[0].CaptureDataset != "audit.gw" || !pol.Policies[0].CaptureBodies {
		t.Fatalf("enterprise policies = %+v", pol)
	}
}

func TestGatewayTokensBudgetsAndPrices(t *testing.T) {
	b := newFake()
	now := timestamppb.Now()
	b.gatewayTokens = &gatewaypb.ListGatewayTokensResponse{
		Tokens: []*gatewaypb.GatewayToken{
			{
				TokenId:    "gt-1",
				Name:       "prod-edge",
				Last4:      "wxyz",
				CreatedBy:  "alice@acme.example",
				CreatedAt:  now,
				LastUsedAt: now,
				RevokedAt:  now,
			},
		},
	}
	b.gatewayBudgets = &gatewaypb.ListGatewayBudgetsResponse{
		Budgets: []*gatewaypb.GatewayBudget{
			{
				BudgetId:     "b-ent",
				ScopeKind:    gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_ENTERPRISE,
				Period:       gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_MONTHLY,
				MaxTokens:    1_000_000,
				MaxUsdMicros: 25_500_000,
				Enabled:      true,
				CurrentUsage: &gatewaypb.GatewayBudgetUsage{
					InputTokens:  1000,
					OutputTokens: 500,
					CachedTokens: 200,
					TotalTokens:  1700,
					UsdMicros:    1_250_000,
					RequestCount: 12,
					WindowStart:  now,
					UpdatedAt:    now,
				},
			},
			{
				BudgetId:     "b-key",
				ScopeKind:    gatewaypb.GatewayBudgetScope_GATEWAY_BUDGET_SCOPE_API_KEY,
				ScopeId:      "k-1",
				Period:       gatewaypb.GatewayBudgetPeriod_GATEWAY_BUDGET_PERIOD_DAILY,
				MaxTokens:    50_000,
				MaxUsdMicros: 0,
				Enabled:      false,
			},
		},
	}
	b.gatewayPrices = &gatewaypb.ListGatewayPricesResponse{
		Prices: []*gatewaypb.GatewayPrice{
			{
				Pattern: "claude-*",
				Terms: &gatewaypb.GatewayPriceTerms{
					Rates: &gatewaypb.GatewayPriceRates{
						InputMicrosPerMillion:       proto.Int64(3_000_000),
						OutputMicrosPerMillion:      proto.Int64(15_000_000),
						CachedInputMicrosPerMillion: 300_000,
					},
					LongContextAboveTokens: 200_000,
					LongContextRates: &gatewaypb.GatewayPriceRates{
						InputMicrosPerMillion:  proto.Int64(6_000_000),
						OutputMicrosPerMillion: proto.Int64(22_500_000),
					},
				},
				UpdatedBy: "alice@acme.example",
				CreatedAt: now,
				UpdatedAt: now,
			},
		},
		History: []*gatewaypb.GatewayPriceChange{
			{
				ChangeId:  "ch-1",
				Pattern:   "claude-*",
				ChangedBy: "alice@acme.example",
				ChangedAt: now,
				After: &gatewaypb.GatewayPriceTerms{
					Rates: &gatewaypb.GatewayPriceRates{InputMicrosPerMillion: proto.Int64(3_000_000)},
				},
			},
		},
	}
	cs := connect(t, Config{}, b)

	var tok ListGatewayTokensOutput
	call(t, cs, ToolListGatewayTokens, map[string]any{}, &tok)
	if len(b.gatewayTokenReqs) != 1 || b.gatewayTokenReqs[0].GetIncludeRevoked() {
		t.Fatalf("default includeRevoked should be false, got %v", b.gatewayTokenReqs)
	}
	call(t, cs, ToolListGatewayTokens, map[string]any{"includeRevoked": true}, &tok)
	if !b.gatewayTokenReqs[1].GetIncludeRevoked() || tok.Tokens[0].TokenID != "gt-1" || tok.Tokens[0].Last4 != "wxyz" {
		t.Fatalf("tokens = %+v, reqs = %v", tok, b.gatewayTokenReqs)
	}

	var bud ListGatewayBudgetsOutput
	call(t, cs, ToolListGatewayBudgets, map[string]any{}, &bud)
	if len(bud.Budgets) != 2 || bud.Budgets[0].MaxUSD != "$25.5000" || bud.Budgets[0].CurrentUsage.USD != "$1.2500" || bud.Budgets[1].MaxUSD != "" {
		t.Fatalf("budgets = %+v", bud)
	}
	if bud.Budgets[1].ScopeKind != "api_key" || bud.Budgets[1].Period != "daily" {
		t.Fatalf("api key budget = %+v", bud.Budgets[1])
	}

	var pr ListGatewayPricesOutput
	call(t, cs, ToolListGatewayPrices, map[string]any{"includeHistory": true}, &pr)
	if !b.gatewayPriceReqs[0].GetIncludeHistory() || len(pr.Prices) != 1 || pr.Prices[0].Terms.Rates.InputUSDPerMillion != "$3.0000" ||
		pr.Prices[0].Terms.LongContextRates.OutputUSDPerMillion != "$22.5000" || len(pr.History) != 1 {
		t.Fatalf("prices = %+v", pr)
	}

	// Resolve priced model with enterprise override and serverTerms.
	b.gatewayResolved = &gatewaypb.ResolveGatewayPriceResponse{
		Priced:  true,
		Source:  gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE,
		Pattern: "claude-*",
		Terms: &gatewaypb.GatewayPriceTerms{
			Rates: &gatewaypb.GatewayPriceRates{InputMicrosPerMillion: proto.Int64(2_000_000)},
		},
		ServerTerms: &gatewaypb.GatewayPriceTerms{
			Rates: &gatewaypb.GatewayPriceRates{InputMicrosPerMillion: proto.Int64(3_000_000)},
		},
	}
	var rp ResolveGatewayPriceOutput
	call(t, cs, ToolResolveGatewayPrice, map[string]any{"model": "claude-sonnet-4"}, &rp)
	if !rp.Priced || rp.Source != "enterprise" || rp.Terms.Rates.InputUSDPerMillion != "$2.0000" || rp.ServerTerms.Rates.InputUSDPerMillion != "$3.0000" {
		t.Fatalf("resolved priced = %+v", rp)
	}

	// Resolve unpriced model explains fail-closed behavior.
	b.gatewayResolved = &gatewaypb.ResolveGatewayPriceResponse{Priced: false}
	var unp ResolveGatewayPriceOutput
	call(t, cs, ToolResolveGatewayPrice, map[string]any{"model": "unknown-model"}, &unp)
	if unp.Priced || !strings.Contains(unp.Note, "fail closed") {
		t.Fatalf("resolved unpriced = %+v", unp)
	}

	// Empty or whitespace model is rejected locally without calling backend.
	calls := len(b.gatewayResolveIn)
	if res := call(t, cs, ToolResolveGatewayPrice, map[string]any{"model": "   "}, nil); !res.IsError || len(b.gatewayResolveIn) != calls {
		t.Fatalf("empty model should fail locally, got error=%v calls=%d", res.IsError, len(b.gatewayResolveIn)-calls)
	}
}

func TestGatewayUsageAndEvents(t *testing.T) {
	b := newFake()
	now := timestamppb.Now()
	keys := make([]*gatewaypb.GatewayKeyUsage, 0, 25)
	actors := make([]*gatewaypb.GatewayActorUsage, 0, 25)
	users := make([]*gatewaypb.GatewayUserUsage, 0, 25)
	models := make([]*gatewaypb.GatewayModelUsage, 0, 25)
	for i := range 25 {
		keys = append(keys, &gatewaypb.GatewayKeyUsage{KeyId: fmt.Sprintf("k-%d", i), UsdMicros: 1_000_000})
		actors = append(actors, &gatewaypb.GatewayActorUsage{ActorId: fmt.Sprintf("user-%d@example.com", i), AuthType: "otlp_claude_code", UsdMicros: 250_000})
		users = append(users, &gatewaypb.GatewayUserUsage{
			UserKey:     fmt.Sprintf("user:u-%d", i),
			UserId:      fmt.Sprintf("u-%d", i),
			DisplayName: fmt.Sprintf("user-%d@example.com", i),
			Kind:        "member",
			UsdMicros:   1_250_000,
			Sources: []*gatewaypb.GatewayUserUsageSource{
				{Kind: "api_key", KeyId: fmt.Sprintf("k-%d", i), UsdMicros: 1_000_000},
			},
		})
		models = append(models, &gatewaypb.GatewayModelUsage{Model: fmt.Sprintf("m-%d", i), UsdMicros: 500_000})
	}
	b.gatewayUsage = &gatewaypb.GetGatewayUsageResponse{
		Since:            now,
		Until:            now,
		TotalRequests:    100,
		AllowedRequests:  90,
		DeniedRequests:   8,
		ErrorRequests:    2,
		UnpricedRequests: 1,
		InputTokens:      5000,
		OutputTokens:     2500,
		CachedTokens:     500,
		TotalTokens:      8000,
		UsdMicros:        12_345_678,
		ByKey:            keys,
		ByActor:          actors,
		ByUser:           users,
		ByModel:          models,
		EarliestMonth:    "2026-06",
	}
	b.gatewayEvents = &gatewaypb.ListGatewayEventsResponse{
		NextPageToken: "ev-p2",
		Events: []*gatewaypb.GatewayEvent{
			{
				EventId:        "ev-1",
				OccurredAt:     now,
				TraceId:        "tr-1",
				SpanId:         "sp-1",
				ActorId:        "actor-1",
				AuthType:       "api_key",
				KeyId:          "k-1",
				Role:           "ROLE_MEMBER",
				Method:         "POST",
				Path:           "/mcp",
				Model:          "gpt-5",
				McpMethod:      "tools/call",
				McpTool:        "delete_db",
				PolicyId:       "pol-1",
				Outcome:        gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY,
				Reason:         "policy denied",
				HttpStatus:     403,
				LatencyMs:      15,
				InputTokens:    100,
				OutputTokens:   50,
				CachedTokens:   10,
				UsdMicros:      250_000,
				PricingStatus:  gatewaypb.GatewayPricingStatus_GATEWAY_PRICING_STATUS_PRICED,
				CaptureDataset: "audit.gw",
				GatewayTokenId: "gt-1",
			},
		},
	}
	cs := connect(t, Config{}, b)

	// Default usage query leaves bounds unset and truncates at default top=20.
	var defUsage GetGatewayUsageOutput
	call(t, cs, ToolGetGatewayUsage, map[string]any{}, &defUsage)
	req0 := b.gatewayUsageReqs[0]
	if req0.GetAllTime() || req0.GetSince() != nil || req0.GetUntil() != nil {
		t.Fatalf("default usage req should leave bounds unset: %v", req0)
	}
	if defUsage.USD != "$12.3457" || len(defUsage.ByKey) != 20 || !defUsage.MoreKeys ||
		len(defUsage.ByActor) != 20 || !defUsage.MoreActors ||
		len(defUsage.ByModel) != 20 || !defUsage.MoreModels {
		t.Fatalf("default usage = %+v", defUsage)
	}
	if defUsage.ByKey[0].USD != "$1.0000" || defUsage.ByActor[0].USD != "$0.2500" || defUsage.ByModel[0].USD != "$0.5000" {
		t.Fatalf("usage breakdown USD formatting wrong: %+v / %+v / %+v", defUsage.ByKey[0], defUsage.ByActor[0], defUsage.ByModel[0])
	}

	// allTime usage query forwards all_time=true.
	var allUsage GetGatewayUsageOutput
	call(t, cs, ToolGetGatewayUsage, map[string]any{"allTime": true, "top": 500}, &allUsage)
	if !b.gatewayUsageReqs[1].GetAllTime() || !allUsage.AllTime || allUsage.MoreKeys || len(allUsage.ByKey) != 25 ||
		allUsage.MoreActors || len(allUsage.ByActor) != 25 {
		t.Fatalf("allTime usage = %+v, req = %v", allUsage, b.gatewayUsageReqs[1])
	}

	// month usage query forwards month and returns byUser, moreUsers, and earliestMonth.
	var monthUsage GetGatewayUsageOutput
	call(t, cs, ToolGetGatewayUsage, map[string]any{"month": "2026-11", "top": 20}, &monthUsage)
	if b.gatewayUsageReqs[2].GetMonth() != "2026-11" || len(monthUsage.ByUser) != 20 || !monthUsage.MoreUsers || monthUsage.EarliestMonth != "2026-06" || monthUsage.ByUser[0].USD != "$1.2500" {
		t.Fatalf("month usage = %+v, req = %v", monthUsage, b.gatewayUsageReqs[2])
	}

	// Reject month/allTime conflicts and malformed timestamps locally.
	for _, bad := range []map[string]any{
		{"allTime": true, "since": "2026-11-01T00:00:00Z"},
		{"allTime": true, "until": "2026-11-02T00:00:00Z"},
		{"month": "2026-11", "allTime": true},
		{"month": "2026-11", "since": "2026-11-01T00:00:00Z"},
		{"month": "2026-11", "until": "2026-11-02T00:00:00Z"},
		{"since": "not-a-timestamp"},
		{"until": "yesterday"},
	} {
		n := len(b.gatewayUsageReqs)
		if res := call(t, cs, ToolGetGatewayUsage, bad, nil); !res.IsError || len(b.gatewayUsageReqs) != n {
			t.Errorf("usage %v should fail locally without backend call", bad)
		}
	}

	// Filtered events listing.
	var ev ListGatewayEventsOutput
	call(t, cs, ToolListGatewayEvents, map[string]any{
		"outcome":        "deny",
		"model":          "gpt-5",
		"mcpTool":        "delete_*",
		"keyId":          "k-1",
		"actorId":        "  alice@example.com  ",
		"gatewayTokenId": "gt-1",
		"since":          "2026-11-01T00:00:00Z",
		"until":          "2026-11-02T00:00:00Z",
		"limit":          50,
		"pageToken":      "p1",
	}, &ev)
	er := b.gatewayEventReqs[0]
	if er.GetOutcome() != gatewaypb.GatewayOutcome_GATEWAY_OUTCOME_DENY || er.GetMcpTool() != "delete_*" || er.GetActorId() != "alice@example.com" || er.GetPageSize() != 50 || er.GetGatewayTokenId() != "gt-1" {
		t.Fatalf("event req = %v", er)
	}
	if !ev.More || ev.NextPageToken != "ev-p2" || len(ev.Events) != 1 || ev.Events[0].Outcome != "deny" || ev.Events[0].USD != "$0.2500" || ev.Events[0].PricingStatus != "priced" {
		t.Fatalf("events = %+v", ev)
	}

	// Default limit 20 and cap 100.
	call(t, cs, ToolListGatewayEvents, map[string]any{}, &ev)
	if b.gatewayEventReqs[1].GetPageSize() != 20 {
		t.Errorf("default event limit = %d, want 20", b.gatewayEventReqs[1].GetPageSize())
	}
	call(t, cs, ToolListGatewayEvents, map[string]any{"limit": 500}, &ev)
	if b.gatewayEventReqs[2].GetPageSize() != 100 {
		t.Errorf("capped event limit = %d, want 100", b.gatewayEventReqs[2].GetPageSize())
	}

	// Invalid outcome and timestamps rejected locally.
	for _, bad := range []map[string]any{
		{"outcome": "blocked"},
		{"since": "last week"},
		{"until": "2026-99-99"},
	} {
		n := len(b.gatewayEventReqs)
		if res := call(t, cs, ToolListGatewayEvents, bad, nil); !res.IsError || len(b.gatewayEventReqs) != n {
			t.Errorf("events %v should fail locally without backend call", bad)
		}
	}
}

func TestGatewayErrorsRemainDistinguishable(t *testing.T) {
	b := newFake()
	cs := connect(t, Config{}, b)

	b.gatewayErr = status.Error(codes.PermissionDenied, "missing gateway.events:read")
	res := call(t, cs, ToolListGatewayEvents, map[string]any{}, nil)
	if !res.IsError || !strings.Contains(errorText(res), "denied") || !strings.Contains(errorText(res), "not an absence of data") {
		t.Fatalf("denied gateway call = %q", errorText(res))
	}

	b.gatewayErr = status.Error(codes.FailedPrecondition, "gateway store is not configured")
	res = call(t, cs, ToolListGatewayBudgets, map[string]any{}, nil)
	if !res.IsError || !strings.Contains(errorText(res), "not configured") {
		t.Fatalf("unconfigured gateway call = %q", errorText(res))
	}
}
