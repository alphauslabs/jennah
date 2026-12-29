package services

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const dnsLookupTimeout = 5 * time.Second

// TXTLookup resolves DNS TXT records for domain ownership verification.
type TXTLookup interface {
	LookupTXT(ctx context.Context, name string) ([]string, error)
}

func (s *service) resolver() TXTLookup {
	if s.txtLookup != nil {
		return s.txtLookup
	}
	return net.DefaultResolver
}

func enterpriseDomainProto(d *authstore.EnterpriseDomain) *authpb.EnterpriseDomain {
	if d == nil {
		return nil
	}
	out := &authpb.EnterpriseDomain{
		DomainId:     d.DomainID,
		EnterpriseId: d.EnterpriseID,
		Domain:       d.Domain,
		Status:       d.Status,
		TxtHost:      authstore.DomainTXTHost(d.Domain),
	}
	if d.Status == authstore.DomainStatusPending {
		out.TxtValue = authstore.DomainTXTValue(d.VerificationToken)
	}
	if !d.VerifiedAt.IsZero() {
		out.VerifiedAt = timestamppb.New(d.VerifiedAt)
	}
	if !d.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(d.CreatedAt)
	}
	return out
}

// verifyDomainTXT checks _jennah-verify.<domain> for an exact TXT match.
// Never returns raw resolver errors or internal DNS server addresses.
func verifyDomainTXT(ctx context.Context, lookup TXTLookup, domain, token string) error {
	host := authstore.DomainTXTHost(domain)
	want := authstore.DomainTXTValue(token)

	lctx, cancel := context.WithTimeout(ctx, dnsLookupTimeout)
	defer cancel()

	records, err := lookup.LookupTXT(lctx, host)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return status.Errorf(codes.FailedPrecondition,
				"No DNS TXT record was found at %s. Publish TXT value %q and retry verification.", host, want)
		}
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &dnsErr) && dnsErr.Timeout()) {
			return status.Errorf(codes.FailedPrecondition,
				"DNS lookup for %s timed out. Ensure the TXT record %q is published and retry shortly.", host, want)
		}
		glog.Warningf("VerifyEnterpriseDomain: lookup %s failed: %v", host, err)
		return status.Errorf(codes.FailedPrecondition,
			"Could not verify DNS TXT record at %s due to a temporary lookup failure. Please retry shortly.", host)
	}

	for _, rec := range records {
		if strings.TrimSpace(rec) == want {
			return nil
		}
	}
	if len(records) == 0 {
		return status.Errorf(codes.FailedPrecondition,
			"No DNS TXT record was found at %s. Publish TXT value %q and retry verification.", host, want)
	}
	return status.Errorf(codes.FailedPrecondition,
		"DNS TXT record at %s did not match the expected value %q. Check the record and retry verification.", host, want)
}

func (s *service) AddEnterpriseDomain(ctx context.Context, in *authpb.AddEnterpriseDomainRequest) (*authpb.AddEnterpriseDomainResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot manage enterprise domains.")
	}
	if strings.TrimSpace(in.GetDomain()) == "" {
		return nil, status.Error(codes.InvalidArgument, "The domain field is required.")
	}

	d, err := s.appdata.AuthStore.AddEnterpriseDomain(ctx, id.EnterpriseID, in.GetDomain(), id.UserID)
	switch {
	case errors.Is(err, authstore.ErrDomainConsumer):
		return nil, status.Error(codes.InvalidArgument, "Public or consumer email domains cannot be verified for team join.")
	case errors.Is(err, authstore.ErrDomainInvalid):
		return nil, status.Error(codes.InvalidArgument, "The domain name is invalid.")
	case errors.Is(err, authstore.ErrDomainAlreadyExists):
		return nil, status.Error(codes.AlreadyExists, "That domain is already registered for this enterprise.")
	case errors.Is(err, authstore.ErrDomainLimitReached):
		return nil, status.Errorf(codes.ResourceExhausted, "This enterprise has reached the limit of %d domains.", authstore.MaxEnterpriseDomains)
	case err != nil:
		glog.Errorf("AddEnterpriseDomain: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to register the domain.")
	}
	glog.Infof("AddEnterpriseDomain: enterprise=%s domain=%s id=%s by=%s", id.EnterpriseID, d.Domain, d.DomainID, id.UserID)
	return &authpb.AddEnterpriseDomainResponse{Domain: enterpriseDomainProto(d)}, nil
}

func (s *service) VerifyEnterpriseDomain(ctx context.Context, in *authpb.VerifyEnterpriseDomainRequest) (*authpb.VerifyEnterpriseDomainResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot verify enterprise domains.")
	}
	if strings.TrimSpace(in.GetDomainId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "The domain_id field is required.")
	}

	d, err := s.appdata.AuthStore.GetEnterpriseDomain(ctx, id.EnterpriseID, in.GetDomainId())
	if errors.Is(err, authstore.ErrDomainNotFound) {
		return nil, status.Error(codes.NotFound, "Enterprise domain not found.")
	}
	if err != nil {
		glog.Errorf("VerifyEnterpriseDomain: get enterprise=%s domain_id=%s: %v", id.EnterpriseID, in.GetDomainId(), err)
		return nil, status.Error(codes.Internal, "Failed to read the enterprise domain.")
	}
	if d.Status == authstore.DomainStatusVerified {
		return &authpb.VerifyEnterpriseDomainResponse{Domain: enterpriseDomainProto(d)}, nil
	}

	// DNS lookup intentionally runs outside any database transaction.
	if err := verifyDomainTXT(ctx, s.resolver(), d.Domain, d.VerificationToken); err != nil {
		return nil, err
	}

	updated, err := s.appdata.AuthStore.MarkEnterpriseDomainVerified(ctx, id.EnterpriseID, d.DomainID)
	if errors.Is(err, authstore.ErrDomainNotFound) {
		return nil, status.Error(codes.NotFound, "Enterprise domain not found.")
	}
	if err != nil {
		glog.Errorf("VerifyEnterpriseDomain: mark verified enterprise=%s domain_id=%s: %v", id.EnterpriseID, d.DomainID, err)
		return nil, status.Error(codes.Internal, "Failed to mark the domain as verified.")
	}
	glog.Infof("VerifyEnterpriseDomain: enterprise=%s domain=%s id=%s by=%s", id.EnterpriseID, updated.Domain, updated.DomainID, id.UserID)
	return &authpb.VerifyEnterpriseDomainResponse{Domain: enterpriseDomainProto(updated)}, nil
}

func (s *service) ListEnterpriseDomains(ctx context.Context, _ *authpb.ListEnterpriseDomainsRequest) (*authpb.ListEnterpriseDomainsResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot list enterprise domains.")
	}

	domains, err := s.appdata.AuthStore.ListEnterpriseDomains(ctx, id.EnterpriseID)
	if err != nil {
		glog.Errorf("ListEnterpriseDomains: enterprise=%s: %v", id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to list enterprise domains.")
	}
	out := make([]*authpb.EnterpriseDomain, 0, len(domains))
	for _, d := range domains {
		out = append(out, enterpriseDomainProto(d))
	}
	return &authpb.ListEnterpriseDomainsResponse{Domains: out}, nil
}

func (s *service) RemoveEnterpriseDomain(ctx context.Context, in *authpb.RemoveEnterpriseDomainRequest) (*authpb.RemoveEnterpriseDomainResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot remove enterprise domains.")
	}
	if strings.TrimSpace(in.GetDomainId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "The domain_id field is required.")
	}

	err := s.appdata.AuthStore.RemoveEnterpriseDomain(ctx, id.EnterpriseID, in.GetDomainId())
	if errors.Is(err, authstore.ErrDomainNotFound) {
		return nil, status.Error(codes.NotFound, "Enterprise domain not found.")
	}
	if err != nil {
		glog.Errorf("RemoveEnterpriseDomain: enterprise=%s domain_id=%s: %v", id.EnterpriseID, in.GetDomainId(), err)
		return nil, status.Error(codes.Internal, "Failed to remove the enterprise domain.")
	}
	glog.Infof("RemoveEnterpriseDomain: enterprise=%s domain_id=%s by=%s", id.EnterpriseID, in.GetDomainId(), id.UserID)
	return &authpb.RemoveEnterpriseDomainResponse{}, nil
}

func (s *service) ListJoinableEnterprises(ctx context.Context, _ *authpb.ListJoinableEnterprisesRequest) (*authpb.ListJoinableEnterprisesResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot discover joinable enterprises.")
	}

	ents, err := s.appdata.AuthStore.ListJoinableEnterprises(ctx, id.UserID, time.Now())
	if err != nil {
		glog.Errorf("ListJoinableEnterprises: user=%s: %v", id.UserID, err)
		return nil, status.Error(codes.Internal, "Failed to list joinable enterprises.")
	}
	out := make([]*authpb.JoinableEnterprise, 0, len(ents))
	for _, e := range ents {
		out = append(out, &authpb.JoinableEnterprise{
			EnterpriseId: e.EnterpriseID,
			Name:         e.Name,
			Domain:       e.Domain,
		})
	}
	return &authpb.ListJoinableEnterprisesResponse{Enterprises: out}, nil
}

func (s *service) JoinEnterpriseByDomain(ctx context.Context, in *authpb.JoinEnterpriseByDomainRequest) (*authpb.JoinEnterpriseByDomainResponse, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	if id.IsDelegated() {
		return nil, status.Error(codes.PermissionDenied, "Delegated credentials cannot join enterprises.")
	}
	if strings.TrimSpace(in.GetEnterpriseId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "The enterprise_id field is required.")
	}

	role, err := s.appdata.AuthStore.JoinEnterpriseByDomain(ctx, id.UserID, in.GetEnterpriseId(), time.Now())
	switch {
	case errors.Is(err, authstore.ErrPreviouslyRemovedMember):
		return nil, status.Error(codes.PermissionDenied,
			"You were previously removed from or left this enterprise. Ask an administrator to invite you to rejoin.")
	case errors.Is(err, authstore.ErrSeatCeilingReached):
		return nil, status.Error(codes.ResourceExhausted,
			"That enterprise has no seats left on its current plan. Ask an administrator to free a seat or upgrade.")
	case errors.Is(err, authstore.ErrAlreadyMember):
		return nil, status.Error(codes.AlreadyExists, "You are already a member of this enterprise.")
	case errors.Is(err, authstore.ErrDomainNotJoinable):
		return nil, status.Error(codes.FailedPrecondition, "This enterprise is not eligible for domain join.")
	case err != nil:
		glog.Errorf("JoinEnterpriseByDomain: user=%s enterprise=%s: %v", id.UserID, in.GetEnterpriseId(), err)
		return nil, status.Error(codes.Internal, "Failed to join the enterprise.")
	}
	glog.Infof("JoinEnterpriseByDomain: user=%s enterprise=%s role=%s", id.UserID, in.GetEnterpriseId(), role)
	return &authpb.JoinEnterpriseByDomainResponse{
		EnterpriseId: in.GetEnterpriseId(),
		Role:         roleEnum(role),
	}, nil
}
