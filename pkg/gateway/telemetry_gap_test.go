package gateway

import (
	"context"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/token"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func TestTelemetryGapTracker(t *testing.T) {
	t.Run("silent gateway alerts after minCalls and rate-limits warnings", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		var warnings []TelemetryGapEvent
		tr := NewTelemetryGapTracker(TelemetryGapConfig{
			Window:       5 * time.Minute,
			MinCalls:     3,
			Action:       TelemetryGapActionWarn,
			WarnInterval: time.Minute,
			Now:          func() time.Time { return now },
			OnGapWarning: func(ev TelemetryGapEvent) {
				mu.Lock()
				warnings = append(warnings, ev)
				mu.Unlock()
			},
		})

		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		if tr.GapAlerts() != 0 {
			t.Fatalf("expected 0 alerts before minCalls, got %d", tr.GapAlerts())
		}

		// Duplicates must not mask silence.
		tr.RecordIngestedLLMSpan("ent-1", "tok-1", true)
		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		if tr.GapAlerts() != 1 {
			t.Fatalf("expected 1 alert at minCalls, got %d", tr.GapAlerts())
		}
		if tr.ShouldDenyLLM("ent-1", "tok-1") {
			t.Fatal("warn-only mode must never deny")
		}

		// Additional calls within WarnInterval do not emit duplicate warnings.
		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		if tr.GapAlerts() != 1 {
			t.Fatalf("expected rate-limited alert count 1, got %d", tr.GapAlerts())
		}

		// Advancing past WarnInterval emits a second warning.
		now = now.Add(61 * time.Second)
		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		if tr.GapAlerts() != 2 {
			t.Fatalf("expected 2 alerts after warn interval, got %d", tr.GapAlerts())
		}

		mu.Lock()
		defer mu.Unlock()
		if len(warnings) != 2 {
			t.Fatalf("got %d warning callbacks, want 2", len(warnings))
		}
		if warnings[0].EnterpriseID != "ent-1" || warnings[0].GatewayTokenID != "tok-1" ||
			warnings[0].AllowedLLMCalls != 3 || warnings[0].IngestedLLMSpans != 0 || warnings[0].DuplicateLLMSpans != 1 {
			t.Fatalf("unexpected first warning payload: %+v", warnings[0])
		}
	})

	t.Run("healthy telemetry triggers no alert and clears gap", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
		tr := NewTelemetryGapTracker(TelemetryGapConfig{
			Window:   5 * time.Minute,
			MinCalls: 2,
			Action:   TelemetryGapActionDeny,
			Now:      func() time.Time { return now },
		})

		tr.RecordAllowedLLMCall("ent-1", "tok-ok")
		tr.RecordIngestedLLMSpan("ent-1", "tok-ok", false)
		tr.RecordAllowedLLMCall("ent-1", "tok-ok")
		if tr.GapAlerts() != 0 {
			t.Fatalf("healthy traffic emitted %d alerts, want 0", tr.GapAlerts())
		}
		if tr.ShouldDenyLLM("ent-1", "tok-ok") {
			t.Fatal("healthy traffic must not be denied")
		}
	})

	t.Run("persistence errors trigger gap warning even with some ingested spans", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
		tr := NewTelemetryGapTracker(TelemetryGapConfig{
			Window:   5 * time.Minute,
			MinCalls: 2,
			Action:   TelemetryGapActionWarn,
			Now:      func() time.Time { return now },
		})

		tr.RecordAllowedLLMCall("ent-1", "tok-err")
		tr.RecordIngestedLLMSpan("ent-1", "tok-err", false)
		tr.RecordAllowedLLMCall("ent-1", "tok-err")
		if tr.GapAlerts() != 0 {
			t.Fatalf("expected 0 alerts before persistence error, got %d", tr.GapAlerts())
		}
		tr.RecordOTLPPersistError("ent-1", "tok-err")
		if tr.GapAlerts() != 1 || tr.PersistErrors() != 1 {
			t.Fatalf("got alerts=%d persistErrs=%d, want 1/1", tr.GapAlerts(), tr.PersistErrors())
		}
	})

	t.Run("deny mode denies during silence and recovers on span or window expiry", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
		tr := NewTelemetryGapTracker(TelemetryGapConfig{
			Window:   100 * time.Second,
			MinCalls: 2,
			Action:   TelemetryGapActionDeny,
			Now:      func() time.Time { return now },
		})

		tr.RecordAllowedLLMCall("ent-1", "tok-deny")
		tr.RecordAllowedLLMCall("ent-1", "tok-deny")
		if !tr.ShouldDenyLLM("ent-1", "tok-deny") {
			t.Fatal("expected deny during telemetry silence")
		}
		if tr.DeniedRequests() != 1 {
			t.Fatalf("DeniedRequests = %d, want 1", tr.DeniedRequests())
		}

		// Recovery via fresh OTLP span.
		tr.RecordIngestedLLMSpan("ent-1", "tok-deny", false)
		if tr.ShouldDenyLLM("ent-1", "tok-deny") {
			t.Fatal("expected recovery after ingested span")
		}

		// Advance past rolling window and verify counts expire cleanly.
		now = now.Add(120 * time.Second)
		snap := tr.Snapshot("ent-1", "tok-deny")
		if snap.AllowedLLMCalls != 0 || snap.IngestedLLMSpans != 0 || snap.InGap {
			t.Fatalf("expected expired empty snapshot, got %+v", snap)
		}
	})

	t.Run("bounded LRU eviction safely resets cold keys", func(t *testing.T) {
		now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
		tr := NewTelemetryGapTracker(TelemetryGapConfig{
			Window:     5 * time.Minute,
			MinCalls:   2,
			MaxEntries: 2,
			Now:        func() time.Time { return now },
		})

		tr.RecordAllowedLLMCall("ent-1", "tok-1")
		tr.RecordAllowedLLMCall("ent-2", "tok-2")
		tr.RecordAllowedLLMCall("ent-3", "tok-3") // evicts ent-1/tok-1

		snap := tr.Snapshot("ent-1", "tok-1")
		if snap.AllowedLLMCalls != 0 {
			t.Fatalf("evicted key should reset safely to 0, got %d", snap.AllowedLLMCalls)
		}
	})
}

func TestTelemetryGapExtAuthzAndOTLPIntegration(t *testing.T) {
	now := time.Date(2026, 12, 27, 2, 0, 0, 0, time.UTC)
	st := newMemGatewayStore()
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey("jennah_sk_gap"): {
			KeyID:           "key-1",
			EnterpriseID:    "ent-gap",
			CreatedByUserID: "u-1",
			Tier:            entitlements.TierPro,
		},
	}}
	tr := NewTelemetryGapTracker(TelemetryGapConfig{
		Window:   5 * time.Minute,
		MinCalls: 2,
		Action:   TelemetryGapActionDeny,
		Now:      func() time.Time { return now },
	})
	srv, err := NewServer(Config{
		Policy:       PolicySet{DefaultEffect: EffectAllow},
		Keys:         keys,
		Roles:        keys,
		Store:        st,
		TelemetryGap: tr,
		Now:          func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	otlp := NewOTLPReceiver(OTLPConfig{
		Store:        st,
		TelemetryGap: tr,
		Now:          func() time.Time { return now },
	})

	callLLM := func() bool {
		t.Helper()
		req := makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer jennah_sk_gap"},
			`{"model":"gpt-4o-mini","messages":[]}`)
		resp, err := srv.Check(context.Background(), req)
		if err != nil {
			t.Fatalf("Check LLM err: %v", err)
		}
		return admitted(resp)
	}
	callMCP := func() bool {
		t.Helper()
		req := makeCheckReq("POST", "/mcp",
			map[string]string{"authorization": "Bearer jennah_sk_gap"},
			`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"read_doc"}}`)
		resp, err := srv.Check(context.Background(), req)
		if err != nil {
			t.Fatalf("Check MCP err: %v", err)
		}
		return admitted(resp)
	}

	if !callLLM() || !callLLM() {
		t.Fatal("first two LLM calls should be allowed before silence threshold hits")
	}
	// Third LLM call is denied with 503 telemetry_unavailable.
	req := makeCheckReq("POST", "/v1/chat/completions",
		map[string]string{"authorization": "Bearer jennah_sk_gap"},
		`{"model":"gpt-4o-mini","messages":[]}`)
	resp, err := srv.Check(context.Background(), req)
	if err != nil {
		t.Fatalf("Check third LLM err: %v", err)
	}
	if admitted(resp) || resp.GetDeniedResponse().GetStatus().GetCode() != 503 {
		t.Fatalf("expected 503 telemetry_unavailable deny, got %+v", resp)
	}
	// Non-LLM MCP requests remain unaffected under telemetryGapAction: "deny".
	if !callMCP() {
		t.Fatal("non-LLM MCP call must remain allowed under telemetryGapAction: deny")
	}

	// Exporting a fresh OTLP LLM span restores LLM traffic immediately.
	traceID, _ := hex.DecodeString("0102030405060708090a0b0c0d0e0f10")
	spanID, _ := hex.DecodeString("0102030405060708")
	_, err = otlp.Export(context.Background(), &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{{
					TraceId:           traceID,
					SpanId:            spanID,
					StartTimeUnixNano: uint64(now.UnixNano()),
					EndTimeUnixNano:   uint64(now.Add(100 * time.Millisecond).UnixNano()),
					Attributes: []*commonpb.KeyValue{
						{Key: HeaderOrgID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "ent-gap"}}},
						{Key: "gen_ai.response.model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "gpt-4o-mini"}}},
						{Key: "gen_ai.usage.input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 100}}},
						{Key: "gen_ai.usage.output_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 50}}},
					},
				}},
			}},
		}},
	})
	if err != nil {
		t.Fatalf("OTLP Export err: %v", err)
	}
	if !callLLM() {
		t.Fatal("LLM traffic should recover immediately after fresh OTLP LLM span")
	}
}
