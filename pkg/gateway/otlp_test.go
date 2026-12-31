package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestPricingTableComputeAndOverrides(t *testing.T) {
	pt := NewPricingTable([]ModelPrice{
		{Pattern: "custom-vllm-*", InputMicrosPer1M: 50_000, OutputMicrosPer1M: 100_000},
		{Pattern: "gpt-4o-mini", InputMicrosPer1M: 200_000, OutputMicrosPer1M: 800_000},
	})

	// Exact override wins over default gpt-4o-mini* rate (150k / 600k).
	micros, st := pt.Compute("gpt-4o-mini", 1000, 500, 0)
	if st != gatewaystore.PricingPriced || micros != 600 {
		t.Fatalf("gpt-4o-mini override = (%d, %s), want (600, priced)", micros, st)
	}

	// Default Bedrock Claude Sonnet 4 rate (3M in, 15M out, 300k cached per 1M).
	micros, st = pt.Compute("us.anthropic.claude-sonnet-4-20250514-v1:0", 2000, 1000, 1000)
	// 1000 of the 2000 input tokens are cached:
	// (1000*3M + 1000*15M + 1000*300k) / 1M = 3000 + 15000 + 300 = 18300
	if st != gatewaystore.PricingPriced || micros != 18300 {
		t.Fatalf("claude-sonnet-4 = (%d, %s), want (18300, priced)", micros, st)
	}

	// Custom override glob.
	micros, st = pt.Compute("custom-vllm-70b", 1_000_000, 500_000, 0)
	if st != gatewaystore.PricingPriced || micros != 100_000 {
		t.Fatalf("custom-vllm-70b = (%d, %s), want (100000, priced)", micros, st)
	}

	// Unknown model never fabricates cost.
	micros, st = pt.Compute("unknown-local-model", 1000, 500, 0)
	if st != gatewaystore.PricingUnpriced || micros != 0 {
		t.Fatalf("unknown model = (%d, %s), want (0, unpriced)", micros, st)
	}

	// Non-LLM / zero-token call returns na.
	micros, st = pt.Compute("", 0, 0, 0)
	if st != gatewaystore.PricingNotApplicable || micros != 0 {
		t.Fatalf("empty model = (%d, %s), want (0, na)", micros, st)
	}
}

type fakeCaptureDS struct {
	dsstore.Backend
	placements      map[string]*dsstore.Placement
	tables          map[string]*dsstore.Table
	cachedTables    map[string][]*dsstore.Table
	fromCache       bool
	getTableCalls   int
	listCached      int
	listStrongCalls int
	committed       []dsstore.RowOp
}

func (f *fakeCaptureDS) Resolve(_ context.Context, entID, dsID string) (*dsstore.Placement, error) {
	p, ok := f.placements[entID+"/"+dsID]
	if !ok {
		return nil, errors.New("not found")
	}
	return p, nil
}

func (f *fakeCaptureDS) ListTablesCached(_ context.Context, entID, dsID string, _ time.Time) ([]*dsstore.Table, bool, error) {
	f.listCached++
	if f.cachedTables != nil {
		if list, ok := f.cachedTables[entID+"/"+dsID]; ok {
			return list, f.fromCache, nil
		}
	}
	var out []*dsstore.Table
	prefix := entID + "/" + dsID + "/"
	for k, tbl := range f.tables {
		if strings.HasPrefix(k, prefix) {
			out = append(out, tbl)
		}
	}
	return out, f.fromCache, nil
}

func (f *fakeCaptureDS) ListTablesStrong(_ context.Context, entID, dsID string) ([]*dsstore.Table, error) {
	f.listStrongCalls++
	var out []*dsstore.Table
	prefix := entID + "/" + dsID + "/"
	for k, tbl := range f.tables {
		if strings.HasPrefix(k, prefix) {
			out = append(out, tbl)
		}
	}
	return out, nil
}

func (f *fakeCaptureDS) GetTable(_ context.Context, entID, dsID, logical string) (*dsstore.Table, error) {
	f.getTableCalls++
	t, ok := f.tables[entID+"/"+dsID+"/"+logical]
	if !ok {
		return nil, errors.New("table not found")
	}
	return t, nil
}

func (f *fakeCaptureDS) CommitData(_ context.Context, _, _, _ string, _ dsstore.Resolver, ops []dsstore.RowOp, _ bool, _ string) (*dsstore.CommitReceipt, error) {
	f.committed = append(f.committed, ops...)
	return &dsstore.CommitReceipt{}, nil
}

type maskSecretScrubber struct{}

func (maskSecretScrubber) Scrub(s string) (string, int) {
	if strings.Contains(s, "SECRET-123") {
		return strings.ReplaceAll(s, "SECRET-123", "[REDACTED]"), 1
	}
	return s, 0
}

type fakeS3Putter struct {
	mu      sync.Mutex
	buckets []string
	keys    []string
	bodies  [][]byte
}

func (f *fakeS3Putter) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	b, _ := io.ReadAll(in.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.buckets = append(f.buckets, *in.Bucket)
	f.keys = append(f.keys, *in.Key)
	f.bodies = append(f.bodies, b)
	return &s3.PutObjectOutput{}, nil
}

type dedupMemStore struct {
	*memGatewayStore
	seen map[string]bool
}

func (d *dedupMemStore) RecordEvent(ctx context.Context, ev gatewaystore.Event, inc bool) (bool, error) {
	d.mu.Lock()
	key := ev.EnterpriseID + "|" + ev.TraceID + "|" + ev.SpanID
	if ev.TraceID != "" && ev.SpanID != "" && d.seen[key] {
		d.mu.Unlock()
		return false, nil
	}
	d.seen[key] = true
	d.mu.Unlock()
	return d.memGatewayStore.RecordEvent(ctx, ev, inc)
}

func TestOTLPReceiverExportDedupCaptureAndS3(t *testing.T) {
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	ds := &fakeCaptureDS{
		placements: map[string]*dsstore.Placement{
			"ent-a/llm-traces": {Database: "pg-main"},
			"ent-b/shared-ds":  {Database: "pg-main"},
		},
		tables: map[string]*dsstore.Table{
			"ent-a/llm-traces/gateway_traces": {
				LogicalName:  "gateway_traces",
				PhysicalName: "ds_gateway_traces",
				Status:       dsstore.SchemaReady,
			},
			"ent-b/shared-ds/gateway_traces": {
				LogicalName:  "gateway_traces",
				PhysicalName: "ds_shared_traces",
				Status:       dsstore.SchemaReady,
			},
		},
	}
	capturer := NewDatasetCapturer(ds, maskSecretScrubber{})
	if !capturer.RedactionActive() {
		t.Fatal("expected RedactionActive() == true for custom scrubber")
	}

	s3Mock := &fakeS3Putter{}
	fixedNow := time.Date(2026, 12, 15, 16, 5, 0, 0, time.UTC)
	sink := NewS3AuditSinkWithClient(AuditS3Config{
		Bucket:        "audit-bucket",
		Prefix:        "jennah-gw",
		FlushInterval: time.Hour,
		MaxBatchSize:  10,
	}, s3Mock, func() time.Time { return fixedNow })

	var invalidated []string
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:     NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-secret-42"}),
		Store:    st,
		Capturer: capturer,
		S3Sink:   sink,
		OnUsageUpdated: func(entID string) {
			invalidated = append(invalidated, entID)
		},
		Now: func() time.Time { return fixedNow },
	})

	// 1. Missing shared secret is rejected with Unauthenticated.
	if _, err := rec.Export(context.Background(), &coltracepb.ExportTraceServiceRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing secret err = %v, want Unauthenticated", err)
	}

	authCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, "gw-secret-42"))
	startNS := uint64(fixedNow.UnixNano())
	endNS := uint64(fixedNow.Add(350 * time.Millisecond).UnixNano())

	req := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						strAttr("service.name", "agentgateway"),
					},
				},
				ScopeSpans: []*tracepb.ScopeSpans{
					{
						Spans: []*tracepb.Span{
							// Governed LLM span with body capture enabled.
							{
								TraceId:           []byte{1, 2, 3, 4},
								SpanId:            []byte{5, 6},
								StartTimeUnixNano: startNS,
								EndTimeUnixNano:   endNS,
								Attributes: []*commonpb.KeyValue{
									strAttr(HeaderOrgID, "ent-a"),
									strAttr(HeaderActorID, "u-alice"),
									strAttr(HeaderKeyID, "key-1"),
									strAttr(HeaderPolicyID, "pol-capture"),
									strAttr(HeaderCaptureDataset, "llm-traces"),
									boolAttr("x-jennah-capture-bodies", true),
									strAttr("http.request.method", "POST"),
									strAttr("url.path", "/v1/chat/completions"),
									intAttr("http.response.status_code", 200),
									strAttr("gen_ai.request.model", "gpt-4o-mini"),
									intAttr("gen_ai.usage.input_tokens", 1000),
									intAttr("gen_ai.usage.output_tokens", 500),
									strAttr("gen_ai.prompt", "My token is SECRET-123"),
									strAttr("gen_ai.completion", "Acknowledged"),
								},
							},
							// Cross-enterprise capture attempt: ent-a naming ent-b's dataset.
							{
								TraceId:           []byte{9, 9, 9, 9},
								SpanId:            []byte{8, 8},
								StartTimeUnixNano: startNS,
								EndTimeUnixNano:   endNS,
								Attributes: []*commonpb.KeyValue{
									strAttr(HeaderOrgID, "ent-a"),
									strAttr(HeaderCaptureDataset, "shared-ds"),
									strAttr("gen_ai.request.model", "gpt-4o-mini"),
									intAttr("gen_ai.usage.input_tokens", 100),
								},
							},
							// Unrelated span without org_id: ignored.
							{
								TraceId: []byte{7, 7},
								SpanId:  []byte{7},
							},
						},
					},
				},
			},
		},
	}

	// Export twice to verify deduplication.
	if _, err := rec.Export(authCtx, req); err != nil {
		t.Fatalf("first Export: %v", err)
	}
	if _, err := rec.Export(authCtx, req); err != nil {
		t.Fatalf("retry Export: %v", err)
	}

	st.mu.Lock()
	gotEvents := append([]gatewaystore.Event(nil), st.events...)
	st.mu.Unlock()
	if len(gotEvents) != 2 {
		t.Fatalf("stored events = %d, want 2 (deduped)", len(gotEvents))
	}
	// gpt-4o-mini default: (1000*150k + 500*600k)/1M = 450 micros.
	if gotEvents[0].USDMicros != 450 || gotEvents[0].PricingStatus != gatewaystore.PricingPriced || gotEvents[0].LatencyMS != 350 {
		t.Fatalf("unexpected first event: %+v", gotEvents[0])
	}
	if len(invalidated) != 1 || invalidated[0] != "ent-a" {
		t.Fatalf("invalidated = %v, want [ent-a]", invalidated)
	}

	// Only ent-a's own dataset received a captured row, with SECRET-123 scrubbed.
	if len(ds.committed) != 1 {
		t.Fatalf("captured rows = %d, want 1", len(ds.committed))
	}
	row := ds.committed[0].Row
	if row["prompt_text"] != "My token is [REDACTED]" || row["redaction_count"] != int64(1) {
		t.Fatalf("unexpected captured row: %+v", row)
	}

	// Close S3 sink and verify gzipped JSONL object key and contents.
	sink.Close()
	s3Mock.mu.Lock()
	defer s3Mock.mu.Unlock()
	if len(s3Mock.keys) != 1 {
		t.Fatalf("S3 uploads = %d, want 1", len(s3Mock.keys))
	}
	if !strings.HasPrefix(s3Mock.keys[0], "jennah-gw/dt=2026-12-15/hr=16/ent=ent-a/") || !strings.HasSuffix(s3Mock.keys[0], ".jsonl.gz") {
		t.Fatalf("unexpected S3 key: %q", s3Mock.keys[0])
	}
	gzr, err := gzip.NewReader(bytes.NewReader(s3Mock.bodies[0]))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	raw, _ := io.ReadAll(gzr)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("JSONL lines = %d, want 2", len(lines))
	}
	var decoded gatewaystore.Event
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil || decoded.EnterpriseID != "ent-a" {
		t.Fatalf("decoded JSONL line = (%+v, %v)", decoded, err)
	}
}

func strAttr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

func TestOTLPReceiverCacheWriteTokens(t *testing.T) {
	rec := NewOTLPReceiver(OTLPConfig{
		Store: newMemGatewayStore(),
		Prices: NewPriceSource(PriceSourceConfig{
			Table: NewPricingTable([]ModelPrice{{
				Pattern: "claude-test", InputMicrosPer1M: 3_000_000, OutputMicrosPer1M: 15_000_000,
				CachedInputMicrosPer1M: 300_000, CacheWriteInputMicrosPer1M: 3_750_000,
			}}),
		}),
	})
	for _, tc := range []struct {
		name     string
		attrs    []*commonpb.KeyValue
		wantCW   int64
		wantCost int64
	}{
		{
			name: "agentgateway normalized cache_creation",
			attrs: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr("gen_ai.request.model", "claude-test"),
				intAttr("gen_ai.usage.input_tokens", 1000),
				intAttr("gen_ai.usage.cache_read.input_tokens", 200),
				intAttr("gen_ai.usage.cache_creation.input_tokens", 500),
			},
			wantCW:   500,
			wantCost: (300*3_000_000 + 200*300_000 + 500*3_750_000) / 1_000_000,
		},
		{
			name: "fallback cache_write attribute",
			attrs: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr("gen_ai.request.model", "claude-test"),
				intAttr("gen_ai.usage.input_tokens", 1000),
				intAttr("gen_ai.usage.cache_write.input_tokens", 400),
			},
			wantCW:   400,
			wantCost: (600*3_000_000 + 400*3_750_000) / 1_000_000,
		},
		{
			name: "absent cache_write defaults to zero",
			attrs: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr("gen_ai.request.model", "claude-test"),
				intAttr("gen_ai.usage.input_tokens", 1000),
			},
			wantCW:   0,
			wantCost: 3000,
		},
		{
			name: "separately reported cache_creation exceeds input",
			attrs: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr("gen_ai.request.model", "claude-test"),
				intAttr("gen_ai.usage.input_tokens", 200),
				intAttr("gen_ai.usage.cache_read.input_tokens", 100),
				intAttr("gen_ai.usage.cache_creation.input_tokens", 500),
			},
			wantCW:   500,
			wantCost: (200*3_000_000 + 100*300_000 + 500*3_750_000) / 1_000_000,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := &tracepb.Span{Attributes: tc.attrs}
			ev, _, _, _, ok := rec.parseSpan(context.Background(), nil, sp)
			if !ok {
				t.Fatal("parseSpan returned ok=false")
			}
			if err := rec.price(context.Background(), &ev, requestedModels(nil, sp)); err != nil {
				t.Fatalf("price: %v", err)
			}
			if ev.CacheWriteTokens != tc.wantCW || ev.USDMicros != tc.wantCost || ev.PricingStatus != gatewaystore.PricingPriced {
				t.Fatalf("got (cw=%d, usd=%d, status=%s), want (cw=%d, usd=%d, priced)",
					ev.CacheWriteTokens, ev.USDMicros, ev.PricingStatus, tc.wantCW, tc.wantCost)
			}
		})
	}
}

func intAttr(k string, v int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v}}}
}

func boolAttr(k string, v bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v}}}
}

func TestOTLPReceiverRecordsGatewayVersion(t *testing.T) {
	st := newMemGatewayStore()
	rawTok, hash, last4, err := token.GenerateGatewayToken()
	if err != nil {
		t.Fatalf("GenerateGatewayToken: %v", err)
	}
	st.tokens = []gatewaystore.GatewayToken{
		{
			EnterpriseID: "ent-a",
			TokenID:      "tok-1",
			Name:         "aws-prod",
			TokenHash:    hash,
			Last4:        last4,
		},
	}

	writes := make(chan string, 8)
	st.onSetVersion = func(entID, tokenID, version string, err error) {
		status := "ok"
		if err != nil {
			status = "err"
		}
		writes <- entID + "|" + tokenID + "|" + version + "|" + status
	}

	var mu sync.Mutex
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	auth := NewGatewayAuthenticator(GatewayAuthConfig{
		SharedSecret: "shared-secret",
		RequireAuth:  true,
		Tokens:       st,
		Now:          clock,
	})
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:  auth,
		Store: st,
		Now:   clock,
	})

	exportBatch := func(secret, version string) {
		t.Helper()
		var attrs []*commonpb.KeyValue
		if version != "" {
			attrs = append(attrs, strAttr("service.version", version))
		}
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, secret))
		if _, err := rec.Export(ctx, &coltracepb.ExportTraceServiceRequest{
			ResourceSpans: []*tracepb.ResourceSpans{{
				Resource: &resourcepb.Resource{Attributes: attrs},
			}},
		}); err != nil {
			t.Fatalf("Export(%q): %v", version, err)
		}
	}

	waitWrite := func(want string) {
		t.Helper()
		select {
		case got := <-writes:
			if got != want {
				t.Fatalf("write = %q, want %q", got, want)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for write %q", want)
		}
	}
	expectNoWrite := func(label string) {
		t.Helper()
		select {
		case got := <-writes:
			t.Fatalf("%s: unexpected write %q", label, got)
		case <-time.After(50 * time.Millisecond):
		}
	}

	// Shared-secret calls and missing service.version do not write.
	exportBatch("shared-secret", "1.8.1")
	exportBatch(rawTok, "")
	expectNoWrite("shared secret or missing version")

	// First token batch writes 1.8.1.
	exportBatch(rawTok, "1.8.1")
	waitWrite("ent-a|tok-1|1.8.1|ok")

	// Repeated batch with same version does not write again, even after cooldown.
	advance(2 * gatewayVersionWriteCooldown)
	exportBatch(rawTok, "1.8.1")
	expectNoWrite("same version repeat")

	// Advance past the 1.8.1 cooldown so 1.9.0 writes immediately.
	advance(gatewayVersionWriteCooldown / 2)
	exportBatch(rawTok, "1.9.0")
	waitWrite("ent-a|tok-1|1.9.0|ok")

	// Changing back to 1.8.1 within cooldown is suppressed.
	advance(5 * time.Second)
	exportBatch(rawTok, "1.8.1")
	expectNoWrite("within cooldown")

	// After cooldown expires, failing write removes cache entry so next batch retries.
	st.mu.Lock()
	st.setVersionErr = errors.New("spanner unavailable")
	st.mu.Unlock()
	advance(gatewayVersionWriteCooldown)
	exportBatch(rawTok, "1.8.2")
	waitWrite("ent-a|tok-1|1.8.2|err")
	// SetTokenVersion emits on writes before returning the error to recordVersion,
	// so wait for the failed-write goroutine to evict the cached entry.
	evictKey := GatewayAuthResult{EnterpriseID: "ent-a", TokenID: "tok-1", Kind: gatewaystore.TokenKindGateway}
	evictDeadline := time.Now().Add(time.Second)
	for {
		rec.versionMu.Lock()
		_, stillCached := rec.seenVersions.Peek(evictKey)
		rec.versionMu.Unlock()
		if !stillCached {
			break
		}
		if time.Now().After(evictDeadline) {
			t.Fatalf("timed out waiting for failed write to evict seenVersions entry for %+v", evictKey)
		}
		time.Sleep(time.Millisecond)
	}

	st.mu.Lock()
	st.setVersionErr = nil
	st.mu.Unlock()
	exportBatch(rawTok, "1.8.2")
	waitWrite("ent-a|tok-1|1.8.2|ok")

	st.mu.Lock()
	gotVer := st.tokens[0].LastSeenVersion
	st.mu.Unlock()
	if gotVer != "1.8.2" {
		t.Fatalf("stored LastSeenVersion = %q, want 1.8.2", gotVer)
	}
}

type fakeOTLPPlans struct {
	ent        authstore.EnterpriseEntitlement
	graceStart time.Time
	entErr     error
}

func (f fakeOTLPPlans) EntitlementFor(_ context.Context, _ string) (authstore.EnterpriseEntitlement, error) {
	return f.ent, f.entErr
}

func (f fakeOTLPPlans) GatewayGraceStart(_ context.Context, _ string) (time.Time, error) {
	return f.graceStart, nil
}

type fakeOTLPEventMeter struct {
	paused map[string]bool
}

func (m fakeOTLPEventMeter) RecordCheck(context.Context, string, entitlements.Tier, time.Time) bool {
	return false
}

func (m fakeOTLPEventMeter) MonthlyUsage(context.Context, string) (int64, bool) {
	return 0, false
}

func (m fakeOTLPEventMeter) AuditPaused(_ context.Context, entID string) bool {
	return m.paused[entID]
}

type trackingBudgetStore struct {
	*dedupMemStore
	budgetCalls int
	lastInc     []bool
}

func (s *trackingBudgetStore) RecordEvent(ctx context.Context, ev gatewaystore.Event, inc bool) (bool, error) {
	inserted, err := s.dedupMemStore.RecordEvent(ctx, ev, inc)
	if err == nil && inserted {
		s.mu.Lock()
		s.lastInc = append(s.lastInc, inc)
		s.mu.Unlock()
	}
	return inserted, err
}

func (s *trackingBudgetStore) RecordBudgetUsage(ctx context.Context, ev gatewaystore.Event) error {
	s.mu.Lock()
	s.budgetCalls++
	s.mu.Unlock()
	return nil
}

func TestOTLPPassiveTraceAttributionIsolationAndHealthCheck(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-anthropic")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "op", RequireAuth: true, Tokens: tokens})
	st := &trackingBudgetStore{dedupMemStore: &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}}
	gap := NewTelemetryGapTracker(TelemetryGapConfig{Window: 5 * time.Minute, MinCalls: 1})
	var updated []string

	rec := NewOTLPReceiver(OTLPConfig{
		Auth:           auth,
		Store:          st,
		OnUsageUpdated: func(ent string) { updated = append(updated, ent) },
		TelemetryGap:   gap,
		Now:            func() time.Time { return now },
		OTLPSink: OTLPSinkConfig{
			DefaultEnterpriseID: "ent-local",
		},
	})

	// Token bearer auth without x-jennah-org-id attributes to ent-a as passive.
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))
	req := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "claude-platform")}},
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
				{Name: "anthropic.test", TraceId: []byte{1}, SpanId: []byte{1}},
				{
					Name:    "anthropic.model_request",
					TraceId: []byte{2, 2},
					SpanId:  []byte{2},
					Attributes: []*commonpb.KeyValue{
						strAttr("gen_ai.request.model", "claude-sonnet-4"),
						intAttr("gen_ai.usage.input_tokens", 1000),
						intAttr("gen_ai.usage.output_tokens", 500),
						intAttr("gen_ai.usage.cache_read.input_tokens", 200),
						intAttr("gen_ai.usage.cache_creation.input_tokens", 100),
					},
				},
				{
					Name:    "chat",
					TraceId: []byte{3, 3},
					SpanId:  []byte{3},
					Attributes: []*commonpb.KeyValue{
						strAttr(HeaderOrgID, "ent-b"),
					},
				},
			}}},
		}},
	}

	resp, err := rec.ExportTraces(ctx, req)
	if err != nil {
		t.Fatalf("ExportTraces: %v", err)
	}
	if resp.GetPartialSuccess().GetRejectedSpans() != 1 {
		t.Fatalf("rejected = %d, want 1 (mismatched ent-b)", resp.GetPartialSuccess().GetRejectedSpans())
	}
	if len(st.events) != 1 {
		t.Fatalf("events = %d, want 1 (anthropic.test ignored, ent-b rejected)", len(st.events))
	}
	ev := st.events[0]
	if ev.EnterpriseID != "ent-a" || ev.GatewayTokenID != "tok-anthropic" || ev.AuthType != AuthTypeOTLPAnthropic {
		t.Fatalf("unexpected event provenance: %+v", ev)
	}
	if ev.CachedTokens != 200 || ev.CacheWriteTokens != 100 {
		t.Fatalf("unexpected cache tokens: %+v", ev)
	}
	if len(st.lastInc) != 1 || st.lastInc[0] {
		t.Fatalf("passive span incremented budgets: %v", st.lastInc)
	}
	if len(updated) != 0 {
		t.Fatalf("passive span triggered OnUsageUpdated: %v", updated)
	}
	// TelemetryGapTracker must not count passive spans for tok-anthropic.
	gap.RecordAllowedLLMCall("ent-a", "tok-anthropic")
	if snap := gap.Snapshot("ent-a", "tok-anthropic"); snap.IngestedLLMSpans != 0 || !snap.InGap {
		t.Fatalf("expected passive OTLP span NOT to silence TelemetryGapTracker, got %+v", snap)
	}

	// Shared secret without org falls back to DefaultEnterpriseID.
	opCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, "op"))
	if _, err := rec.ExportTraces(opCtx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
				Name:    "gen_ai.chat",
				TraceId: []byte{4, 4},
				SpanId:  []byte{4},
			}}}},
		}},
	}); err != nil {
		t.Fatalf("shared secret ExportTraces: %v", err)
	}
	if len(st.events) != 2 || st.events[1].EnterpriseID != "ent-local" || st.events[1].GatewayTokenID != "" || st.events[1].AuthType != AuthTypeOTLP {
		t.Fatalf("unexpected default enterprise event: %+v", st.events[1])
	}
}

func TestOTLPPassiveCapturePrecedencePlanAndAuditPause(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-1")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &trackingBudgetStore{dedupMemStore: &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}}
	ds := &fakeCaptureDS{
		placements: map[string]*dsstore.Placement{"ent-a/hdr-ds": {Database: "pg"}, "ent-a/attr-ds": {Database: "pg"}},
		tables: map[string]*dsstore.Table{
			"ent-a/hdr-ds/gateway_traces":  {LogicalName: "gateway_traces", Status: dsstore.SchemaReady},
			"ent-a/attr-ds/gateway_traces": {LogicalName: "gateway_traces", Status: dsstore.SchemaReady},
		},
	}

	// Capture precedence: attribute > header > operator default.
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:     auth,
		Store:    st,
		Capturer: NewDatasetCapturer(ds, maskSecretScrubber{}),
		Now:      func() time.Time { return now },
		OTLPSink: OTLPSinkConfig{CaptureDataset: "def-ds", CaptureBodies: false},
	})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+raws[0],
		HeaderCaptureDataset, "hdr-ds",
		HeaderCaptureBodies, "true",
	))
	if _, err := rec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
				{
					Name: "anthropic.messages.create", TraceId: []byte{1}, SpanId: []byte{1},
					Attributes: []*commonpb.KeyValue{strAttr("gen_ai.prompt", "my SECRET-123")},
				},
				{
					Name: "anthropic.messages.create", TraceId: []byte{2}, SpanId: []byte{2},
					Attributes: []*commonpb.KeyValue{
						strAttr("jennah.capture_dataset", "attr-ds"),
						boolAttr("jennah.capture_bodies", false),
						strAttr("gen_ai.prompt", "should omit"),
					},
				},
			}}},
		}},
	}); err != nil {
		t.Fatalf("ExportTraces capture: %v", err)
	}
	if len(ds.committed) != 2 {
		t.Fatalf("captured = %d, want 2", len(ds.committed))
	}
	if ds.committed[0].Row["prompt_text"] != "my [REDACTED]" {
		t.Fatalf("header capture prompt = %v, want scrubbed", ds.committed[0].Row["prompt_text"])
	}
	if ds.committed[1].Row["prompt_text"] != "" {
		t.Fatalf("attr override captureBodies=false prompt = %v, want empty", ds.committed[1].Row["prompt_text"])
	}

	// Metered audit pause skips RecordEvent and leaves budgets untouched by default.
	pausedRec := NewOTLPReceiver(OTLPConfig{
		Auth:       auth,
		Store:      st,
		EventMeter: fakeOTLPEventMeter{paused: map[string]bool{"ent-a": true}},
		Now:        func() time.Time { return now },
	})
	beforeEvents := len(st.events)
	if _, err := pausedRec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{Name: "anthropic.model_request", TraceId: []byte{9}, SpanId: []byte{9}}}}},
		}},
	}); err != nil {
		t.Fatalf("paused ExportTraces: %v", err)
	}
	if len(st.events) != beforeEvents || st.budgetCalls != 0 {
		t.Fatalf("paused passive wrote events %d->%d budgetCalls=%d, want unchanged", beforeEvents, len(st.events), st.budgetCalls)
	}

	// EnforcePlan refuses after 14-day grace.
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
	if _, err := expiredRec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expired plan err = %v, want PermissionDenied", err)
	}
}

func TestOTLPReceiverSkipsAgentgatewayChildAndNonGenAISpans(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-aws")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:  auth,
		Store: st,
		Now:   func() time.Time { return now },
	})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))

	// 1. agentgateway batch: 1 governed span + 2 internal child spans without org header.
	_, err := rec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "agentgateway")}},
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
				{
					Name:    "POST /v1/messages",
					TraceId: []byte{1, 1},
					SpanId:  []byte{1},
					Attributes: []*commonpb.KeyValue{
						strAttr(HeaderOrgID, "ent-a"),
						strAttr(HeaderAuthType, "api_key"),
						strAttr("gen_ai.request.model", "claude-opus-5-5"),
						intAttr("gen_ai.usage.input_tokens", 100),
						intAttr("gen_ai.usage.output_tokens", 20),
					},
				},
				{
					Name:    "ext_authz",
					TraceId: []byte{1, 1},
					SpanId:  []byte{2},
					Attributes: []*commonpb.KeyValue{
						strAttr("http.request.method", "POST"),
					},
				},
				{
					Name:    "gen_ai.internal",
					TraceId: []byte{1, 1},
					SpanId:  []byte{3},
					Attributes: []*commonpb.KeyValue{
						strAttr("gen_ai.request.model", "claude-opus-5-5"),
					},
				},
			}}},
		}},
	})
	if err != nil {
		t.Fatalf("agentgateway ExportTraces: %v", err)
	}
	if len(st.events) != 1 || st.events[0].AuthType == AuthTypeOTLP || st.events[0].Model != "claude-opus-5-5" {
		t.Fatalf("agentgateway events = %+v, want exactly 1 governed span", st.events)
	}

	// 2. Non-agentgateway app batch: plain HTTP span skipped, GenAI span kept.
	_, err = rec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "my-app")}},
			ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
				{
					Name:    "HTTP GET",
					TraceId: []byte{2, 2},
					SpanId:  []byte{1},
					Attributes: []*commonpb.KeyValue{
						strAttr("http.request.method", "GET"),
					},
				},
				{
					Name:    "gen_ai.chat",
					TraceId: []byte{2, 2},
					SpanId:  []byte{2},
					Attributes: []*commonpb.KeyValue{
						strAttr("gen_ai.request.model", "gpt-4o-mini"),
					},
				},
			}}},
		}},
	})
	if err != nil {
		t.Fatalf("my-app ExportTraces: %v", err)
	}
	if len(st.events) != 2 || st.events[1].Model != "gpt-4o-mini" || st.events[1].AuthType != AuthTypeOTLP {
		t.Fatalf("my-app events = %+v, want 2 total ending with gpt-4o-mini otlp", st.events)
	}
}

func TestOTLPReceiverSkipsVersionForOTLPToken(t *testing.T) {
	st := newMemGatewayStore()
	rawTok, hash, last4, err := token.GenerateGatewayToken()
	if err != nil {
		t.Fatalf("GenerateGatewayToken: %v", err)
	}
	st.tokens = []gatewaystore.GatewayToken{
		{
			EnterpriseID: "ent-a",
			TokenID:      "tok-otlp",
			Name:         "anthropic-otlp",
			TokenHash:    hash,
			Last4:        last4,
			Kind:         gatewaystore.TokenKindOTLP,
		},
	}

	writes := make(chan string, 4)
	st.onSetVersion = func(entID, tokenID, version string, err error) {
		writes <- entID + "|" + tokenID + "|" + version
	}
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: st})
	rec := NewOTLPReceiver(OTLPConfig{Auth: auth, Store: st})

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+rawTok))
	if _, err := rec.Export(ctx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.version", "2.1.0")}},
		}},
	}); err != nil {
		t.Fatalf("Export with OTLP token: %v", err)
	}

	select {
	case got := <-writes:
		t.Fatalf("unexpected SetTokenVersion write for OTLP-only token: %q", got)
	case <-time.After(50 * time.Millisecond):
	}
	st.mu.Lock()
	ver := st.tokens[0].LastSeenVersion
	st.mu.Unlock()
	if ver != "" {
		t.Fatalf("stored LastSeenVersion = %q, want empty for OTLP token", ver)
	}
}

type cachedFakeOTLPPlans struct {
	ent            authstore.EnterpriseEntitlement
	graceStart     time.Time
	strongCalls    int
	cachedCalls    int
	graceCallCount int
}

func (f *cachedFakeOTLPPlans) EntitlementFor(_ context.Context, _ string) (authstore.EnterpriseEntitlement, error) {
	f.strongCalls++
	return f.ent, nil
}

func (f *cachedFakeOTLPPlans) EntitlementForCached(_ context.Context, _ string) (authstore.EnterpriseEntitlement, error) {
	f.cachedCalls++
	return f.ent, nil
}

func (f *cachedFakeOTLPPlans) GatewayGraceStart(_ context.Context, _ string) (time.Time, error) {
	f.graceCallCount++
	return f.graceStart, nil
}

func TestOTLPReceiverPrefersCachedEntitlementLookup(t *testing.T) {
	plans := &cachedFakeOTLPPlans{
		ent: authstore.EnterpriseEntitlement{Tier: entitlements.TierEnterprise},
	}
	tokens, raws := newFakeTokens(t, "ent-a/tok-gw")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:        auth,
		EnforcePlan: true,
		Plans:       plans,
		Store:       newMemGatewayStore(),
	})

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))
	if _, err := rec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{}); err != nil {
		t.Fatalf("ExportTraces: %v", err)
	}
	if _, err := rec.ExportLogs(ctx, &collogspb.ExportLogsServiceRequest{}); err != nil {
		t.Fatalf("ExportLogs: %v", err)
	}
	if _, err := rec.ExportMetrics(ctx, &colmetricspb.ExportMetricsServiceRequest{}); err != nil {
		t.Fatalf("ExportMetrics: %v", err)
	}
	if plans.cachedCalls != 3 {
		t.Fatalf("EntitlementForCached calls = %d, want 3", plans.cachedCalls)
	}
	if plans.strongCalls != 0 {
		t.Fatalf("EntitlementFor strong calls = %d, want 0", plans.strongCalls)
	}
}

type batchSpyGatewayStore struct {
	*dedupMemStore
	recordEventCalls      int
	recordBatchCalls      int
	lastBatchLen          int
	recordBudgetCalls     int
	recordBudgetBatchCall int
	lastBudgetBatchLen    int
}

func (s *batchSpyGatewayStore) RecordEvent(ctx context.Context, ev gatewaystore.Event, inc bool) (bool, error) {
	s.mu.Lock()
	s.recordEventCalls++
	s.mu.Unlock()
	return s.dedupMemStore.RecordEvent(ctx, ev, inc)
}

func (s *batchSpyGatewayStore) RecordEventsBatch(ctx context.Context, events []gatewaystore.BatchEvent) ([]bool, error) {
	s.mu.Lock()
	s.recordBatchCalls++
	s.lastBatchLen = len(events)
	s.mu.Unlock()
	out := make([]bool, len(events))
	for i, it := range events {
		ins, err := s.dedupMemStore.RecordEvent(ctx, it.Event, it.IncrementBudgets)
		if err != nil {
			return nil, err
		}
		out[i] = ins
	}
	return out, nil
}

func (s *batchSpyGatewayStore) RecordBudgetUsage(_ context.Context, _ gatewaystore.Event) error {
	s.mu.Lock()
	s.recordBudgetCalls++
	s.mu.Unlock()
	return nil
}

func (s *batchSpyGatewayStore) RecordBudgetUsageBatch(_ context.Context, events []gatewaystore.Event) error {
	s.mu.Lock()
	s.recordBudgetBatchCall++
	s.lastBudgetBatchLen = len(events)
	s.mu.Unlock()
	return nil
}

func TestOTLPReceiverBatchesTraceAndLogPersistence(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	st := &batchSpyGatewayStore{
		dedupMemStore: &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}},
	}
	s3Mock := &fakeS3Putter{}
	sink := NewS3AuditSinkWithClient(AuditS3Config{
		Bucket:        "audit-bucket",
		Prefix:        "jennah-gw",
		FlushInterval: time.Hour,
		MaxBatchSize:  100,
	}, s3Mock, func() time.Time { return now })

	rec := NewOTLPReceiver(OTLPConfig{
		Auth:   NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-secret"}),
		Store:  st,
		S3Sink: sink,
		OTLPSink: OTLPSinkConfig{
			CountTowardBudgets: true,
		},
		Now: func() time.Time { return now },
	})
	authCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, "gw-secret"))
	startNS := uint64(now.UnixNano())
	endNS := uint64(now.Add(100 * time.Millisecond).UnixNano())

	makeSpan := func(traceByte, spanByte byte) *tracepb.Span {
		return &tracepb.Span{
			TraceId:           []byte{traceByte, 0, 0, 1},
			SpanId:            []byte{spanByte, 1},
			StartTimeUnixNano: startNS,
			EndTimeUnixNano:   endNS,
			Attributes: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr(HeaderKeyID, "key-1"),
				strAttr("gen_ai.request.model", "gpt-4o-mini"),
				intAttr("gen_ai.usage.input_tokens", 10),
				intAttr("gen_ai.usage.output_tokens", 5),
			},
		}
	}

	// 3 spans where the 3rd duplicates the 1st.
	if _, err := rec.ExportTraces(authCtx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "agentgateway")}},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{makeSpan(1, 1), makeSpan(2, 2), makeSpan(1, 1)},
			}},
		}},
	}); err != nil {
		t.Fatalf("ExportTraces: %v", err)
	}
	if st.recordBatchCalls != 1 || st.lastBatchLen != 3 || st.recordEventCalls != 0 {
		t.Fatalf("trace batch calls=%d len=%d singleCalls=%d, want 1/3/0",
			st.recordBatchCalls, st.lastBatchLen, st.recordEventCalls)
	}
	if len(st.events) != 2 {
		t.Fatalf("persisted trace events = %d, want 2 (duplicate dropped)", len(st.events))
	}

	// Close S3 sink to flush and ensure only the 2 non-duplicate spans were enqueued.
	sink.Close()
	if len(s3Mock.bodies) != 1 {
		t.Fatalf("s3 puts = %d, want 1", len(s3Mock.bodies))
	}
	gz, err := gzip.NewReader(bytes.NewReader(s3Mock.bodies[0]))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	bodyBytes, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		t.Fatalf("read gunzipped s3 body: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(bodyBytes)), "\n"); len(lines) != 2 {
		t.Fatalf("s3 body lines = %d, want 2 (%q)", len(lines), string(bodyBytes))
	}

	// AuditPaused routes traces to RecordBudgetUsageBatch in one call.
	pausedRec := NewOTLPReceiver(OTLPConfig{
		Auth:       NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-secret"}),
		Store:      st,
		EventMeter: fakeOTLPEventMeter{paused: map[string]bool{"ent-a": true}},
		Now:        func() time.Time { return now },
	})
	if _, err := pausedRec.ExportTraces(authCtx, &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "agentgateway")}},
			ScopeSpans: []*tracepb.ScopeSpans{{
				Spans: []*tracepb.Span{makeSpan(3, 3), makeSpan(4, 4)},
			}},
		}},
	}); err != nil {
		t.Fatalf("paused ExportTraces: %v", err)
	}
	if st.recordBudgetBatchCall != 1 || st.lastBudgetBatchLen != 2 || st.recordBudgetCalls != 0 {
		t.Fatalf("paused budget batch calls=%d len=%d singleCalls=%d, want 1/2/0",
			st.recordBudgetBatchCall, st.lastBudgetBatchLen, st.recordBudgetCalls)
	}

	// ExportLogs batches multiple audit log records into 1 RecordEventsBatch call.
	logRec := NewOTLPReceiver(OTLPConfig{
		Auth:  NewGatewayAuthenticator(GatewayAuthConfig{SharedSecret: "gw-secret"}),
		Store: st,
		OTLPSink: OTLPSinkConfig{
			CountTowardBudgets: true,
		},
		Now: func() time.Time { return now },
	})
	st.recordBatchCalls = 0
	st.lastBatchLen = 0
	st.recordEventCalls = 0
	makeLog := func(id string) *logspb.LogRecord {
		return &logspb.LogRecord{
			TimeUnixNano: startNS,
			Attributes: []*commonpb.KeyValue{
				strAttr("event.name", "api_request"),
				strAttr("jennah.org_id", "ent-a"),
				strAttr("model", "claude-sonnet-4-6"),
				strAttr("request_id", id),
				intAttr("input_tokens", 10),
				intAttr("output_tokens", 5),
			},
		}
	}
	if _, err := logRec.ExportLogs(authCtx, &collogspb.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{strAttr("service.name", "claude-code")}},
			ScopeLogs: []*logspb.ScopeLogs{{
				LogRecords: []*logspb.LogRecord{makeLog("req-1"), makeLog("req-2")},
			}},
		}},
	}); err != nil {
		t.Fatalf("ExportLogs: %v", err)
	}
	if st.recordBatchCalls != 1 || st.lastBatchLen != 2 || st.recordEventCalls != 0 {
		t.Fatalf("log batch calls=%d len=%d singleCalls=%d, want 1/2/0",
			st.recordBatchCalls, st.lastBatchLen, st.recordEventCalls)
	}
}

func TestOTLPPassiveActorFallbackPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-otlp")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:  auth,
		Store: st,
		Now:   func() time.Time { return now },
	})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+raws[0]))

	cases := []struct {
		name      string
		resAttrs  []*commonpb.KeyValue
		spanAttrs []*commonpb.KeyValue
		wantActor string
	}{
		{
			name: "user.id beats fallbacks",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
				strAttr("anthropic.organization.id", "org-1"),
				strAttr("anthropic.workspace.id", "wrkspc_1"),
			},
			spanAttrs: []*commonpb.KeyValue{
				strAttr("user.id", "usr-123"),
				strAttr("gen_ai.agent.name", "agent-name"),
			},
			wantActor: "usr-123",
		},
		{
			name: "user.email beats fallbacks",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-code"),
				strAttr("anthropic.workspace.id", "wrkspc_1"),
			},
			spanAttrs: []*commonpb.KeyValue{
				strAttr("user.email", "dev@example.com"),
				strAttr("gen_ai.agent.name", "agent-name"),
			},
			wantActor: "dev@example.com",
		},
		{
			name: "gen_ai.agent.name wins when user attrs absent",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
				strAttr("anthropic.organization.id", "org-1"),
				strAttr("anthropic.workspace.id", "wrkspc_1"),
			},
			spanAttrs: []*commonpb.KeyValue{
				strAttr("gen_ai.agent.name", "support-agent"),
				strAttr("gen_ai.agent.id", "agt-123"),
			},
			wantActor: "support-agent",
		},
		{
			name: "gen_ai.agent.id over workspace",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
				strAttr("anthropic.organization.id", "org-1"),
				strAttr("anthropic.workspace.id", "wrkspc_1"),
			},
			spanAttrs: []*commonpb.KeyValue{
				strAttr("gen_ai.agent.id", "agt-123"),
			},
			wantActor: "agt-123",
		},
		{
			name: "anthropic.workspace.id over org and service",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
				strAttr("anthropic.organization.id", "org-1"),
				strAttr("anthropic.workspace.id", "wrkspc_1"),
			},
			wantActor: "wrkspc_1",
		},
		{
			name: "anthropic.organization.id over service",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
				strAttr("anthropic.organization.id", "org-1"),
			},
			wantActor: "org-1",
		},
		{
			name: "service.name final fallback",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "claude-platform"),
			},
			wantActor: "claude-platform",
		},
		{
			name: "active agentgateway span without actor stays empty",
			resAttrs: []*commonpb.KeyValue{
				strAttr("service.name", "agentgateway"),
			},
			spanAttrs: []*commonpb.KeyValue{
				strAttr(HeaderOrgID, "ent-a"),
				strAttr(HeaderAuthType, "api_key"),
			},
			wantActor: "",
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spanAttrs := append([]*commonpb.KeyValue{
				strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
				intAttr("gen_ai.usage.input_tokens", 10),
				intAttr("gen_ai.usage.output_tokens", 5),
			}, tc.spanAttrs...)
			before := len(st.events)
			if _, err := rec.ExportTraces(ctx, &coltracepb.ExportTraceServiceRequest{
				ResourceSpans: []*tracepb.ResourceSpans{{
					Resource: &resourcepb.Resource{Attributes: tc.resAttrs},
					ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{{
						Name:       "anthropic.model_request",
						TraceId:    []byte{0x10, byte(i + 1)},
						SpanId:     []byte{0x20, byte(i + 1)},
						Attributes: spanAttrs,
					}}}},
				}},
			}); err != nil {
				t.Fatalf("ExportTraces: %v", err)
			}
			if len(st.events) != before+1 {
				t.Fatalf("events = %d, want %d", len(st.events), before+1)
			}
			if got := st.events[before].ActorID; got != tc.wantActor {
				t.Fatalf("ActorID = %q, want %q", got, tc.wantActor)
			}
		})
	}
}

func TestOTLPClaudePlatformWrapperSpanDedupAndCapture(t *testing.T) {
	now := time.Date(2026, 12, 31, 3, 0, 0, 0, time.UTC)
	tokens, raws := newFakeTokens(t, "ent-a/tok-otlp")
	auth := NewGatewayAuthenticator(GatewayAuthConfig{RequireAuth: true, Tokens: tokens})
	st := &dedupMemStore{memGatewayStore: newMemGatewayStore(), seen: map[string]bool{}}
	ds := &fakeCaptureDS{
		placements: map[string]*dsstore.Placement{"ent-a/otlp-ds": {Database: "pg"}},
		tables: map[string]*dsstore.Table{
			"ent-a/otlp-ds/gateway_traces": {LogicalName: "gateway_traces", Status: dsstore.SchemaReady},
		},
	}
	s3Mock := &fakeS3Putter{}
	sink := NewS3AuditSinkWithClient(AuditS3Config{
		Bucket:        "audit-bucket",
		Prefix:        "jennah-gw",
		FlushInterval: time.Hour,
		MaxBatchSize:  100,
	}, s3Mock, func() time.Time { return now })

	rec := NewOTLPReceiver(OTLPConfig{
		Auth:     auth,
		Store:    st,
		Capturer: NewDatasetCapturer(ds, maskSecretScrubber{}),
		S3Sink:   sink,
		Now:      func() time.Time { return now },
	})
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"authorization", "Bearer "+raws[0],
		HeaderCaptureDataset, "otlp-ds",
		HeaderCaptureBodies, "true",
	))

	req := &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{
			{
				Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
					strAttr("service.name", "claude-platform"),
					strAttr("anthropic.workspace.id", "wrkspc_abc"),
				}},
				ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
					// Parent wrapper with bodies and tokens: skipped from GatewayEvents/S3, captured to dataset.
					{
						Name:    "anthropic.messages.create",
						Kind:    tracepb.Span_SPAN_KIND_SERVER,
						TraceId: []byte{1, 0, 0, 1},
						SpanId:  []byte{1, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("http.request.method", "POST"),
							strAttr("url.path", "/v1/messages"),
							intAttr("http.response.status_code", 200),
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 2206),
							intAttr("gen_ai.usage.output_tokens", 63),
							strAttr("gen_ai.input.messages", "prompt SECRET-123"),
							strAttr("gen_ai.output.messages", "reply ok"),
						},
					},
					// Child model_request: persisted with fallback ActorID.
					{
						Name:    "anthropic.model_request",
						Kind:    tracepb.Span_SPAN_KIND_INTERNAL,
						TraceId: []byte{1, 0, 0, 1},
						SpanId:  []byte{1, 2},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 2206),
							intAttr("gen_ai.usage.output_tokens", 63),
						},
					},
					// OpenAI-compatible wrapper: skipped from GatewayEvents.
					{
						Name:    "anthropic.chat.completions.create",
						Kind:    tracepb.Span_SPAN_KIND_SERVER,
						TraceId: []byte{2, 0, 0, 1},
						SpanId:  []byte{2, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 100),
							intAttr("gen_ai.usage.output_tokens", 20),
						},
					},
					// Child model_request for chat completions: persisted.
					{
						Name:    "anthropic.model_request",
						Kind:    tracepb.Span_SPAN_KIND_INTERNAL,
						TraceId: []byte{2, 0, 0, 1},
						SpanId:  []byte{2, 2},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 100),
							intAttr("gen_ai.usage.output_tokens", 20),
						},
					},
					// Managed Agents turn wrapper: skipped from GatewayEvents.
					{
						Name:    "anthropic.session.turn",
						Kind:    tracepb.Span_SPAN_KIND_INTERNAL,
						TraceId: []byte{3, 0, 0, 1},
						SpanId:  []byte{3, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 50),
							intAttr("gen_ai.usage.output_tokens", 10),
						},
					},
					// Child model_request for session turn: persisted.
					{
						Name:    "anthropic.model_request",
						Kind:    tracepb.Span_SPAN_KIND_INTERNAL,
						TraceId: []byte{3, 0, 0, 1},
						SpanId:  []byte{3, 2},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 50),
							intAttr("gen_ai.usage.output_tokens", 10),
						},
					},
					// Pre-model HTTP 429 wrapper with zero tokens: kept in GatewayEvents.
					{
						Name:    "anthropic.messages.create",
						Kind:    tracepb.Span_SPAN_KIND_SERVER,
						TraceId: []byte{4, 0, 0, 1},
						SpanId:  []byte{4, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("http.request.method", "POST"),
							strAttr("url.path", "/v1/messages"),
							intAttr("http.response.status_code", 429),
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
						},
					},
					// Pre-model STATUS_CODE_ERROR wrapper with zero tokens: kept in GatewayEvents.
					{
						Name:    "anthropic.messages.create",
						Kind:    tracepb.Span_SPAN_KIND_SERVER,
						TraceId: []byte{5, 0, 0, 1},
						SpanId:  []byte{5, 1},
						Status:  &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: "overloaded"},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
						},
					},
					// SDK CLIENT span even if tagged claude-platform: kept in GatewayEvents.
					{
						Name:    "anthropic.messages.create",
						Kind:    tracepb.Span_SPAN_KIND_CLIENT,
						TraceId: []byte{6, 0, 0, 1},
						SpanId:  []byte{6, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 10),
							intAttr("gen_ai.usage.output_tokens", 5),
						},
					},
				}}},
			},
			// SDK-only app span (service.name != claude-platform): kept in GatewayEvents.
			{
				Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
					strAttr("service.name", "my-app"),
				}},
				ScopeSpans: []*tracepb.ScopeSpans{{Spans: []*tracepb.Span{
					{
						Name:    "anthropic.messages.create",
						Kind:    tracepb.Span_SPAN_KIND_CLIENT,
						TraceId: []byte{7, 0, 0, 1},
						SpanId:  []byte{7, 1},
						Attributes: []*commonpb.KeyValue{
							strAttr("gen_ai.request.model", "claude-sonnet-4-6"),
							intAttr("gen_ai.usage.input_tokens", 15),
							intAttr("gen_ai.usage.output_tokens", 7),
						},
					},
				}}},
			},
		},
	}

	if _, err := rec.ExportTraces(ctx, req); err != nil {
		t.Fatalf("ExportTraces: %v", err)
	}

	// Expected persisted events: 3 model_request + 2 failed wrappers + 1 CLIENT claude-platform + 1 my-app = 7.
	if len(st.events) != 7 {
		t.Fatalf("persisted events = %d, want 7; got %+v", len(st.events), st.events)
	}
	if st.events[0].SpanID != "0102" || st.events[0].ActorID != "wrkspc_abc" || st.events[0].InputTokens != 2206 {
		t.Fatalf("first event = %+v, want span 0102 with actor wrkspc_abc", st.events[0])
	}
	if st.events[3].Outcome != gatewaystore.OutcomeDeny || st.events[3].HTTPStatus != 429 {
		t.Fatalf("429 wrapper event = %+v, want deny/429", st.events[3])
	}
	if st.events[4].Outcome != gatewaystore.OutcomeError || st.events[4].Reason != "overloaded" {
		t.Fatalf("error wrapper event = %+v, want error/overloaded", st.events[4])
	}
	if st.events[5].SpanID != "0601" || st.events[6].SpanID != "0701" || st.events[6].ActorID != "my-app" {
		t.Fatalf("SDK client events = (%+v, %+v), want spans 0601 and 0701 (actor my-app)", st.events[5], st.events[6])
	}

	// Verify the skipped anthropic.messages.create wrapper still captured scrubbed bodies.
	foundWrapperCapture := false
	for _, op := range ds.committed {
		if op.Row["prompt_text"] == "prompt [REDACTED]" && op.Row["response_text"] == "reply ok" && op.Row["actor_id"] == "wrkspc_abc" {
			foundWrapperCapture = true
		}
	}
	if !foundWrapperCapture {
		t.Fatalf("expected scrubbed wrapper body capture, got %+v", ds.committed)
	}

	// Verify S3 only received the 7 persisted events (not the 3 skipped wrappers).
	sink.Close()
	if len(s3Mock.bodies) != 1 {
		t.Fatalf("s3 puts = %d, want 1", len(s3Mock.bodies))
	}
	gz, err := gzip.NewReader(bytes.NewReader(s3Mock.bodies[0]))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	bodyBytes, err := io.ReadAll(gz)
	_ = gz.Close()
	if err != nil {
		t.Fatalf("read gunzipped s3 body: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(bodyBytes)), "\n"); len(lines) != 7 {
		t.Fatalf("s3 body lines = %d, want 7", len(lines))
	}
}
