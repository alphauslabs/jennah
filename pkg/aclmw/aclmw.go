// Package aclmw is the resource-access middleware: a unary interceptor,
// chained last (after authorizemw), that enforces WHICH resource a call may
// touch, in every selector namespace.
//
// It is the second half of a two-layer decision. authorizemw answers "may this
// caller perform this KIND of operation" from the method→permission registry;
// this interceptor answers "on THIS agent" / "on THIS dataset" from the caller's
// resolved selectors for that namespace. Both must pass. Neither substitutes for
// the other, and neither substitutes for the enterprise row-level tenancy clamp
// in the store layer.
//
// Enforcement is driven by the SHAPE OF THE REQUEST rather than a per-method
// table: every scope-scoped request message carries the scope id and every
// dataset-scoped one carries dataset_id, so an interface assertion per namespace
// covers GetAgent, DeleteAgent, GetScope, DeleteScope, CommitMemory, QueryMemory,
// InspectMemory, SupersedeEdge, DeclareTables, CommitData, QueryData, and any
// resource-scoped RPC added later, the day it is added. There is deliberately no
// second registry to drift out of step with the first.
//
// The scope id arrives under EITHER of two field names and both are read: scope_id,
// which every HTTP route binds, and agent_instance_id, the deprecated alias kept
// for gRPC and SDK callers written before a workspace was one KIND of scope. A
// request naming two different scopes is refused rather than resolved by
// precedence, because this interceptor is what decides which id the caller's
// selectors are matched against.
//
// A request naming resources in BOTH namespaces must satisfy both checks; the
// namespaces are independent, so blanket agent reach never excuses a missing
// dataset selector.
//
// Two things are NOT handled here:
//
//   - Listings. A method that returns scoped data without naming one resource
//     (ListAgents, ListDatasets) cannot be gated with a yes/no; it must be
//     FILTERED to the caller's visible resources in the query. Those methods are
//     named in FilteredListings and are covered by the guard test, not by this
//     interceptor.
//   - Creation. CreateAgent carries an agent_instance_id but the agent does not
//     exist yet, so its check is "does a selector already cover this id" and it
//     lives in the handler with the rest of the spawn validation. It is listed in
//     HandlerEnforced for the same reason: so the guard test knows it was a
//     decision and not an omission. CreateDataset is the same shape.
package aclmw

import (
	"context"
	"errors"
	"strings"

	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/golang/glog"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// agentScoped is satisfied by every request message that names a single target
// scope under the deprecated field name. protoc generates this getter for the
// agent_instance_id field, so the assertion is the enforcement trigger.
type agentScoped interface {
	GetAgentInstanceId() string
}

// scopeScoped is the same trigger under the field's CURRENT name. Both exist, and
// both must be consulted, because the two names address one thing: every HTTP
// route now binds scope_id, while agent_instance_id survives for gRPC and SDK
// callers written against the older name.
//
// Consulting only one would be the worst kind of bug this file can have. A request
// arriving with the field this interceptor does not read looks like a request that
// names no resource at all, and a request naming no resource falls through the loop
// untouched, so the selector check would be SKIPPED rather than failed, silently,
// on the platform's entire memory data plane.
type scopeScoped interface {
	GetScopeId() string
}

// datasetScoped is the dataset namespace's equivalent, satisfied by every request
// message carrying dataset_id.
type datasetScoped interface {
	GetDatasetId() string
}

// targetOf returns the resource id req names in ns, or "" if it names none. It
// errors when the request names two different scopes in the two fields that can
// carry one, which is refused rather than resolved by precedence (see
// authz.ScopeIDOf).
func targetOf(req any, ns authz.Namespace) (string, error) {
	switch ns {
	case authz.NamespaceAgent:
		var scopeID, agentID string
		if s, ok := req.(scopeScoped); ok {
			scopeID = s.GetScopeId()
		}
		if s, ok := req.(agentScoped); ok {
			agentID = s.GetAgentInstanceId()
		}
		return authz.ScopeIDOf(scopeID, agentID)
	case authz.NamespaceDataset:
		if s, ok := req.(datasetScoped); ok {
			return s.GetDatasetId(), nil
		}
	}
	return "", nil
}

// ErrScopeNotFound is what a ScopeKindResolver returns when the named scope does
// not resolve in the caller's enterprise. It is reported separately from a failure
// because the two get opposite treatment: see UnaryInterceptor.
var ErrScopeNotFound = errors.New("aclmw: scope not found")

// familyOf reports which resource family a method's not-found should be worded for, so
// that a reach refusal reads exactly like the handler's own not-found for the same
// route. Status parity alone would not be enough: a generic message from the
// interceptor beside a specific one from the handler distinguishes precisely what the
// status stopped distinguishing.
//
// Keyed by SERVICE rather than by method, on purpose. The wording follows the resource
// a service is about, so a new method on an already-classified service inherits the
// right answer instead of needing an entry, and there is no per-method list to fall
// out of date. TestEveryScopedServiceHasAFamily requires the classification for every
// service that can return a namespace's data.
//
// An unclassified service falls back to authz's generic not-found: still a not-found,
// so it discloses nothing, which is the property that must not depend on a map being
// complete. The guard is what keeps the wording right.
func familyOf(fullMethod string) authz.ResourceFamily {
	// "/pkg.Service/Method" -> "pkg.Service"
	trimmed := strings.TrimPrefix(fullMethod, "/")
	if i := strings.LastIndex(trimmed, "/"); i >= 0 {
		trimmed = trimmed[:i]
	}
	return ResourceFamilyByService[trimmed]
}

// ScopeKindResolver reports which selector namespace governs a memory scope, by
// resolving the scope's KIND (add-memory-scopes). It must answer from the CONTROL
// PLANE only: the namespace decision precedes routing, and the data-plane database
// that holds the authoritative row is chosen by the very routing decision the kind
// participates in, so a data-plane read here would be a read whose target is not
// yet known and, for a scope homed in another region, a cross-region round trip in
// front of every memory request.
//
// It returns ErrScopeNotFound for an unknown scope, and any other error for a
// failure to answer.
type ScopeKindResolver func(ctx context.Context, enterpriseID, scopeID string) (authz.Namespace, error)

// UnaryInterceptor enforces the resource-access layer. A call with no injected
// identity (an authmw-allowlisted public/pre-login method) passes through
// untouched, matching authorizemw.
//
// A call that DOES carry an identity but no resolved selectors is denied. That
// state means authorizemw did not run, or bailed before attaching a grant, so
// nothing about the caller's agent reach has been established — and the honest
// answer to "may I touch this agent" is then no. The failure direction is
// deliberate: a misconfigured interceptor chain takes the data plane down rather
// than opening every agent to every caller.
//
// resolveKind supplies the scope namespace decision (see ScopeKindResolver). A nil
// resolver governs every scope through the AGENT namespace, which is the behavior
// that predates subject scopes; production always supplies one.
func UnaryInterceptor(resolveKind ScopeKindResolver) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id, ok := authctx.From(ctx)
		if !ok {
			return handler(ctx, req)
		}
		// CreateAgent/CreateScope/CreateDataset are resource-scoped but check coverage
		// in their handlers (the resource does not exist yet); see the package comment.
		if HandlerEnforced[info.FullMethod] {
			return handler(ctx, req)
		}

		// The check itself, shared by both branches below. There is no
		// permission-based exemption from it, deliberately. An earlier version exempted
		// holders of agent.access:manage on the theory that they could grant themselves
		// any selector anyway: true of root and admin, whose reach is already blanket,
		// but false of a delegate holding access:manage scoped to a subtree, who would
		// have gained every agent in the enterprise. root and admin pass because their
		// built-in selector set IS the blanket selector, so the exemption was redundant
		// where it was sound and unsafe where it was not. The same reasoning applies to
		// datastore.access:manage and to agent.subjects:manage.
		check := func(ns authz.Namespace, resourceID string) error {
			grants, ok := authz.SelectorsFromContext(ctx)
			if !ok {
				glog.Errorf("aclmw: %s: no resolved selectors on an authenticated call; "+
					"denying (fail-closed) — is authorizemw chained before this interceptor?", info.FullMethod)
				return status.Error(codes.PermissionDenied, "not permitted")
			}
			// Matched against THIS namespace's set only. Reach in another namespace is
			// not consulted and cannot satisfy this check.
			if !grants.For(ns).Match(resourceID) {
				// Security-relevant, so logged without -v. The resource id is the caller's
				// own input; the selector set is not logged here (it is at resolution time).
				//
				// The LOG is now the only place the namespace of the decision is named. The
				// wire answer cannot carry it: this refusal has to be indistinguishable from
				// the one an identifier naming nothing receives, and "no subject selector
				// matches" announces that a subject scope by that id exists. An operator
				// debugging a selector set reads it here.
				glog.Infof("aclmw: %s: DENY, no %s selector matches %s=%s (answering not-found)",
					info.FullMethod, ns, ns, resourceID)
				return authz.ReachRefusal(familyOf(info.FullMethod))
			}
			glog.Infof("aclmw: %s: ALLOW %s=%s", info.FullMethod, ns, resourceID)
			return nil
		}

		// The DATASET namespace is shape-triggered and independent: a request naming
		// both a dataset and a scope must satisfy both, and blanket reach in one
		// namespace never excuses a missing selector in the other.
		if s, ok := req.(datasetScoped); ok {
			if dsID := s.GetDatasetId(); dsID != "" {
				if err := check(authz.NamespaceDataset, dsID); err != nil {
					return nil, err
				}
			}
		}

		// The SCOPE namespaces are not shape-triggered, and cannot be. An agent
		// workspace and a subject scope share one identifier space and arrive in the
		// same request field, so the request's shape says a scope was named and says
		// nothing about which namespace governs it. Only the scope's KIND does, which
		// is why it is resolved here rather than inferred.
		scopeID, err := targetOf(req, authz.NamespaceAgent)
		if err != nil {
			// Refused HERE rather than deferred to the handler: this interceptor is what
			// decides which id the caller's selectors are matched against, so a request
			// that names two cannot be admitted and sorted out downstream.
			glog.Infof("aclmw: %s: DENY, request names two different scopes", info.FullMethod)
			return nil, status.Error(codes.InvalidArgument, "the request names two different scopes")
		}
		if scopeID == "" {
			// Names no scope: either not scope-scoped, or malformed, and the handler's
			// own validation is the right place for that error.
			return handler(ctx, req)
		}
		ns := authz.NamespaceAgent
		if resolveKind != nil {
			resolved, rerr := resolveKind(ctx, id.EnterpriseID, scopeID)
			switch {
			case errors.Is(rerr, ErrScopeNotFound):
				// A scope that does not exist is reached by nobody, so there is no reach
				// question to answer and no namespace to answer it in. Passing it through
				// lets the handler report NOT FOUND, which is what an unknown id has always
				// returned and what it should keep returning: turning it into a permission
				// error here would tell a caller their own just-created scope was forbidden
				// rather than absent. The handler resolves the scope itself before touching
				// anything, so nothing is reachable by this path.
				glog.Infof("aclmw: %s: scope %s does not resolve; deferring to the handler's not-found", info.FullMethod, scopeID)
				return handler(ctx, req)
			case rerr != nil:
				// A FAILURE to answer is not an absence. Defaulting the namespace here
				// would authorize a subject scope through the caller's agent selectors,
				// which is precisely what independent namespaces exist to prevent.
				glog.Errorf("aclmw: %s: resolving the kind of scope %s failed: %v", info.FullMethod, scopeID, rerr)
				return nil, status.Error(codes.Internal, "could not determine which access rules govern this scope")
			default:
				ns = resolved
			}
		}
		if err := check(ns, scopeID); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
}
