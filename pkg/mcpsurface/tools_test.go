package mcpsurface

import (
	"slices"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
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
	if !strings.HasPrefix(out.Approvals, "none") || out.RemembersTo != "" || len(out.Notes) != 3 {
		t.Errorf("a key without approval reads and no write target should say so: %+v", out)
	}
	if slices.Contains(out.Tools, ToolWrite) || !slices.Contains(out.Tools, ToolQueryRows) {
		t.Errorf("tools = %v", out.Tools)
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

	b.who.OauthGrant.Scopes = []string{"agent.agents:read", "approval.requests:read"}
	call(t, connect(t, Config{}, b), ToolDescribeReach, map[string]any{}, &out)
	if out.Approvals != "every approval request in the enterprise" {
		t.Fatalf("Approvals with scope = %q, want every approval request in the enterprise", out.Approvals)
	}
}
