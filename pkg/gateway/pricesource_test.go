package gateway

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/token"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
)

func entPrice(pattern string, input int64) gatewaystore.Price {
	return gatewaystore.Price{Pattern: pattern, Terms: gatewaystore.PriceTerms{InputMicrosPer1M: input}}
}

func TestEnterprisePriceLookupOrder(t *testing.T) {
	table := NewPricingTable([]ModelPrice{
		{Pattern: "server-model", InputMicrosPer1M: 900},
		{Pattern: "gpt-5.5", InputMicrosPer1M: 901},
		{Pattern: "shared", InputMicrosPer1M: 902},
	})
	e := NewEnterprisePrices(table, []gatewaystore.Price{
		entPrice("gemini-*", 1),
		entPrice("*", 99), // refused when set; ranked last if it ever exists
		entPrice("gemini-4-*", 2),
		entPrice("gemini-4-neon", 3),
		entPrice("*-4-neon-x*", 4),
		entPrice("gemini-4-neon-2026-11-02", 5),
		entPrice("shared", 6),
		entPrice("b-*-z", 7),
		entPrice("a*b-z", 8),
	})
	noCatchAll := NewEnterprisePrices(table, []gatewaystore.Price{entPrice("shared", 6), entPrice("gemini-4-neon", 3)})
	for _, tc := range []struct {
		prices *EnterprisePrices
		model  string
		input  int64
		origin PriceOrigin
	}{
		{e, " Gemini-4-Neon ", 3, PriceOriginEnterprise},
		{e, "gemini-4-neon-2026-11-02", 5, PriceOriginEnterprise},
		{e, "gemini-4-neon-20261103", 3, PriceOriginEnterprise},
		{e, "gemini-4-neon@20261103", 3, PriceOriginEnterprise},
		{e, "gemini-4-neon-lite", 2, PriceOriginEnterprise},
		{e, "gemini-4-neon-xl", 4, PriceOriginEnterprise},
		{e, "gemini-3.8-flash", 1, PriceOriginEnterprise},
		{e, "anything", 99, PriceOriginEnterprise},
		{noCatchAll, "shared", 6, PriceOriginEnterprise},
		{noCatchAll, "server-model", 900, PriceOriginServer},
		{noCatchAll, "gpt-5.5-2026-04-23", 901, PriceOriginServer},
		{noCatchAll, "gpt-6.2-sol", 2_000_000, PriceOriginBuiltIn},
		{noCatchAll, "gemini-4-neon-lite", 0, PriceOriginNone},
		{noCatchAll, " ", 0, PriceOriginNone},
	} {
		p, origin := tc.prices.Lookup(tc.model)
		if p.InputMicrosPer1M != tc.input || origin != tc.origin {
			t.Errorf("Lookup(%q) = %d from %d, want %d from %d", tc.model, p.InputMicrosPer1M, origin, tc.input, tc.origin)
		}
	}
}

func TestEnterprisePriceTermsAreCharged(t *testing.T) {
	e := NewEnterprisePrices(NewPricingTable(nil), []gatewaystore.Price{
		{Pattern: "m", Terms: gatewaystore.PriceTerms{
			InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 2_000_000, CachedInputMicrosPer1M: 100_000,
			LongAboveInputTokens: 1000, LongInputMicrosPer1M: 3_000_000, LongOutputMicrosPer1M: 4_000_000, LongCachedInputMicrosPer1M: 500_000,
		}},
		{Pattern: "free"},
	})
	for _, tc := range []struct {
		model           string
		in, out, cached int64
		want            int64
		status          gatewaystore.PricingStatus
	}{
		{"m", 1000, 10, 100, 900 + 20 + 10, gatewaystore.PricingPriced},
		{"m", 1001, 10, 101, 2700 + 40 + 50, gatewaystore.PricingPriced},
		{"free", 1000, 1000, 0, 0, gatewaystore.PricingPriced},
		{"other", 1000, 0, 0, 0, gatewaystore.PricingUnpriced},
		{"m", 0, 0, 0, 0, gatewaystore.PricingNotApplicable},
	} {
		if got, st := e.Compute(tc.model, tc.in, tc.out, tc.cached); got != tc.want || st != tc.status {
			t.Errorf("Compute(%q, %d, %d, %d) = (%d, %s), want (%d, %s)", tc.model, tc.in, tc.out, tc.cached, got, st, tc.want, tc.status)
		}
	}
}

// One price source serves the refusal and the recorded cost, for one enterprise
// at a time, and a change reaches both without a restart.
// spanStore keeps the events of exported spans apart from the denials that the
// server records in the background.
type spanStore struct {
	*memGatewayStore
	spans []gatewaystore.Event
}

func (s *spanStore) RecordEvent(_ context.Context, ev gatewaystore.Event, _ bool) (bool, error) {
	s.spans = append(s.spans, ev)
	return true, nil
}

func TestEnterprisePricesInCheckAndRecordedCost(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	st := newMemGatewayStore()
	raw := map[string]string{"ent-a": "jennah_sk_unpriced_1", "ent-b": "jennah_sk_unpriced_2"}
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{}}
	for ent, r := range raw {
		keys.byHash[token.HashAPIKey(r)] = &authstore.ResolvedAPIKey{KeyID: "key-" + ent, EnterpriseID: ent, CreatedByUserID: "u", Tier: "paid"}
		st.budgets[ent] = []gatewaystore.BudgetWithUsage{{Budget: gatewaystore.Budget{EnterpriseID: ent, BudgetID: "b1",
			ScopeKind: gatewaystore.ScopeEnterprise, Period: gatewaystore.PeriodMonthly, MaxUSDMicros: 50_000_000, Enabled: true}}}
	}
	clock := func() time.Time { return now }
	prices := NewPriceSource(PriceSourceConfig{Store: st, CacheTTL: 5 * time.Second, Now: clock})
	srv, err := NewServer(Config{Signer: testSigner(t), Keys: keys, Store: st, Prices: prices, Now: clock, Policy: PolicySet{DefaultEffect: EffectAllow}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	spans := &spanStore{memGatewayStore: st}
	rec := NewOTLPReceiver(OTLPConfig{Store: spans, Prices: srv.Prices(), Now: clock})

	check := func(ent, model string) (typev3.StatusCode, string) {
		t.Helper()
		resp, err := srv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer " + raw[ent]}, `{"model":"`+model+`"}`))
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		return resp.GetDeniedResponse().GetStatus().GetCode(), resp.GetDeniedResponse().GetBody()
	}
	export := func(ent string, attrs ...*commonpb.KeyValue) (*gatewaystore.Event, int64) {
		t.Helper()
		before := len(spans.spans)
		resp, err := rec.Export(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
			Spans: []*tracepb.Span{{Attributes: append(attrs, strAttr(HeaderOrgID, ent))}}}}}}})
		if err != nil {
			t.Fatalf("Export: %v", err)
		}
		if len(spans.spans) == before {
			return nil, resp.GetPartialSuccess().GetRejectedSpans()
		}
		return &spans.spans[len(spans.spans)-1], resp.GetPartialSuccess().GetRejectedSpans()
	}
	usage := func(model string) []*commonpb.KeyValue {
		return []*commonpb.KeyValue{strAttr("gen_ai.response.model", model), intAttr("gen_ai.usage.input_tokens", 1_000_000)}
	}

	if code, body := check("ent-a", "new-model"); code != typev3.StatusCode_Forbidden || !strings.Contains(body, "jnh gateway prices set") {
		t.Fatalf("unpriced model: %v %s", code, body)
	}
	st.prices["ent-a"] = []gatewaystore.Price{entPrice("new-model", 7), entPrice("gpt-6.2-sol", 5)}
	if code, _ := check("ent-a", "new-model"); code != typev3.StatusCode_Forbidden {
		t.Fatalf("cached prices were not used: %v", code)
	}
	now = now.Add(5 * time.Second)
	if code, body := check("ent-a", "new-model"); code != 0 {
		t.Fatalf("priced model refused after the cache expired: %s", body)
	}
	if code, _ := check("ent-b", "new-model"); code != typev3.StatusCode_Forbidden {
		t.Fatalf("ent-b used the price of ent-a: %v", code)
	}
	for _, tc := range []struct {
		ent, model string
		micros     int64
		status     gatewaystore.PricingStatus
	}{
		{"ent-a", "new-model", 7, gatewaystore.PricingPriced},
		{"ent-a", "gpt-6.2-sol", 5, gatewaystore.PricingPriced},
		{"ent-b", "gpt-6.2-sol", 4_000_000, // the list price for a long prompt
			gatewaystore.PricingPriced},
		{"ent-b", "new-model", 0, gatewaystore.PricingUnpriced},
	} {
		if ev, _ := export(tc.ent, usage(tc.model)...); ev == nil || ev.USDMicros != tc.micros || ev.PricingStatus != tc.status {
			t.Errorf("%s %s recorded %+v, want %d %s", tc.ent, tc.model, ev, tc.micros, tc.status)
		}
	}

	// A change on this node needs no wait.
	st.prices["ent-a"] = []gatewaystore.Price{entPrice("new-model", 9)}
	prices.Invalidate("ent-a")
	if ev, _ := export("ent-a", usage("new-model")...); ev == nil || ev.USDMicros != 9 {
		t.Errorf("after Invalidate recorded %+v, want 9", ev)
	}

	// Prices that cannot be read: refuse and reject, and only where they matter.
	st.priceErr = errors.New("down")
	prices.Invalidate("ent-a")
	if code, body := check("ent-a", "gpt-6.2-sol"); code != typev3.StatusCode_ServiceUnavailable {
		t.Errorf("check without prices: %v %s", code, body)
	}
	if ev, rejected := export("ent-a", usage("gpt-6.2-sol")...); ev != nil || rejected != 1 {
		t.Errorf("recorded %+v with %d rejected, want nothing recorded and 1 rejected", ev, rejected)
	}
	if ev, rejected := export("ent-a", strAttr("mcp.tool.name", "search")); ev == nil || rejected != 0 || ev.PricingStatus != gatewaystore.PricingNotApplicable {
		t.Errorf("tool call recorded %+v with %d rejected", ev, rejected)
	}
	tokenCap := &st.budgets["ent-a"][0].Budget
	tokenCap.MaxUSDMicros, tokenCap.MaxTokens = 0, 1_000_000_000
	srv.InvalidateEnterprise("ent-a")
	if code, body := check("ent-a", "gpt-6.2-sol"); code != 0 {
		t.Errorf("check without a USD budget needs no prices: %v %s", code, body)
	}
}

type atomicPriceCatalog struct {
	snap atomic.Pointer[extension.GatewayPriceSnapshot]
}

func (c *atomicPriceCatalog) set(s extension.GatewayPriceSnapshot) {
	cp := s
	c.snap.Store(&cp)
}

func (c *atomicPriceCatalog) Snapshot() extension.GatewayPriceSnapshot {
	if p := c.snap.Load(); p != nil {
		return *p
	}
	return extension.GatewayPriceSnapshot{}
}

func TestGatewayPriceCatalogPrecedenceAndLiveReload(t *testing.T) {
	ctx := context.Background()
	cat := &atomicPriceCatalog{}
	cat.set(extension.GatewayPriceSnapshot{
		Version: "v1",
		Overrides: []extension.GatewayPriceEntry{
			{Pattern: "op-model", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 111}},
			{Pattern: "gpt-6.2-sol", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 222}},
			{Pattern: "ent-model", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 333}},
			// Invalid entries must be skipped without corrupting valid ones.
			{Pattern: "*", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 1}},
			{Pattern: "neg-model", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: -5}},
			{Pattern: "over-model", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: gatewaystore.MaxPriceMicrosPer1M + 1}},
			{Pattern: "bad-long", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 10, LongInputMicrosPer1M: 20}},
		},
		Fallbacks: []extension.GatewayPriceEntry{
			// Must not shadow built-in defaults.
			{Pattern: "claude-opus-5-5", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 999}},
			// Must price a model absent from built-in defaults.
			{Pattern: "vendor.extra-1", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 444, OutputMicrosPer1M: 555}},
		},
	})

	st := newMemGatewayStore()
	st.prices["ent-a"] = []gatewaystore.Price{entPrice("ent-model", 100)}
	st.budgets["ent-a"] = []gatewaystore.BudgetWithUsage{{Budget: gatewaystore.Budget{
		EnterpriseID: "ent-a", BudgetID: "b1", ScopeKind: gatewaystore.ScopeEnterprise,
		Period: gatewaystore.PeriodMonthly, MaxUSDMicros: 50_000_000, Enabled: true,
	}}}
	rawKey := "jennah_sk_catalog_1"
	keys := &fakeKeys{byHash: map[string]*authstore.ResolvedAPIKey{
		token.HashAPIKey(rawKey): {KeyID: "k1", EnterpriseID: "ent-a", CreatedByUserID: "u", Tier: "paid"},
	}}
	// Long TTL ensures only a catalog version bump triggers a reload.
	prices := NewPriceSource(PriceSourceConfig{
		Table:    NewPricingTable([]ModelPrice{{Pattern: "op-model", InputMicrosPer1M: 50}}),
		Catalog:  cat,
		Store:    st,
		CacheTTL: time.Hour,
	})
	srv, err := NewServer(Config{Signer: testSigner(t), Keys: keys, Store: st, Prices: prices, Policy: PolicySet{DefaultEffect: EffectAllow}})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer srv.Close()
	spans := &spanStore{memGatewayStore: st}
	rec := NewOTLPReceiver(OTLPConfig{Store: spans, Prices: srv.Prices()})

	// Precedence checks against ent-a.
	ep, err := prices.For(ctx, "ent-a")
	if err != nil {
		t.Fatalf("For: %v", err)
	}
	for _, tc := range []struct {
		model  string
		input  int64
		origin PriceOrigin
	}{
		{"ent-model", 100, PriceOriginEnterprise},
		{"op-model", 50, PriceOriginServer},
		{"gpt-6.2-sol", 222, PriceOriginServer},
		{"claude-opus-5-5", 4_000_000, PriceOriginBuiltIn},
		{"vendor.extra-1", 444, PriceOriginServer},
		{"vendor.extra-1-2026-01-02", 444, PriceOriginServer},
		{"neg-model", 0, PriceOriginNone},
		{"over-model", 0, PriceOriginNone},
		{"bad-long", 0, PriceOriginNone},
		{"unlisted-model", 0, PriceOriginNone},
	} {
		p, origin := ep.Lookup(tc.model)
		if p.InputMicrosPer1M != tc.input || origin != tc.origin {
			t.Errorf("Lookup(%q) = (%d, %d), want (%d, %d)", tc.model, p.InputMicrosPer1M, origin, tc.input, tc.origin)
		}
	}

	// Same version must reuse the compiled table pointer (no-op fast path).
	t1 := prices.Table()
	t2 := prices.Table()
	if t1 != t2 {
		t.Fatalf("expected identical *PricingTable pointer when version is unchanged")
	}

	// ext_authz admits vendor.extra-1 and refuses vendor.extra-2.
	check := func(model string) typev3.StatusCode {
		t.Helper()
		resp, err := srv.Check(ctx, makeCheckReq("POST", "/v1/chat/completions",
			map[string]string{"authorization": "Bearer " + rawKey}, `{"model":"`+model+`"}`))
		if err != nil {
			t.Fatalf("Check(%s): %v", model, err)
		}
		return resp.GetDeniedResponse().GetStatus().GetCode()
	}
	if code := check("vendor.extra-1"); code != 0 {
		t.Fatalf("vendor.extra-1 refused: %v", code)
	}
	if code := check("vendor.extra-2"); code != typev3.StatusCode_Forbidden {
		t.Fatalf("vendor.extra-2 = %v, want 403", code)
	}

	// Bump catalog version: ext_authz and OTLP must reflect changes immediately.
	cat.set(extension.GatewayPriceSnapshot{
		Version: "v2",
		Fallbacks: []extension.GatewayPriceEntry{
			{Pattern: "vendor.extra-1", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 888, OutputMicrosPer1M: 999}},
			{Pattern: "vendor.extra-2", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 777, OutputMicrosPer1M: 111}},
		},
	})
	if prices.Table() == t1 {
		t.Fatalf("expected new *PricingTable pointer after version bump")
	}
	if code := check("vendor.extra-2"); code != 0 {
		t.Fatalf("vendor.extra-2 refused after version bump: %v", code)
	}
	_, err = rec.Export(ctx, &coltracepb.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{ScopeSpans: []*tracepb.ScopeSpans{{
		Spans: []*tracepb.Span{{Attributes: []*commonpb.KeyValue{
			strAttr(HeaderOrgID, "ent-a"),
			strAttr("gen_ai.response.model", "vendor.extra-1"),
			intAttr("gen_ai.usage.input_tokens", 1_000_000),
		}}},
	}}}}})
	if err != nil {
		t.Fatalf("Export: %v", err)
	}
	if got := spans.spans[len(spans.spans)-1]; got.USDMicros != 888 || got.PricingStatus != gatewaystore.PricingPriced {
		t.Fatalf("OTLP recorded %+v, want 888 priced", got)
	}

	// Store == nil also observes live reloads.
	noStore := NewPriceSource(PriceSourceConfig{Catalog: cat})
	if p, ok := noStore.Table().Lookup("vendor.extra-2"); !ok || p.InputMicrosPer1M != 777 {
		t.Fatalf("no-store v2 lookup = (%+v, %v), want 777", p, ok)
	}
	epNoStore, err := noStore.For(ctx, "any")
	if err != nil {
		t.Fatalf("no-store For: %v", err)
	}
	if p, origin := epNoStore.Lookup("vendor.extra-2"); origin != PriceOriginServer || p.InputMicrosPer1M != 777 {
		t.Fatalf("no-store For lookup = (%+v, %d), want 777 server", p, origin)
	}
	cat.set(extension.GatewayPriceSnapshot{
		Version: "v3",
		Fallbacks: []extension.GatewayPriceEntry{
			{Pattern: "vendor.extra-2", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 123}},
		},
	})
	epNoStore, _ = noStore.For(ctx, "any")
	if p, origin := epNoStore.Lookup("vendor.extra-2"); origin != PriceOriginServer || p.InputMicrosPer1M != 123 {
		t.Fatalf("no-store v3 For lookup = (%+v, %d), want 123 server", p, origin)
	}
}
