package authstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// These exercise the tier-change entry point against the emulator (same harness as
// store_test.go: SPANNER_EMULATOR_HOST + TEST_SPANNER_DB, skipped otherwise).
//
// What they are protecting: the platform derives every entitlement from the tier
// string and is indifferent to how it was set, so any source can write it. With two
// billing integrations that indifference lets one silently clobber the other, and a
// replayed cancellation from a dead subscription lands on a live one. The rules
// below are the whole defense, so each gets its own scenario.

// newTrialEnterprise creates an enterprise via the signup path and returns its id.
// It starts on the trial tier and is platform-owned, which is the state the first
// paid subscription acquires.
func newTrialEnterprise(t *testing.T, ctx context.Context, st *authstore.Store) string {
	t.Helper()
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: uniq("sub-tier"), Email: "tier@b.com", EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	ent, err := st.EntitlementFor(ctx, acc.ActiveEnterpriseID)
	if err != nil {
		t.Fatal(err)
	}
	if ent.Tier != entitlements.TierTrial {
		t.Fatalf("a new enterprise should start on the trial tier, got %q", ent.Tier)
	}
	return acc.ActiveEnterpriseID
}

// The first paid subscription on a platform-owned (trial) enterprise succeeds and
// takes ownership, so an adapter never has to coordinate a handover from nobody.
func TestSetTier_FirstPaidSubscriptionAcquiresOwnership(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	res, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierPro, Source: "stripe", OrderingToken: 100,
	})
	if err != nil {
		t.Fatalf("first paid write should succeed: %v", err)
	}
	if !res.OwnershipAcquired {
		t.Error("first write on a platform-owned enterprise should acquire ownership")
	}
	if res.PreviousTier != entitlements.TierTrial || res.Tier != entitlements.TierPro {
		t.Errorf("unexpected transition %s -> %s", res.PreviousTier, res.Tier)
	}
	if res.AccessTokensInvalidBefore.IsZero() {
		t.Error("a tier change must stamp the access-token invalidation watermark")
	}

	got, err := st.EntitlementFor(ctx, entID)
	if err != nil || got.Tier != entitlements.TierPro {
		t.Fatalf("persisted tier = %q err=%v, want pro", got.Tier, err)
	}
}

// A second source cannot write an enterprise another source owns — the failure
// mode two billing integrations would otherwise have.
func TestSetTier_NonOwnerRejected(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierPro, Source: "stripe", OrderingToken: 100,
	}); err != nil {
		t.Fatal(err)
	}
	_, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierEnterprise, Source: "aws-marketplace", OrderingToken: 200,
	})
	if !errors.Is(err, authstore.ErrTierNotOwned) {
		t.Fatalf("want ErrTierNotOwned, got %v", err)
	}
	if got, _ := st.EntitlementFor(ctx, entID); got.Tier != entitlements.TierPro {
		t.Fatalf("a rejected write changed the tier to %q", got.Tier)
	}
}

// A cancellation from a non-owner must not downgrade: the enterprise keeps the tier
// it is actually paying for. This is the specific case where "last write wins" would
// take a paying customer's platform away.
func TestSetTier_NonOwnerCancellationDoesNotDowngrade(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierTeam, Source: "stripe", OrderingToken: 10,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CancelSubscription(ctx, entID, "aws-marketplace", 99); !errors.Is(err, authstore.ErrTierNotOwned) {
		t.Fatalf("want ErrTierNotOwned for a non-owner cancellation, got %v", err)
	}
	if got, _ := st.EntitlementFor(ctx, entID); got.Tier != entitlements.TierTeam {
		t.Fatalf("non-owner cancellation downgraded the tier to %q", got.Tier)
	}
}

// A replayed or out-of-order event is rejected by its ordering token, so a
// redelivered notification cannot regress a tier.
func TestSetTier_StaleOrReplayedTokenRejected(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierTeam, Source: "stripe", OrderingToken: 500,
	}); err != nil {
		t.Fatal(err)
	}
	for _, tok := range []int64{500, 499, 0} { // exact replay, out-of-order, unset
		_, err := st.SetTier(ctx, entID, authstore.TierChange{
			Tier: entitlements.TierScale, Source: "stripe", OrderingToken: tok,
		})
		if !errors.Is(err, authstore.ErrTierStaleToken) {
			t.Fatalf("token %d: want ErrTierStaleToken, got %v", tok, err)
		}
	}
	if got, _ := st.EntitlementFor(ctx, entID); got.Tier != entitlements.TierTeam {
		t.Fatalf("a stale write changed the tier to %q", got.Tier)
	}
	// A strictly newer token from the owner still applies.
	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierScale, Source: "stripe", OrderingToken: 501,
	}); err != nil {
		t.Fatalf("a newer token from the owner should apply: %v", err)
	}
}

// Ownership moves between two real sources only through an explicit transfer, never
// as a side effect of a routine write — and afterwards the prior owner is the one
// being rejected. This is how a support intervention overrides a provider without a
// database edit.
func TestSetTier_ExplicitOwnershipTransfer(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierPro, Source: "stripe", OrderingToken: 1,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierEnterprise, Source: authstore.SourceOperator, OrderingToken: 2, TakeOwnership: true,
	})
	if err != nil {
		t.Fatalf("explicit transfer should succeed: %v", err)
	}
	if !res.OwnershipAcquired || res.PreviousSource != "stripe" || res.Source != authstore.SourceOperator {
		t.Fatalf("unexpected transfer result %+v", res)
	}
	// The prior owner is now a non-owner.
	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierScale, Source: "stripe", OrderingToken: 3,
	}); !errors.Is(err, authstore.ErrTierNotOwned) {
		t.Fatalf("the prior owner should be rejected after a transfer, got %v", err)
	}
	if got, _ := st.EntitlementFor(ctx, entID); got.Tier != entitlements.TierEnterprise {
		t.Fatalf("tier after transfer = %q, want enterprise", got.Tier)
	}
}

// The owner's cancellation lands on the terminal cancelled tier, NOT back on trial.
// Routing it to trial would block the account (correct) while telling a former
// annual subscriber that their *trial* ended and raising TRIAL_EXPIRED, which the
// console renders as a trial-specific prompt.
func TestSetTier_OwnerCancellationLandsOnCancelled(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.TierTeam, Source: "stripe", OrderingToken: 1,
	}); err != nil {
		t.Fatal(err)
	}
	res, err := st.CancelSubscription(ctx, entID, "stripe", 2)
	if err != nil {
		t.Fatalf("the owner's cancellation should succeed: %v", err)
	}
	if res.Tier != entitlements.TierCancelled {
		t.Fatalf("cancellation landed on %q, want cancelled", res.Tier)
	}
	got, err := st.EntitlementFor(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Tier != entitlements.TierCancelled {
		t.Fatalf("persisted tier = %q, want cancelled", got.Tier)
	}
	// And the resulting state blocks the caller with the cancellation reason rather
	// than the trial one — the whole point of a separate terminal tier.
	stt, _ := entitlements.NewState(got.Tier, got.TrialEndsAt)
	if stt.Active(time.Now()) {
		t.Error("a cancelled enterprise must not be active")
	}
	if stt.InactiveReason() != entitlements.ReasonSubscriptionCancelled {
		t.Fatalf("reason = %q, want %q", stt.InactiveReason(), entitlements.ReasonSubscriptionCancelled)
	}
}

// An unknown tier string is refused at the entry point rather than persisted: the
// fallback exists to survive a bad tier already in the row, not to make writing one
// acceptable.
func TestSetTier_UnknownTierRejected(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	if _, err := st.SetTier(ctx, entID, authstore.TierChange{
		Tier: entitlements.Tier("platinum-deluxe"), Source: "stripe", OrderingToken: 1,
	}); !errors.Is(err, authstore.ErrTierUnknown) {
		t.Fatalf("want ErrTierUnknown, got %v", err)
	}
	if got, _ := st.EntitlementFor(ctx, entID); got.Tier != entitlements.TierTrial {
		t.Fatalf("a rejected write changed the tier to %q", got.Tier)
	}
}

// A tier write against a missing enterprise is not-found, so a late provider event
// for a deleted account cannot resurrect billing state.
func TestSetTier_MissingEnterprise(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	if _, err := st.SetTier(ctx, uniq("no-such-ent"), authstore.TierChange{
		Tier: entitlements.TierPro, Source: "stripe", OrderingToken: 1,
	}); !errors.Is(err, authstore.ErrEnterpriseNotFound) {
		t.Fatalf("want ErrEnterpriseNotFound, got %v", err)
	}
}

// A lapsed, unowned trial is recorded as Free (add-free-tier, design D1), with the
// access-token invalidation every tier change carries; a second call is a no-op.
func TestTransitionTimeBounded_LapsedTrialBecomesFree(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)

	// Not due yet: the deadline is two weeks out.
	if applied, err := st.TransitionTimeBounded(ctx, entID, entitlements.TierTrial, entitlements.TierFree); err != nil || applied {
		t.Fatalf("a live trial must not transition: applied=%v err=%v", applied, err)
	}
	if _, err := st.SetTrialEndsAt(ctx, entID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	ids, err := st.LapsedUnownedTrials(ctx, time.Now(), 10000)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, id := range ids {
		found = found || id == entID
	}
	if !found {
		t.Fatal("a lapsed unowned trial must be listed as a transition candidate")
	}

	applied, err := st.TransitionTimeBounded(ctx, entID, entitlements.TierTrial, entitlements.TierFree)
	if err != nil || !applied {
		t.Fatalf("a lapsed unowned trial must transition: applied=%v err=%v", applied, err)
	}
	own, err := st.TierOwnershipFor(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	if own.Tier != entitlements.TierFree || own.Source != authstore.SourcePlatform {
		t.Fatalf("after transition: tier=%q source=%q, want free / platform", own.Tier, own.Source)
	}
	if again, err := st.TransitionTimeBounded(ctx, entID, entitlements.TierTrial, entitlements.TierFree); err != nil || again {
		t.Fatalf("a second transition must be a no-op: applied=%v err=%v", again, err)
	}
	// A Free enterprise is still unowned, so the first paid subscription acquires it.
	if res, err := st.SetTier(ctx, entID, authstore.TierChange{Tier: entitlements.TierPro, Source: "aws-marketplace", OrderingToken: time.Now().UnixNano()}); err != nil || !res.OwnershipAcquired {
		t.Fatalf("a paid subscription must acquire a Free enterprise: res=%+v err=%v", res, err)
	}
}

// A trial that a billing source acquired before the transition was recorded keeps
// its paid tier: the compare-and-set sees the owner and changes nothing.
func TestTransitionTimeBounded_ConvertedTrialIsUntouched(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	entID := newTrialEnterprise(t, ctx, st)
	if _, err := st.SetTrialEndsAt(ctx, entID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTier(ctx, entID, authstore.TierChange{Tier: entitlements.TierPro, Source: "aws-marketplace", OrderingToken: 1}); err != nil {
		t.Fatal(err)
	}
	applied, err := st.TransitionTimeBounded(ctx, entID, entitlements.TierTrial, entitlements.TierFree)
	if err != nil || applied {
		t.Fatalf("a converted trial must not transition: applied=%v err=%v", applied, err)
	}
	if own, _ := st.TierOwnershipFor(ctx, entID); own.Tier != entitlements.TierPro || own.Source != "aws-marketplace" {
		t.Fatalf("converted trial now tier=%q source=%q, want pro / aws-marketplace", own.Tier, own.Source)
	}
}

// The PostgreSQL SetTier passes GatewayPlanChange to SQL as a number, so the
// values are part of its contract.
func TestGatewayPlanChangeValues(t *testing.T) {
	if authstore.GatewayPlanKeep != 0 || authstore.GatewayPlanLost != 1 || authstore.GatewayPlanHeld != 2 {
		t.Fatal("GatewayPlanChange values changed; update the CASE in postgres SetTier")
	}
}
