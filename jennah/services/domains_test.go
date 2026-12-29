package services

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type fakeTXTLookup struct {
	records map[string][]string
	err     error
}

func (f *fakeTXTLookup) LookupTXT(_ context.Context, name string) ([]string, error) {
	if f.err != nil {
		return nil, f.err
	}
	recs, ok := f.records[name]
	if !ok {
		return nil, &net.DNSError{Name: name, IsNotFound: true}
	}
	return recs, nil
}

type fakeDomainStore struct {
	authstore.Backend
	domains    map[string]*authstore.EnterpriseDomain
	joinable   []*authstore.JoinableEnterprise
	joinErr    error
	addErr     error
	removeErr  error
	markErr    error
	nextDomSeq int
}

func newFakeDomainStore() *fakeDomainStore {
	return &fakeDomainStore{domains: map[string]*authstore.EnterpriseDomain{}}
}

func (f *fakeDomainStore) AddEnterpriseDomain(_ context.Context, entID, rawDomain, userID string) (*authstore.EnterpriseDomain, error) {
	if f.addErr != nil {
		return nil, f.addErr
	}
	dom, err := authstore.NormalizeDomain(rawDomain)
	if err != nil {
		return nil, err
	}
	for _, d := range f.domains {
		if d.EnterpriseID == entID && d.Domain == dom {
			return nil, authstore.ErrDomainAlreadyExists
		}
	}
	f.nextDomSeq++
	d := &authstore.EnterpriseDomain{
		DomainID:          "dom-" + string(rune('0'+f.nextDomSeq)),
		EnterpriseID:      entID,
		Domain:            dom,
		Status:            authstore.DomainStatusPending,
		VerificationToken: "tok-" + entID + "-" + dom,
		CreatedByUserID:   userID,
		CreatedAt:         time.Now(),
	}
	f.domains[d.DomainID] = d
	return d, nil
}

func (f *fakeDomainStore) GetEnterpriseDomain(_ context.Context, entID, domID string) (*authstore.EnterpriseDomain, error) {
	d := f.domains[domID]
	if d == nil || d.EnterpriseID != entID {
		return nil, authstore.ErrDomainNotFound
	}
	cp := *d
	return &cp, nil
}

func (f *fakeDomainStore) MarkEnterpriseDomainVerified(_ context.Context, entID, domID string) (*authstore.EnterpriseDomain, error) {
	if f.markErr != nil {
		return nil, f.markErr
	}
	d := f.domains[domID]
	if d == nil || d.EnterpriseID != entID {
		return nil, authstore.ErrDomainNotFound
	}
	d.Status = authstore.DomainStatusVerified
	d.VerifiedAt = time.Now()
	cp := *d
	return &cp, nil
}

func (f *fakeDomainStore) ListEnterpriseDomains(_ context.Context, entID string) ([]*authstore.EnterpriseDomain, error) {
	var out []*authstore.EnterpriseDomain
	for _, d := range f.domains {
		if d.EnterpriseID == entID {
			cp := *d
			out = append(out, &cp)
		}
	}
	return out, nil
}

func (f *fakeDomainStore) RemoveEnterpriseDomain(_ context.Context, entID, domID string) error {
	if f.removeErr != nil {
		return f.removeErr
	}
	d := f.domains[domID]
	if d == nil || d.EnterpriseID != entID {
		return authstore.ErrDomainNotFound
	}
	delete(f.domains, domID)
	return nil
}

func (f *fakeDomainStore) ListJoinableEnterprises(_ context.Context, _ string, _ time.Time) ([]*authstore.JoinableEnterprise, error) {
	return f.joinable, nil
}

func (f *fakeDomainStore) JoinEnterpriseByDomain(_ context.Context, _, _ string, _ time.Time) (string, error) {
	if f.joinErr != nil {
		return "", f.joinErr
	}
	return authstore.RoleMember, nil
}

func TestVerifyDomainTXT(t *testing.T) {
	ctx := context.Background()
	t.Run("exact match", func(t *testing.T) {
		l := &fakeTXTLookup{records: map[string][]string{
			"_jennah-verify.acme.com": {"other=1", "  jennah-site-verification=abc  "},
		}}
		if err := verifyDomainTXT(ctx, l, "acme.com", "abc"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("missing record", func(t *testing.T) {
		l := &fakeTXTLookup{records: map[string][]string{}}
		err := verifyDomainTXT(ctx, l, "acme.com", "abc")
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "No DNS TXT record") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("mismatch", func(t *testing.T) {
		l := &fakeTXTLookup{records: map[string][]string{
			"_jennah-verify.acme.com": {"jennah-site-verification=wrong"},
		}}
		err := verifyDomainTXT(ctx, l, "acme.com", "abc")
		if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "did not match") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("timeout and internal error sanitized", func(t *testing.T) {
		l := &fakeTXTLookup{err: &net.DNSError{Server: "10.0.0.53:53", Err: "i/o timeout", IsTimeout: true}}
		err := verifyDomainTXT(ctx, l, "acme.com", "abc")
		if status.Code(err) != codes.FailedPrecondition || strings.Contains(err.Error(), "10.0.0.53") {
			t.Fatalf("error leaked or wrong code: %v", err)
		}
		l2 := &fakeTXTLookup{err: errors.New("dial udp 10.9.9.9:53: connection refused")}
		err2 := verifyDomainTXT(ctx, l2, "acme.com", "abc")
		if status.Code(err2) != codes.FailedPrecondition || strings.Contains(err2.Error(), "10.9.9.9") {
			t.Fatalf("error leaked or wrong code: %v", err2)
		}
	})
}

func TestEnterpriseDomainHandlers(t *testing.T) {
	st := newFakeDomainStore()
	lookup := &fakeTXTLookup{records: map[string][]string{}}
	svc := &service{
		appdata:   &app.Data{AuthStore: st},
		txtLookup: lookup,
	}

	adminA := authctx.With(context.Background(), &authctx.Identity{UserID: "u-a", EnterpriseID: "ent-a"})
	adminB := authctx.With(context.Background(), &authctx.Identity{UserID: "u-b", EnterpriseID: "ent-b"})
	apiKeyCtx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-a", EnterpriseID: "ent-a", ViaAPIKey: true, APIKeyID: "key-1"})

	// API keys refused on all 6 RPCs.
	if _, err := svc.AddEnterpriseDomain(apiKeyCtx, &authpb.AddEnterpriseDomainRequest{Domain: "acme.com"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("AddEnterpriseDomain api key: %v", err)
	}
	if _, err := svc.VerifyEnterpriseDomain(apiKeyCtx, &authpb.VerifyEnterpriseDomainRequest{DomainId: "d"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("VerifyEnterpriseDomain api key: %v", err)
	}
	if _, err := svc.ListEnterpriseDomains(apiKeyCtx, &authpb.ListEnterpriseDomainsRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ListEnterpriseDomains api key: %v", err)
	}
	if _, err := svc.RemoveEnterpriseDomain(apiKeyCtx, &authpb.RemoveEnterpriseDomainRequest{DomainId: "d"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("RemoveEnterpriseDomain api key: %v", err)
	}
	if _, err := svc.ListJoinableEnterprises(apiKeyCtx, &authpb.ListJoinableEnterprisesRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("ListJoinableEnterprises api key: %v", err)
	}
	if _, err := svc.JoinEnterpriseByDomain(apiKeyCtx, &authpb.JoinEnterpriseByDomainRequest{EnterpriseId: "ent-a"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("JoinEnterpriseByDomain api key: %v", err)
	}

	// Consumer domain rejected.
	if _, err := svc.AddEnterpriseDomain(adminA, &authpb.AddEnterpriseDomainRequest{Domain: "gmail.com"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("consumer domain: %v", err)
	}

	// Many-to-1: enterprise A and B both add and verify acme.com.
	addA, err := svc.AddEnterpriseDomain(adminA, &authpb.AddEnterpriseDomainRequest{Domain: "Acme.COM."})
	if err != nil {
		t.Fatalf("AddEnterpriseDomain A: %v", err)
	}
	addB, err := svc.AddEnterpriseDomain(adminB, &authpb.AddEnterpriseDomainRequest{Domain: "acme.com"})
	if err != nil {
		t.Fatalf("AddEnterpriseDomain B: %v", err)
	}
	if addA.Domain.TxtValue == "" || addA.Domain.TxtValue == addB.Domain.TxtValue {
		t.Fatalf("expected distinct non-empty txt values: %q vs %q", addA.Domain.TxtValue, addB.Domain.TxtValue)
	}

	lookup.records["_jennah-verify.acme.com"] = []string{addA.Domain.TxtValue, addB.Domain.TxtValue}
	verA, err := svc.VerifyEnterpriseDomain(adminA, &authpb.VerifyEnterpriseDomainRequest{DomainId: addA.Domain.DomainId})
	if err != nil || verA.Domain.Status != authstore.DomainStatusVerified || verA.Domain.TxtValue != "" {
		t.Fatalf("VerifyEnterpriseDomain A = (%+v, %v)", verA, err)
	}
	if _, err := svc.VerifyEnterpriseDomain(adminB, &authpb.VerifyEnterpriseDomainRequest{DomainId: addB.Domain.DomainId}); err != nil {
		t.Fatalf("VerifyEnterpriseDomain B: %v", err)
	}

	// List and remove.
	listed, err := svc.ListEnterpriseDomains(adminA, &authpb.ListEnterpriseDomainsRequest{})
	if err != nil || len(listed.Domains) != 1 {
		t.Fatalf("ListEnterpriseDomains A = (%+v, %v)", listed, err)
	}
	if _, err := svc.RemoveEnterpriseDomain(adminA, &authpb.RemoveEnterpriseDomainRequest{DomainId: addA.Domain.DomainId}); err != nil {
		t.Fatalf("RemoveEnterpriseDomain A: %v", err)
	}

	// Join error mapping.
	userCtx := authctx.With(context.Background(), &authctx.Identity{UserID: "u-1", EnterpriseID: "ent-personal"})
	st.joinable = []*authstore.JoinableEnterprise{{EnterpriseID: "ent-b", Name: "Acme", Domain: "acme.com"}}
	jList, err := svc.ListJoinableEnterprises(userCtx, &authpb.ListJoinableEnterprisesRequest{})
	if err != nil || len(jList.Enterprises) != 1 {
		t.Fatalf("ListJoinableEnterprises = (%+v, %v)", jList, err)
	}
	joined, err := svc.JoinEnterpriseByDomain(userCtx, &authpb.JoinEnterpriseByDomainRequest{EnterpriseId: "ent-b"})
	if err != nil || joined.Role != authpb.Role_ROLE_MEMBER {
		t.Fatalf("JoinEnterpriseByDomain = (%+v, %v)", joined, err)
	}
	st.joinErr = authstore.ErrPreviouslyRemovedMember
	if _, err := svc.JoinEnterpriseByDomain(userCtx, &authpb.JoinEnterpriseByDomainRequest{EnterpriseId: "ent-b"}); status.Code(err) != codes.PermissionDenied || !strings.Contains(err.Error(), "invite") {
		t.Fatalf("removed member error = %v", err)
	}
	st.joinErr = authstore.ErrSeatCeilingReached
	if _, err := svc.JoinEnterpriseByDomain(userCtx, &authpb.JoinEnterpriseByDomainRequest{EnterpriseId: "ent-b"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("seat ceiling error = %v", err)
	}
	st.joinErr = authstore.ErrDomainNotJoinable
	if _, err := svc.JoinEnterpriseByDomain(userCtx, &authpb.JoinEnterpriseByDomainRequest{EnterpriseId: "ent-b"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("not joinable error = %v", err)
	}
}
