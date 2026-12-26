package services

import (
	"context"
	"errors"
	"fmt"
	"strings"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/gateway"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ListGatewayPrices returns the enterprise's own model prices, and their newest
// changes when asked for.
func (s *gatewayService) ListGatewayPrices(ctx context.Context, in *gatewaypb.ListGatewayPricesRequest) (*gatewaypb.ListGatewayPricesResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	rows, err := st.ListPrices(ctx, id.EnterpriseID)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	out := &gatewaypb.ListGatewayPricesResponse{}
	for _, p := range rows {
		out.Prices = append(out.Prices, priceToProto(p))
	}
	if !in.GetIncludeHistory() {
		return out, nil
	}
	changes, err := st.ListPriceChanges(ctx, id.EnterpriseID, gatewaystore.MaxPriceChangesPageSize)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	for _, c := range changes {
		change := &gatewaypb.GatewayPriceChange{
			ChangeId:  c.ChangeID,
			Pattern:   c.Pattern,
			ChangedBy: c.ChangedBy,
			ChangedAt: timestamppb.New(c.ChangedAt),
		}
		if c.Before != nil {
			change.Before = priceTermsToProto(*c.Before)
		}
		if c.After != nil {
			change.After = priceTermsToProto(*c.After)
		}
		out.History = append(out.History, change)
	}
	return out, nil
}

// SetGatewayPrice creates or replaces the enterprise's price for one model name
// or pattern.
func (s *gatewayService) SetGatewayPrice(ctx context.Context, in *gatewaypb.SetGatewayPriceRequest) (*gatewaypb.SetGatewayPriceResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot modify gateway prices.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	terms, err := priceTermsFromProto(in.GetTerms())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	saved, err := st.SetPrice(ctx, gatewaystore.Price{
		EnterpriseID: id.EnterpriseID,
		Pattern:      in.GetPattern(),
		Terms:        terms,
		UpdatedBy:    id.UserID,
	})
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidatePrices(id.EnterpriseID)
	return &gatewaypb.SetGatewayPriceResponse{Price: priceToProto(saved)}, nil
}

// DeleteGatewayPrice deletes the enterprise's price for one model name or
// pattern, so the server's price, if any, applies again.
func (s *gatewayService) DeleteGatewayPrice(ctx context.Context, in *gatewaypb.DeleteGatewayPriceRequest) (*gatewaypb.DeleteGatewayPriceResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot delete gateway prices.")
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.GetPattern()) == "" {
		return nil, status.Error(codes.InvalidArgument, "pattern is required")
	}
	deleted, err := st.DeletePrice(ctx, id.EnterpriseID, in.GetPattern(), id.UserID)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	s.invalidatePrices(id.EnterpriseID)
	return &gatewaypb.DeleteGatewayPriceResponse{Deleted: deleted}, nil
}

// ResolveGatewayPrice returns the price one model gets in the caller's
// enterprise. It reads the store rather than the gateway's cache, so that it
// shows a change made on any node.
func (s *gatewayService) ResolveGatewayPrice(ctx context.Context, in *gatewaypb.ResolveGatewayPriceRequest) (*gatewaypb.ResolveGatewayPriceResponse, error) {
	id, err := callerIdentity(ctx)
	if err != nil {
		return nil, err
	}
	st, err := s.requireStore()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.GetModel()) == "" {
		return nil, status.Error(codes.InvalidArgument, "model is required")
	}
	rows, err := st.ListPrices(ctx, id.EnterpriseID)
	if err != nil {
		return nil, mapGatewayStoreErr(err)
	}
	table := s.serverPricingTable()
	price, origin := gateway.NewEnterprisePrices(table, rows).Lookup(in.GetModel())
	if origin == gateway.PriceOriginNone {
		return &gatewaypb.ResolveGatewayPriceResponse{}, nil
	}
	out := &gatewaypb.ResolveGatewayPriceResponse{
		Priced:  true,
		Pattern: price.Pattern,
		Terms:   priceTermsToProto(price.Terms()),
	}
	switch origin {
	case gateway.PriceOriginEnterprise:
		out.Source = gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_ENTERPRISE
		if server, ok := table.Lookup(in.GetModel()); ok {
			out.ServerTerms = priceTermsToProto(server.Terms())
		}
	case gateway.PriceOriginServer:
		out.Source = gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_SERVER
	case gateway.PriceOriginBuiltIn:
		out.Source = gatewaypb.GatewayPriceSource_GATEWAY_PRICE_SOURCE_BUILT_IN
	}
	return out, nil
}

func (s *gatewayService) serverPricingTable() *gateway.PricingTable {
	if s.appdata != nil && s.appdata.GatewayServer != nil {
		return s.appdata.GatewayServer.Prices().Table()
	}
	return s.resolvedConfig().PricingTable()
}

func (s *gatewayService) invalidatePrices(enterpriseID string) {
	if s.appdata == nil {
		return
	}
	if s.appdata.GatewayServer != nil {
		s.appdata.GatewayServer.Prices().Invalidate(enterpriseID)
	}
	s.publishInvalidation("prices", enterpriseID, "")
}

func priceToProto(p gatewaystore.Price) *gatewaypb.GatewayPrice {
	return &gatewaypb.GatewayPrice{
		Pattern:   p.Pattern,
		Terms:     priceTermsToProto(p.Terms),
		UpdatedBy: p.UpdatedBy,
		CreatedAt: timestamppb.New(p.CreatedAt),
		UpdatedAt: timestamppb.New(p.UpdatedAt),
	}
}

func priceTermsToProto(t gatewaystore.PriceTerms) *gatewaypb.GatewayPriceTerms {
	out := &gatewaypb.GatewayPriceTerms{Rates: &gatewaypb.GatewayPriceRates{
		InputMicrosPerMillion:           &t.InputMicrosPer1M,
		OutputMicrosPerMillion:          &t.OutputMicrosPer1M,
		CachedInputMicrosPerMillion:     t.CachedInputMicrosPer1M,
		CacheWriteInputMicrosPerMillion: t.CacheWriteInputMicrosPer1M,
	}}
	if t.LongAboveInputTokens > 0 {
		out.LongContextAboveTokens = t.LongAboveInputTokens
		out.LongContextRates = &gatewaypb.GatewayPriceRates{
			InputMicrosPerMillion:           &t.LongInputMicrosPer1M,
			OutputMicrosPerMillion:          &t.LongOutputMicrosPer1M,
			CachedInputMicrosPerMillion:     t.LongCachedInputMicrosPer1M,
			CacheWriteInputMicrosPerMillion: t.LongCacheWriteInputMicrosPer1M,
		}
	}
	return out
}

// priceTermsFromProto checks what the stored form cannot express: a rate that
// was left out, which must not turn into a free model.
func priceTermsFromProto(in *gatewaypb.GatewayPriceTerms) (gatewaystore.PriceTerms, error) {
	var t gatewaystore.PriceTerms
	if err := requireRates("terms.rates", in.GetRates()); err != nil {
		return t, err
	}
	t.InputMicrosPer1M = in.GetRates().GetInputMicrosPerMillion()
	t.OutputMicrosPer1M = in.GetRates().GetOutputMicrosPerMillion()
	t.CachedInputMicrosPer1M = in.GetRates().GetCachedInputMicrosPerMillion()
	t.CacheWriteInputMicrosPer1M = in.GetRates().GetCacheWriteInputMicrosPerMillion()

	long := in.GetLongContextRates()
	if (long != nil) != (in.GetLongContextAboveTokens() != 0) {
		return t, errors.New("terms.long_context_rates and terms.long_context_above_tokens must be set together")
	}
	if long != nil {
		if err := requireRates("terms.long_context_rates", long); err != nil {
			return t, err
		}
		t.LongAboveInputTokens = in.GetLongContextAboveTokens()
		t.LongInputMicrosPer1M = long.GetInputMicrosPerMillion()
		t.LongOutputMicrosPer1M = long.GetOutputMicrosPerMillion()
		t.LongCachedInputMicrosPer1M = long.GetCachedInputMicrosPerMillion()
		t.LongCacheWriteInputMicrosPer1M = long.GetCacheWriteInputMicrosPerMillion()
	}
	return t, nil
}

func requireRates(field string, r *gatewaypb.GatewayPriceRates) error {
	if r == nil || r.InputMicrosPerMillion == nil || r.OutputMicrosPerMillion == nil {
		return fmt.Errorf("%s needs both an input and an output rate (0 means free)", field)
	}
	return nil
}
