package services

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The overage band (add-marketplace-overage-metering, task 4.3): every scenario of
// the formation-overage spec's "Overage is available only through an active
// consumption subscription" and "The overage band ends at a hard ceiling", the
// multiple's effect on the next formation, and the entitlements delta's
// "billable enterprise's ceiling includes its overage band".

const (
	testConsumptionProduct     = "prod-consumption"
	testEntitlementOnlyProduct = "prod-contracts"
)

// newOverageFixture is a token fixture whose deployment serves one consumption
// listing and one entitlement-only listing, with the enterprise's control-plane
// row present so a multiple can be stored on it.
func newOverageFixture(t *testing.T) *tokenFixture {
	t.Helper()
	fx := newTokenFixture(t, &scriptedModel{})
	fx.memory.appdata.MarketplaceParams = app.MarketplaceParams{Listings: map[string]app.MarketplaceListing{
		testConsumptionProduct:     {ConsumptionDimension: "form_unit"},
		testEntitlementOnlyProduct: {},
	}}
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.InsertOrUpdateMap("Enterprises", map[string]any{
		"EnterpriseId": fx.entID, "RootUserId": "u-root", "CreatedAt": spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatalf("enterprise row: %v", err)
	}
	return fx
}

// useUnits records one meter row of n units this month.
func (fx *tokenFixture) useUnits(t *testing.T, n int64) {
	t.Helper()
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.Insert("AgentFormationUsage",
		[]string{"EnterpriseId", "CreatedAt", "FormationId", "ScopeId", "Region", "Units"},
		[]any{fx.entID, spanner.CommitTimestamp, uuid.NewString(), fx.scopeID, "us-east-1", n})}); err != nil {
		t.Fatalf("insert meter row: %v", err)
	}
}

// subscribe binds a subscription on product in state to the enterprise and
// returns its id.
func (fx *tokenFixture) subscribe(t *testing.T, product, state string) string {
	t.Helper()
	id := "arn:" + uuid.NewString()
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.InsertMap("BillingSubscriptions", map[string]any{
		"Source": "aws-marketplace", "SubscriptionId": id, "ProductRef": product,
		"EnterpriseId": fx.entID, "State": state, "CreatedAt": spanner.CommitTimestamp,
	})}); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}
	return id
}

func (fx *tokenFixture) setSubscriptionState(t *testing.T, id, state string) {
	t.Helper()
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.UpdateMap("BillingSubscriptions", map[string]any{
		"Source": "aws-marketplace", "SubscriptionId": id, "State": state,
	})}); err != nil {
		t.Fatalf("update subscription: %v", err)
	}
}

// setMultiple stores the enterprise's overage multiple, in halves.
func (fx *tokenFixture) setMultiple(t *testing.T, halves int64) {
	t.Helper()
	if _, err := fx.sc.Apply(context.Background(), []*spanner.Mutation{spanner.UpdateMap("Enterprises", map[string]any{
		"EnterpriseId": fx.entID, "OverageMultipleHalves": halves,
	})}); err != nil {
		t.Fatalf("set multiple: %v", err)
	}
}

// admit runs the formation ceiling for the enterprise on tier, with a fresh window
// read as each formation gets.
func (fx *tokenFixture) admit(tier entitlements.Tier) error {
	deadline := time.Time{}
	if tier == entitlements.TierTrial {
		deadline = time.Now().Add(24 * time.Hour)
	}
	return fx.memory.checkFormationCeiling(withTier(fx.caller, tier, deadline), fx.entID, fx.memory.newFormationWindowRead(fx.entID))
}

// reasonOf is errorReason for an error rather than a status.
func reasonOf(err error) string { return errorReason(status.Convert(err)) }

// wantAdmitted, wantAllowanceRefusal and wantOverageRefusal assert which of the
// three outcomes the ceiling gave. The two refusals are told apart by their
// reason, which is what the console keys on.
func wantAdmitted(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: refused (%v), want admitted", what, err)
	}
}

func wantAllowanceRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.ResourceExhausted || reasonOf(err) == ReasonFormationOverageLimit {
		t.Errorf("%s: %v (reason %q), want the plain allowance refusal", what, err, reasonOf(err))
	}
}

func wantOverageRefusal(t *testing.T, what string, err error) {
	t.Helper()
	if status.Code(err) != codes.ResourceExhausted || reasonOf(err) != ReasonFormationOverageLimit {
		t.Errorf("%s: %v (reason %q), want %s", what, err, reasonOf(err), ReasonFormationOverageLimit)
	}
}

// --- Overage is available only through an active consumption subscription ---

func TestOverage_ConsumptionSubscriberIsBillable(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 4) // opt in to 2x
	fx.useUnits(t, 550)
	wantAdmitted(t, "Pro at 550 with an active consumption subscription and 2x multiple", fx.admit(entitlements.TierPro))
}

func TestOverage_DefaultMultipleRefusesAtAllowance(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.useUnits(t, 550)
	err := fx.admit(entitlements.TierPro)
	wantOverageRefusal(t, "Pro at 550 with the default 0x multiple", err)
	msg := status.Convert(err).Message()
	for _, want := range []string{"overage limit", "550 units", "0 units", "root or administrator"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not name %q", msg, want)
		}
	}
}

func TestOverage_EntitlementOnlySubscriberIsNotBillable(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testEntitlementOnlyProduct, "active")
	fx.useUnits(t, 550)
	wantAllowanceRefusal(t, "Pro at 550 on the entitlement-only product", fx.admit(entitlements.TierPro))
}

func TestOverage_TierWithoutSubscriptionIsNotBillable(t *testing.T) {
	fx := newOverageFixture(t)
	fx.useUnits(t, 550)
	wantAllowanceRefusal(t, "an operator-set Pro at 550", fx.admit(entitlements.TierPro))
}

// The tier gate is applied from the caller's tier, so a subscription does not make
// Free or the trial billable.
func TestOverage_FreeAndTrialAreNeverBillable(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.useUnits(t, 10)
	wantAllowanceRefusal(t, "Free at its 10-unit day", fx.admit(entitlements.TierFree))
	fx.useUnits(t, 540)
	wantAllowanceRefusal(t, "trial at its 550 units", fx.admit(entitlements.TierTrial))
}

func TestOverage_GraceWindowIsNotBillable(t *testing.T) {
	fx := newOverageFixture(t)
	id := fx.subscribe(t, testConsumptionProduct, "pending_verification")
	fx.setMultiple(t, 4) // opt in to 2x
	fx.useUnits(t, 550)
	wantAllowanceRefusal(t, "Pro at 550 awaiting verification", fx.admit(entitlements.TierPro))
	fx.setSubscriptionState(t, id, "active")
	wantAdmitted(t, "the same enterprise once active again", fx.admit(entitlements.TierPro))
}

// Billability is read per formation, so a cancellation mid-month stops the band at
// the next one, with no new credential.
func TestOverage_CancellationStopsTheBandAtOnce(t *testing.T) {
	fx := newOverageFixture(t)
	id := fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 4) // opt in to 2x
	fx.useUnits(t, 700)
	wantAdmitted(t, "Pro at 700 while billable", fx.admit(entitlements.TierPro))
	fx.setSubscriptionState(t, id, "cancelled")
	wantAllowanceRefusal(t, "the next formation after the cancellation", fx.admit(entitlements.TierPro))
}

// --- The overage band ends at a hard ceiling ---

func TestOverage_HardCeiling(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 4) // opt in to 2x

	// The entitlements delta: admitted past 550, refusals begin at 1,542.
	fx.useUnits(t, 550)
	wantAdmitted(t, "550 used", fx.admit(entitlements.TierPro))
	fx.useUnits(t, 150)
	wantAdmitted(t, "700 used", fx.admit(entitlements.TierPro))
	fx.useUnits(t, 841)
	wantAdmitted(t, "1,541 used, one unit short of the ceiling", fx.admit(entitlements.TierPro))
	fx.useUnits(t, 1)

	err := fx.admit(entitlements.TierPro)
	wantOverageRefusal(t, "1,542 used", err)
	msg := status.Convert(err).Message()
	for _, want := range []string{"overage limit", "1542 units", "992", "root or administrator"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not name %q", msg, want)
		}
	}
}

// The formation that crosses the ceiling was admitted below it and finishes with
// all its units; only the next is refused. (Metering the crossing formation in full
// is the formation-units path; this pins the admission side.)
func TestOverage_CrossingFormationIsAdmitted(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 4) // opt in to 2x
	fx.useUnits(t, 1540)
	wantAdmitted(t, "1,540 of 1,542", fx.admit(entitlements.TierPro))
	fx.useUnits(t, 4) // the crossing formation's 4 units land
	wantOverageRefusal(t, "the formation after it, at 1,544", fx.admit(entitlements.TierPro))
}

// --- The multiple, read on every formation ---

func TestOverage_MultipleZeroTurnsOverageOff(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 0)
	fx.useUnits(t, 550)
	// Still billable, so the refusal says a root or administrator can lift it.
	wantOverageRefusal(t, "a 0x multiple at 550", fx.admit(entitlements.TierPro))
}

func TestOverage_RaisingTheMultipleAdmitsImmediately(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.useUnits(t, 550)
	wantOverageRefusal(t, "at the default 0x ceiling", fx.admit(entitlements.TierPro))
	fx.setMultiple(t, 8) // 0x to 4x
	wantAdmitted(t, "after raising to 4x", fx.admit(entitlements.TierPro))
}

func TestOverage_LoweringBelowUsageRefuses(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 4) // opt in to 2x
	fx.useUnits(t, 1200)
	wantAdmitted(t, "1,200 at 2x", fx.admit(entitlements.TierPro))
	fx.setMultiple(t, 2) // 1x: ceiling 550 + 496 = 1,046
	wantOverageRefusal(t, "1,200 after lowering to 1x", fx.admit(entitlements.TierPro))
}

// The multiple keeps its meaning across a tier change: 3x is 4,488 units on Scale.
func TestOverage_MultipleFollowsTheTier(t *testing.T) {
	fx := newOverageFixture(t)
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.setMultiple(t, 6)
	fx.useUnits(t, 1800+4487)
	wantAdmitted(t, "Scale one unit short of 1,800 + 4,488", fx.admit(entitlements.TierScale))
	fx.useUnits(t, 1)
	wantOverageRefusal(t, "Scale at 1,800 + 4,488", fx.admit(entitlements.TierScale))
}

// Ordinary use is unchanged for an enterprise that is not billable: one-unit
// formations refuse after the 550th.
func TestOverage_NotBillableRefusesAtTheAllowance(t *testing.T) {
	fx := newOverageFixture(t)
	fx.useUnits(t, 549)
	wantAdmitted(t, "549 of 550", fx.admit(entitlements.TierPro))
	fx.useUnits(t, 1)
	wantAllowanceRefusal(t, "550 of 550", fx.admit(entitlements.TierPro))
}

// No consumption listing configured: nobody is billable, whatever is stored.
func TestOverage_NoConsumptionListingMeansNoBand(t *testing.T) {
	fx := newOverageFixture(t)
	fx.memory.appdata.MarketplaceParams = app.MarketplaceParams{}
	fx.subscribe(t, testConsumptionProduct, "active")
	fx.useUnits(t, 550)
	wantAllowanceRefusal(t, "550 with no consumption listing configured", fx.admit(entitlements.TierPro))
}
