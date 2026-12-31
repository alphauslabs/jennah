package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func strBody(s string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: s}}
}

func TestOTLPLogsClaudeCodeDedupPricingAndExclusion(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-cc")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	ds := &fakeCaptureDS{
		placements: map[string]*dsstore.Placement{"ent-a/cc-traces": {Database: "pg"}},
		tables: map[string]*dsstore.Table{
			"ent-a/cc-traces/gateway_traces": {LogicalName: "gateway_traces", Status: dsstore.SchemaReady},
		},
	}

	rec := NewOTLPReceiver(OTLPConfig{
		Auth:     auth,
		Store:    st,
		Capturer: NewDatasetCapturer(ds, maskSecretScrubber{}),
		Now:      func() time.Time { return now },
	})

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+raws[0],
		HeaderCaptureDataset, "cc-traces",
		HeaderCaptureBodies, "true",
	))

	req := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				strAttr("service.name", "claude-code"),
				strAttr("user.email", "dev@example.com"),
			}},
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
				// Prefixed body, unprefixed event.name, unknown model with client cost_usd.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_request"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_request"),
						strAttr("request_id", "req_123"),
						strAttr("model", "unknown-claude-future"),
						strAttr("input_tokens", "1000"),
						intAttr("output_tokens", 200),
						intAttr("cache_read_tokens", 50),
						intAttr("cache_creation_tokens", 25),
						intAttr("duration_ms", 420),
						{Key: "cost_usd", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: 1.25}}},
					},
				},
				// Two distinct api_error attempts sharing request_id.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_error"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_error"),
						strAttr("request_id", "req_err"),
						intAttr("attempt", 1),
						intAttr("status_code", 429),
						strAttr("error", "rate limit"),
					},
				},
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_error"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_error"),
						strAttr("request_id", "req_err"),
						intAttr("attempt", 2),
						intAttr("status_code", 500),
						strAttr("error", "server error"),
					},
				},
				// api_refusal.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_refusal"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_refusal"),
						strAttr("request_id", "req_123"),
						strAttr("model", "claude-sonnet-4"),
					},
				},
				// Accepted tool_decision must NOT write to GatewayEvents; rejected must.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.tool_decision"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "tool_decision"),
						strAttr("tool_name", "Bash"),
						strAttr("decision", "accept"),
						strAttr("session.id", "s1"),
						intAttr("event.sequence", 1),
					},
				},
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.tool_decision"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "tool_decision"),
						strAttr("tool_name", "Write"),
						strAttr("decision", "reject"),
						strAttr("source", "user_reject"),
						strAttr("session.id", "s1"),
						intAttr("event.sequence", 2),
					},
				},
				// tool_result with string "false" success.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.tool_result"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "tool_result"),
						strAttr("tool_name", "Bash"),
						strAttr("success", "false"),
						intAttr("duration_ms", 99),
						strAttr("session.id", "s1"),
						intAttr("event.sequence", 3),
					},
				},
				// Content-heavy events excluded from GatewayEvents.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.user_prompt"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "user_prompt"),
						strAttr("prompt", "hello SECRET-123"),
					},
				},
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.assistant_response"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "assistant_response"),
						strAttr("response", "world"),
					},
				},
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_request_body"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_request_body"),
						strAttr("body", `{"msg":"hi"}`),
					},
				},
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_response_body"),
					Attributes: []*commonpb.KeyValue{
						strAttr("event.name", "api_response_body"),
						strAttr("body", `{"ok":true}`),
					},
				},
				// Cross-tenant mismatch rejected.
				{
					TimeUnixNano: uint64(now.UnixNano()),
					Body:         strBody("claude_code.api_request"),
					Attributes: []*commonpb.KeyValue{
						strAttr(HeaderOrgID, "ent-b"),
						strAttr("event.name", "api_request"),
						strAttr("request_id", "req_b"),
					},
				},
			}}},
		}},
	}

	// Send twice to test deterministic deduplication.
	resp, err := rec.ExportLogs(ctx, req)
	if err != nil {
		t.Fatalf("first ExportLogs: %v", err)
	}
	if resp.GetPartialSuccess().GetRejectedLogRecords() != 1 {
		t.Fatalf("rejected = %d, want 1", resp.GetPartialSuccess().GetRejectedLogRecords())
	}
	if _, err := rec.ExportLogs(ctx, req); err != nil {
		t.Fatalf("retry ExportLogs: %v", err)
	}

	// Expected GatewayEvents: api_request (1) + api_error (2) + api_refusal (1) +
	// rejected tool_decision (1) + tool_result (1) = 6.
	if len(st.events) != 6 {
		t.Fatalf("stored events = %d, want 6; got %+v", len(st.events), st.events)
	}
	apiReq := st.events[0]
	if apiReq.AuthType != AuthTypeOTLPClaudeCode || apiReq.EnterpriseID != "ent-a" ||
		apiReq.ActorID != "dev@example.com" || apiReq.InputTokens != 1000 || apiReq.OutputTokens != 200 ||
		apiReq.CachedTokens != 50 || apiReq.CacheWriteTokens != 25 || apiReq.LatencyMS != 420 ||
		apiReq.USDMicros != 0 || apiReq.PricingStatus != gatewaystore.PricingUnpriced {
		t.Fatalf("unexpected api_request event: %+v", apiReq)
	}
	if st.events[3].Outcome != gatewaystore.OutcomeDeny || st.events[3].Reason != "api_refusal" {
		t.Fatalf("unexpected api_refusal: %+v", st.events[3])
	}
	if st.events[4].Outcome != gatewaystore.OutcomeDeny || st.events[4].MCPTool != "Write" {
		t.Fatalf("unexpected rejected tool_decision: %+v", st.events[4])
	}
	if st.events[5].Outcome != gatewaystore.OutcomeError || st.events[5].MCPTool != "Bash" {
		t.Fatalf("unexpected tool_result: %+v", st.events[5])
	}

	// Verify user_prompt was captured and scrubbed without writing to GatewayEvents.
	foundPrompt := false
	for _, op := range ds.committed {
		if op.Row["prompt_text"] == "hello [REDACTED]" {
			foundPrompt = true
		}
	}
	if !foundPrompt {
		t.Fatalf("expected scrubbed user_prompt in dataset capture, got %+v", ds.committed)
	}

	// Metered plan refusal.
	expiredRec := NewOTLPReceiver(OTLPConfig{
		Auth:        auth,
		Store:       st,
		EnforcePlan: true,
		Plans: fakeOTLPPlans{
			ent:        authstore.EnterpriseEntitlement{Tier: entitlements.TierFree, TrialEndsAt: now.Add(-20 * 24 * time.Hour)},
			graceStart: now.Add(-15 * 24 * time.Hour),
		},
		Now: func() time.Time { return now },
	})
	if _, err := expiredRec.ExportLogs(ctx, req); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expired plan err = %v, want PermissionDenied", err)
	}
}

func TestOTLPLogsActorFallback(t *testing.T) {
	now := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-cc")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:  auth,
		Store: st,
		Now:   func() time.Time { return now },
	})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))

	req := &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{
			{
				Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
					strAttr("service.name", "claude-platform"),
					strAttr("anthropic.workspace.id", "wrkspc_log"),
				}},
				ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
					{
						TimeUnixNano: uint64(now.UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strAttr("event.name", "api_request"),
							strAttr("request_id", "req_ws"),
							strAttr("model", "claude-sonnet-4-6"),
							intAttr("input_tokens", 10),
							intAttr("output_tokens", 5),
						},
					},
				}}},
			},
			{
				Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
					strAttr("service.name", "claude-code"),
				}},
				ScopeLogs: []*logspb.ScopeLogs{{LogRecords: []*logspb.LogRecord{
					{
						TimeUnixNano: uint64(now.UnixNano()),
						Attributes: []*commonpb.KeyValue{
							strAttr("event.name", "api_request"),
							strAttr("request_id", "req_svc"),
							strAttr("model", "claude-sonnet-4-6"),
							intAttr("input_tokens", 10),
							intAttr("output_tokens", 5),
						},
					},
				}}},
			},
		},
	}

	if _, err := rec.ExportLogs(ctx, req); err != nil {
		t.Fatalf("ExportLogs: %v", err)
	}
	if len(st.events) != 2 {
		t.Fatalf("events = %d, want 2", len(st.events))
	}
	if st.events[0].ActorID != "wrkspc_log" {
		t.Fatalf("first log ActorID = %q, want wrkspc_log", st.events[0].ActorID)
	}
	if st.events[1].ActorID != "claude-code" {
		t.Fatalf("second log ActorID = %q, want claude-code", st.events[1].ActorID)
	}
}
