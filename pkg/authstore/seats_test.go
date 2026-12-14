package authstore_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/alphauslabs/jennah/pkg/token"
)

// The seat ceiling has to bind at ACCEPT time, not just at invite time: any number
// of invites can be issued while there is room, and if each acceptance is admitted
// on the strength of "there was room when I was invited", the enterprise ends up
// over its ceiling. These run against the emulator (same harness as store_test.go).

// newMemberUser creates a fresh user (with their own root enterprise) who can accept
// an invitation into someone else's enterprise.
func newMemberUser(t *testing.T, ctx context.Context, st *authstore.Store, email string) string {
	t.Helper()
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: uniq("sub-seat"), Email: email, EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return acc.UserID
}

// Several invites issued while seats were available must not ALL be acceptable: once
// the ceiling is reached, the next acceptance is refused. This is the gap that an
// invite-time-only check cannot close.
func TestAcceptInvitationEnforcesSeatCeiling(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, "seat-root@b.com")

	// The enterprise is on trial; find how many seats that actually allows so the test
	// tracks the catalog instead of hardcoding a number that pricing may change.
	ent, err := st.EntitlementFor(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	limits, _ := entitlements.For(ent.Tier)
	max := limits.MaxSeats
	if max == entitlements.Unlimited || max <= 1 {
		t.Skipf("tier %q declares MaxSeats=%d; this test needs a finite ceiling above 1", ent.Tier, max)
	}
	if !entitlements.Enforced(entitlements.LimitSeats) {
		t.Skip("the seat ceiling is report-only; acceptance is admitted by design")
	}

	// Root already holds one seat. Issue invites for every remaining seat PLUS one
	// extra — all created while there was room, which is the hazard.
	expires := time.Now().Add(time.Hour)
	free := max - 1
	tokens := make([]string, 0, free+1)
	for i := int64(0); i < free+1; i++ {
		raw, _ := invite(t, ctx, st, entID, uniq("seat-invitee")+"@b.com", authstore.RoleMember, rootUser, expires)
		tokens = append(tokens, raw)
	}

	// Accepting up to the ceiling succeeds.
	for i, raw := range tokens[:free] {
		user := newMemberUser(t, ctx, st, uniq("seat-user")+"@b.com")
		if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), user, time.Now()); err != nil {
			t.Fatalf("accept %d of %d free seats should succeed: %v", i+1, free, err)
		}
	}

	// The one past the ceiling is refused, and the membership is not granted.
	extraUser := newMemberUser(t, ctx, st, uniq("seat-overflow")+"@b.com")
	_, _, err = st.AcceptInvitation(ctx, token.HashInviteToken(tokens[free]), extraUser, time.Now())
	if !errors.Is(err, authstore.ErrSeatCeilingReached) {
		t.Fatalf("accept past the ceiling: want ErrSeatCeilingReached, got %v", err)
	}
	if _, err := st.RoleFor(ctx, extraUser, entID); !errors.Is(err, authstore.ErrNotMember) {
		t.Fatalf("a refused acceptance must grant no membership, got err=%v", err)
	}

	// And the seat count stopped exactly at the ceiling.
	seats, err := st.CountMembers(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	if seats != max {
		t.Fatalf("seats = %d, want exactly the ceiling %d", seats, max)
	}
}

// Re-accepting an invitation as an existing member must never be refused: a live
// membership already holds its seat, so the accept adds none.
func TestAcceptInvitationExistingMemberIgnoresCeiling(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, "seat-idem-root@b.com")
	limits, _ := entitlements.For(entitlements.TierTrial)
	if limits.MaxSeats == entitlements.Unlimited {
		t.Skip("no finite seat ceiling to test against")
	}

	// Fill the enterprise to its ceiling.
	expires := time.Now().Add(time.Hour)
	var lastRaw, lastUser string
	for i := int64(1); i < limits.MaxSeats; i++ {
		raw, _ := invite(t, ctx, st, entID, uniq("seat-fill")+"@b.com", authstore.RoleMember, rootUser, expires)
		user := newMemberUser(t, ctx, st, uniq("seat-fill-user")+"@b.com")
		if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), user, time.Now()); err != nil {
			t.Fatalf("filling seat %d: %v", i, err)
		}
		lastRaw, lastUser = raw, user
	}

	// The enterprise is now full. The member who already accepted re-presents their
	// (now consumed) token: it is rejected as an invalid invitation, NOT as a seat
	// problem — the ceiling must not turn a consumed token into a misleading error.
	_, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(lastRaw), lastUser, time.Now())
	if !errors.Is(err, authstore.ErrInvitationInvalid) {
		t.Fatalf("a consumed token should be ErrInvitationInvalid, got %v", err)
	}
}

// Pending invitations count against the ceiling at invite time, so an admin cannot
// quietly over-commit seats and leave the invitees to discover it.
func TestCountPendingInvitations(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, "seat-pending-root@b.com")
	if n, err := st.CountPendingInvitations(ctx, entID, time.Now()); err != nil || n != 0 {
		t.Fatalf("fresh enterprise: pending = %d err=%v, want 0", n, err)
	}

	raw, _ := invite(t, ctx, st, entID, uniq("pending")+"@b.com", authstore.RoleMember, rootUser, time.Now().Add(time.Hour))
	if n, err := st.CountPendingInvitations(ctx, entID, time.Now()); err != nil || n != 1 {
		t.Fatalf("after one invite: pending = %d err=%v, want 1", n, err)
	}

	// Accepting it moves the claim from "pending" to an occupied seat, so the pending
	// count drops — otherwise the seat would be counted twice.
	user := newMemberUser(t, ctx, st, uniq("pending-user")+"@b.com")
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), user, time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountPendingInvitations(ctx, entID, time.Now()); err != nil || n != 0 {
		t.Fatalf("after acceptance: pending = %d err=%v, want 0", n, err)
	}

	// An expired invite can never be accepted, so it reserves no seat.
	invite(t, ctx, st, entID, uniq("expired")+"@b.com", authstore.RoleMember, rootUser, time.Now().Add(time.Hour))
	if n, err := st.CountPendingInvitations(ctx, entID, time.Now().Add(2*time.Hour)); err != nil || n != 0 {
		t.Fatalf("expired invite: pending = %d err=%v, want 0", n, err)
	}
}
