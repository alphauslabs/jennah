package services

import (
	"context"
	"errors"
	"strings"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Multi-scope query resolution (add-memory-scopes phase 4).
//
// A caller NAMES candidate scopes; the gateway ADMITS them. Everything in this
// file runs between those two verbs, and every one of its refusals is a refusal
// rather than a narrowing: a query computed over fewer scopes than the caller asked
// for returns a partial answer indistinguishable from a complete one.

// scopesPerQueryExceeded reports the effective ceiling and whether a query naming
// `named` scopes exceeds it, through the report-only switch so the bound records
// what it WOULD refuse before it refuses anything (task 9.2).
//
// It REFUSES rather than clamps, which is why it uses ParamExceeded rather than
// ClampParam: dropping scopes to fit would return a partial answer indistinguishable
// from a complete one. With no entitlement state on the context (an unauthenticated
// or misconfigured path) the compile-time backstop applies unconditionally, so the
// bound is never absent.
func (s *memoryService) scopesPerQueryExceeded(ctx context.Context, named int64) (int64, bool) {
	st, ok := entitlements.From(ctx)
	if !ok {
		return MaxScopesPerQuery, named > MaxScopesPerQuery
	}
	max := st.Ent().MaxScopesPerQuery
	if max == entitlements.Unlimited || max <= 0 {
		max = MaxScopesPerQuery
	}
	// The backstop still applies: a tier may lower the ceiling, never raise it past
	// what the KNN scan cost supports, because the count is scan work rather than a
	// packaging lever.
	if max > MaxScopesPerQuery {
		max = MaxScopesPerQuery
	}
	return max, entitlements.ParamExceeded(entitlements.LimitScopesPerQuery, st.Tier, named, max)
}

// MaxScopesPerQuery is the COMPILE-TIME backstop on how many scopes one query may
// evaluate: no tier may buy past it, because the count is exact-KNN scan work rather
// than a packaging lever. The per-tier ceiling (Entitlements.MaxScopesPerQuery) may
// be lower and is what a caller is measured against.
//
// Formerly the only bound; kept as the backstop for the reason above.
//
// The bound exists because semantic search is exact KNN, which is affordable
// precisely because each scope is a small contiguous key range; a multi-scope query
// scans one such range per scope, so total work scales with the count. The per-scope
// argument for holding no approximate index is unchanged, which is why the COUNT has
// to be bounded instead.
//
// MEASURED on live db0001 at production embedding width, 2026-08-19 (task 10.4):
// the semantic section costs about 23ms plus 19ms per scope at 2,000 chunks per
// scope, so 8 scopes lands near 177ms best case. Linear in the count, which is the
// shape that makes a bound of this size affordable rather than generous.
//
// The per-scope term tracks CHUNKS per scope (about 2ms per scope at 200 chunks), so
// this bounds one factor of a product whose other factor is unbounded today. See
// entitlements/reportonly.go.
const MaxScopesPerQuery = 8

// scopeNotFound is the ONE answer this surface gives for a scope the caller cannot
// have: it does not exist, or no selector of theirs reaches it. Both must read
// identically or the pair discloses which identifiers are real, and on the subject
// namespace an identifier is a person.
//
// It names the id, unlike the single-scope routes, and that is safe and worth keeping:
// a request here may name several scopes, so "one of the named scopes" would leave a
// caller with no way to tell which of five was wrong, and the id it echoes is the
// caller's own input. What matters is that the ABSENT and the UNREACHABLE case both
// name it, which is why every refusal on this path goes through here.
func scopeNotFound(scopeID string) error {
	return status.Errorf(codes.NotFound, "The scope %q was not found.", scopeID)
}

// resolvedScopes is the outcome of admitting a multi-scope query: the set every
// statement clamps to, plus the data-plane database they all live in.
type resolvedScopes struct {
	set    agentstore.ScopeSet
	dbPath string
	// entID is the caller's enterprise, carried so the caller of this helper does
	// not re-read it from the context.
	entID string
	// width and genEnabled are the route scope's region properties, resolved once.
	width      int
	genEnabled bool
}

// admitQueryScopes resolves the route scope plus any additional scopes into one
// admitted, co-resident scope set.
//
// The sequence matters and is not an implementation detail:
//
//  1. BOUND first, so an over-wide request costs one refusal rather than N
//     control-plane lookups.
//  2. RESOLVE each scope once, yielding its kind and its home region together. The
//     kind decides which selector namespace authorizes it; the region decides
//     whether the scopes can be read in one snapshot at all.
//  3. ADMIT per namespace, refusing the whole request on any scope out of reach.
//  4. CO-RESIDENCY last, because it is the only check whose failure is about the
//     deployment rather than the caller's authority, and a caller should learn they
//     cannot reach a scope before they learn it lives elsewhere.
//
// No data-plane statement executes before any of it.
func (s *memoryService) admitQueryScopes(ctx context.Context, routeScope string, additional []string) (*resolvedScopes, error) {
	// The single-scope path is the pre-existing one, untouched: same resolution,
	// same admission, same errors. A query naming no additional scopes must behave
	// identically to how it behaved before this capability existed.
	if len(additional) == 0 {
		tgt, err := s.resolveTarget(ctx, routeScope)
		if err != nil {
			return nil, err
		}
		// The namespace comes from the scope's KIND, resolved by the read above. One
		// scope is not a special case: the single-scope path is where subject reach was
		// silently useless, because this admission named the agent namespace itself.
		set, err := s.admitScopes(ctx, tgt.ns, routeScope)
		if err != nil {
			return nil, err
		}
		return &resolvedScopes{set: set, dbPath: tgt.dbPath, entID: tgt.entID, width: tgt.width, genEnabled: tgt.genEnabled}, nil
	}

	id, err := s.identity(ctx)
	if err != nil {
		return nil, err
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}

	// 1. The bound, counted over the DEDUPLICATED set including the route scope: a
	// caller naming the same subject twice has asked for one scope's work, and the
	// limit is about work. Refused with the limit named, never truncated to the
	// first N, because a truncated set answers a question nobody asked.
	named := []string{routeScope}
	seen := map[string]bool{routeScope: true}
	for _, raw := range additional {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			return nil, status.Error(codes.InvalidArgument, "An additional scope id must not be empty.")
		}
		if seen[sid] {
			continue
		}
		seen[sid] = true
		named = append(named, sid)
	}
	if max, over := s.scopesPerQueryExceeded(ctx, int64(len(named))); over {
		return nil, status.Errorf(codes.InvalidArgument,
			"A query may name at most %d scopes; this one names %d.", max, len(named))
	}

	// 2. One control-plane resolution per scope, cache-first, yielding kind and
	// region together. An unknown scope is NOT FOUND naming it: the caller asked
	// about something that does not exist, which is not an authorization outcome.
	type resolved struct {
		ns     authz.Namespace
		region string
	}
	info := make(map[string]resolved, len(named))
	byNamespace := map[authz.Namespace][]string{}
	for _, sid := range named {
		a, gerr := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, sid)
		if errors.Is(gerr, agentstore.ErrAgentNotFound) {
			return nil, scopeNotFound(sid)
		}
		if gerr != nil {
			glog.Errorf("QueryMemory: resolving scope %s: ent=%s: %v", sid, id.EnterpriseID, gerr)
			return nil, status.Error(codes.Internal, "Failed to resolve the requested scopes.")
		}
		ns := scopeNamespaceOf(a)
		info[sid] = resolved{ns: ns, region: a.Region}
		byNamespace[ns] = append(byNamespace[ns], sid)
	}

	// 3. Admission, per namespace, because the namespace follows the scope's kind.
	// A caller with blanket agent reach and no subject reach names an agent and a
	// subject and is refused: reach in one namespace never satisfies the other.
	admissions := make([]authz.Admission, 0, len(byNamespace))
	for _, ns := range authz.Namespaces() {
		ids := byNamespace[ns]
		if len(ids) == 0 {
			continue
		}
		a, aerr := authz.Admit(ctx, ns, ids...)
		if aerr != nil {
			glog.Infof("QueryMemory: DENY ent=%s ns=%s scopes=%v: %v (answering not-found)",
				id.EnterpriseID, ns, ids, aerr)
			// Refused as the not-found for the OFFENDING id, which is what makes this
			// indistinguishable from the resolution loop's answer above for the same id.
			// A refusal naming the namespace, or naming no id at all where the absent case
			// names one, would tell the caller which of the ids they named is real.
			var na *authz.NotAdmittedError
			if errors.As(aerr, &na) {
				return nil, scopeNotFound(na.ID)
			}
			if errors.Is(aerr, authz.ErrSelectorsUnresolved) {
				// A broken chain, not a reach outcome: nothing was decided about existence,
				// so this must not be dressed as an absence.
				glog.Errorf("QueryMemory: no resolved selectors on an authenticated call: ns=%s", ns)
				return nil, status.Error(codes.PermissionDenied, "not permitted")
			}
			return nil, scopeNotFound(ids[0])
		}
		admissions = append(admissions, a)
	}
	set, err := agentstore.AdmittedScopeSet(admissions...)
	if err != nil {
		// An empty resolved set is refused rather than executed: an empty result is
		// indistinguishable from "nothing matched", which reports an authorization
		// outcome as an absence of data.
		return nil, status.Error(codes.InvalidArgument, "The request resolved to no scope.")
	}

	// 4. Co-residency. Two databases cannot share a read snapshot, so combining
	// their results would present two instants as one consistent answer, which is
	// the defect class the platform has already ruled out for multi-section reads.
	// It is refused rather than satisfied by reading each database separately.
	routeRegion := info[routeScope].region
	regionName, rc, err := s.appdata.Config.DataPlane.ResolveRegion(routeRegion)
	if err != nil {
		glog.Errorf("QueryMemory: region %q no longer configured: ent=%s scope=%s: %v", routeRegion, id.EnterpriseID, routeScope, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the requested scopes.")
	}
	for _, sid := range named {
		if sid == routeScope {
			continue
		}
		other := info[sid]
		if other.region == routeRegion {
			continue
		}
		_, orc, oerr := s.appdata.Config.DataPlane.ResolveRegion(other.region)
		// Different region names may still resolve to one database; what the snapshot
		// needs is one DATABASE, so that is what is compared. A region that no longer
		// resolves is treated as a mismatch rather than an internal error: the scope
		// is unreachable from here either way, and naming it is the useful answer.
		if oerr == nil && orc.Database == rc.Database {
			continue
		}
		return nil, status.Errorf(codes.FailedPrecondition,
			"The scope %q is homed in region %q and cannot be queried together with %q in region %q; "+
				"query it on its own instead.", sid, other.region, routeScope, regionName)
	}

	// 5. Currency, last and on the resolved database: every admitted scope lives in
	// one region (step 4 refused the rest), so one check covers the whole query. A
	// combined query must not be able to reach a behind region by naming a co-resident
	// scope — the statements are the same statements, and they compile no better for
	// having been asked for two scopes at once.
	if err := refuseIfRegionBehind(s.appdata, "QueryMemory", regionName); err != nil {
		return nil, err
	}

	width := rc.EmbeddingDimensions
	if width <= 0 {
		width = agentstore.DefaultEmbeddingDimensions
	}
	glog.Infof("QueryMemory: ent=%s scopes=%v region=%s", id.EnterpriseID, named, regionName)
	return &resolvedScopes{
		set: set, dbPath: rc.Database, entID: id.EnterpriseID,
		width: width, genEnabled: s.appdata.RegionEmbeddingReady(rc),
	}, nil
}

// identity returns the caller's verified identity or the standard refusal.
func (s *memoryService) identity(ctx context.Context) (*authctx.Identity, error) {
	id, ok := authctx.From(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "No caller identity was found.")
	}
	return id, nil
}

// admitCommitScope resolves the ONE scope a commit writes: the request's
// target_scope when it names one, otherwise the scope named by the route.
//
// The target arrives in the BODY, so aclmw never saw it: the interceptor gates the
// route scope, and a body field that redirected the write past that gate would be a
// way around the whole selector layer. It is therefore resolved and admitted here,
// in the namespace its own kind selects, exactly as an additional query scope is.
//
// A commit writes exactly one scope by contract, and that holds even when two
// scopes share a data-plane database: a commit spanning scopes is impossible across
// regions, so permitting it for co-resident scopes would make the atomicity a
// caller relies on depend on deployment topology. The single-scope set returned
// here is what makes the store's writeTarget refusal unreachable in practice rather
// than load-bearing.
func (s *memoryService) admitCommitScope(ctx context.Context, routeScope, targetScope string) (*resolvedScopes, error) {
	target := strings.TrimSpace(targetScope)
	if target == "" || target == routeScope {
		// The default: the route's own scope, resolved and admitted by the path that
		// predates target_scope, byte for byte.
		tgt, err := s.resolveTarget(ctx, routeScope)
		if err != nil {
			return nil, err
		}
		// The namespace comes from the scope's KIND, resolved by the read above. One
		// scope is not a special case: the single-scope path is where subject reach was
		// silently useless, because this admission named the agent namespace itself.
		set, err := s.admitScopes(ctx, tgt.ns, routeScope)
		if err != nil {
			return nil, err
		}
		return &resolvedScopes{set: set, dbPath: tgt.dbPath, entID: tgt.entID, width: tgt.width, genEnabled: tgt.genEnabled}, nil
	}

	id, err := s.identity(ctx)
	if err != nil {
		return nil, err
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		return nil, status.Error(codes.FailedPrecondition, "The agent platform is not configured.")
	}
	a, err := s.appdata.AgentStore.GetAgent(ctx, id.EnterpriseID, target)
	if errors.Is(err, agentstore.ErrAgentNotFound) {
		return nil, scopeNotFound(target)
	}
	if err != nil {
		glog.Errorf("CommitMemory: resolving target scope %s: ent=%s: %v", target, id.EnterpriseID, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the target scope.")
	}
	ns := scopeNamespaceOf(a)
	adm, err := authz.Admit(ctx, ns, target)
	if err != nil {
		glog.Infof("CommitMemory: DENY ent=%s ns=%s target=%s: %v (answering not-found)",
			id.EnterpriseID, ns, target, err)
		if errors.Is(err, authz.ErrSelectorsUnresolved) {
			glog.Errorf("CommitMemory: no resolved selectors on an authenticated call: ns=%s", ns)
			return nil, status.Error(codes.PermissionDenied, "not permitted")
		}
		return nil, scopeNotFound(target)
	}
	set, err := agentstore.AdmittedScopeSet(adm)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "The request resolved to no scope.")
	}
	// The write lands in the TARGET's region, not the route's. Resolving it here is
	// what makes committing to a subject homed elsewhere work at all.
	regionName, rc, err := s.appdata.Config.DataPlane.ResolveRegion(a.Region)
	if err != nil {
		glog.Errorf("CommitMemory: region %q no longer configured: ent=%s scope=%s: %v", a.Region, id.EnterpriseID, target, err)
		return nil, status.Error(codes.Internal, "Failed to resolve the target scope.")
	}
	// Checked against the TARGET's region for the same reason the database is taken
	// from it: this write lands there, so the route scope's region being current says
	// nothing about whether this commit can be served. Refused rather than attempted,
	// so a commit cannot half-land on the objects that do exist.
	if err := refuseIfRegionBehind(s.appdata, "CommitMemory", regionName); err != nil {
		return nil, err
	}
	width := rc.EmbeddingDimensions
	if width <= 0 {
		width = agentstore.DefaultEmbeddingDimensions
	}
	glog.Infof("CommitMemory: ent=%s route=%s target=%s ns=%s region=%s", id.EnterpriseID, routeScope, target, ns, a.Region)
	return &resolvedScopes{
		set: set, dbPath: rc.Database, entID: id.EnterpriseID,
		width: width, genEnabled: s.appdata.RegionEmbeddingReady(rc),
	}, nil
}
