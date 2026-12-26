package services

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func priceRates(in, out, cached, cacheWrite int64) *gatewaypb.GatewayPriceRates {
	return &gatewaypb.GatewayPriceRates{
		InputMicrosPerMillion:           &in,
		OutputMicrosPerMillion:          &out,
		CachedInputMicrosPerMillion:     cached,
		CacheWriteInputMicrosPerMillion: cacheWrite,
	}
}

func TestGatewayServicePrices(t *testing.T) {
	st := newFakeGatewayStore()
	cfg := app.Config{Gateway: &app.GatewayConfig{Enabled: true, ModelPricing: []app.GatewayModelPriceConfig{
		{Pattern: "srv-*", InputMicrosPer1M: 5, LongContext: &app.GatewayLongContextPriceConfig{AboveInputTokens: 10, InputMicrosPer1M: 6}},
	}}}
	resolved, err := cfg.ResolveGateway()
	if err != nil {
		t.Fatalf("ResolveGateway: %v", err)
	}
	// A long cache, so that only the service's invalidation can refresh it.
	gwSrv, err := gateway.NewServer(gateway.Config{Store: st, Prices: gateway.NewPriceSource(gateway.PriceSourceConfig{
		Table: resolved.PricingTable(), Store: st, CacheTTL: time.Hour,
	})})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gwSrv.Close()
	svc := NewGateway(context.Background(), &app.Data{
		Config:       cfg,
		GatewayStore: st, GatewayServer: gwSrv,
	})
	as := func(ent string, viaKey bool) context.Context {
		return authctx.With(context.Background(), &authctx.Identity{UserID: "u-" + ent, EnterpriseID: ent, ViaAPIKey: viaKey})
	}
	admin, other, apiKey := as("ent-1", false), as("ent-2", false), as("ent-1", true)
	full := &gatewaypb.GatewayPriceTerms{Rates: priceRates(1, 2, 3, 8), LongContextRates: priceRates(4, 5, 6, 9), LongContextAboveTokens: 7}
	recorded := func(model string) int64 {
		t.Helper()
		p, err := gwSrv.Prices().For(context.Background(), "ent-1")
		if err != nil {
			t.Fatal(err)
		}
		micros, _ := p.Compute(model, 1_000_000, 0, 0)
		return micros
	}

	if _, err := svc.SetGatewayPrice(apiKey, &gatewaypb.SetGatewayPriceRequest{Pattern: "m", Terms: full}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("API key set = %v", err)
	}
	if _, err := svc.DeleteGatewayPrice(apiKey, &gatewaypb.DeleteGatewayPriceRequest{Pattern: "m"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("API key delete = %v", err)
	}
	one := int64(1)
	for name, terms := range map[string]*gatewaypb.GatewayPriceTerms{
		"none":                {},
		"no output":           {Rates: &gatewaypb.GatewayPriceRates{InputMicrosPerMillion: &one}},
		"no input":            {Rates: &gatewaypb.GatewayPriceRates{OutputMicrosPerMillion: &one}},
		"negative":            {Rates: priceRates(-1, 0, 0, 0)},
		"neg cache write":     {Rates: priceRates(1, 1, 0, -1)},
		"cache write too big": {Rates: priceRates(1, 1, 0, gatewaystore.MaxPriceMicrosPer1M+1)},
		"threshold only":      {Rates: priceRates(1, 1, 0, 0), LongContextAboveTokens: 5},
		"long rates only":     {Rates: priceRates(1, 1, 0, 0), LongContextRates: priceRates(1, 1, 0, 0)},
		"long without output": {Rates: priceRates(1, 1, 0, 0), LongContextAboveTokens: 5, LongContextRates: &gatewaypb.GatewayPriceRates{InputMicrosPerMillion: &one}},
	} {
		if _, err := svc.SetGatewayPrice(admin, &gatewaypb.SetGatewayPriceRequest{Pattern: "m", Terms: terms}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: set = %v, want InvalidArgument", name, err)
		}
	}
	if len(st.prices["ent-1"]) != 0 {
		t.Fatalf("refused calls stored %v", st.prices["ent-1"])
	}

	// Every rate makes the round trip, and the gateway uses it at once.
	if got := recorded("srv-a"); got != 6 {
		t.Fatalf("server price charged %d, want 6", got)
	}
	set, err := svc.SetGatewayPrice(admin, &gatewaypb.SetGatewayPriceRequest{Pattern: "SRV-a", Terms: full})
	if err != nil || set.GetPrice().GetPattern() != "srv-a" || set.GetPrice().GetUpdatedBy() != "u-ent-1" || !proto.Equal(set.GetPrice().GetTerms(), full) {
		t.Fatalf("SetGatewayPrice = %v, %v", set, err)
	}
	if got := recorded("srv-a"); got != 4 {
		t.Errorf("after set charged %d, want 4", got)
	}

	resolve := func(ctx context.Context, model string) *gatewaypb.ResolveGatewayPriceResponse {
		t.Helper()
		r, err := svc.ResolveGatewayPrice(ctx, &gatewaypb.ResolveGatewayPriceRequest{Model: model})
		if err != nil {
			t.Fatalf("Resolve %s: %v", model, err)
		}
		return r
	}
	r := resolve(admin, "srv-a")
	if !r.GetPriced() || r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE || !proto.Equal(r.GetTerms(), full) ||
		r.GetServerTerms().GetRates().GetInputMicrosPerMillion() != 5 || r.GetServerTerms().GetLongContextRates().GetInputMicrosPerMillion() != 6 {
		t.Errorf("enterprise price = %v", r)
	}
	if r := resolve(other, "srv-a"); r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER || r.GetPattern() != "srv-*" || r.GetServerTerms() != nil {
		t.Errorf("server price = %v", r)
	}
	if r := resolve(admin, "claude-opus-5-5"); r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_BUILT_IN || r.GetTerms().GetRates().GetInputMicrosPerMillion() != 4_000_000 {
		t.Errorf("built-in price = %v", r)
	}
	if r := resolve(admin, "nope"); !proto.Equal(r, &gatewaypb.ResolveGatewayPriceResponse{}) {
		t.Errorf("no price = %v", r)
	}
	if _, err := svc.ResolveGatewayPrice(admin, &gatewaypb.ResolveGatewayPriceRequest{Model: " "}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("blank model = %v", err)
	}

	if del, err := svc.DeleteGatewayPrice(other, &gatewaypb.DeleteGatewayPriceRequest{Pattern: "srv-a"}); err != nil || del.GetDeleted() {
		t.Errorf("another enterprise's delete = %v, %v", del, err)
	}
	if del, err := svc.DeleteGatewayPrice(admin, &gatewaypb.DeleteGatewayPriceRequest{Pattern: "srv-a"}); err != nil || !del.GetDeleted() {
		t.Errorf("delete = %v, %v", del, err)
	}
	if got := recorded("srv-a"); got != 6 {
		t.Errorf("after delete charged %d, want 6", got)
	}

	list, err := svc.ListGatewayPrices(admin, &gatewaypb.ListGatewayPricesRequest{})
	if err != nil || len(list.GetPrices()) != 0 || len(list.GetHistory()) != 0 {
		t.Errorf("list = %v, %v", list, err)
	}
	list, err = svc.ListGatewayPrices(admin, &gatewaypb.ListGatewayPricesRequest{IncludeHistory: true})
	if h := list.GetHistory(); err != nil || len(h) != 2 || h[0].GetAfter() != nil || !proto.Equal(h[0].GetBefore(), full) ||
		h[1].GetBefore() != nil || !proto.Equal(h[1].GetAfter(), full) || h[0].GetChangedBy() != "u-ent-1" {
		t.Errorf("history = %v, %v", list, err)
	}
	if list, err := svc.ListGatewayPrices(other, &gatewaypb.ListGatewayPricesRequest{IncludeHistory: true}); err != nil || len(list.GetHistory()) != 0 {
		t.Errorf("another enterprise's history = %v, %v", list, err)
	}
	if err := mapGatewayStoreErr(errors.Join(gatewaystore.ErrPriceLimit)); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("price limit = %v", err)
	}
}

type testAtomicCatalog struct {
	snap atomic.Pointer[extension.GatewayPriceSnapshot]
}

func (c *testAtomicCatalog) set(s extension.GatewayPriceSnapshot) {
	cp := s
	c.snap.Store(&cp)
}

func (c *testAtomicCatalog) Snapshot() extension.GatewayPriceSnapshot {
	if p := c.snap.Load(); p != nil {
		return *p
	}
	return extension.GatewayPriceSnapshot{}
}

func TestResolveGatewayPriceUsesLiveCatalog(t *testing.T) {
	st := newFakeGatewayStore()
	cat := &testAtomicCatalog{}
	cat.set(extension.GatewayPriceSnapshot{
		Version: "v1",
		Overrides: []extension.GatewayPriceEntry{
			{Pattern: "gpt-6.2-sol", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 123, OutputMicrosPer1M: 456}},
		},
		Fallbacks: []extension.GatewayPriceEntry{
			{Pattern: "ext.fallback-1", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 700, OutputMicrosPer1M: 800}},
		},
	})
	gwSrv, err := gateway.NewServer(gateway.Config{
		Store: st,
		Prices: gateway.NewPriceSource(gateway.PriceSourceConfig{
			Catalog:  cat,
			Store:    st,
			CacheTTL: time.Hour,
		}),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gwSrv.Close()

	svc := NewGateway(context.Background(), &app.Data{
		Config:        app.Config{Gateway: &app.GatewayConfig{Enabled: true}},
		GatewayStore:  st,
		GatewayServer: gwSrv,
	})
	admin := authctx.With(context.Background(), &authctx.Identity{UserID: "u1", EnterpriseID: "ent-1"})

	r, err := svc.ResolveGatewayPrice(admin, &gatewaypb.ResolveGatewayPriceRequest{Model: "gpt-6.2-sol"})
	if err != nil {
		t.Fatalf("Resolve override: %v", err)
	}
	if !r.GetPriced() || r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER || r.GetTerms().GetRates().GetInputMicrosPerMillion() != 123 {
		t.Fatalf("override resolve = %+v, want SERVER 123", r)
	}

	r, err = svc.ResolveGatewayPrice(admin, &gatewaypb.ResolveGatewayPriceRequest{Model: "ext.fallback-1"})
	if err != nil {
		t.Fatalf("Resolve fallback: %v", err)
	}
	if !r.GetPriced() || r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER || r.GetTerms().GetRates().GetInputMicrosPerMillion() != 700 {
		t.Fatalf("fallback resolve = %+v, want SERVER 700", r)
	}

	cat.set(extension.GatewayPriceSnapshot{
		Version: "v2",
		Fallbacks: []extension.GatewayPriceEntry{
			{Pattern: "ext.fallback-1", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 999, OutputMicrosPer1M: 1111}},
		},
	})
	r, err = svc.ResolveGatewayPrice(admin, &gatewaypb.ResolveGatewayPriceRequest{Model: "ext.fallback-1"})
	if err != nil {
		t.Fatalf("Resolve fallback v2: %v", err)
	}
	if r.GetTerms().GetRates().GetInputMicrosPerMillion() != 999 || r.GetSource() != gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER {
		t.Fatalf("fallback v2 resolve = %+v, want SERVER 999", r)
	}
}
