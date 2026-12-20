package authstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
)

// This file is the ONE place Enterprises.Tier is written. Everything that can
// change an enterprise's tier — the operator subcommand today, a billing
// provider's adapter later — goes through SetTier, for two reasons that both stop
// working the moment a second writer exists:
//
//   - Provenance. The platform derives every entitlement from the tier string and
//     is indifferent to how it was set. That indifference is what keeps billing
//     separable, but it also means a tier write is unauthenticated as to origin.
//     With one provider that is harmless; with two (direct billing alongside a
//     cloud marketplace listing), two independent event streams can write the same
//     enterprise with no way to tell which is authoritative, so a stale
//     notification from a dead subscription silently clobbers a live one. SetTier
//     records who owns the tier, rejects writes from anyone else, and rejects
//     replays and out-of-order deliveries by ordering token.
//
//   - Invalidation. A tier change has to invalidate the enterprise's outstanding
//     access tokens (they carry the tier, verified with no DB lookup). Doing that
//     in the same transaction as the write is what makes it unskippable: a source
//     cannot set a tier and forget to invalidate, because it cannot set a tier any
//     other way.

// SourcePlatform is the tier owner of an enterprise nobody is billing yet — a
// trial enterprise. It is stored as NULL/empty rather than a literal, so existing
// rows need no backfill, and it is the state that lets the FIRST paid subscription
// from any source acquire ownership rather than contend for it.
const SourcePlatform = ""

// SourceOperator is the tier source for a human intervention through the operator
// CLI. It is a source like any other: it must own the tier to write it, or take
// ownership explicitly, so a support fix is as auditable as a provider event.
const SourceOperator = "operator"

var (
	// ErrTierNotOwned is returned when a tier write comes from a source that does
	// not own the enterprise's tier. The tier is unchanged.
	ErrTierNotOwned = errors.New("tier is owned by another billing source")
	// ErrTierStaleToken is returned when a tier write's ordering token is not newer
	// than the last applied write's — a replay or an out-of-order delivery. The tier
	// is unchanged.
	ErrTierStaleToken = errors.New("tier write ordering token is not newer than the last applied")
	// ErrTierUnknown is returned when a write names a tier the catalog does not
	// define, which would leave the enterprise degrading to the fallback tier.
	ErrTierUnknown = errors.New("unknown tier")
)

// TierChange is one tier write. Source identifies the writer (SourceOperator, or a
// provider adapter's identifier) and is checked against the enterprise's current
// owner. OrderingToken must be strictly greater than the last applied write's for
// this enterprise; a source derives it from its own event stream (an event
// timestamp in epoch nanos, or a provider sequence number) so that replays and
// out-of-order deliveries are detectable without the platform knowing anything
// about the provider.
//
// TakeOwnership makes this an explicit ownership transfer rather than a routine
// write, which is the only way ownership ever moves between two non-platform
// sources — never as a side effect. It is what lets an operator override a
// provider during a support intervention without a database edit.
type TierChange struct {
	Tier          entitlements.Tier
	Source        string
	OrderingToken int64
	TakeOwnership bool
}

// TierChangeResult reports what a successful SetTier did, for logging and for the
// operator CLI to print.
type TierChangeResult struct {
	PreviousTier   entitlements.Tier
	PreviousSource string
	Tier           entitlements.Tier
	Source         string
	// OwnershipAcquired is true when this write took ownership of a
	// previously platform-owned (trial) enterprise, or transferred it explicitly.
	OwnershipAcquired bool
	// AccessTokensInvalidBefore is the watermark stamped by this change; access
	// tokens for the enterprise issued before it are superseded.
	AccessTokensInvalidBefore time.Time
}

// SetTier is the single entry point for changing an enterprise's tier. In one
// read-write transaction it checks provenance, applies the write, and stamps the
// access-token invalidation watermark so the change is effective at the client's
// next refresh rather than at its token's natural expiry.
//
// It returns ErrEnterpriseNotFound for a missing or tombstoned enterprise,
// ErrTierUnknown for a tier the catalog does not define, ErrTierNotOwned when in.
// Source is not the current owner (and is not taking ownership), and
// ErrTierStaleToken when the ordering token is not newer than the last applied.
// Every rejection is recorded and leaves the tier unchanged.
//
// Ownership: a platform-owned (trial) enterprise is acquired by the first source
// to write a tier, so no adapter has to coordinate a handover that never happened.
// Between two real sources, ownership moves only when in.TakeOwnership is set.
//
// Invalidation is stamped on EVERY tier change, without branching on direction. An
// upgrade must be immediate (a customer who just paid and is still blocked files a
// ticket); a downgrade is merely *allowed* to lag, so making it immediate too is
// permitted and is simpler than a direction-aware path — one less thing to get
// wrong in the case that matters least.
func (s *Store) SetTier(ctx context.Context, enterpriseID string, in TierChange) (out TierChangeResult, err error) {
	if _, known := entitlements.For(in.Tier); !known {
		return TierChangeResult{}, fmt.Errorf("%w: %q", ErrTierUnknown, in.Tier)
	}
	now := time.Now()
	err = s.readWriteTxn(ctx, "SetTier", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		out = TierChangeResult{} // reset on transaction retry

		row, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
			[]string{"Tier", "TierSource", "TierOrderingToken", "DeletedAt", "TrialEndsAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		if rerr != nil {
			return rerr
		}
		var (
			curTier, curSource spanner.NullString
			curToken           spanner.NullInt64
			deletedAt          spanner.NullTime
			trialEndsAt        spanner.NullTime
		)
		if cerr := row.Columns(&curTier, &curSource, &curToken, &deletedAt, &trialEndsAt); cerr != nil {
			return cerr
		}
		// A tombstoned enterprise is already gone; treat it as not found so a late
		// provider event cannot resurrect billing state for a deleted account.
		if deletedAt.Valid {
			return ErrEnterpriseNotFound
		}

		out.PreviousTier = tierOrTrial(curTier.StringVal)
		out.PreviousSource = curSource.StringVal
		out.Tier, out.Source = in.Tier, in.Source

		// Provenance: only the owning source may write, unless this is an explicit
		// transfer, or the enterprise is still platform-owned (trial) and this write
		// is the first paid subscription acquiring it.
		owner := curSource.StringVal
		switch {
		case owner == in.Source:
			// The owner writing its own enterprise: the ordinary case.
		case owner == SourcePlatform:
			out.OwnershipAcquired = true
		case in.TakeOwnership:
			out.OwnershipAcquired = true
		default:
			glog.Warningf("SetTier: REJECTED (not owner): enterprise=%s owner=%q source=%q tier=%s->%s token=%d",
				enterpriseID, owner, in.Source, out.PreviousTier, in.Tier, in.OrderingToken)
			return ErrTierNotOwned
		}

		// Ordering: reject a replay or an out-of-order delivery. Checked after
		// provenance so a non-owner's stale event is reported as the ownership problem
		// it is, not as an ordering one.
		if curToken.Valid && in.OrderingToken <= curToken.Int64 {
			glog.Warningf("SetTier: REJECTED (stale token): enterprise=%s source=%q token=%d last=%d",
				enterpriseID, in.Source, in.OrderingToken, curToken.Int64)
			return ErrTierStaleToken
		}

		out.AccessTokensInvalidBefore = now
		muts := []*spanner.Mutation{tierWrite(enterpriseID, in.Tier, in.Source, in.OrderingToken, now)}
		switch GatewayPlanChangeFor(out.PreviousTier, in.Tier, trialEndsAt.Time) {
		case GatewayPlanLost:
			muts = append(muts, spanner.UpdateMap("Enterprises", map[string]any{"EnterpriseId": enterpriseID, "GatewayPlanEndedAt": now}))
		case GatewayPlanHeld:
			muts = append(muts, spanner.UpdateMap("Enterprises", map[string]any{"EnterpriseId": enterpriseID, "GatewayPlanEndedAt": spanner.NullTime{}}))
		}
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return TierChangeResult{}, err
	}
	glog.Infof("SetTier: enterprise=%s tier=%s->%s source=%q->%q token=%d ownershipAcquired=%v accessTokensInvalidBefore=%s",
		enterpriseID, out.PreviousTier, out.Tier, out.PreviousSource, out.Source, in.OrderingToken,
		out.OwnershipAcquired, out.AccessTokensInvalidBefore.UTC().Format(time.RFC3339Nano))
	return out, nil
}

// GatewayPlanChange says what a tier change does to GatewayPlanEndedAt
// (gateway-in-trial, design D3).
type GatewayPlanChange int

const (
	// GatewayPlanKeep leaves it: the change neither takes the gateway away nor
	// gives it.
	GatewayPlanKeep GatewayPlanChange = iota
	// GatewayPlanLost sets it to the change's time: the change takes the gateway
	// away.
	GatewayPlanLost
	// GatewayPlanHeld clears it: the new tier includes the gateway.
	GatewayPlanHeld
)

// GatewayPlanChangeFor decides GatewayPlanChange for a change from tier from to
// tier to, for an enterprise with trialEndsAt. Both tiers are judged as they are
// in effect, so a trial that has already ended (and so is Free) does not "lose"
// the gateway again when an operator moves it to Free: its grace stays counted
// from TrialEndsAt.
func GatewayPlanChangeFor(from, to entitlements.Tier, trialEndsAt time.Time) GatewayPlanChange {
	had, _ := entitlements.NewState(from, trialEndsAt)
	has, _ := entitlements.NewState(to, trialEndsAt)
	switch {
	case has.Ent().GatewayGovernance:
		return GatewayPlanHeld
	case had.Ent().GatewayGovernance:
		return GatewayPlanLost
	default:
		return GatewayPlanKeep
	}
}

// GatewayGraceStart is when an enterprise's plan stopped including the gateway,
// for entitlements.GatewayStopsAt: gatewayPlanEndedAt when set, otherwise
// trialEndsAt (zero when neither is known).
func GatewayGraceStart(gatewayPlanEndedAt, trialEndsAt time.Time) time.Time {
	if !gatewayPlanEndedAt.IsZero() {
		return gatewayPlanEndedAt
	}
	return trialEndsAt
}

// tierWrite is the one mutation that changes Enterprises.Tier, shared by SetTier and
// TransitionTimeBounded. Every tier change invalidates the enterprise's outstanding
// access tokens in the same write as the tier itself, so no path can change a tier
// and skip the invalidation. SourcePlatform is stored as NULL, as signup leaves it.
func tierWrite(enterpriseID string, tier entitlements.Tier, source string, token int64, now time.Time) *spanner.Mutation {
	src := spanner.NullString{StringVal: source, Valid: source != SourcePlatform}
	return spanner.UpdateMap("Enterprises", map[string]any{
		"EnterpriseId":              enterpriseID,
		"Tier":                      string(tier),
		"TierSource":                src,
		"TierOrderingToken":         token,
		"AccessTokensInvalidBefore": now,
		"UpdatedAt":                 spanner.CommitTimestamp, // control-plane-cache poller
	})
}

// ErasureTierMutation moves an enterprise to the terminal cancelled tier as the
// first step of its dormancy erasure (add-free-tier, design D10), with the access-
// token invalidation every tier change carries, so nothing new is written to the
// enterprise while it is erased. It is a mutation, not a write, because it must
// commit in the same transaction as the erasure intent. The dormancy store's own
// eligibility re-check (platform-owned, Free, unbilled) stands in for SetTier's
// provenance check, which a platform-source write would not pass.
func ErasureTierMutation(enterpriseID string, now time.Time) *spanner.Mutation {
	return tierWrite(enterpriseID, entitlements.TierCancelled, SourcePlatform, now.UnixNano(), now)
}

// TransitionTimeBounded records a time-bounded tier's transition on the enterprise
// record (add-free-tier, design D1): a trial past its deadline becomes to (Free).
// Callers are already treated as the transition tier from their credential alone;
// this write makes the record agree.
//
// A COMPARE-AND-SET, and the reason it is not a SetTier call. It applies only
// while the enterprise still holds from, no billing source owns its tier, and the
// deadline has passed, all re-read inside the transaction. So a trial that bound a
// paid subscription between the caller's scan and this write keeps its paid tier:
// SetTier would let the platform source "acquire" it, which is exactly wrong here.
// The ordering token is the deadline in epoch nanoseconds, so a replay is a no-op.
//
// applied reports whether the write happened; false with a nil error is the
// ordinary "nothing to do" (already transitioned, converted, or not yet due).
func (s *Store) TransitionTimeBounded(ctx context.Context, enterpriseID string, from, to entitlements.Tier) (applied bool, err error) {
	if _, known := entitlements.For(to); !known {
		return false, fmt.Errorf("%w: %q", ErrTierUnknown, to)
	}
	now := time.Now()
	err = s.readWriteTxn(ctx, "TransitionTimeBounded", func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		applied = false // reset on transaction retry
		row, rerr := txn.ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
			[]string{"Tier", "TierSource", "TierOrderingToken", "TrialEndsAt", "DeletedAt"})
		if spanner.ErrCode(rerr) == codes.NotFound {
			return ErrEnterpriseNotFound
		}
		if rerr != nil {
			return rerr
		}
		var (
			tier, source spanner.NullString
			token        spanner.NullInt64
			deadline     spanner.NullTime
			deletedAt    spanner.NullTime
		)
		if cerr := row.Columns(&tier, &source, &token, &deadline, &deletedAt); cerr != nil {
			return cerr
		}
		if deletedAt.Valid {
			return ErrEnterpriseNotFound
		}
		if tierOrTrial(tier.StringVal) != from || source.StringVal != SourcePlatform ||
			!deadline.Valid || now.Before(deadline.Time) {
			return nil
		}
		next := deadline.Time.UnixNano()
		if token.Valid && next <= token.Int64 {
			return nil
		}
		applied = true
		return txn.BufferWrite([]*spanner.Mutation{tierWrite(enterpriseID, to, SourcePlatform, next, now)})
	})
	if err != nil {
		return false, err
	}
	if applied {
		glog.Infof("TransitionTimeBounded: enterprise=%s tier=%s->%s source=platform accessTokensInvalidBefore=%s",
			enterpriseID, from, to, now.UTC().Format(time.RFC3339Nano))
	}
	return applied, nil
}

// LapsedUnownedTrials lists enterprises still recorded as trial, owned by no
// billing source, whose deadline is at or before now: the candidates
// TransitionTimeBounded will move to Free. Cross-enterprise by design (it is a
// sweep); the Enterprises table is small and control-plane.
func (s *Store) LapsedUnownedTrials(ctx context.Context, now time.Time, limit int) (ids []string, err error) {
	defer logRead("LapsedUnownedTrials", readStrong, time.Now(), &err)
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT EnterpriseId FROM Enterprises
		      WHERE Tier = @trial AND TierSource IS NULL AND TrialEndsAt <= @now AND DeletedAt IS NULL
		      LIMIT @limit`,
		Params: map[string]any{"trial": string(entitlements.TierTrial), "now": now, "limit": int64(limit)},
	})
	err = iter.Do(func(r *spanner.Row) error {
		var id string
		if cerr := r.Column(0, &id); cerr != nil {
			return cerr
		}
		ids = append(ids, id)
		return nil
	})
	return ids, err
}

// TierOwnership is the provenance side of an enterprise's tier: what it is, who
// owns it, and the last ordering token applied. It is the read counterpart to
// SetTier's write.
type TierOwnership struct {
	Tier entitlements.Tier
	// Source is the owning billing source, empty for a platform-owned (trial)
	// enterprise — the state the first paid subscription acquires.
	Source string
	// OrderingToken is the last applied write's token, zero when none has been
	// applied (so any token is newer).
	OrderingToken int64
}

// External reports whether the tier is owned by an external billing source
// rather than by the platform or an operator. It is the question the console
// actually asks — an externally owned plan must not offer an in-app plan change,
// because the foreign write would be rejected server-side.
func (o TierOwnership) External() bool {
	return o.Source != SourcePlatform && o.Source != SourceOperator
}

// TierOwnershipFor reads an enterprise's tier provenance. It exists because
// EntitlementFor deliberately returns only what the token mint needs (tier and
// trial deadline); knowing *who owns* the tier is a billing-surface question, and
// answering it from the same read would put a column nothing else wants on the
// hot path.
func (s *Store) TierOwnershipFor(ctx context.Context, enterpriseID string) (out TierOwnership, err error) {
	defer logRead("TierOwnershipFor", readStrong, time.Now(), &err)
	var row *spanner.Row
	row, err = s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
		[]string{"Tier", "TierSource", "TierOrderingToken", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return TierOwnership{}, ErrEnterpriseNotFound
	}
	if err != nil {
		return TierOwnership{}, err
	}
	var (
		tier, source spanner.NullString
		token        spanner.NullInt64
		deletedAt    spanner.NullTime
	)
	if err = row.Columns(&tier, &source, &token, &deletedAt); err != nil {
		return TierOwnership{}, err
	}
	if deletedAt.Valid {
		return TierOwnership{}, ErrEnterpriseNotFound
	}
	return TierOwnership{
		Tier:          tierOrTrial(tier.StringVal),
		Source:        source.StringVal,
		OrderingToken: token.Int64,
	}, nil
}

// CancelSubscription ends the enterprise's subscription by moving it to the
// terminal cancelled tier. It is a thin, named wrapper over SetTier so a
// cancellation cannot be expressed as "set the tier back to trial" — which would
// block the account (correct) but present a former annual subscriber with an
// expired *trial* and a TRIAL_EXPIRED reason the console renders as a
// trial-specific prompt. The trial deadline is immutable and long past for such an
// account, so there is no way to make trial mean "cancelled".
//
// It is subject to the same provenance rules as any other write: a cancellation
// from a source that does not own the tier is rejected and the enterprise keeps
// its paid tier, which is exactly the protection a second billing integration
// needs.
func (s *Store) CancelSubscription(ctx context.Context, enterpriseID, source string, orderingToken int64) (TierChangeResult, error) {
	return s.SetTier(ctx, enterpriseID, TierChange{
		Tier:          entitlements.TierCancelled,
		Source:        source,
		OrderingToken: orderingToken,
	})
}

// AccessTokenSuperseded reports whether an access token for enterpriseID issued at
// issuedAt has been invalidated by a tier change. It is the read side of the
// invalidation watermark and is deliberately cache-only: the auth interceptor
// verifies a token with no Spanner read, and adding one here would put a database
// round trip in front of every authenticated RPC.
//
// A cache miss (or a disabled cache) therefore answers false. The cost of that
// fail-open is bounded and is exactly the pre-change behavior: the client keeps its
// old tier until the access token expires on its own. The cost of failing closed
// would be rejecting valid tokens whenever the cache is cold.
func (s *Store) AccessTokenSuperseded(enterpriseID string, issuedAt time.Time) bool {
	if s.cache == nil || issuedAt.IsZero() {
		return false
	}
	row, ok := s.cache.LookupEnterprise(enterpriseID)
	if !ok || row.AccessTokensInvalidBefore.IsZero() {
		return false
	}
	return issuedAt.Before(row.AccessTokensInvalidBefore)
}

// GatewayGraceStart returns when enterpriseID's plan stopped including the
// gateway (see the package function GatewayGraceStart). It is read only for an
// enterprise whose plan does not include the gateway, so it is off the path of
// every entitled call. When the control-plane cache is enabled and holds the
// enterprise row, it answers from memory with no Spanner read. A missing or
// deleted enterprise gives the zero time.
func (s *Store) GatewayGraceStart(ctx context.Context, enterpriseID string) (time.Time, error) {
	if s.cache != nil {
		if row, ok := s.cache.LookupEnterprise(enterpriseID); ok {
			return GatewayGraceStart(row.GatewayPlanEndedAt, row.TrialEndsAt), nil
		}
	}
	row, err := s.sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{enterpriseID},
		[]string{"GatewayPlanEndedAt", "TrialEndsAt", "DeletedAt"})
	if spanner.ErrCode(err) == codes.NotFound {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	var ended, trial, deleted spanner.NullTime
	if err := row.Columns(&ended, &trial, &deleted); err != nil {
		return time.Time{}, err
	}
	if deleted.Valid {
		return time.Time{}, nil
	}
	return GatewayGraceStart(ended.Time, trial.Time), nil
}
