// Package authorizemw is the RBAC authorization middleware: a unary interceptor,
// chained after authmw and entitlemw, that resolves the caller's effective
// permissions (server-side, never from the token) and enforces the per-method
// permission the authz registry requires. It is fail-closed: a method that is
// neither registry-gated nor on the no-permission allowlist is denied.
//
// It resolves the caller's grant from the live membership role for a user
// principal (via a Resolver) and from the key's own row for an API-key principal,
// then attaches it to the context so a handler needing a finer check (e.g.
// RemoveMember's self-vs-other rule) can read it back with authz.FromContext.
//
// A grant has two dimensions, resolved together here: the permission set this
// interceptor enforces, and the per-namespace selector grants the NEXT
// interceptor (internal/aclmw) enforces. Both are attached to the context,
// so the selector layer costs no second resolution and can never observe a
// permission set and a selector set of different freshness.
package authorizemw

import (
	"context"
	"errors"

	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Resolver resolves a user principal's grant — effective permissions AND agent
// selectors — from live state. *authstore.Store satisfies it. API-key principals
// are resolved from their own stored scopes and selectors without this interface.
type Resolver interface {
	ResolveForUser(ctx context.Context, userID, enterpriseID string) (authz.Grant, error)
}

// UnaryInterceptor enforces the method→permission registry. A call with no
// injected identity (an authmw-allowlisted public/pre-login method) passes
// through untouched. A nil resolver disables user-principal enforcement
// (pass-through), matching how the rest of the chain degrades to open when auth
// is not configured; it should be non-nil whenever auth is on.
func UnaryInterceptor(resolver Resolver) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id, ok := authctx.From(ctx)
		if !ok {
			// At V(2), not the default level. This branch is the hottest path on the
			// server: the load balancer's health probe carries no identity and arrives
			// every few seconds per prober on every instance, forever, so a line here is
			// a line that buries everything worth reading. It says nothing a reader
			// could act on either — "no identity" is the expected, correct state for an
			// allowlisted or pre-login method, and the methods that reach it are a fixed,
			// enumerable set (see authmw's allowlist), not something to discover from
			// logs. Run with -v=2 to get the per-request trace back.
			glog.V(2).Infof("authorizemw: %s: no identity (allowlisted/pre-login), pass-through", info.FullMethod)
			return handler(ctx, req)
		}

		var grant authz.Grant
		if id.ViaAPIKey {
			grant = apiKeyGrant(id)
			glog.Infof("authorizemw: %s: api-key principal (ent=%s, scoped=%t), effective perms=%v selectors=%v",
				info.FullMethod, id.EnterpriseID, len(id.Scopes) > 0, grant.Permissions.Slice(), grant.Selectors.Strings())
		} else if id.ViaOAuth {
			if resolver == nil {
				glog.Errorf("authorizemw: %s: nil resolver for oauth principal; denying (fail-closed)", info.FullMethod)
				return nil, status.Error(codes.PermissionDenied, "not permitted")
			}
			live, err := resolver.ResolveForUser(ctx, id.UserID, id.EnterpriseID)
			if err != nil {
				glog.Infof("authorizemw: %s: oauth live resolve failed for user=%s ent=%s grant=%s: %v",
					info.FullMethod, id.UserID, id.EnterpriseID, id.OAuthGrantID, err)
				return nil, resolveErr(id, info.FullMethod, err)
			}
			grant = intersectOAuthGrant(id, live)
			glog.Infof("authorizemw: %s: oauth principal (user=%s ent=%s grant=%s), effective perms=%v selectors=%v",
				info.FullMethod, id.UserID, id.EnterpriseID, id.OAuthGrantID, grant.Permissions.Slice(), grant.Selectors.Strings())
		} else {
			if resolver == nil {
				glog.Infof("authorizemw: %s: nil resolver, user-principal enforcement disabled, pass-through", info.FullMethod)
				return handler(ctx, req)
			}
			var err error
			grant, err = resolver.ResolveForUser(ctx, id.UserID, id.EnterpriseID)
			if err != nil {
				glog.Infof("authorizemw: %s: resolve failed for user=%s ent=%s: %v",
					info.FullMethod, id.UserID, id.EnterpriseID, err)
				return nil, resolveErr(id, info.FullMethod, err)
			}
			glog.Infof("authorizemw: %s: user principal (user=%s ent=%s), effective perms=%v selectors=%v",
				info.FullMethod, id.UserID, id.EnterpriseID, grant.Permissions.Slice(), grant.Selectors.Strings())
		}
		perms := grant.Permissions
		ctx = authz.WithPermissions(ctx, perms)
		// Attach the selectors even on the no-permission and denial paths below: the
		// selector interceptor treats "nothing attached" as fail-closed, so anything
		// that reaches a handler must carry a resolved (possibly empty) set.
		ctx = authz.WithSelectors(ctx, grant.Selectors)

		// No-permission methods (session/self-service and dynamic-authorization
		// RPCs) pass through with perms attached for the handler to use.
		if authz.RequiresNoPermission(info.FullMethod) {
			glog.Infof("authorizemw: %s: no-permission method, pass-through with perms attached", info.FullMethod)
			return handler(ctx, req)
		}
		perm, gated := authz.RequiredPermission(info.FullMethod)
		if !gated {
			// Fail-closed: an unmapped, non-allowlisted method is denied so a newly
			// added RPC can never ship silently ungated.
			glog.Errorf("authorizemw: method %s is not in the permission registry; denying (fail-closed)", info.FullMethod)
			return nil, status.Error(codes.PermissionDenied, "not permitted")
		}
		if !perms.Has(perm) {
			// A denial is a security-relevant event worth seeing without -v; log the
			// missing permission (never the whole set) so the "why was I denied?"
			// question is answerable from the default log stream.
			glog.Infof("authorizemw: %s: DENY, caller lacks %q", info.FullMethod, perm)
			return nil, status.Errorf(codes.PermissionDenied, "caller lacks the %q permission", perm)
		}
		glog.Infof("authorizemw: %s: ALLOW, %q satisfied", info.FullMethod, perm)
		return handler(ctx, req)
	}
}

// apiKeyGrant returns an API-key principal's grant: its stored scopes (or the
// member-equivalent default when it carries none — an unscoped key, preserving
// pre-RBAC behavior), and its OWN stored selectors, per namespace.
//
// The asymmetry between the two dimensions is deliberate. An absent scope set
// falls back to a member-equivalent default; an absent selector set does NOT fall
// back to anything, because a key is a service principal in its own right and
// never borrows the reach of the user who minted it. A key with no selectors
// reaches no agent and no dataset — which is why the default scope set widening
// to include the datastore permissions (see authz.DefaultAPIKeyScopes) gives an
// unscoped key no dataset access whatsoever.
//
// Note also that a key can never hold a management-class permission, so it can
// hold neither agent.access:manage nor datastore.access:manage, and therefore
// never qualifies for a selector-check exemption — not even one minted by a root.
//
// That exclusion is enforced twice, deliberately. mintAPIKey rejects a
// management-class scope at creation, which is where a caller is told why; and the
// stored set is filtered again HERE, at the point of use, so the guarantee holds
// for a row regardless of how it came to exist. The second check earns its keep now
// that the gRPC surface is publicly reachable (see the grpc-transport spec): this
// exclusion is what stands between a key-authenticated caller and the
// enterprise-administration RPCs, and a guarantee that lives only at the write path
// is one a row written by any other means does not carry.
func apiKeyGrant(id *authctx.Identity) authz.Grant {
	perms := authz.PermissionSetFromStrings(id.Scopes)
	if len(id.Scopes) == 0 {
		perms = authz.DefaultAPIKeyScopes()
	}
	for p := range perms {
		if authz.IsManagement(p) {
			glog.Errorf("authorizemw: api key for user=%s enterprise=%s carries management-class %q; dropping it — a key's scope must never contain one",
				id.UserID, id.EnterpriseID, p)
			delete(perms, p)
		}
	}
	return authz.Grant{
		Permissions: perms,
		Selectors: authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
			authz.NamespaceAgent:   authz.SelectorSetFromStrings(id.AgentSelectors),
			authz.NamespaceDataset: authz.SelectorSetFromStrings(id.DatasetSelectors),
			authz.NamespaceSubject: authz.SelectorSetFromStrings(id.SubjectSelectors),
		}),
	}
}

// intersectOAuthGrant intersects the OAuth grant's consented permissions and
// selectors with the user's live enterprise membership grant, and strips all
// management-class permissions. Empty consented scopes confer no permissions.
func intersectOAuthGrant(id *authctx.Identity, live authz.Grant) authz.Grant {
	boundedPerms := authz.PermissionSetFromStrings(id.Scopes)
	perms := live.Permissions.Intersect(boundedPerms)
	for p := range perms {
		if authz.IsManagement(p) {
			glog.Errorf("authorizemw: oauth grant=%s for user=%s enterprise=%s carries management-class %q; dropping it",
				id.OAuthGrantID, id.UserID, id.EnterpriseID, p)
			delete(perms, p)
		}
	}
	boundedSels := authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
		authz.NamespaceAgent:   authz.SelectorSetFromStrings(id.AgentSelectors),
		authz.NamespaceDataset: authz.SelectorSetFromStrings(id.DatasetSelectors),
		authz.NamespaceSubject: authz.SelectorSetFromStrings(id.SubjectSelectors),
	})
	return authz.Grant{
		Permissions: perms,
		Selectors:   live.Selectors.Intersect(boundedSels),
	}
}

// resolveErr maps a resolver failure to a gRPC status. A caller with no
// membership in the token's enterprise is denied (PermissionDenied); any other
// failure (e.g. a Spanner error) fails closed as Internal rather than leaking
// through.
func resolveErr(id *authctx.Identity, method string, err error) error {
	if errors.Is(err, authstore.ErrNotMember) {
		return status.Error(codes.PermissionDenied, "not a member of this enterprise")
	}
	glog.Errorf("authorizemw: resolving permissions failed for user=%s enterprise=%s method=%s: %v", id.UserID, id.EnterpriseID, method, err)
	return status.Error(codes.Internal, "could not verify permissions")
}
