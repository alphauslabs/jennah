package gateway

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc/metadata"
)

func TestOTLPMetricsAndCaptureMetric(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-cc")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &trackingBudgetStore{dedupMemStore: &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}}

	req := &colmetricspb.ExportMetricsServiceRequest{
		ResourceMetrics: []*metricspb.ResourceMetrics{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				strAttr("service.name", "claude-code"),
				strAttr("user.email", "dev@example.com"),
			}},
			ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{
				{
					Name: "claude_code.token.usage",
					Unit: "tokens",
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{DataPoints: []*metricspb.NumberDataPoint{{
						TimeUnixNano: uint64(now.UnixNano()),
						Value:        &metricspb.NumberDataPoint_AsInt{AsInt: 5000},
						Attributes:   []*commonpb.KeyValue{strAttr("model", "claude-sonnet-4"), strAttr("type", "input")},
					}}}},
				},
				{
					Name: "claude_code.cost.usage",
					Unit: "USD",
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{DataPoints: []*metricspb.NumberDataPoint{{
						TimeUnixNano: uint64(now.UnixNano()),
						Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: 0.42},
					}}}},
				},
				{
					Name: "claude_code.lines_of_code.count",
					Unit: "lines",
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{DataPoints: []*metricspb.NumberDataPoint{{
						StartTimeUnixNano: uint64(now.Add(-time.Minute).UnixNano()),
						TimeUnixNano:      uint64(now.UnixNano()),
						Value:             &metricspb.NumberDataPoint_AsInt{AsInt: 42},
						Attributes:        []*commonpb.KeyValue{strAttr("type", "added"), strAttr("session.id", "sess-1")},
					}}}},
				},
				// Cross-tenant data point rejected.
				{
					Name: "claude_code.commit.count",
					Data: &metricspb.Metric_Sum{Sum: &metricspb.Sum{DataPoints: []*metricspb.NumberDataPoint{{
						TimeUnixNano: uint64(now.UnixNano()),
						Value:        &metricspb.NumberDataPoint_AsInt{AsInt: 1},
						Attributes:   []*commonpb.KeyValue{strAttr(HeaderOrgID, "ent-b")},
					}}}},
				},
			}}},
		}},
	}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))

	// Unconfigured dataset returns OK with zero writes.
	noCapRec := NewOTLPReceiver(OTLPConfig{Auth: auth, Store: st, Now: func() time.Time { return now }})
	resp, err := noCapRec.ExportMetrics(ctx, req)
	if err != nil {
		t.Fatalf("noCap ExportMetrics: %v", err)
	}
	if resp.GetPartialSuccess().GetRejectedDataPoints() != 1 {
		t.Fatalf("rejected = %d, want 1", resp.GetPartialSuccess().GetRejectedDataPoints())
	}
	if len(st.events) != 0 || st.budgetCalls != 0 {
		t.Fatalf("metrics mutated events=%d or budgets=%d", len(st.events), st.budgetCalls)
	}

	// Configured dataset writes rows into <dataset>.otel_metrics, scoped to ent-a.
	ds := &fakeCaptureDS{
		placements: map[string]*dsstore.Placement{
			"ent-a/metrics-ds": {Database: "pg"},
			"ent-b/other-ds":   {Database: "pg"},
		},
		tables: map[string]*dsstore.Table{
			"ent-a/metrics-ds/otel_metrics": {LogicalName: "otel_metrics", Status: dsstore.SchemaReady},
			"ent-b/other-ds/otel_metrics":   {LogicalName: "otel_metrics", Status: dsstore.SchemaReady},
		},
		cachedTables: map[string][]*dsstore.Table{
			"ent-a/metrics-ds": {}, // force cache miss -> Confirm
		},
		fromCache: true,
	}
	capRec := NewOTLPReceiver(OTLPConfig{
		Auth:     auth,
		Store:    st,
		Capturer: NewDatasetCapturer(ds, nil),
		Now:      func() time.Time { return now },
		OTLPSink: OTLPSinkConfig{CaptureDataset: "metrics-ds"},
	})
	if _, err := capRec.ExportMetrics(ctx, req); err != nil {
		t.Fatalf("cap ExportMetrics: %v", err)
	}
	if ds.listStrongCalls == 0 {
		t.Fatal("expected Confirm (ListTablesStrong) on stale cache miss")
	}
	if len(ds.committed) != 3 {
		t.Fatalf("committed metric rows = %d, want 3 (ent-b rejected)", len(ds.committed))
	}
	if ds.committed[2].Table != DefaultMetricsTableName || ds.committed[2].Row["metric_name"] != "claude_code.lines_of_code.count" ||
		ds.committed[2].Row["value_int"] != int64(42) || ds.committed[2].Row["session_id"] != "sess-1" {
		t.Fatalf("unexpected metric row: %+v", ds.committed[2])
	}
	if len(st.events) != 0 || st.budgetCalls != 0 {
		t.Fatalf("metrics mutated events=%d or budgets=%d", len(st.events), st.budgetCalls)
	}

	// Missing dataset and cross-enterprise dataset do not fail ingestion.
	crossCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+raws[0],
		HeaderCaptureDataset, "other-ds",
	))
	if _, err := capRec.ExportMetrics(crossCtx, req); err != nil {
		t.Fatalf("cross-enterprise dataset ExportMetrics failed: %v", err)
	}
	if len(ds.committed) != 3 {
		t.Fatalf("cross-enterprise dataset received a write: %d", len(ds.committed))
	}
}
