package reauth

import (
	"context"
	"errors"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authmw"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// These run the REAL authorization interceptors over principals re-resolved by
// fakes, because the property under test is that deferred work is authorized by
// the request path's own code, with the principal's authority as it is now.

type principals struct {
	keys map[string]*authstore.ResolvedAPIKey // live keys by id; absent means revoked or expired
}

func (p principals) ResolveAPIKeyByID(_ context.Context, keyID string, _ time.Time) (*authstore.ResolvedAPIKey, error) {
	if rk, ok := p.keys[keyID]; ok {
		return rk, nil
	}
	return nil, authstore.ErrAPIKeyInvalid
}

func (p principals) EntitlementFor(context.Context, string) (authstore.EnterpriseEntitlement, error) {
	return authstore.EnterpriseEntitlement{Tier: entitlements.TierPro}, nil
}

// users answers a user's CURRENT grant: what their role says now.
type users map[string]authz.Grant

func (u users) ResolveForUser(_ context.Context, userID, _ string) (authz.Grant, error) {
	if g, ok := u[userID]; ok {
		return g, nil
	}
	return authz.Grant{}, errors.New("no membership")
}

func reach(sels ...string) authz.SelectorGrants {
	set := make([]authz.Selector, 0, len(sels))
	for _, s := range sels {
		sel, err := authz.ParseSelector(authz.NamespaceAgent, s)
		if err != nil {
			panic(err)
		}
		set = append(set, sel)
	}
	return authz.AgentGrants(authz.NewSelectorSet(set...))
}

const ent = "ent-1"

func authority(p principals, u users) *Authority {
	return New(p, authorizemw.UnaryInterceptor(u), aclmw.UnaryInterceptor(nil))
}

func submit(scope string) *agentpb.SubmitFormationRequest {
	return &agentpb.SubmitFormationRequest{ScopeId: scope}
}

const method = agentpb.MemoryService_SubmitFormation_FullMethodName

func TestEstablishLiveKey(t *testing.T) {
	a := authority(principals{keys: map[string]*authstore.ResolvedAPIKey{
		"key-1": {KeyID: "key-1", EnterpriseID: ent, CreatedByUserID: "u-1",
			Scopes: []string{string(authz.AgentMemoryWrite)}, AgentSelectors: []string{"support.bot-01"}},
	}}, nil)

	ctx, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-1", APIKeyID: "key-1"}, method, submit("support.bot-01"))
	if err != nil {
		t.Fatalf("live key: %v", err)
	}
	id, ok := authctx.From(ctx)
	if !ok || !id.ViaAPIKey || id.APIKeyID != "key-1" || id.EnterpriseID != ent {
		t.Fatalf("established identity = %+v", id)
	}
}

func TestEstablishRevokedOrExpiredKey(t *testing.T) {
	// A revoked or expired key resolves to ErrAPIKeyInvalid, which is the only
	// thing the store says about either.
	a := authority(principals{}, nil)
	_, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-1", APIKeyID: "key-gone"}, method, submit("support.bot-01"))
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("revoked key: %v, want Unauthenticated", err)
	}
}

func TestEstablishKeyFromAnotherEnterprise(t *testing.T) {
	a := authority(principals{keys: map[string]*authstore.ResolvedAPIKey{
		"key-1": {KeyID: "key-1", EnterpriseID: "ent-other", Scopes: []string{string(authz.AgentMemoryWrite)}, AgentSelectors: []string{"*"}},
	}}, nil)
	_, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-1", APIKeyID: "key-1"}, method, submit("support.bot-01"))
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("key now resolving to another enterprise: %v, want Unauthenticated", err)
	}
}

func TestEstablishKeyOutsideItsReach(t *testing.T) {
	a := authority(principals{keys: map[string]*authstore.ResolvedAPIKey{
		"key-1": {KeyID: "key-1", EnterpriseID: ent, Scopes: []string{string(authz.AgentMemoryWrite)}, AgentSelectors: []string{"support.bot-01"}},
	}}, nil)
	_, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-1", APIKeyID: "key-1"}, method, submit("billing.bot"))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("scope outside the key's reach: %v, want NotFound", err)
	}
}

func TestEstablishUserWhoseReachNarrowed(t *testing.T) {
	p := authmw.Principal{EnterpriseID: ent, UserID: "u-1"}
	write := authz.NewSet(authz.AgentMemoryWrite)

	wide := authority(principals{}, users{"u-1": {Permissions: write, Selectors: reach("support.*")}})
	if _, err := wide.Establish(context.Background(), p, method, submit("support.bot-01")); err != nil {
		t.Fatalf("user within reach: %v", err)
	}

	// The role was edited after the formation was submitted: the formation runs
	// under the reach the user has now.
	narrowed := authority(principals{}, users{"u-1": {Permissions: write, Selectors: reach("sales.*")}})
	if _, err := narrowed.Establish(context.Background(), p, method, submit("support.bot-01")); status.Code(err) != codes.NotFound {
		t.Fatalf("user whose reach narrowed: %v, want NotFound", err)
	}

	// And under the permissions the user has now.
	readOnly := authority(principals{}, users{"u-1": {Permissions: authz.NewSet(authz.AgentMemoryRead), Selectors: reach("support.*")}})
	if _, err := readOnly.Establish(context.Background(), p, method, submit("support.bot-01")); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("user who lost memory write: %v, want PermissionDenied", err)
	}
}

func TestEstablishDeletedUser(t *testing.T) {
	a := authority(principals{}, users{})
	_, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-gone"}, method, submit("support.bot-01"))
	if err == nil {
		t.Fatal("a user with no membership was authorized")
	}
}

func TestEstablishWithoutAuthority(t *testing.T) {
	var a *Authority
	if _, err := a.Establish(context.Background(), authmw.Principal{EnterpriseID: ent, UserID: "u-1"}, method, submit("x")); err == nil {
		t.Fatal("a nil Authority authorized work")
	}
}
