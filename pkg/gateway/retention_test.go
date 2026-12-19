package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func TestRetentionDaysFor_OTLP(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		resolver func(context.Context, string) int
		wantDays int
	}{
		{
			name:     "custom 365 days",
			resolver: func(context.Context, string) int { return 365 },
			wantDays: 365,
		},
		{
			name:     "zero falls back to default",
			resolver: func(context.Context, string) int { return 0 },
			wantDays: 90,
		},
		{
			name:     "negative falls back to default",
			resolver: func(context.Context, string) int { return -1 },
			wantDays: 90,
		},
		{
			name:     "nil falls back to default",
			resolver: nil,
			wantDays: 90,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemGatewayStore()
			rec := NewOTLPReceiver(OTLPConfig{
				Store:                 store,
				EventRetentionDays:    90,
				EventRetentionDaysFor: tc.resolver,
				Now:                   func() time.Time { return now },
			})
			req := &coltracepb.ExportTraceServiceRequest{
				ResourceSpans: []*tracepb.ResourceSpans{{
					ScopeSpans: []*tracepb.ScopeSpans{{
						Spans: []*tracepb.Span{{
							TraceId: []byte("1234567890123456"),
							SpanId:  []byte("12345678"),
							Attributes: []*commonpb.KeyValue{
								{Key: HeaderOrgID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "ent-1"}}},
								{Key: "http.response.status_code", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 200}}},
							},
						}},
					}},
				}},
			}
			if _, err := rec.Export(context.Background(), req); err != nil {
				t.Fatalf("Export: %v", err)
			}
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.events) != 1 {
				t.Fatalf("got %d events, want 1", len(store.events))
			}
			ev := store.events[0]
			want := ev.OccurredAt.Add(time.Duration(tc.wantDays) * 24 * time.Hour)
			if !ev.ExpiresAt.Equal(want) {
				t.Errorf("ExpiresAt = %v, want %v (%d days)", ev.ExpiresAt, want, tc.wantDays)
			}
		})
	}
}

func TestRetentionDaysFor_ExtAuthz(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	rawKey := "jennah_sk_retention_test"
	cases := []struct {
		name     string
		resolver func(context.Context, string) int
		wantDays int
	}{
		{
			name:     "custom 365 days",
			resolver: func(context.Context, string) int { return 365 },
			wantDays: 365,
		},
		{
			name:     "zero falls back to default",
			resolver: func(context.Context, string) int { return 0 },
			wantDays: 90,
		},
		{
			name:     "negative falls back to default",
			resolver: func(context.Context, string) int { return -1 },
			wantDays: 90,
		},
		{
			name:     "nil falls back to default",
			resolver: nil,
			wantDays: 90,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemGatewayStore()
			keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
				token.HashAPIKey(rawKey): {KeyID: "key-1", EnterpriseID: "ent-1", CreatedByUserID: "user-1"},
			}}
			srv, err := NewServer(Config{
				Policy:                PolicySet{DefaultEffect: EffectDeny},
				Keys:                  keys,
				Roles:                 keys,
				Store:                 store,
				EventRetentionDays:    90,
				EventRetentionDaysFor: tc.resolver,
				Now:                   func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			req := makeCheckReq("POST", "/v1/chat/completions",
				map[string]string{"authorization": "Bearer " + rawKey},
				`{"model":"gpt-5.5-mini","messages":[{"role":"user","content":"hi"}]}`)
			if _, err := srv.Check(context.Background(), req); err != nil {
				t.Fatalf("Check: %v", err)
			}
			srv.Close()
			store.mu.Lock()
			defer store.mu.Unlock()
			if len(store.events) != 1 {
				t.Fatalf("got %d events, want 1", len(store.events))
			}
			ev := store.events[0]
			want := ev.OccurredAt.Add(time.Duration(tc.wantDays) * 24 * time.Hour)
			if !ev.ExpiresAt.Equal(want) {
				t.Errorf("ExpiresAt = %v, want %v (%d days)", ev.ExpiresAt, want, tc.wantDays)
			}
		})
	}
}
