package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
)

func TestDefaultPricing(t *testing.T) {
	const m = 1_000_000
	pt := NewPricingTable(nil)
	// Prices in micro-USD for 1M tokens, at prompts below any long-context tier.
	for model, want := range map[string][3]int64{
		"claude-opus-5-6":                                {4 * m, 20 * m, 200_000},
		"claude-opus-5-5":                                {4 * m, 20 * m, 200_000},
		"claude-opus-5":                                  {5 * m, 25 * m, 500_000},
		"claude-opus-4-6":                                {5 * m, 25 * m, 500_000},
		"claude-opus-4-5@20251101":                       {5 * m, 25 * m, 500_000},
		"claude-opus-4-1-20250805":                       {15 * m, 75 * m, 1_500_000},
		"claude-sonnet-5-6":                              {2 * m, 10 * m, 100_000},
		"claude-sonnet-5-5":                              {2 * m, 10 * m, 100_000},
		"claude-sonnet-5":                                {2 * m, 10 * m, 200_000},
		"claude-fable-5-2":                               {8 * m, 40 * m, 200_000},
		"claude-fable-5":                                 {10 * m, 50 * m, 1 * m},
		"claude-haiku-5-5":                               {100_000, 500_000, 10_000},
		"us.anthropic.claude-opus-5-6":                   {4_400_000, 22 * m, 220_000},
		"us.anthropic.claude-opus-5-5":                   {4_400_000, 22 * m, 220_000},
		"us.anthropic.claude-sonnet-5-6":                 {2_200_000, 11 * m, 110_000},
		"anthropic.claude-opus-4-6-v1":                   {5_500_000, 27_500_000, 550_000},
		"global.anthropic.claude-opus-5-6":               {4 * m, 20 * m, 200_000},
		"global.anthropic.claude-opus-5-5":               {4 * m, 20 * m, 200_000},
		"global.anthropic.claude-sonnet-5-6":             {2 * m, 10 * m, 100_000},
		"us.anthropic.claude-haiku-4-5-20251001-v1:0":    {1_100_000, 5_500_000, 110_000},
		"us.anthropic.claude-sonnet-4-20250514-v1:0":     {3 * m, 15 * m, 300_000},
		"us.amazon.nova-2-lite-v1:0":                     {330_000, 2_750_000, 82_500},
		"amazon.nova-lite-v1:0":                          {60_000, 240_000, 15_000},
		"amazon.ergo-1.0":                                {1_100_000, 3_300_000, 33_000},
		"global.amazon.ergo-1.0":                         {1_100_000, 3_300_000, 33_000},
		"openai.gpt-6.2-sol":                             {2_200_000, 11 * m, 110_000},
		"gpt-6.2-sol":                                    {2 * m, 10 * m, 100_000},
		"gpt-5.4-2026-03-05":                             {2_500_000, 15 * m, 250_000},
		"gpt-5.4-mini":                                   {750_000, 4_500_000, 75_000},
		"gpt-4o-mini-2024-07-18":                         {150_000, 600_000, 75_000},
		"gemini-4-carbon":                                {4 * m, 20 * m, 200_000},
		"gemini-helium":                                  {1_500_000, 7_500_000, 75_000},
		"publishers/google/models/gemini-helium":         {1_500_000, 7_500_000, 75_000},
		"google/gemini-3.8-flash":                        {1_500_000, 7_500_000, 150_000},
		"gemini-3.5-flash-lite":                          {300_000, 2_500_000, 30_000},
		"publishers/google/models/gemini-2.5-flash-lite": {100_000, 400_000, 10_000},
	} {
		p, ok := pt.Lookup(model)
		if got := [3]int64{p.InputMicrosPer1M, p.OutputMicrosPer1M, p.CachedInputMicrosPer1M}; !ok || got != want {
			t.Errorf("%s: priced=%v by %q at %v, want %v", model, ok, p.Pattern, got, want)
		}
	}

	// A model newer than the table must not take an older model's price.
	for _, model := range []string{"claude-opus-5-7", "claude-sonnet-6", "gpt-6.2-sol-pro", "gpt-5.5-cyber-preview", "gemini-3.8-flash-cyber", "gemini-5-neon", "amazon.ergo-2.0"} {
		if p, ok := pt.Lookup(model); ok {
			t.Errorf("%s took the price of %q", model, p.Pattern)
		}
	}

	// Map iteration builds part of the table, so no name may match two prices.
	seen := map[string]bool{}
	for _, p := range DefaultModelPricing {
		if seen[p.Pattern] {
			t.Errorf("pattern %q is listed twice", p.Pattern)
		}
		seen[p.Pattern] = true
		if p.InputMicrosPer1M <= 0 {
			t.Errorf("pattern %q has no input price", p.Pattern)
		}
	}
}

func TestComputeCachedAndLongContext(t *testing.T) {
	pt := NewPricingTable([]ModelPrice{{Pattern: "no-cache-rate", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 1_000_000}})
	for _, tc := range []struct {
		name, model     string
		in, out, cached int64
		want            int64
	}{
		{"input includes cached", "claude-opus-5-5", 1000, 0, 900, 100*4 + 180},
		{"all cached", "claude-opus-5-5", 1000, 0, 1000, 200},
		{"cached counted apart", "claude-opus-5-5", 100, 0, 1000, 400 + 200},
		{"no cached rate charges input", "no-cache-rate", 1000, 0, 400, 1000},
		{"at the long threshold", "gpt-6.2-sol", 272_000, 1000, 0, 272_000*2 + 10_000},
		{"above the long threshold", "gpt-6.2-sol", 272_001, 1000, 0, 272_001*4 + 15_000},
		{"cached tokens count to the threshold", "claude-haiku-5-5", 200_000, 0, 200_000, 10_000},
		{"gemini long prompt", "gemini-2.5-pro", 200_001, 1_000_000, 200_001, 15_000_000 + 50_000},
	} {
		got, st := pt.Compute(tc.model, tc.in, tc.out, tc.cached)
		if st != gatewaystore.PricingPriced || got != tc.want {
			t.Errorf("%s: Compute = (%d, %s), want (%d, priced)", tc.name, got, st, tc.want)
		}
	}
}

func TestComputeCacheWritePricing(t *testing.T) {
	pt := NewPricingTable([]ModelPrice{
		{Pattern: "no-cw-rate", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 2_000_000, CachedInputMicrosPer1M: 100_000},
		{
			Pattern: "custom-cw", InputMicrosPer1M: 3_000_000, OutputMicrosPer1M: 15_000_000,
			CachedInputMicrosPer1M: 300_000, CacheWriteInputMicrosPer1M: 3_750_000,
			Long: &LongContextPrice{
				AboveInputTokens: 100_000, InputMicrosPer1M: 6_000_000, OutputMicrosPer1M: 22_500_000,
				CachedInputMicrosPer1M: 600_000, CacheWriteInputMicrosPer1M: 7_500_000,
			},
		},
	})
	for _, tc := range []struct {
		name, model                 string
		in, out, cached, cacheWrite int64
		want                        int64
	}{
		{"normalized read and write", "custom-cw", 1000, 100, 200, 500, (300*3_000_000 + 100*15_000_000 + 200*300_000 + 500*3_750_000) / 1_000_000},
		{"curated claude-opus-5-5 1.25x", "claude-opus-5-5", 1000, 0, 200, 500, (300*4_000_000 + 200*200_000 + 500*5_000_000) / 1_000_000},
		{"curated amazon.ergo-1.0", "amazon.ergo-1.0", 1_000_000, 0, 200_000, 500_000, 1_024_100},
		{"missing cache-write falls back to input", "no-cw-rate", 1000, 0, 0, 400, 1000},
		{"separately reported tokens fallback", "custom-cw", 300, 0, 200, 500, (300*3_000_000 + 200*300_000 + 500*3_750_000) / 1_000_000},
		{"separately reported triggers long threshold", "custom-cw", 50_000, 0, 30_000, 30_000, (50_000*6_000_000 + 30_000*600_000 + 30_000*7_500_000) / 1_000_000},
		{"long-context cache-write", "custom-cw", 100_001, 0, 0, 50_000, (50_001*6_000_000 + 50_000*7_500_000) / 1_000_000},
	} {
		got, st := pt.ComputeWithCacheWrite(tc.model, tc.in, tc.out, tc.cached, tc.cacheWrite)
		if st != gatewaystore.PricingPriced || got != tc.want {
			t.Errorf("%s: ComputeWithCacheWrite = (%d, %s), want (%d, priced)", tc.name, got, st, tc.want)
		}
	}
}

func TestUnpricedModelUnderUSDBudget(t *testing.T) {
	signer := testSigner(t)
	raw := map[string]string{"key-1": "jennah_sk_unpriced_1", "key-2": "jennah_sk_unpriced_2"}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{}}
	for id, r := range raw {
		keys.byHash[token.HashAPIKey(r)] = &authstore.ResolvedAPIKey{KeyID: id, EnterpriseID: "ent-b", CreatedByUserID: "u", Tier: "paid"}
	}
	budget := func(scope gatewaystore.BudgetScope, scopeID string, tokens, usd int64, enabled bool) gatewaystore.Budget {
		return gatewaystore.Budget{EnterpriseID: "ent-b", BudgetID: "b1", ScopeKind: scope, ScopeID: scopeID,
			Period: gatewaystore.PeriodMonthly, MaxTokens: tokens, MaxUSDMicros: usd, Enabled: enabled}
	}
	usdCap := budget(gatewaystore.ScopeEnterprise, "", 0, 50_000_000, true)
	for _, tc := range []struct {
		name    string
		budgets []gatewaystore.Budget
		key     string
		body    string
		allow   bool
		pricing *PricingTable
		refused bool
	}{
		{name: "no budget", key: "key-1", body: `{"model":"new-model"}`},
		{name: "USD cap", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"model":"new-model"}`, refused: true},
		{name: "priced model", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"model":"gemini-3.8-flash"}`},
		{name: "priced amazon ergo global", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"model":"global.amazon.ergo-1.0"}`},
		{name: "operator priced", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"model":"new-model"}`,
			pricing: NewPricingTable([]ModelPrice{{Pattern: "new-*", InputMicrosPer1M: 1}})},
		{name: "operator allows", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"model":"new-model"}`, allow: true},
		{name: "token cap only", budgets: []gatewaystore.Budget{budget(gatewaystore.ScopeEnterprise, "", 1000, 0, true)}, key: "key-1", body: `{"model":"new-model"}`},
		{name: "disabled cap", budgets: []gatewaystore.Budget{budget(gatewaystore.ScopeEnterprise, "", 0, 50, false)}, key: "key-1", body: `{"model":"new-model"}`},
		{name: "this key's cap", budgets: []gatewaystore.Budget{budget(gatewaystore.ScopeAPIKey, "key-1", 0, 50, true)}, key: "key-1", body: `{"model":"new-model"}`, refused: true},
		{name: "another key's cap", budgets: []gatewaystore.Budget{budget(gatewaystore.ScopeAPIKey, "key-1", 0, 50, true)}, key: "key-2", body: `{"model":"new-model"}`},
		{name: "MCP call", budgets: []gatewaystore.Budget{usdCap}, key: "key-1", body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemGatewayStore()
			for _, b := range tc.budgets {
				st.budgets["ent-b"] = append(st.budgets["ent-b"], gatewaystore.BudgetWithUsage{Budget: b})
			}
			srv, err := NewServer(Config{Signer: signer, Keys: keys, Store: st, Policy: PolicySet{DefaultEffect: EffectAllow},
				Prices: NewPriceSource(PriceSourceConfig{Table: tc.pricing, Store: st}), AllowUnpricedModels: tc.allow})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			defer srv.Close()
			path := "/v1/chat/completions"
			if strings.Contains(tc.body, "jsonrpc") {
				path = "/mcp"
			}
			resp, err := srv.Check(context.Background(), makeCheckReq("POST", path,
				map[string]string{"authorization": "Bearer " + raw[tc.key]}, tc.body))
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			denied := resp.GetDeniedResponse()
			if !tc.refused {
				if denied != nil {
					t.Fatalf("refused: %s", denied.GetBody())
				}
				return
			}
			var body struct {
				Error struct {
					Type     string `json:"type"`
					Message  string `json:"message"`
					BudgetID string `json:"budget_id"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(denied.GetBody()), &body); err != nil {
				t.Fatalf("body %q: %v", denied.GetBody(), err)
			}
			if denied.GetStatus().GetCode() != typev3.StatusCode_Forbidden || body.Error.Type != "model_unpriced" ||
				body.Error.BudgetID != "b1" || !strings.Contains(body.Error.Message, "new-model") {
				t.Fatalf("got %v %+v", denied.GetStatus(), body)
			}
		})
	}
}

func TestSpanPricedByRequestedModel(t *testing.T) {
	rec := NewOTLPReceiver(OTLPConfig{Store: newMemGatewayStore()})
	for _, tc := range []struct {
		name, request, response string
		micros                  int64
		status                  gatewaystore.PricingStatus
	}{
		{"response name has a price", "gpt-6.2-sol", "gpt-5.5", 5000, gatewaystore.PricingPriced},
		{"only the requested name has a price", "gpt-6.2-sol", "internal-build-7", 2000, gatewaystore.PricingPriced},
		{"neither has a price", "new-model", "internal-build-7", 0, gatewaystore.PricingUnpriced},
	} {
		sp := &tracepb.Span{Attributes: []*commonpb.KeyValue{
			strAttr(HeaderOrgID, "ent-a"),
			strAttr("gen_ai.request.model", tc.request),
			strAttr("gen_ai.response.model", tc.response),
			intAttr("gen_ai.usage.input_tokens", 1000),
		}}
		ev, _, _, _, ok := rec.parseSpan(context.Background(), nil, sp)
		if err := rec.price(context.Background(), &ev, requestedModels(nil, sp)); err != nil {
			t.Fatalf("%s: price: %v", tc.name, err)
		}
		if !ok || ev.Model != tc.response || ev.USDMicros != tc.micros || ev.PricingStatus != tc.status {
			t.Errorf("%s: model %q, (%d, %s), want (%d, %s)", tc.name, ev.Model, ev.USDMicros, ev.PricingStatus, tc.micros, tc.status)
		}
	}
}

func TestCheckPricedErrorFailureMode(t *testing.T) {
	signer := testSigner(t)
	rawKey := "jennah_sk_price_err_1"
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawKey): {KeyID: "key-1", EnterpriseID: "ent-b", CreatedByUserID: "u", Tier: "paid"},
	}}
	newSrv := func(mode FailureMode) (*Server, *recordingAuditSink) {
		st := newMemGatewayStore()
		st.priceErr = errors.New("price db down")
		st.budgets["ent-b"] = []gatewaystore.BudgetWithUsage{
			{Budget: gatewaystore.Budget{
				EnterpriseID: "ent-b", BudgetID: "b1", ScopeKind: gatewaystore.ScopeEnterprise,
				Period: gatewaystore.PeriodMonthly, MaxUSDMicros: 50_000_000, Enabled: true,
			}},
		}
		audit := &recordingAuditSink{}
		ext := extension.NewRegistry()
		_ = ext.RegisterAuditSink(audit)
		srv, err := NewServer(Config{
			Signer: signer, Keys: keys, Store: st, Extensions: ext,
			Policy:      PolicySet{DefaultEffect: EffectAllow},
			Prices:      NewPriceSource(PriceSourceConfig{Store: st}),
			FailureMode: mode,
		})
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		t.Cleanup(srv.Close)
		return srv, audit
	}

	req := makeCheckReq("POST", "/v1/chat/completions", map[string]string{"authorization": "Bearer " + rawKey}, `{"model":"gemini-3.8-flash"}`)

	denySrv, _ := newSrv(FailureModeDeny)
	rDeny, err := denySrv.Check(context.Background(), req)
	if err != nil || rDeny.GetDeniedResponse().GetStatus().GetCode() != typev3.StatusCode_ServiceUnavailable {
		t.Fatalf("deny mode price error: got (%+v, %v), want 503", rDeny, err)
	}

	allowSrv, audit := newSrv(FailureModeAllow)
	rAllow, err := allowSrv.Check(context.Background(), req)
	if err != nil || !admitted(rAllow) {
		t.Fatalf("allow mode price error: got (%+v, %v), want admitted", rAllow, err)
	}
	if last := audit.events[len(audit.events)-1]; last.Outcome != "allow" || last.Metadata["reason"] != ReasonFailOpenStoreUnavailable {
		t.Fatalf("allow mode price error audit = %+v, want %q", last, ReasonFailOpenStoreUnavailable)
	}
}

func TestEmbeddedDefaultPricingInvariants(t *testing.T) {
	var cat defaultPriceCatalog
	if err := json.Unmarshal(embeddedDefaultPricingJSON, &cat); err != nil {
		t.Fatalf("unmarshal embedded pricing_defaults.json: %v", err)
	}
	if cat.SchemaVersion != 1 {
		t.Fatalf("schema_version = %d, want 1", cat.SchemaVersion)
	}
	seen := map[string]bool{}
	for _, r := range cat.Prices {
		pat := strings.ToLower(strings.TrimSpace(r.Pattern))
		if pat == "" || pat != r.Pattern {
			t.Errorf("pattern %q must be non-empty, trimmed, and lowercase", r.Pattern)
		}
		if seen[pat] {
			t.Errorf("duplicate pattern %q in pricing_defaults.json", pat)
		}
		seen[pat] = true
		if pat == "*" || (strings.HasPrefix(pat, "*") && strings.HasSuffix(pat, "*")) {
			t.Errorf("pattern %q is too broad", pat)
		}
		if r.InputMicrosPer1M <= 0 {
			t.Errorf("pattern %q has non-positive input rate %d", pat, r.InputMicrosPer1M)
		}
		terms := gatewaystore.PriceTerms{
			InputMicrosPer1M:           r.InputMicrosPer1M,
			OutputMicrosPer1M:          r.OutputMicrosPer1M,
			CachedInputMicrosPer1M:     r.CachedInputMicrosPer1M,
			CacheWriteInputMicrosPer1M: r.CacheWriteInputMicrosPer1M,
		}
		if r.Long != nil {
			terms.LongAboveInputTokens = r.Long.AboveInputTokens
			terms.LongInputMicrosPer1M = r.Long.InputMicrosPer1M
			terms.LongOutputMicrosPer1M = r.Long.OutputMicrosPer1M
			terms.LongCachedInputMicrosPer1M = r.Long.CachedInputMicrosPer1M
			terms.LongCacheWriteInputMicrosPer1M = r.Long.CacheWriteInputMicrosPer1M
		}
		if err := gatewaystore.ValidatePrice(gatewaystore.Price{
			EnterpriseID: "_embedded",
			Pattern:      pat,
			Terms:        terms,
		}); err != nil {
			t.Errorf("pattern %q failed ValidatePrice: %v", pat, err)
		}
	}

	// Curated entries must precede embedded entries with the same pattern.
	merged := mergeDefaultPricing(
		[]ModelPrice{{Pattern: "same-model", InputMicrosPer1M: 111}},
		[]ModelPrice{
			{Pattern: "same-model", InputMicrosPer1M: 999},
			{Pattern: "embedded-only", InputMicrosPer1M: 222},
		},
	)
	if len(merged) != 2 || merged[0].InputMicrosPer1M != 111 || merged[1].Pattern != "embedded-only" {
		t.Fatalf("mergeDefaultPricing = %+v, want curated same-model (111) then embedded-only (222)", merged)
	}
	// A curated glob pattern must still beat an exact embedded pattern.
	defIdx := buildPriceIndex([]ModelPrice{{Pattern: "*glob-precedence-1", InputMicrosPer1M: 111}})
	embIdx := buildPriceIndex([]ModelPrice{{Pattern: "glob-precedence-1", InputMicrosPer1M: 999}})
	tbl := &PricingTable{
		defaultsIdx: &defIdx,
		embeddedIdx: &embIdx,
	}
	if p, origin := tbl.lookup("glob-precedence-1"); origin != PriceOriginBuiltIn || p.InputMicrosPer1M != 111 {
		t.Fatalf("curated glob vs embedded exact = (%+v, %d), want 111 built-in", p, origin)
	}
}

func referenceLookupSlice(entries []ModelPrice, lowerModel string, alsoExact ...string) (ModelPrice, bool) {
	for _, name := range append([]string{lowerModel}, alsoExact...) {
		for _, e := range entries {
			if strings.ToLower(e.Pattern) == name {
				return e, true
			}
		}
	}
	for _, e := range entries {
		if GlobMatch(strings.ToLower(e.Pattern), lowerModel) {
			return e, true
		}
	}
	return ModelPrice{}, false
}

func TestPricingTableIndexEquivalence(t *testing.T) {
	overrides := []ModelPrice{
		{Pattern: "Custom-VLLM-*", InputMicrosPer1M: 50_000, OutputMicrosPer1M: 100_000},
		{Pattern: "GPT-5.5", InputMicrosPer1M: 1_111_111, OutputMicrosPer1M: 2_222_222},
		{Pattern: "gpt-5.5", InputMicrosPer1M: 9_999_999, OutputMicrosPer1M: 9_999_999}, // duplicate must lose to first
	}
	fallbacks := []ModelPrice{
		{Pattern: "fallback-model", InputMicrosPer1M: 10_000, OutputMicrosPer1M: 20_000},
		{Pattern: "fallback-*", InputMicrosPer1M: 30_000, OutputMicrosPer1M: 40_000},
	}
	pt := NewPricingTableWithFallbacks(overrides, fallbacks)

	referenceLookup := func(model string) (ModelPrice, PriceOrigin) {
		m := strings.ToLower(strings.TrimSpace(model))
		if p, ok := referenceLookupSlice(overrides, m, undatedModel(m)); ok {
			return p, PriceOriginServer
		}
		if p, ok := referenceLookupSlice(curatedModelPricing, m); ok {
			return p, PriceOriginBuiltIn
		}
		if p, ok := referenceLookupSlice(embeddedModelPricing, m); ok {
			return p, PriceOriginBuiltIn
		}
		if p, ok := referenceLookupSlice(fallbacks, m, undatedModel(m)); ok {
			return p, PriceOriginServer
		}
		return ModelPrice{}, PriceOriginNone
	}

	samples := []string{
		"custom-vllm-70b",
		"gpt-5.5",
		"gpt-5.5-2026-04-23",
		"claude-sonnet-4-6",
		"us.anthropic.claude-sonnet-4-20250514-v1:0",
		"fallback-model",
		"fallback-model-2026-05-01",
		"fallback-custom",
		"unknown-local-model-xyz",
	}
	if len(embeddedModelPricing) > 0 {
		samples = append(samples, embeddedModelPricing[0].Pattern)
	}
	for _, model := range samples {
		wantP, wantOrigin := referenceLookup(model)
		gotP, gotOrigin := pt.lookup(strings.ToLower(strings.TrimSpace(model)))
		if gotOrigin != wantOrigin || !reflect.DeepEqual(gotP, wantP) {
			t.Errorf("lookup(%q) = (%+v, %d), want (%+v, %d)", model, gotP, gotOrigin, wantP, wantOrigin)
		}
		// Second call hits the cache and must match identically.
		gotP2, gotOrigin2 := pt.lookup(strings.ToLower(strings.TrimSpace(model)))
		if gotOrigin2 != wantOrigin || !reflect.DeepEqual(gotP2, wantP) {
			t.Errorf("cached lookup(%q) = (%+v, %d), want (%+v, %d)", model, gotP2, gotOrigin2, wantP, wantOrigin)
		}
	}
}

func TestPricingTableCacheBoundedUnderUnknownModels(t *testing.T) {
	pt := NewPricingTable(nil)
	for i := 0; i < 6000; i++ {
		if _, ok := pt.Lookup(fmt.Sprintf("unknown-model-%d", i)); ok {
			t.Fatalf("unexpected match for unknown-model-%d", i)
		}
	}
	pt.cacheMu.RLock()
	size := len(pt.cache)
	pt.cacheMu.RUnlock()
	if size > maxPricingMissCacheThreshold {
		t.Fatalf("miss cache grew to %d entries, want <= %d", size, maxPricingMissCacheThreshold)
	}
	if _, ok := pt.Lookup("claude-sonnet-4-6"); !ok {
		t.Fatalf("expected known model claude-sonnet-4-6 to resolve after unknown flood")
	}
	pt.cacheMu.RLock()
	_, cached := pt.cache["claude-sonnet-4-6"]
	pt.cacheMu.RUnlock()
	if !cached {
		t.Fatalf("expected priced model to still be cacheable after unknown flood")
	}
}
