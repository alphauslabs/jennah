package authstore

import (
	"context"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
)

// This file holds the cache-first wrappers for the security-sensitive hot
// resolvers. Each consults the in-process control-plane cache when it can give a
// definitive, sufficiently-fresh answer (zero Spanner reads) and otherwise falls
// through to the *Live method in store.go, which reads Spanner and repopulates
// the cache. The freshness gate (checkedRecently) enforces the D8 revocation
// staleness budget: a cached entry is trusted only while it was re-validated
// against Spanner within the budget, so a dropped invalidation delta cannot let a
// revoked credential be honored beyond the budget.

// ResolveAPIKey validates a presented key by hash and returns its tenancy. With
// the cache disabled it reads Spanner live. With the cache enabled it serves a
// definitive answer from cache when possible — an immediate rejection for a
// revoked/expired key (both monotonic, so a stale cache is still correct), or a
// valid result when the key was re-validated within the budget and its
// enterprise is cached — otherwise it falls through to a live read.
func (s *Store) ResolveAPIKey(ctx context.Context, keyHash string, now time.Time) (*ResolvedAPIKey, error) {
	if s.cache != nil {
		if rk, err, handled := s.resolveAPIKeyCache(keyHash, now); handled {
			return rk, err
		}
		glog.Infof("cpcache: miss for ResolveAPIKey(hash=%s)", keyHash)
	}
	return s.resolveAPIKeyLive(ctx, keyHash, now)
}

// resolveAPIKeyCache attempts to answer from cache. handled is false when the
// cache cannot give a definitive, fresh answer (miss, stale, or enterprise not
// cached), in which case the caller falls through to Spanner.
func (s *Store) resolveAPIKeyCache(keyHash string, now time.Time) (rk *ResolvedAPIKey, err error, handled bool) {
	kr, ok := s.cache.LookupAPIKey(keyHash)
	if !ok {
		return nil, nil, false // miss (or tombstoned) → live path
	}
	// Revocation and expiry are monotonic (a key never un-revokes and ExpiresAt is
	// fixed at creation), so a cached "invalid" is authoritative regardless of
	// freshness — reject immediately with no Spanner read.
	if !kr.RevokedAt.IsZero() || (!kr.ExpiresAt.IsZero() && !now.Before(kr.ExpiresAt)) {
		glog.Infof("cpcache: hit (invalid) for ResolveAPIKey(hash=%s)", keyHash)
		return nil, ErrAPIKeyInvalid, true
	}
	// Looks valid: only trust it while this node re-validated the key within the
	// budget, and only when the enterprise is present in cache (for the trial
	// deadline + existence). Otherwise re-validate live.
	if !s.checkedRecently(&s.keyCheck, keyHash, now) {
		return nil, nil, false
	}
	er, eok := s.cache.LookupEnterprise(kr.EnterpriseID)
	if !eok {
		return nil, nil, false // enterprise not cached (or tombstoned) → live path
	}
	out := &ResolvedAPIKey{
		KeyID:           kr.KeyID,
		EnterpriseID:    kr.EnterpriseID,
		CreatedByUserID: kr.CreatedByUserID,
		Scopes:          kr.Scopes,
		AgentSelectors:  kr.AgentSelectors,
		// Both selector namespaces come from the same cached row as the scopes, so a
		// key can never resolve its permissions against one freshness and its reach
		// against another.
		DatasetSelectors: kr.DatasetSelectors,
		SubjectSelectors: kr.SubjectSelectors,
		// The cached enterprise row carries the tier, so the key path resolves a paid
		// tier with no Spanner read — same source as the live path, same fallback for
		// an un-backfilled row.
		Tier: tierOrTrial(er.Tier),
	}
	if !er.TrialEndsAt.IsZero() {
		out.TrialEndsAt = er.TrialEndsAt
	}
	glog.Infof("cpcache: hit for ResolveAPIKey(hash=%s)", keyHash)
	return out, nil, true
}

// EntitlementForCached returns the enterprise's persisted tier and trial
// deadline, answering from the in-process control-plane cache when enabled and
// populated (zero Spanner reads). On a cache miss (or when the cache is
// disabled), it reads Enterprises with bounded staleness (confirming NotFound
// strongly) and populates the cache. Token mint/refresh paths must continue
// using the strong EntitlementFor method.
func (s *Store) EntitlementForCached(ctx context.Context, enterpriseID string) (out EnterpriseEntitlement, err error) {
	if s.cache != nil {
		if row, ok := s.cache.LookupEnterprise(enterpriseID); ok {
			return EnterpriseEntitlement{
				Tier:        tierOrTrial(row.Tier),
				TrialEndsAt: row.TrialEndsAt,
			}, nil
		}
	}
	defer logRead("EntitlementForCached", readWeak, time.Now(), &err)
	cols := []string{"TrialEndsAt", "Tier", "AccessTokensInvalidBefore", "LexicalEnabledAt", "LexicalReadyAt", "GatewayPlanEndedAt", "DeletedAt", "UpdatedAt"}
	row, rerr := s.controlPlaneRead(readWeak).ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, cols)
	if spanner.ErrCode(rerr) == codes.NotFound && !s.strongByDefault() {
		row, rerr = s.controlPlaneRead(readStrong).ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID}, cols)
	}
	if rerr != nil {
		return EnterpriseEntitlement{}, rerr
	}
	var (
		te, invalidBefore, lexEnabled, lexReady, gwEnded, deleted, updated spanner.NullTime
		tier                                                               spanner.NullString
	)
	if err = row.Columns(&te, &tier, &invalidBefore, &lexEnabled, &lexReady, &gwEnded, &deleted, &updated); err != nil {
		return EnterpriseEntitlement{}, err
	}
	s.cacheEnterprise(enterpriseID, te, tier, invalidBefore, lexEnabled, lexReady, gwEnded, deleted, updated)
	out.Tier = tierOrTrial(tier.StringVal)
	if te.Valid {
		out.TrialEndsAt = te.Time
	}
	return out, nil
}

// The two Count* resolvers below back counted-ceiling entitlement checks (live API
// keys, occupied seats). Both are cache-first for the same reason as the resolvers
// above — the cache is a full replica, so a populated cache answers with no
// Spanner read — but neither takes a staleness budget: a count is not a security
// decision the way revocation is, so at worst a stale count admits one object over
// the ceiling. Drift is add-cross-plane-reconciliation's concern, and the ceilings
// ship report-only precisely so the real distribution is known before any of this
// refuses a call.

// CountActiveAPIKeys returns how many usable (not revoked, not expired) API keys
// the enterprise holds at now. A revoked key occupies no slot, so revoking one
// frees capacity immediately.
func (s *Store) CountActiveAPIKeys(ctx context.Context, enterpriseID string, now time.Time) (n int64, err error) {
	if s.cache != nil {
		return int64(s.cache.CountActiveAPIKeys(enterpriseID, now)), nil
	}
	defer logRead("CountActiveAPIKeys", readWeak, time.Now(), &err)
	return s.countOne(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM ApiKeys
		      WHERE EnterpriseId = @ent AND DeletedAt IS NULL AND RevokedAt IS NULL
		        AND (ExpiresAt IS NULL OR ExpiresAt > @now)`,
		Params: map[string]any{"ent": enterpriseID, "now": now},
	})
}

// CountMembers returns how many live memberships the enterprise has — its
// occupied seats.
func (s *Store) CountMembers(ctx context.Context, enterpriseID string) (n int64, err error) {
	if s.cache != nil {
		return int64(s.cache.CountMemberships(enterpriseID)), nil
	}
	defer logRead("CountMembers", readWeak, time.Now(), &err)
	return s.countOne(ctx, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM Memberships WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID},
	})
}

// countOne runs a single-value COUNT(*) statement, so no row payload crosses the
// wire for a check that only needs a number.
// readWeak deliberately: these counts back COUNTED-CEILING entitlement checks,
// whose worst case is a bounded approximation (a race can admit one over the
// limit, reconciled out of band) rather than an incorrect refusal. Strengthening
// them would put a cross-region read on the create path to tighten a number that
// is already documented as approximate — the same call agentstore.CountAgents
// makes. Do not "fix" this to match the resolvers below.
func (s *Store) countOne(ctx context.Context, stmt spanner.Statement) (int64, error) {
	iter := s.controlPlaneRead(readWeak).Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// RoleForCached returns the user's role in the enterprise, or ErrNotMember.
// With the cache enabled, it answers from cpcache while the membership was
// re-validated within the staleness budget (zero Spanner reads), falling back
// to a weak read with strong confirmation on absence or tombstone. RefreshToken
// and other callers requiring an authoritative read must continue using RoleFor.
func (s *Store) RoleForCached(ctx context.Context, userID, enterpriseID string) (string, error) {
	if s.cache == nil {
		return s.RoleFor(ctx, userID, enterpriseID)
	}
	now := time.Now()
	if role, err, handled := s.roleForCache(userID, enterpriseID, now); handled {
		return role, err
	}
	glog.Infof("cpcache: miss for RoleForCached(user=%s ent=%s)", userID, enterpriseID)
	return s.roleForLive(ctx, userID, enterpriseID, now)
}

func (s *Store) roleForCache(userID, enterpriseID string, now time.Time) (string, error, bool) {
	if !s.checkedRecently(&s.mbrCheck, cpcache.MembershipKey(userID, enterpriseID), now) {
		return "", nil, false
	}
	mrow, ok := s.cache.LookupMembership(userID, enterpriseID)
	if !ok {
		glog.Infof("cpcache: hit (not member) for RoleForCached(user=%s ent=%s)", userID, enterpriseID)
		return "", ErrNotMember, true
	}
	glog.Infof("cpcache: hit for RoleForCached(user=%s ent=%s) role=%s", userID, enterpriseID, mrow.MembershipRole)
	return mrow.MembershipRole, nil, true
}

func (s *Store) roleForLive(ctx context.Context, userID, enterpriseID string, now time.Time) (string, error) {
	role, deletedAt, updatedAt, found, err := s.readMembership(ctx, readWeak, userID, enterpriseID)
	if err != nil {
		return "", err
	}
	if (!found || deletedAt.Valid) && !s.strongByDefault() {
		role, deletedAt, updatedAt, found, err = s.readMembership(ctx, readStrong, userID, enterpriseID)
		if err != nil {
			return "", err
		}
	}
	if !found {
		s.mbrCheck.Store(cpcache.MembershipKey(userID, enterpriseID), now)
		return "", ErrNotMember
	}
	s.cacheMembership(userID, enterpriseID, role, deletedAt, updatedAt, now)
	if deletedAt.Valid {
		return "", ErrNotMember
	}
	return role, nil
}

// ResolveForUser returns a user's effective permissions in an enterprise,
// resolving the live membership role (never a token claim) and expanding it: a
// built-in role from the code catalog (no further I/O) or a custom role's stored
// grants. It returns ErrNotMember when the user has no live membership.
//
// With the cache enabled this is served from the control-plane cache while the
// membership (and, for a custom role, the role) was re-validated within the
// staleness budget — so the RBAC authorization hot path takes no Spanner read in
// steady state. A role change or a removal propagates as a delta (and is bounded
// by the budget even if a delta is dropped), matching the API-key resolver's model.
func (s *Store) ResolveForUser(ctx context.Context, userID, enterpriseID string) (authz.Grant, error) {
	now := time.Now()
	if s.cache != nil {
		if g, err, handled := s.resolveForUserCache(userID, enterpriseID, now); handled {
			return g, err
		}
		glog.Infof("cpcache: miss for ResolveForUser(user=%s ent=%s)", userID, enterpriseID)
	}
	return s.resolveForUserLive(ctx, userID, enterpriseID, now)
}

// resolveForUserCache answers from cache when it can be trusted. handled is false
// (fall through to Spanner) on a miss or a not-recently-revalidated entry.
func (s *Store) resolveForUserCache(userID, enterpriseID string, now time.Time) (authz.Grant, error, bool) {
	if !s.checkedRecently(&s.mbrCheck, cpcache.MembershipKey(userID, enterpriseID), now) {
		return authz.Grant{}, nil, false
	}
	mrow, ok := s.cache.LookupMembership(userID, enterpriseID)
	if !ok {
		// Re-validated within the budget and absent → confirmed not a member.
		glog.Infof("cpcache: hit (not member) for ResolveForUser(user=%s ent=%s)", userID, enterpriseID)
		return authz.Grant{}, ErrNotMember, true
	}
	if set, isBuiltin := authz.Expand(mrow.MembershipRole); isBuiltin {
		sels, _ := authz.ExpandSelectors(mrow.MembershipRole)
		glog.Infof("cpcache: hit for ResolveForUser(user=%s ent=%s) builtin role=%s", userID, enterpriseID, mrow.MembershipRole)
		return authz.Grant{Permissions: set, Selectors: sels}, nil, true
	}
	// Custom role: its permission set must also be cached and fresh.
	roleID := mrow.MembershipRole
	if !s.checkedRecently(&s.roleCheck, cpcache.RoleKey(enterpriseID, roleID), now) {
		glog.Infof("cpcache: partial hit for ResolveForUser(user=%s ent=%s): custom role=%s not recently revalidated → live", userID, enterpriseID, roleID)
		return authz.Grant{}, nil, false
	}
	rrow, rok := s.cache.LookupRole(enterpriseID, roleID)
	if !rok {
		glog.Infof("cpcache: partial hit for ResolveForUser(user=%s ent=%s): custom role=%s missing/tombstoned → live", userID, enterpriseID, roleID)
		return authz.Grant{}, nil, false // role missing/tombstoned in cache → re-validate live
	}
	glog.Infof("cpcache: hit for ResolveForUser(user=%s ent=%s) custom role=%s", userID, enterpriseID, roleID)
	// Permissions and selectors come from the SAME cached row, so the two halves of
	// the grant can never disagree about how fresh they are.
	return authz.Grant{
		Permissions: authz.PermissionSetFromStrings(rrow.Permissions),
		Selectors:   selectorGrants(rrow.AgentSelectors, rrow.DatasetSelectors, rrow.SubjectSelectors),
	}, nil, true
}

// selectorGrants assembles a custom role's or key's stored per-namespace selector
// columns into the resolved grant. The two columns stay separate all the way
// through: containment and matching are per namespace, so agent reach must never
// be foldable into dataset reach at any point in the resolution path.
func selectorGrants(agentSels, datasetSels, subjectSels []string) authz.SelectorGrants {
	return authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
		authz.NamespaceAgent:   authz.SelectorSetFromStrings(agentSels),
		authz.NamespaceDataset: authz.SelectorSetFromStrings(datasetSels),
		authz.NamespaceSubject: authz.SelectorSetFromStrings(subjectSels),
	})
}

// readMembership reads one membership row in the given mode. found is false when
// the row is absent, reported separately from err so the caller can decide whether
// an absence is trustworthy rather than having it collapsed into an error.
func (s *Store) readMembership(ctx context.Context, m readMode, userID, enterpriseID string) (
	role string, deletedAt, updatedAt spanner.NullTime, found bool, err error) {
	start := time.Now()
	row, rerr := s.controlPlaneRead(m).ReadRow(ctx, "Memberships", spanner.Key{userID, enterpriseID},
		[]string{"Role", "DeletedAt", "UpdatedAt"})
	if rerr != nil {
		if spanner.ErrCode(rerr) == codes.NotFound {
			logModeRead("Memberships.get", m, start, false, nil)
			return "", deletedAt, updatedAt, false, nil
		}
		logModeRead("Memberships.get", m, start, false, rerr)
		return "", deletedAt, updatedAt, false, rerr
	}
	if cerr := row.Columns(&role, &deletedAt, &updatedAt); cerr != nil {
		return "", deletedAt, updatedAt, false, cerr
	}
	logModeRead("Memberships.get", m, start, true, nil)
	return role, deletedAt, updatedAt, true, nil
}

// readRole reads one custom-role row in the given mode, with the same
// found-separate-from-error contract as readMembership.
func (s *Store) readRole(ctx context.Context, m readMode, enterpriseID, roleID string) (
	perms, agentSels, datasetSels, subjectSels []string, deletedAt, updatedAt spanner.NullTime, found bool, err error) {
	start := time.Now()
	row, rerr := s.controlPlaneRead(m).ReadRow(ctx, "Roles", spanner.Key{enterpriseID, roleID},
		[]string{"Permissions", "AgentSelectors", "DatasetSelectors", "SubjectSelectors", "DeletedAt", "UpdatedAt"})
	if rerr != nil {
		if spanner.ErrCode(rerr) == codes.NotFound {
			logModeRead("Roles.get", m, start, false, nil)
			return nil, nil, nil, nil, deletedAt, updatedAt, false, nil
		}
		logModeRead("Roles.get", m, start, false, rerr)
		return nil, nil, nil, nil, deletedAt, updatedAt, false, rerr
	}
	if cerr := row.Columns(&perms, &agentSels, &datasetSels, &subjectSels, &deletedAt, &updatedAt); cerr != nil {
		return nil, nil, nil, nil, deletedAt, updatedAt, false, cerr
	}
	logModeRead("Roles.get", m, start, true, nil)
	return perms, agentSels, datasetSels, subjectSels, deletedAt, updatedAt, true, nil
}

// resolveForUserLive reads the membership (and, for a custom role, the role) from
// Spanner, populates the cache, and expands to a permission set.
//
// A NEGATIVE IS CONFIRMED BEFORE IT IS RETURNED OR MEMOIZED. The first read is
// weak. A membership that is FOUND and live is honored as-is — no extra read, so
// the authorization hot path is untouched. An apparent absence (no row, or a
// tombstoned one) is re-read strongly first, because an absence at
// T-readMaxStaleness says nothing about now: a member added moments ago, or one
// removed and re-added, can be missing from a weak read.
//
// The memoization is why this matters more here than elsewhere. The re-validation
// time recorded on absence lets resolveForUserCache answer ErrNotMember from a
// recent check plus a cache miss with NO read at all — so an absence that was
// never confirmed does not produce one wrong answer, it produces every answer on
// this node until the budget lapses. Recording only a CONFIRMED absence is the
// whole fix; the cache-first path above is correct given a trustworthy memo.
//
// The extra read is affordable because these callers are authenticated: it is
// attributable to a known principal and bounded by that principal's request rate.
// That is exactly why resolveAPIKeyLive does NOT do this — see its comment.
func (s *Store) resolveForUserLive(ctx context.Context, userID, enterpriseID string, now time.Time) (authz.Grant, error) {
	role, deletedAt, updatedAt, found, err := s.readMembership(ctx, readWeak, userID, enterpriseID)
	if err != nil {
		return authz.Grant{}, err
	}
	// strongByDefault: with no bound configured the first read was already
	// authoritative, so confirming it would be a second identical read.
	if (!found || deletedAt.Valid) && !s.strongByDefault() {
		role, deletedAt, updatedAt, found, err = s.readMembership(ctx, readStrong, userID, enterpriseID)
		if err != nil {
			return authz.Grant{}, err
		}
	}
	if !found {
		// Confirmed absent (or already strong), so it may be memoized.
		s.mbrCheck.Store(cpcache.MembershipKey(userID, enterpriseID), now)
		return authz.Grant{}, ErrNotMember
	}
	s.cacheMembership(userID, enterpriseID, role, deletedAt, updatedAt, now)
	if deletedAt.Valid {
		return authz.Grant{}, ErrNotMember
	}
	if set, isBuiltin := authz.Expand(role); isBuiltin {
		sels, _ := authz.ExpandSelectors(role)
		return authz.Grant{Permissions: set, Selectors: sels}, nil
	}
	return s.resolveCustomRoleLive(ctx, enterpriseID, role, now)
}

// resolveCustomRoleLive reads a custom role's grants from Spanner and caches them.
// Its negative is confirmed before being returned or memoized, for the same reason
// resolveForUserLive's is: a role created moments ago is absent from a weak read,
// and a memoized ErrRoleNotFound sticks for the whole staleness budget.
func (s *Store) resolveCustomRoleLive(ctx context.Context, enterpriseID, roleID string, now time.Time) (authz.Grant, error) {
	perms, agentSels, datasetSels, subjectSels, deletedAt, updatedAt, found, err := s.readRole(ctx, readWeak, enterpriseID, roleID)
	if err != nil {
		return authz.Grant{}, err
	}
	if (!found || deletedAt.Valid) && !s.strongByDefault() {
		perms, agentSels, datasetSels, subjectSels, deletedAt, updatedAt, found, err = s.readRole(ctx, readStrong, enterpriseID, roleID)
		if err != nil {
			return authz.Grant{}, err
		}
	}
	if !found {
		s.roleCheck.Store(cpcache.RoleKey(enterpriseID, roleID), now)
		return authz.Grant{}, ErrRoleNotFound
	}
	s.cacheRole(enterpriseID, roleID, perms, agentSels, datasetSels, subjectSels, deletedAt, updatedAt, now)
	if deletedAt.Valid {
		return authz.Grant{}, ErrRoleNotFound
	}
	return authz.Grant{
		Permissions: authz.PermissionSetFromStrings(perms),
		Selectors:   selectorGrants(agentSels, datasetSels, subjectSels),
	}, nil
}

// cacheMembership populates (or tombstones) the cached membership entry from a
// live read, using the row's commit timestamp for LWW ordering, and records the
// re-validation time. No-op when the cache is disabled.
func (s *Store) cacheMembership(userID, enterpriseID, role string, deletedAt, updatedAt spanner.NullTime, now time.Time) {
	if s.cache == nil {
		return
	}
	op := cpcache.OpUpsert
	if deletedAt.Valid {
		op = cpcache.OpDelete
	}
	s.cache.Apply(cpcache.Delta{
		Table:    cpcache.TableMemberships,
		Key:      cpcache.MembershipKey(userID, enterpriseID),
		Op:       op,
		Row:      cpcache.Row{EnterpriseID: enterpriseID, MembershipRole: role},
		CommitTs: nullTimeValue(updatedAt),
	})
	s.mbrCheck.Store(cpcache.MembershipKey(userID, enterpriseID), now)
}

// cacheRole populates (or tombstones) the cached custom-role entry from a live
// read and records the re-validation time. No-op when the cache is disabled.
func (s *Store) cacheRole(enterpriseID, roleID string, perms, agentSels, datasetSels, subjectSels []string, deletedAt, updatedAt spanner.NullTime, now time.Time) {
	if s.cache == nil {
		return
	}
	op := cpcache.OpUpsert
	if deletedAt.Valid {
		op = cpcache.OpDelete
	}
	s.cache.Apply(cpcache.Delta{
		Table: cpcache.TableRoles,
		Key:   cpcache.RoleKey(enterpriseID, roleID),
		Op:    op,
		Row: cpcache.Row{
			EnterpriseID: enterpriseID, Permissions: perms,
			AgentSelectors: agentSels, DatasetSelectors: datasetSels, SubjectSelectors: subjectSels,
		},
		CommitTs: nullTimeValue(updatedAt),
	})
	s.roleCheck.Store(cpcache.RoleKey(enterpriseID, roleID), now)
}

// cacheEnterprise populates (or tombstones) the cached enterprise entry from a
// live read using the row's real commit timestamp for correct last-writer-wins
// ordering against concurrent deltas. No-op when the cache is disabled.
func (s *Store) cacheEnterprise(enterpriseID string, trialEndsAt spanner.NullTime, tier spanner.NullString, invalidBefore, lexicalEnabledAt, lexicalReadyAt, gatewayPlanEndedAt, deletedAt, updatedAt spanner.NullTime) {
	if s.cache == nil {
		return
	}
	row := cpcache.Row{
		EnterpriseID:              enterpriseID,
		Tier:                      tier.StringVal,
		AccessTokensInvalidBefore: nullTimeValue(invalidBefore),
		LexicalEnabledAt:          nullTimeValue(lexicalEnabledAt),
		LexicalReadyAt:            nullTimeValue(lexicalReadyAt),
		GatewayPlanEndedAt:        nullTimeValue(gatewayPlanEndedAt),
	}
	if trialEndsAt.Valid {
		row.TrialEndsAt = trialEndsAt.Time
	}
	op := cpcache.OpUpsert
	if deletedAt.Valid {
		op = cpcache.OpDelete
	}
	s.cache.Apply(cpcache.Delta{
		Table:    cpcache.TableEnterprises,
		Key:      enterpriseID,
		Op:       op,
		Row:      row,
		CommitTs: nullTimeValue(updatedAt),
	})
}

// nullTimeValue returns the time or the zero time when the column is NULL.
func nullTimeValue(nt spanner.NullTime) time.Time {
	if nt.Valid {
		return nt.Time
	}
	return time.Time{}
}
