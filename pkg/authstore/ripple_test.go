package authstore_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
)

// Emulator tests for add-ripple-login (same harness as store_test.go).

func rippleIn(org, user string) authstore.RippleUpsertInput {
	sub, isRoot := org, true
	if user != "" {
		sub, isRoot = org+"."+user, false
	}
	return authstore.RippleUpsertInput{
		Subject: sub, OrgID: org, IsRoot: isRoot,
		Email: uniq("r") + "@ripple.example", DisplayName: sub,
	}
}

func liveMembers(t *testing.T, ctx context.Context, st *authstore.Store, entID string) map[string]string {
	t.Helper()
	ms, err := st.ListMembers(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range ms {
		out[m.UserID] = m.Role
	}
	return out
}

func TestUpsertRippleAccountOrgLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	org := uniq("MSP")

	// A sub-user before activation: rejected, nothing written.
	if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, "early")); !errors.Is(err, authstore.ErrRippleOrgNotActivated) {
		t.Fatalf("sub-user before activation: err = %v", err)
	}

	// Root activates the org.
	root, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
	if err != nil {
		t.Fatal(err)
	}
	if !root.IsNewUser || root.ActiveEnterpriseID == "" {
		t.Fatalf("root = %+v", root)
	}
	if got, _ := st.RootUserID(ctx, root.ActiveEnterpriseID); got != root.UserID {
		t.Fatalf("root of org enterprise = %q, want %q", got, root.UserID)
	}

	// Sub-users auto-join as members of the same enterprise.
	alice, err := st.UpsertRippleAccount(ctx, rippleIn(org, "alice"))
	if err != nil {
		t.Fatal(err)
	}
	if alice.ActiveEnterpriseID != root.ActiveEnterpriseID || !alice.IsNewUser {
		t.Fatalf("alice = %+v, want enterprise %s", alice, root.ActiveEnterpriseID)
	}
	// The early sub-user can now sign in too.
	if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, "early")); err != nil {
		t.Fatalf("early after activation: %v", err)
	}
	m := liveMembers(t, ctx, st, root.ActiveEnterpriseID)
	if len(m) != 3 || m[root.UserID] != authstore.RoleRoot || m[alice.UserID] != authstore.RoleMember {
		t.Fatalf("members = %v", m)
	}

	// Returning sign-ins are stable and not new.
	again, err := st.UpsertRippleAccount(ctx, rippleIn(org, "alice"))
	if err != nil || again.UserID != alice.UserID || again.IsNewUser {
		t.Fatalf("returning alice = %+v, %v", again, err)
	}
	rootAgain, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
	if err != nil || rootAgain.UserID != root.UserID || rootAgain.ActiveEnterpriseID != root.ActiveEnterpriseID {
		t.Fatalf("returning root = %+v, %v", rootAgain, err)
	}

	// A member removed in jennah is not re-added by signing in again.
	if err := st.RemoveMember(ctx, root.ActiveEnterpriseID, alice.UserID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, "alice")); !errors.Is(err, authstore.ErrNoMembership) {
		t.Fatalf("removed alice: err = %v, want ErrNoMembership", err)
	}
	if _, ok := liveMembers(t, ctx, st, root.ActiveEnterpriseID)[alice.UserID]; ok {
		t.Fatal("removed member was re-added")
	}
}

func TestUpsertRippleAccountDoesNotLinkByEmail(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	email := uniq("same") + "@x.com"
	googleUser, _ := signup(t, ctx, st, email)

	in := rippleIn(uniq("MSP"), "")
	in.Email = email
	acc, err := st.UpsertRippleAccount(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if acc.UserID == googleUser {
		t.Fatal("ripple identity was linked to the google account by email")
	}
}

func TestUpsertRippleAccountConcurrentRootsMakeOneEnterprise(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	org := uniq("MSP")

	const n = 4
	var wg sync.WaitGroup
	ents := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			acc, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
			if err == nil {
				ents[i] = acc.ActiveEnterpriseID
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("racer %d: %v", i, errs[i])
		}
		if ents[i] != ents[0] {
			t.Fatalf("racers landed in different enterprises: %v", ents)
		}
	}
	m := liveMembers(t, ctx, st, ents[0])
	roots := 0
	for _, role := range m {
		if role == authstore.RoleRoot {
			roots++
		}
	}
	if len(m) != 1 || roots != 1 {
		t.Fatalf("members = %v, want exactly one root", m)
	}
}

func TestUpsertRippleAccountReactivatesAfterEnterpriseDeleted(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	sc := rawClient(t, ctx, db)
	org := uniq("MSP")

	first, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
	if err != nil {
		t.Fatal(err)
	}
	// Mark the org's enterprise deleted, then a new root identity for the same
	// org (e.g. a recreated Ripple root) must get a fresh enterprise.
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.UpdateMap("Enterprises", map[string]any{
		"EnterpriseId": first.ActiveEnterpriseID, "DeletedAt": time.Now(),
	})}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, "bob")); !errors.Is(err, authstore.ErrRippleOrgNotActivated) {
		t.Fatalf("sub-user of deleted org enterprise: err = %v", err)
	}
	// Drop the old root identity so the next root sign-in is a new identity,
	// as it would be for a Ripple root recreated after the enterprise was deleted.
	if _, err := sc.Apply(ctx, []*spanner.Mutation{spanner.Delete("UserIdentities", spanner.Key{authstore.ProviderRipple, org})}); err != nil {
		t.Fatal(err)
	}
	second, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
	if err != nil {
		t.Fatal(err)
	}
	if second.ActiveEnterpriseID == first.ActiveEnterpriseID || second.ActiveEnterpriseID == "" {
		t.Fatalf("reactivation reused the deleted enterprise: %+v", second)
	}
}

// Auto-join is a way of gaining a seat, so the ceiling must bind it exactly as
// it binds an accepted invitation.
func TestUpsertRippleAccountEnforcesSeatCeiling(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	org := uniq("MSP")
	root, err := st.UpsertRippleAccount(ctx, rippleIn(org, ""))
	if err != nil {
		t.Fatal(err)
	}
	ent, err := st.EntitlementFor(ctx, root.ActiveEnterpriseID)
	if err != nil {
		t.Fatal(err)
	}
	limits, _ := entitlements.For(ent.Tier)
	max := limits.MaxSeats
	if max == entitlements.Unlimited || max <= 1 {
		t.Skipf("tier %q declares MaxSeats=%d; this test needs a finite ceiling above 1", ent.Tier, max)
	}
	if !entitlements.Enforced(entitlements.LimitSeats) {
		t.Skip("the seat ceiling is report-only; joins are admitted by design")
	}
	for i := int64(1); i < max; i++ {
		if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, uniq("u"))); err != nil {
			t.Fatalf("join %d of %d: %v", i, max-1, err)
		}
	}
	if _, err := st.UpsertRippleAccount(ctx, rippleIn(org, uniq("over"))); !errors.Is(err, authstore.ErrSeatCeilingReached) {
		t.Fatalf("join over the ceiling: err = %v, want ErrSeatCeilingReached", err)
	}
}

func TestRippleThrottle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	th := authstore.RippleThrottle{Window: 30 * time.Minute, UsernameMax: 3, AddressMax: 5}
	now := time.Now()
	user := authstore.RippleUsernameKey(uniq("Alice"))
	addr := authstore.RippleAddressKey(uniq("203.0.113"))

	for i := 0; i < 3; i++ {
		if err := st.CheckRippleThrottle(ctx, th, user, addr, now); err != nil {
			t.Fatalf("attempt %d refused early: %v", i+1, err)
		}
		if err := st.RecordRippleFailure(ctx, th, user, addr, now); err != nil {
			t.Fatal(err)
		}
	}
	// The 4th attempt for this username is refused before Ripple is contacted.
	if err := st.CheckRippleThrottle(ctx, th, user, addr, now); !errors.Is(err, authstore.ErrRippleThrottled) {
		t.Fatalf("4th attempt: err = %v", err)
	}
	// After the window, the username may try again.
	if err := st.CheckRippleThrottle(ctx, th, user, "", now.Add(31*time.Minute)); err != nil {
		t.Fatalf("after window: %v", err)
	}
	// Success clears the username counter.
	if err := st.ClearRippleFailures(ctx, user); err != nil {
		t.Fatal(err)
	}
	if err := st.CheckRippleThrottle(ctx, th, user, "", now); err != nil {
		t.Fatalf("after clear: %v", err)
	}

	// The address limit binds across usernames.
	for i := 0; i < 2; i++ {
		other := authstore.RippleUsernameKey(uniq("other"))
		if err := st.RecordRippleFailure(ctx, th, other, addr, now); err != nil {
			t.Fatal(err)
		}
	}
	fresh := authstore.RippleUsernameKey(uniq("fresh"))
	if err := st.CheckRippleThrottle(ctx, th, fresh, addr, now); !errors.Is(err, authstore.ErrRippleThrottled) {
		t.Fatalf("address over limit: err = %v", err)
	}
}

func TestRippleUsernameKeyHidesUsername(t *testing.T) {
	k := authstore.RippleUsernameKey(" Alice@Example.com ")
	if k != authstore.RippleUsernameKey("alice@example.com") {
		t.Fatal("username key is not case/space-insensitive")
	}
	if len(k) != 2+64 || k[:2] != "u:" {
		t.Fatalf("key = %q", k)
	}
}
