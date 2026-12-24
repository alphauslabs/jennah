package services

import (
	"context"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/extension"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// billingService implements BillingService.
//
// It is registered unconditionally so the service is always enumerable by the
// entitlement classification test and always routable at the edge.
// GetFormationTokenUsage works in all deployments (including self-hosted OSS
// without a commercial billing provider). Hosted billing RPCs delegate to an
// optional extension.BillingHandler registered on appdata.Extensions, returning
// codes.Unimplemented when none is configured.
type billingService struct {
	ctx     context.Context
	appdata *app.Data

	billingpb.UnimplementedBillingServiceServer
}

// NewBilling returns the BillingService implementation.
func NewBilling(ctx context.Context, appdata *app.Data) billingpb.BillingServiceServer {
	return &billingService{ctx: ctx, appdata: appdata}
}

func (s *billingService) handler() (extension.BillingHandler, error) {
	if s.appdata == nil || s.appdata.Extensions == nil {
		return nil, status.Error(codes.Unimplemented, "Billing is not configured on this deployment.")
	}
	h := s.appdata.Extensions.BillingHandler()
	if h == nil {
		return nil, status.Error(codes.Unimplemented, "Billing is not configured on this deployment.")
	}
	return h, nil
}

func (s *billingService) ResolveMarketplaceRegistration(ctx context.Context, in *billingpb.ResolveMarketplaceRegistrationRequest) (*billingpb.ResolveMarketplaceRegistrationResponse, error) {
	h, err := s.handler()
	if err != nil {
		return nil, err
	}
	return h.ResolveMarketplaceRegistration(ctx, in)
}

func (s *billingService) BindMarketplaceRegistration(ctx context.Context, in *billingpb.BindMarketplaceRegistrationRequest) (*billingpb.BindMarketplaceRegistrationResponse, error) {
	h, err := s.handler()
	if err != nil {
		return nil, err
	}
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied,
			"Delegated credentials cannot bind a marketplace subscription. An administrator must complete this from the console.")
	}
	return h.BindMarketplaceRegistration(ctx, in)
}

func (s *billingService) SetFormationOverageCap(ctx context.Context, in *billingpb.SetFormationOverageCapRequest) (*billingpb.SetFormationOverageCapResponse, error) {
	h, err := s.handler()
	if err != nil {
		return nil, err
	}
	id, err := s.caller(ctx)
	if err != nil {
		return nil, err
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied,
			"Delegated credentials cannot change the overage limit. A root or administrator must change it while signed in.")
	}
	return h.SetFormationOverageCap(ctx, in)
}

func (s *billingService) GetBillingState(ctx context.Context, in *billingpb.GetBillingStateRequest) (*billingpb.GetBillingStateResponse, error) {
	h, err := s.handler()
	if err != nil {
		return nil, err
	}
	return h.GetBillingState(ctx, in)
}

// caller returns the verified identity the auth interceptor injected.
func (s *billingService) caller(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	return id, nil
}
