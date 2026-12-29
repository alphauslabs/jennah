package gateway

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
)

var (
	benchInfoSink   RequestInfo
	benchDecSink    Decision
	benchPriceSink  ModelPrice
	benchBoolSink   bool
	benchMicrosSink int64
	benchStatusSink gatewaystore.PricingStatus
	benchCheckSink  *authv3.CheckResponse
	benchOTLPSink   *coltracepb.ExportTraceServiceResponse
)

type discardGatewayStore struct {
	*memGatewayStore
}

func (d *discardGatewayStore) RecordEvent(_ context.Context, _ gatewaystore.Event, _ bool) (bool, error) {
	return true, nil
}

func (d *discardGatewayStore) RecordEventsBatch(_ context.Context, events []gatewaystore.BatchEvent) ([]bool, error) {
	out := make([]bool, len(events))
	for i := range out {
		out[i] = true
	}
	return out, nil
}

func (d *discardGatewayStore) RecordBudgetUsage(_ context.Context, _ gatewaystore.Event) error {
	return nil
}

func (d *discardGatewayStore) RecordBudgetUsageBatch(_ context.Context, _ []gatewaystore.Event) error {
	return nil
}

func benchSigner(b *testing.B) *token.Signer {
	b.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		b.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	signer, err := token.NewSigner(pemBytes, "https://jennah.example.com", "jennah", time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	return signer
}

func makeMetadataCheckReq(method, path string, headers map[string]string, facts map[string]any) *authv3.CheckRequest {
	st, err := structpb.NewStruct(facts)
	if err != nil {
		panic(err)
	}
	return &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			ContextExtensions: map[string]string{
				requestSourceKey: requestSourceMetadata,
			},
			MetadataContext: &corev3.Metadata{
				FilterMetadata: map[string]*structpb.Struct{
					requestFactsKey: st,
				},
			},
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method:  method,
					Path:    path,
					Headers: headers,
				},
			},
		},
	}
}

func BenchmarkExtractRequest(b *testing.B) {
	cases := []struct {
		name   string
		remote bool
		req    *authv3.CheckRequest
	}{
		{
			name: "openai_body",
			req: makeCheckReq("POST", "/v1/chat/completions", map[string]string{
				"authorization": "Bearer eyJhbGciOiJFZERTQSJ9.payload.sig",
				"content-type":  "application/json",
			}, `{"model":"gpt-5.5","messages":[{"role":"user","content":"summarize the quarterly report"}]}`),
		},
		{
			name: "anthropic_body",
			req: makeCheckReq("POST", "/v1/messages", map[string]string{
				"x-api-key":    "jennah_sk_benchmark_key",
				"content-type": "application/json",
			}, `{"model":"claude-sonnet-4-6","max_tokens":1024,"messages":[{"role":"user","content":"hello"}]}`),
		},
		{
			name: "gemini_path",
			req: makeCheckReq("POST", "/v1/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-flash:streamGenerateContent", map[string]string{
				"authorization": "Bearer jennah_sk_benchmark_key",
			}, ""),
		},
		{
			name: "mcp_tools_call",
			req: makeCheckReq("POST", "/mcp", map[string]string{
				"authorization": "Bearer jennah_sk_benchmark_key",
				"content-type":  "application/json",
			}, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refund_order","arguments":{"order_id":"ord-123","amount":42}}}`),
		},
		{
			name:   "metadata_only",
			remote: true,
			req: makeMetadataCheckReq("POST", "/v1/messages", map[string]string{
				"x-api-key": "jennah_sk_benchmark_key",
			}, map[string]any{
				"body":    "object",
				"model":   "claude-sonnet-4-6",
				"jsonrpc": "",
				"method":  "",
				"tool":    "",
			}),
		},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			attrs := tc.req.GetAttributes()
			httpReq := attrs.GetRequest().GetHttp()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				info := ExtractRequest(httpReq)
				resolveRequestFacts(attrs, tc.remote, &info)
				benchInfoSink = info
			}
		})
	}
}

func makeBenchRules(n int, matchIndex int) []Rule {
	rules := make([]Rule, n)
	for i := range rules {
		model := fmt.Sprintf("*nonmatch-model-%d*", i)
		if i == matchIndex {
			model = "*claude-sonnet*"
		}
		rules[i] = Rule{
			ID:     fmt.Sprintf("rule-%02d", i),
			Effect: EffectAllow,
			Roles:  []string{"root", "admin", "member"},
			Models: []string{model},
			Paths:  []string{"/v1/messages*", "/v1/chat/*"},
		}
	}
	return rules
}

func BenchmarkPolicySetEvaluate(b *testing.B) {
	in := PolicyInput{
		EnterpriseID: "ent-bench",
		UserID:       "user-bench",
		Role:         "member",
		KeyID:        "key-bench",
		Method:       "POST",
		Path:         "/v1/messages",
		Model:        "claude-sonnet-4-6",
	}
	b.Run("5_rules_hit", func(b *testing.B) {
		ps := PolicySet{Rules: makeBenchRules(5, 2), DefaultEffect: EffectDeny}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchDecSink = ps.Evaluate(in)
		}
	})
	b.Run("50_rules_tail_match", func(b *testing.B) {
		ps := PolicySet{DefaultEffect: EffectDeny}
		dyn := makeBenchRules(50, 49)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchDecSink = ps.EvaluateWithDynamic(in, dyn)
		}
	})
	b.Run("50_rules_default_miss", func(b *testing.B) {
		ps := PolicySet{DefaultEffect: EffectDeny}
		dyn := makeBenchRules(50, -1)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchDecSink = ps.EvaluateWithDynamic(in, dyn)
		}
	})
}

func BenchmarkPricingTableLookup(b *testing.B) {
	pt := NewPricingTable([]ModelPrice{
		{Pattern: "custom-vllm-*", InputMicrosPer1M: 50_000, OutputMicrosPer1M: 100_000},
		{Pattern: "negotiated-model", InputMicrosPer1M: 200_000, OutputMicrosPer1M: 800_000},
		{Pattern: "internal-embed-*", InputMicrosPer1M: 10_000, OutputMicrosPer1M: 0},
	})
	embeddedSample := ""
	if len(embeddedModelPricing) > 0 {
		embeddedSample = embeddedModelPricing[0].Pattern
	}
	lookups := []struct {
		name  string
		model string
	}{
		{name: "curated_exact", model: "claude-sonnet-4-6"},
		{name: "embedded_exact", model: embeddedSample},
		{name: "dated_model_fallback", model: "us.anthropic.claude-sonnet-4-20250514-v1:0"},
		{name: "override_glob", model: "custom-vllm-70b"},
		{name: "unpriced_miss", model: "unknown-local-model-xyz"},
	}
	for _, tc := range lookups {
		if tc.model == "" {
			continue
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchPriceSink, benchBoolSink = pt.Lookup(tc.model)
			}
		})
	}
	b.Run("uncached_unpriced_miss", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchPriceSink, _ = pt.lookupUncached("unknown-local-model-xyz")
		}
	})
	b.Run("compute_cost", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			benchMicrosSink, benchStatusSink = pt.Compute("us.anthropic.claude-sonnet-4-20250514-v1:0", 2000, 1000, 1000)
		}
	})
}

func newBenchServer(b *testing.B) (*Server, context.Context, string, string) {
	b.Helper()
	signer := benchSigner(b)
	const entID = "ent-bench"
	const userID = "user-bench"
	const keyID = "key-bench"
	jwtTok, err := signer.Mint(userID, "bench@example.com", "google", entID, "enterprise", time.Time{})
	if err != nil {
		b.Fatal(err)
	}
	rawAPIKey := "jennah_sk_bench_secret_value"
	keys := &fakeKeys{
		byHash: map[string]*authstore.ResolvedAPIKey{
			token.HashAPIKey(rawAPIKey): {
				KeyID:           keyID,
				EnterpriseID:    entID,
				CreatedByUserID: userID,
				Tier:            "enterprise",
			},
		},
		roles: map[string]string{
			entID + "/" + userID: "member",
		},
	}

	rawGW, gwHash, gwLast4, err := token.GenerateGatewayToken()
	if err != nil {
		b.Fatal(err)
	}
	baseStore := newMemGatewayStore()
	baseStore.tokens = append(baseStore.tokens, gatewaystore.GatewayToken{
		EnterpriseID: entID,
		TokenID:      "gw-tok-bench",
		Name:         "bench-gw",
		TokenHash:    gwHash,
		Last4:        gwLast4,
		Kind:         gatewaystore.TokenKindGateway,
	})
	pols := make([]gatewaystore.Policy, 5)
	for i := range pols {
		model := fmt.Sprintf("*other-model-%d*", i)
		if i == 4 {
			model = "*claude-sonnet*"
		}
		pols[i] = gatewaystore.Policy{
			EnterpriseID: entID,
			PolicyID:     fmt.Sprintf("pol-%02d", i),
			Priority:     int32((i + 1) * 10),
			Enabled:      true,
			Effect:       gatewaystore.EffectAllow,
			Models:       []string{model},
		}
	}
	baseStore.policies[entID] = pols
	baseStore.budgets[entID] = []gatewaystore.BudgetWithUsage{
		{
			Budget: gatewaystore.Budget{
				EnterpriseID: entID,
				BudgetID:     "bdg-bench",
				ScopeKind:    gatewaystore.ScopeEnterprise,
				Period:       gatewaystore.PeriodDaily,
				MaxTokens:    10_000_000,
				MaxUSDMicros: 100_000_000,
				Enabled:      true,
			},
			Usage: gatewaystore.BudgetUsage{
				EnterpriseID: entID,
				ScopeKind:    gatewaystore.ScopeEnterprise,
				Period:       gatewaystore.PeriodDaily,
				TotalTokens:  100_000,
				USDMicros:    1_000_000,
			},
		},
	}

	gwAuth := NewGatewayAuthenticator(GatewayAuthConfig{
		RequireAuth:   true,
		Tokens:        baseStore,
		TokenCacheTTL: time.Minute,
	})
	srv, err := NewServer(Config{
		Auth:                 gwAuth,
		Signer:               signer,
		Keys:                 keys,
		Roles:                keys,
		Store:                &discardGatewayStore{memGatewayStore: baseStore},
		StripAuthHeaders:     true,
		MaxRequestsPerMinute: 0,
		PolicyCacheTTL:       time.Minute,
		ConfigCacheTTL:       time.Minute,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(srv.Close)

	gwCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, rawGW))
	return srv, gwCtx, jwtTok, rawAPIKey
}

func BenchmarkExtAuthzCheck(b *testing.B) {
	srv, gwCtx, jwtTok, apiKey := newBenchServer(b)

	jwtReq := makeCheckReq("POST", "/v1/messages", map[string]string{
		"authorization": "Bearer " + jwtTok,
		"content-type":  "application/json",
	}, `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
	apiKeyReq := makeCheckReq("POST", "/v1/messages", map[string]string{
		"x-api-key":    apiKey,
		"content-type": "application/json",
	}, `{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hello"}]}`)
	metaReq := makeMetadataCheckReq("POST", "/v1/messages", map[string]string{
		"x-api-key": apiKey,
	}, map[string]any{
		"body":    "object",
		"model":   "claude-sonnet-4-6",
		"jsonrpc": "",
		"method":  "",
		"tool":    "",
	})

	// Warm token, policy, budget, and price caches before measuring.
	for _, req := range []*authv3.CheckRequest{jwtReq, apiKeyReq, metaReq} {
		resp, err := srv.Check(gwCtx, req)
		if err != nil {
			b.Fatalf("warm-up Check error: %v", err)
		}
		if resp.GetStatus().GetCode() != int32(codes.OK) {
			b.Fatalf("warm-up Check denied: code=%d msg=%s", resp.GetStatus().GetCode(), resp.GetStatus().GetMessage())
		}
	}

	b.Run("warm_cache_jwt", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := srv.Check(gwCtx, jwtReq)
			if err != nil {
				b.Fatal(err)
			}
			benchCheckSink = resp
		}
	})
	b.Run("warm_cache_apikey", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := srv.Check(gwCtx, apiKeyReq)
			if err != nil {
				b.Fatal(err)
			}
			benchCheckSink = resp
		}
	})
	b.Run("warm_cache_metadata_only", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, err := srv.Check(gwCtx, metaReq)
			if err != nil {
				b.Fatal(err)
			}
			benchCheckSink = resp
		}
	})
	b.Run("warm_cache_parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				resp, err := srv.Check(gwCtx, apiKeyReq)
				if err != nil {
					b.Fatal(err)
				}
				benchCheckSink = resp
			}
		})
	})
}

func makeBenchTraceBatch(spanCount int, entID string) *coltracepb.ExportTraceServiceRequest {
	nowNS := uint64(time.Now().UTC().UnixNano())
	spans := make([]*tracepb.Span, spanCount)
	for i := range spans {
		spans[i] = &tracepb.Span{
			TraceId:           []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, byte(i)},
			SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
			Name:              "gen_ai.chat",
			StartTimeUnixNano: nowNS - 1_000_000_000,
			EndTimeUnixNano:   nowNS,
			Attributes: []*commonpb.KeyValue{
				{Key: HeaderOrgID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: entID}}},
				{Key: HeaderKeyID, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "key-bench"}}},
				{Key: HeaderAuthType, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "api_key"}}},
				{Key: "gen_ai.request.model", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "claude-sonnet-4-6"}}},
				{Key: "gen_ai.usage.input_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 1000}}},
				{Key: "gen_ai.usage.output_tokens", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: 250}}},
			},
		}
	}
	return &coltracepb.ExportTraceServiceRequest{
		ResourceSpans: []*tracepb.ResourceSpans{
			{
				Resource: &resourcepb.Resource{
					Attributes: []*commonpb.KeyValue{
						{Key: "service.name", Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "agentgateway"}}},
					},
				},
				ScopeSpans: []*tracepb.ScopeSpans{
					{Spans: spans},
				},
			},
		},
	}
}

func BenchmarkOTLPExportTraces(b *testing.B) {
	const entID = "ent-bench"
	rawGW, gwHash, gwLast4, err := token.GenerateGatewayToken()
	if err != nil {
		b.Fatal(err)
	}
	baseStore := newMemGatewayStore()
	baseStore.tokens = append(baseStore.tokens, gatewaystore.GatewayToken{
		EnterpriseID: entID,
		TokenID:      "gw-tok-bench",
		Name:         "bench-gw",
		TokenHash:    gwHash,
		Last4:        gwLast4,
		Kind:         gatewaystore.TokenKindGateway,
	})
	gwAuth := NewGatewayAuthenticator(GatewayAuthConfig{
		RequireAuth:   true,
		Tokens:        baseStore,
		TokenCacheTTL: time.Minute,
	})
	rec := NewOTLPReceiver(OTLPConfig{
		Auth:  gwAuth,
		Store: &discardGatewayStore{memGatewayStore: baseStore},
	})
	gwCtx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(HeaderGatewaySecret, rawGW))

	for _, n := range []int{1, 20, 100} {
		req := makeBenchTraceBatch(n, entID)
		if _, err := rec.ExportTraces(gwCtx, req); err != nil {
			b.Fatalf("warm-up ExportTraces(%d) error: %v", n, err)
		}
		b.Run(fmt.Sprintf("%d_spans", n), func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				resp, err := rec.ExportTraces(gwCtx, req)
				if err != nil {
					b.Fatal(err)
				}
				benchOTLPSink = resp
			}
		})
	}
}
