package authstore_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/google/uuid"
)

// uniq returns a per-run-unique id so tests stay re-runnable against a reused
// database (the emulator DB persists across `go test` invocations): fixed keys
// would collide with rows left by a prior run.
func uniq(prefix string) string { return prefix + "-" + uuid.NewString() }

// These are integration tests against a Spanner emulator. They are skipped
// unless both env vars are set:
//
//	SPANNER_EMULATOR_HOST=localhost:9010
//	TEST_SPANNER_DB=projects/<p>/instances/<i>/databases/<d>   (instance+db pre-created)
//
// With those set the tests apply authstore.DDL (idempotent) and exercise the
// store end-to-end.
func testDB(t *testing.T) string {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping Spanner integration test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping Spanner integration test")
	}
	return db
}

func newStore(t *testing.T, ctx context.Context, db string) *authstore.Store {
	t.Helper()
	admin, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if err := spannertest.ApplyDDL(ctx, admin, db, authstore.DDL); err != nil {
		t.Fatal(err)
	}
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.Close)
	return authstore.New(sc)
}

func TestUpsertAccount_SignupThenReturning(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	in := authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-signup"), Email: "a@b.com", EmailVerified: true}
	acc, err := st.UpsertAccount(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !acc.IsNewUser || acc.UserID == "" || acc.ActiveEnterpriseID == "" {
		t.Fatalf("signup: unexpected account %+v", acc)
	}
	if role, err := st.RoleFor(ctx, acc.UserID, acc.ActiveEnterpriseID); err != nil || role != authstore.RoleRoot {
		t.Fatalf("RoleFor(new enterprise): role=%q err=%v, want root", role, err)
	}

	// Returning login with the same identity: same user + enterprise, not new.
	acc2, err := st.UpsertAccount(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if acc2.IsNewUser || acc2.UserID != acc.UserID || acc2.ActiveEnterpriseID != acc.ActiveEnterpriseID {
		t.Fatalf("returning login: %+v, want same non-new as %+v", acc2, acc)
	}

	ms, err := st.MembershipsFor(ctx, acc.UserID)
	if err != nil || len(ms) != 1 || ms[0].Role != authstore.RoleRoot {
		t.Fatalf("MembershipsFor: %+v err=%v, want one root membership", ms, err)
	}
	if _, err := st.RoleFor(ctx, acc.UserID, "no-such-enterprise"); err != authstore.ErrNotMember {
		t.Fatalf("RoleFor(non-member): want ErrNotMember, got %v", err)
	}
}

// Signup stamps a 30-day trial (extend-trial-30-days), and the migrate backfill,
// which runs on every `jennah migrate`, never rewrites a deadline already
// stamped: an enterprise created under an earlier window keeps it.
func TestSignupStampsThirtyDayTrial(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	before := time.Now()
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-trial30"), Email: "t@b.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.TrialEndsAtFor(ctx, acc.ActiveEnterpriseID)
	if err != nil {
		t.Fatal(err)
	}
	if want := before.Add(30 * 24 * time.Hour); got.Before(want.Add(-time.Minute)) || got.After(want.Add(time.Minute)) {
		t.Fatalf("TrialEndsAt = %v, want about %v (signup + 30 days)", got, want)
	}

	if _, err := st.BackfillTrialEndsAt(ctx, time.Now().Add(365*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	after, err := st.TrialEndsAtFor(ctx, acc.ActiveEnterpriseID)
	if err != nil {
		t.Fatal(err)
	}
	if !after.Equal(got) {
		t.Fatalf("the migrate backfill rewrote a stamped deadline: %v -> %v", got, after)
	}
}

func TestSessionLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()
	hash := uniq("hash-sess")
	userID, entID := uniq("user"), uniq("ent")

	if err := st.CreateSession(ctx, hash, userID, entID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	sess, err := st.VerifySession(ctx, hash, now)
	if err != nil || sess.UserID != userID || sess.EnterpriseID != entID {
		t.Fatalf("VerifySession: %+v err=%v", sess, err)
	}
	if _, err := st.VerifySession(ctx, hash, now.Add(2*time.Hour)); err != authstore.ErrSessionInvalid {
		t.Fatalf("VerifySession(expired): want ErrSessionInvalid, got %v", err)
	}
	if err := st.RevokeSession(ctx, hash, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.VerifySession(ctx, hash, now); err != authstore.ErrSessionInvalid {
		t.Fatalf("VerifySession(revoked): want ErrSessionInvalid, got %v", err)
	}
}

func TestDeleteEnterprise(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	// Signup creates a user + enterprise + root membership.
	providerUID := uniq("sub-del")
	in := authstore.UpsertInput{Provider: "google", ProviderUID: providerUID, Email: "d@b.com", EmailVerified: true}
	acc, err := st.UpsertAccount(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	entID := acc.ActiveEnterpriseID
	hash := uniq("hash-del")
	if err := st.CreateSession(ctx, hash, acc.UserID, entID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// An API key the enterprise owns must be cleaned up with it.
	if _, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID: entID, CreatedByUserID: acc.UserID, Label: "del", Last4: "dddd", KeyHash: uniq("khash-del"),
	}); err != nil {
		t.Fatal(err)
	}

	res, err := st.DeleteEnterprise(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	// The sole member was orphaned, so the whole account is torn down with the
	// enterprise: 1 membership, 1 user, its 1 identity, its 1 session, its 1 key.
	if res.Memberships != 1 || res.Users != 1 || res.Identities != 1 || res.Sessions != 1 || res.APIKeys != 1 {
		t.Fatalf("DeleteEnterprise: %+v, want memberships=1 users=1 identities=1 sessions=1 apikeys=1", res)
	}

	// Membership, user, and session are all gone.
	if _, err := st.RoleFor(ctx, acc.UserID, entID); err != authstore.ErrNotMember {
		t.Fatalf("RoleFor after delete: want ErrNotMember, got %v", err)
	}
	if _, err := st.UserInfo(ctx, acc.UserID); err != authstore.ErrUserNotFound {
		t.Fatalf("UserInfo after delete: want ErrUserNotFound, got %v", err)
	}
	if _, err := st.VerifySession(ctx, hash, now); err != authstore.ErrSessionInvalid {
		t.Fatalf("VerifySession after delete: want ErrSessionInvalid, got %v", err)
	}

	// The identity is gone too, so re-signing-up with the same Google account is a
	// clean *new* signup (this is the bug that caused "account setup failed").
	acc2, err := st.UpsertAccount(ctx, in)
	if err != nil {
		t.Fatalf("re-signup after delete: %v", err)
	}
	if !acc2.IsNewUser || acc2.UserID == acc.UserID || acc2.ActiveEnterpriseID == "" {
		t.Fatalf("re-signup: %+v, want a fresh user+enterprise, got reused user %s", acc2, acc.UserID)
	}

	// Re-deleting a now-missing enterprise reports not found.
	if _, err := st.DeleteEnterprise(ctx, entID); err != authstore.ErrEnterpriseNotFound {
		t.Fatalf("DeleteEnterprise(missing): want ErrEnterpriseNotFound, got %v", err)
	}
}

// TestDeleteEnterpriseMultiMemberAndInvitations covers deleting an enterprise
// that has more than one member and outstanding invitations. A member who
// belongs to another enterprise is kept; the enterprise's invitation rows (both
// the consumed one and the still-pending one) are cleared with it, and the
// pending invite's token no longer resolves.
func TestDeleteEnterpriseMultiMemberAndInvitations(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	// Root owns entID (their own signup enterprise).
	rootUser, entID := signup(t, ctx, st, uniq("root")+"@x.com")
	// A second person who ALSO owns their own enterprise (memberOwnEnt), so they
	// have a membership outside entID and must survive its deletion.
	memberEmail := uniq("member") + "@x.com"
	memberUser, memberOwnEnt := signup(t, ctx, st, memberEmail)

	// Invite that person into entID and accept — entID now has two members, and
	// the accepted invitation row remains in the Invitations table.
	rawAccepted, _ := invite(t, ctx, st, entID, memberEmail, authstore.RoleMember, rootUser, now.Add(authstore.InviteTTL))
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(rawAccepted), memberUser, now); err != nil {
		t.Fatalf("AcceptInvitation: %v", err)
	}
	// Plus one still-pending invitation for someone who never accepted.
	rawPending, _ := invite(t, ctx, st, entID, uniq("pending")+"@x.com", authstore.RoleMember, rootUser, now.Add(authstore.InviteTTL))

	res, err := st.DeleteEnterprise(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	// Two memberships (root + invited member) removed; both invitation rows (the
	// accepted one and the pending one) cleared. Only root is orphaned — the
	// invited member is kept because memberOwnEnt is another membership.
	if res.Memberships != 2 || res.Invitations != 2 || res.Users != 1 {
		t.Fatalf("DeleteEnterprise: %+v, want memberships=2 invitations=2 users=1", res)
	}

	// The kept member still exists and still belongs to their own enterprise.
	if _, err := st.UserInfo(ctx, memberUser); err != nil {
		t.Fatalf("kept member torn down: UserInfo err=%v", err)
	}
	if role, err := st.RoleFor(ctx, memberUser, memberOwnEnt); err != nil || role != authstore.RoleRoot {
		t.Fatalf("kept member lost their own enterprise: role=%q err=%v", role, err)
	}
	if _, err := st.RoleFor(ctx, memberUser, entID); err != authstore.ErrNotMember {
		t.Fatalf("kept member still in deleted enterprise: err=%v, want ErrNotMember", err)
	}

	// The pending invite's token no longer resolves — its row was cleared, so a
	// late click can't mint a membership into the deleted enterprise.
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(rawPending), memberUser, now); err != authstore.ErrInvitationInvalid {
		t.Fatalf("accept dangling invite: want ErrInvitationInvalid, got %v", err)
	}
	if invs, err := st.ListInvitations(ctx, entID); err != nil || len(invs) != 0 {
		t.Fatalf("ListInvitations after delete: %+v err=%v, want empty", invs, err)
	}
}

// TestAcceptInvitationEnterpriseGone verifies the defense-in-depth guard: even
// if a pending invitation survives for an enterprise that no longer exists
// (a delete racing an accept), AcceptInvitation refuses rather than minting a
// ghost membership into the missing tenant. InviteMember doesn't require the
// enterprise to exist, so inviting into an unknown id reproduces the state.
func TestAcceptInvitationEnterpriseGone(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	callerUser, _ := signup(t, ctx, st, uniq("caller")+"@x.com")
	ghostEnt := uniq("ghost-ent") // no Enterprises row exists for this id
	raw, _ := invite(t, ctx, st, ghostEnt, uniq("ghost")+"@x.com", authstore.RoleMember, callerUser, now.Add(authstore.InviteTTL))

	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), callerUser, now); err != authstore.ErrInvitationInvalid {
		t.Fatalf("accept into missing enterprise: want ErrInvitationInvalid, got %v", err)
	}
	// No ghost membership was created into the missing enterprise.
	if _, err := st.RoleFor(ctx, callerUser, ghostEnt); err != authstore.ErrNotMember {
		t.Fatalf("ghost membership created: RoleFor err=%v, want ErrNotMember", err)
	}
}

func TestRotateSession(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()
	oldHash, newHash := uniq("hash-old"), uniq("hash-new")
	userID, entID, entB := uniq("user"), uniq("ent"), uniq("entB")

	if err := st.CreateSession(ctx, oldHash, userID, entID, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Rotate to a new hash, re-scoping to a different enterprise.
	if err := st.RotateSession(ctx, oldHash, newHash, entB, now); err != nil {
		t.Fatal(err)
	}
	// Old token stays valid inside RotationGrace and fails once it elapses.
	if _, err := st.VerifySession(ctx, oldHash, now); err != nil {
		t.Fatalf("VerifySession(old inside grace): want nil, got %v", err)
	}
	if _, err := st.VerifySession(ctx, oldHash, now.Add(authstore.RotationGrace)); err != authstore.ErrSessionInvalid {
		t.Fatalf("VerifySession(old after grace): want ErrSessionInvalid, got %v", err)
	}
	sess, err := st.VerifySession(ctx, newHash, now)
	if err != nil || sess.UserID != userID || sess.EnterpriseID != entB {
		t.Fatalf("VerifySession(new): %+v err=%v, want user=%s ent=%s", sess, err, userID, entB)
	}
	// Re-using the rotated old token after RotationGrace fails.
	if err := st.RotateSession(ctx, oldHash, uniq("hash-x"), entID, now.Add(authstore.RotationGrace)); err != authstore.ErrSessionInvalid {
		t.Fatalf("RotateSession(reuse old after grace): want ErrSessionInvalid, got %v", err)
	}
}

func TestOAuthStateSingleUse(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	key := make([]byte, 32) // AES-256
	now := time.Now()

	id, err := st.CreateOAuthState(ctx, key, []byte("verifier=abc"), time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.ConsumeOAuthState(ctx, key, id, now)
	if err != nil || string(got) != "verifier=abc" {
		t.Fatalf("ConsumeOAuthState: got=%q err=%v", got, err)
	}
	// Single-use: a second consume must fail.
	if _, err := st.ConsumeOAuthState(ctx, key, id, now); err != authstore.ErrStateExpired {
		t.Fatalf("second consume: want ErrStateExpired, got %v", err)
	}
}

func TestDeviceGrantLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	key := make([]byte, 32) // AES-256
	now := time.Now()

	deviceCode, userCode, err := st.CreateDeviceGrant(ctx, "google", 10*time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	if deviceCode == "" || userCode == "" {
		t.Fatalf("CreateDeviceGrant: empty codes device=%q user=%q", deviceCode, userCode)
	}

	// Before approval: pending, no payload.
	status, payload, err := st.PollDeviceGrant(ctx, key, deviceCode, now)
	if err != nil || status != authstore.DeviceStatusPending || payload != nil {
		t.Fatalf("poll(pending): status=%q payload=%q err=%v", status, payload, err)
	}

	// Approve by user_code, then poll delivers the sealed payload exactly once.
	if err := st.ApproveDeviceGrant(ctx, key, userCode, []byte("tokens=xyz"), now); err != nil {
		t.Fatal(err)
	}
	status, payload, err = st.PollDeviceGrant(ctx, key, deviceCode, now)
	if err != nil || status != authstore.DeviceStatusApproved || string(payload) != "tokens=xyz" {
		t.Fatalf("poll(approved): status=%q payload=%q err=%v", status, payload, err)
	}
	// Single-use: the grant is gone after collection.
	if _, _, err := st.PollDeviceGrant(ctx, key, deviceCode, now); err != authstore.ErrDeviceGrantNotFound {
		t.Fatalf("poll(collected): want ErrDeviceGrantNotFound, got %v", err)
	}

	// Approving an unknown user_code fails.
	if err := st.ApproveDeviceGrant(ctx, key, uniq("nope"), []byte("x"), now); err != authstore.ErrDeviceGrantNotFound {
		t.Fatalf("approve(unknown): want ErrDeviceGrantNotFound, got %v", err)
	}

	// An expired grant polls as expired.
	dc2, _, err := st.CreateDeviceGrant(ctx, "github", time.Minute, now)
	if err != nil {
		t.Fatal(err)
	}
	status, _, err = st.PollDeviceGrant(ctx, key, dc2, now.Add(2*time.Minute))
	if err != nil || status != authstore.DeviceStatusExpired {
		t.Fatalf("poll(expired): status=%q err=%v, want expired", status, err)
	}
}

func TestAPIKeyLifecycle(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	// A real enterprise: ResolveAPIKey joins Enterprises for the trial deadline,
	// so the key must belong to one that exists.
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-apikey"), Email: "k@b.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	entID, userID := acc.ActiveEnterpriseID, acc.UserID

	// Create: metadata comes back with a server commit timestamp.
	raw := token.APIKeyPrefix + uniq("secret")
	hash := token.HashAPIKey(raw)
	key, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID: entID, CreatedByUserID: userID, Label: "ci", Last4: "abcd", KeyHash: hash,
	})
	if err != nil {
		t.Fatal(err)
	}
	if key.KeyID == "" || key.CreatedAt.IsZero() || key.Label != "ci" || key.Last4 != "abcd" {
		t.Fatalf("CreateAPIKey: %+v", key)
	}

	// Resolve: valid key yields the enterprise tenancy and minting user.
	rk, err := st.ResolveAPIKey(ctx, hash, now)
	if err != nil || rk.EnterpriseID != entID || rk.CreatedByUserID != userID || rk.KeyID != key.KeyID {
		t.Fatalf("ResolveAPIKey: %+v err=%v", rk, err)
	}
	// An unknown hash is invalid.
	if _, err := st.ResolveAPIKey(ctx, uniq("no-hash"), now); err != authstore.ErrAPIKeyInvalid {
		t.Fatalf("resolve(unknown): want ErrAPIKeyInvalid, got %v", err)
	}

	// List returns the key as metadata (never the secret/hash).
	keys, err := st.ListAPIKeys(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range keys {
		if k.KeyID == key.KeyID {
			found = true
		}
	}
	if !found {
		t.Fatalf("ListAPIKeys did not return the created key %s", key.KeyID)
	}

	// Cross-tenant revoke is treated as not found (never confirms existence).
	if _, err := st.RevokeAPIKey(ctx, uniq("other-ent"), key.KeyID, now); err != authstore.ErrAPIKeyNotFound {
		t.Fatalf("revoke(cross-tenant): want ErrAPIKeyNotFound, got %v", err)
	}

	// Revoke, then the key no longer resolves.
	if _, err := st.RevokeAPIKey(ctx, entID, key.KeyID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAPIKey(ctx, hash, now); err != authstore.ErrAPIKeyInvalid {
		t.Fatalf("resolve(revoked): want ErrAPIKeyInvalid, got %v", err)
	}

	// An expired key is rejected on resolve.
	rawExp := token.APIKeyPrefix + uniq("expsecret")
	hashExp := token.HashAPIKey(rawExp)
	past := now.Add(-time.Hour)
	if _, err := st.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
		EnterpriseID: entID, CreatedByUserID: userID, Label: "exp", Last4: "wxyz", KeyHash: hashExp, ExpiresAt: &past,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ResolveAPIKey(ctx, hashExp, now); err != authstore.ErrAPIKeyInvalid {
		t.Fatalf("resolve(expired): want ErrAPIKeyInvalid, got %v", err)
	}

	// Revoking a missing key reports not found.
	if _, err := st.RevokeAPIKey(ctx, entID, uniq("missing-key"), now); err != authstore.ErrAPIKeyNotFound {
		t.Fatalf("revoke(missing): want ErrAPIKeyNotFound, got %v", err)
	}
}

// signup creates a fresh account (user + own root enterprise) via UpsertAccount
// and returns the user id, that enterprise's id, and the (lower-case) email.
func signup(t *testing.T, ctx context.Context, st *authstore.Store, email string) (userID, entID string) {
	t.Helper()
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: uniq("sub"), Email: email, EmailVerified: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return acc.UserID, acc.ActiveEnterpriseID
}

// invite is a test helper that mints an invite token and creates the invitation,
// returning the raw token and the stored invitation.
func invite(t *testing.T, ctx context.Context, st *authstore.Store, entID, email, role, byUserID string, expires time.Time) (raw string, inv *authstore.Invitation) {
	t.Helper()
	raw, hash, err := token.NewInviteToken()
	if err != nil {
		t.Fatal(err)
	}
	inv, err = st.InviteMember(ctx, authstore.InviteInput{
		EnterpriseID: entID, Email: email, Role: role, InvitedByUserID: byUserID,
		TokenHash: hash, ExpiresAt: expires,
	})
	if err != nil {
		t.Fatalf("InviteMember(%s): %v", email, err)
	}
	return raw, inv
}

func TestInvitations(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	rootEmail := uniq("root") + "@x.com"
	rootUser, entID := signup(t, ctx, st, rootEmail)
	inviteeEmail := uniq("invitee") + "@x.com"
	inviteeUser, _ := signup(t, ctx, st, inviteeEmail)

	// Root role is never grantable.
	if _, err := st.InviteMember(ctx, authstore.InviteInput{
		EnterpriseID: entID, Email: inviteeEmail, Role: authstore.RoleRoot, InvitedByUserID: rootUser,
		TokenHash: "h", ExpiresAt: now.Add(time.Hour),
	}); err != authstore.ErrInvalidRole {
		t.Fatalf("invite root role: want ErrInvalidRole, got %v", err)
	}

	// Inviting an existing member (the root's own email) is rejected.
	if _, err := st.InviteMember(ctx, authstore.InviteInput{
		EnterpriseID: entID, Email: rootEmail, Role: authstore.RoleMember, InvitedByUserID: rootUser,
		TokenHash: "h", ExpiresAt: now.Add(time.Hour),
	}); err != authstore.ErrAlreadyMember {
		t.Fatalf("invite existing member: want ErrAlreadyMember, got %v", err)
	}

	// Happy path: invite the invitee as a member.
	raw, inv := invite(t, ctx, st, entID, inviteeEmail, authstore.RoleMember, rootUser, now.Add(authstore.InviteTTL))
	if inv.Status != authstore.InviteStatusPending || inv.Role != authstore.RoleMember {
		t.Fatalf("invite: unexpected %+v", inv)
	}

	// A second pending invite for the same (enterprise, email) is rejected.
	if _, _, err := func() (string, *authstore.Invitation, error) {
		r, h, _ := token.NewInviteToken()
		i, e := st.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: inviteeEmail, Role: authstore.RoleMember, InvitedByUserID: rootUser,
			TokenHash: h, ExpiresAt: now.Add(time.Hour),
		})
		return r, i, e
	}(); err != authstore.ErrInvitePending {
		t.Fatalf("duplicate pending invite: want ErrInvitePending, got %v", err)
	}

	// ListInvitations shows the pending invite and exposes no token.
	invs, err := st.ListInvitations(ctx, entID)
	if err != nil || len(invs) != 1 || invs[0].InvitationID != inv.InvitationID {
		t.Fatalf("ListInvitations: %+v err=%v", invs, err)
	}

	// Accept it: the invitee gains membership in the enterprise.
	got, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), inviteeUser, now)
	if err != nil || got.EnterpriseID != entID {
		t.Fatalf("AcceptInvitation: %+v err=%v", got, err)
	}
	if role, err := st.RoleFor(ctx, inviteeUser, entID); err != nil || role != authstore.RoleMember {
		t.Fatalf("RoleFor after accept: role=%q err=%v, want member", role, err)
	}

	// Reusing the same token fails (already consumed).
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), inviteeUser, now); err != authstore.ErrInvitationInvalid {
		t.Fatalf("reuse token: want ErrInvitationInvalid, got %v", err)
	}
	// Pending list is now empty.
	if invs, err := st.ListInvitations(ctx, entID); err != nil || len(invs) != 0 {
		t.Fatalf("ListInvitations after accept: %+v err=%v, want empty", invs, err)
	}

	// Expired invite cannot be accepted.
	rawExp, _ := invite(t, ctx, st, entID, uniq("exp")+"@x.com", authstore.RoleMember, rootUser, now.Add(-time.Hour))
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(rawExp), inviteeUser, now); err != authstore.ErrInvitationInvalid {
		t.Fatalf("accept expired: want ErrInvitationInvalid, got %v", err)
	}

	// Revoked invite cannot be accepted.
	rawRev, invRev := invite(t, ctx, st, entID, uniq("rev")+"@x.com", authstore.RoleMember, rootUser, now.Add(time.Hour))
	if err := st.RevokeInvitation(ctx, entID, invRev.InvitationID); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeInvitation(ctx, entID, invRev.InvitationID); err != nil {
		t.Fatalf("revoke idempotent: %v", err)
	}
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(rawRev), inviteeUser, now); err != authstore.ErrInvitationInvalid {
		t.Fatalf("accept revoked: want ErrInvitationInvalid, got %v", err)
	}
	// Revoking across tenants / unknown id reports not found.
	if err := st.RevokeInvitation(ctx, entID, uniq("nope")); err != authstore.ErrInvitationNotFound {
		t.Fatalf("revoke unknown: want ErrInvitationNotFound, got %v", err)
	}

	// Accept is a no-op when the caller is already a member: invite an unrelated
	// email, but accept as the root (already a member) — no duplicate row.
	before, _ := st.MembershipsFor(ctx, rootUser)
	rawNoop, _ := invite(t, ctx, st, entID, uniq("other")+"@x.com", authstore.RoleMember, rootUser, now.Add(time.Hour))
	_, alreadyMember, err := st.AcceptInvitation(ctx, token.HashInviteToken(rawNoop), rootUser, now)
	if err != nil {
		t.Fatalf("accept as existing member: %v", err)
	}
	if !alreadyMember {
		t.Fatalf("accept as existing member: alreadyMember=false, want true")
	}
	after, _ := st.MembershipsFor(ctx, rootUser)
	if len(after) != len(before) {
		t.Fatalf("accept-as-member changed membership count: %d -> %d", len(before), len(after))
	}
	if role, _ := st.RoleFor(ctx, rootUser, entID); role != authstore.RoleRoot {
		t.Fatalf("accept-as-member overwrote root role: got %q", role)
	}
}

func TestMemberManagement(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	now := time.Now()

	rootUser, entID := signup(t, ctx, st, uniq("root")+"@x.com")
	memberUser, _ := signup(t, ctx, st, uniq("mem")+"@x.com")

	// Bring the member into the root's enterprise via an accepted invite.
	raw, _ := invite(t, ctx, st, entID, uniq("mem2")+"@x.com", authstore.RoleMember, rootUser, now.Add(time.Hour))
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), memberUser, now); err != nil {
		t.Fatal(err)
	}

	// ListMembers returns both root and the new member.
	mems, err := st.ListMembers(ctx, entID)
	if err != nil || len(mems) != 2 {
		t.Fatalf("ListMembers: %+v err=%v, want 2", mems, err)
	}

	// Root is protected from role change and removal.
	if err := st.ChangeMemberRole(ctx, entID, rootUser, authstore.RoleMember); err != authstore.ErrRootImmutable {
		t.Fatalf("change root role: want ErrRootImmutable, got %v", err)
	}
	if err := st.RemoveMember(ctx, entID, rootUser, now); err != authstore.ErrRootImmutable {
		t.Fatalf("remove root: want ErrRootImmutable, got %v", err)
	}
	// Non-grantable role rejected.
	if err := st.ChangeMemberRole(ctx, entID, memberUser, authstore.RoleRoot); err != authstore.ErrInvalidRole {
		t.Fatalf("change to root: want ErrInvalidRole, got %v", err)
	}

	// Promote the member to admin.
	if err := st.ChangeMemberRole(ctx, entID, memberUser, authstore.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if role, _ := st.RoleFor(ctx, memberUser, entID); role != authstore.RoleAdmin {
		t.Fatalf("after promote: role=%q, want admin", role)
	}

	// Remove the member: membership gone and their session for this enterprise revoked.
	_, memHash, _ := token.NewRefreshToken()
	if err := st.CreateSession(ctx, memHash, memberUser, entID, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.RemoveMember(ctx, entID, memberUser, now); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if _, err := st.RoleFor(ctx, memberUser, entID); err != authstore.ErrNotMember {
		t.Fatalf("after remove: want ErrNotMember, got %v", err)
	}
	if _, err := st.VerifySession(ctx, memHash, now); err != authstore.ErrSessionInvalid {
		t.Fatalf("session after remove: want ErrSessionInvalid (revoked), got %v", err)
	}
	// Removing a non-member reports not found.
	if err := st.RemoveMember(ctx, entID, uniq("ghost"), now); err != authstore.ErrNotMember {
		t.Fatalf("remove non-member: want ErrNotMember, got %v", err)
	}
}

// joinEnterprise brings an existing user into entID with the given role via an
// accepted invitation — the only non-operator path that grants a membership.
func joinEnterprise(t *testing.T, ctx context.Context, st *authstore.Store, entID, byUserID, joinerUserID, role string) {
	t.Helper()
	now := time.Now()
	raw, _ := invite(t, ctx, st, entID, uniq("join")+"@x.com", role, byUserID, now.Add(time.Hour))
	if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), joinerUserID, now); err != nil {
		t.Fatalf("AcceptInvitation: %v", err)
	}
}

// wantRole fails unless userID's live role in entID is want.
func wantRole(t *testing.T, ctx context.Context, st *authstore.Store, userID, entID, want string) {
	t.Helper()
	got, err := st.RoleFor(ctx, userID, entID)
	if err != nil {
		t.Fatalf("RoleFor(%s): %v", userID, err)
	}
	if got != want {
		t.Fatalf("RoleFor(%s) = %q, want %q", userID, got, want)
	}
}

// TestTransferRoot covers the happy path and asserts the property that makes the
// operation safe: Memberships and Enterprises.RootUserId agree afterward, because
// both are written from the same observation in one commit.
func TestTransferRoot(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, uniq("tr-root")+"@x.com")
	memberUser, _ := signup(t, ctx, st, uniq("tr-mem")+"@x.com")
	joinEnterprise(t, ctx, st, entID, rootUser, memberUser, authstore.RoleMember)

	if err := st.TransferRoot(ctx, entID, rootUser, memberUser); err != nil {
		t.Fatalf("TransferRoot: %v", err)
	}

	// The swap: target is root, outgoing root lands on admin (not member).
	wantRole(t, ctx, st, memberUser, entID, authstore.RoleRoot)
	wantRole(t, ctx, st, rootUser, entID, authstore.RoleAdmin)

	// RootUserId agrees with Memberships — the drift this design exists to prevent.
	got, err := st.RootUserID(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	if got != memberUser {
		t.Fatalf("RootUserId = %q, want %q (drifted from Memberships)", got, memberUser)
	}

	// Exactly one root. The MembershipsSingleRoot index would also have rejected the
	// commit, but assert it here too: this covers the in-transaction checks, which
	// stay the first line of defense (see singleroot_test.go for the backstop).
	mems, err := st.ListMembers(ctx, entID)
	if err != nil {
		t.Fatal(err)
	}
	roots := 0
	for _, m := range mems {
		if m.Role == authstore.RoleRoot {
			roots++
		}
	}
	if roots != 1 {
		t.Fatalf("root count = %d, want exactly 1 (members=%+v)", roots, mems)
	}

	// The former root can no longer transfer: authority moved with the role, and a
	// second attempt by them is refused even though their permission set is
	// unchanged (root and admin are permission-identical).
	if err := st.TransferRoot(ctx, entID, rootUser, memberUser); !errors.Is(err, authstore.ErrNotRoot) {
		t.Fatalf("former root transfers again: want ErrNotRoot, got %v", err)
	}

	// The new root can now remove the former one — the two-step offboarding path.
	if err := st.RemoveMember(ctx, entID, rootUser, time.Now()); err != nil {
		t.Fatalf("new root removes former root: %v", err)
	}
	// ...and is itself protected, exactly as the original root was.
	if err := st.RemoveMember(ctx, entID, memberUser, time.Now()); !errors.Is(err, authstore.ErrRootImmutable) {
		t.Fatalf("remove new root: want ErrRootImmutable, got %v", err)
	}
	if err := st.ChangeMemberRole(ctx, entID, memberUser, authstore.RoleMember); !errors.Is(err, authstore.ErrRootImmutable) {
		t.Fatalf("demote new root: want ErrRootImmutable, got %v", err)
	}
}

// TestTransferRootRejections covers every refusal path. These are the tests that
// matter most: the whole point of the design is who CANNOT transfer.
func TestTransferRootRejections(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, uniq("trr-root")+"@x.com")
	adminUser, _ := signup(t, ctx, st, uniq("trr-admin")+"@x.com")
	joinEnterprise(t, ctx, st, entID, rootUser, adminUser, authstore.RoleAdmin)
	outsider, _ := signup(t, ctx, st, uniq("trr-out")+"@x.com")

	// An admin cannot transfer, though its permission set is identical to root's.
	if err := st.TransferRoot(ctx, entID, adminUser, rootUser); !errors.Is(err, authstore.ErrNotRoot) {
		t.Fatalf("admin transfers: want ErrNotRoot, got %v", err)
	}
	// A non-member cannot transfer, and is told the same thing an admin is.
	if err := st.TransferRoot(ctx, entID, outsider, adminUser); !errors.Is(err, authstore.ErrNotRoot) {
		t.Fatalf("non-member transfers: want ErrNotRoot, got %v", err)
	}
	// An empty caller is a programming error, never "skip the check".
	if err := st.TransferRoot(ctx, entID, "", adminUser); !errors.Is(err, authstore.ErrNotRoot) {
		t.Fatalf("empty caller: want ErrNotRoot, got %v", err)
	}
	// Self-transfer is refused rather than silently succeeding as a no-op.
	if err := st.TransferRoot(ctx, entID, rootUser, rootUser); !errors.Is(err, authstore.ErrSameUser) {
		t.Fatalf("self transfer: want ErrSameUser, got %v", err)
	}
	// The target must be a live member: never-a-member, and left-the-enterprise.
	if err := st.TransferRoot(ctx, entID, rootUser, outsider); !errors.Is(err, authstore.ErrNotMember) {
		t.Fatalf("non-member target: want ErrNotMember, got %v", err)
	}
	if err := st.TransferRoot(ctx, entID, rootUser, uniq("ghost")); !errors.Is(err, authstore.ErrNotMember) {
		t.Fatalf("unknown target: want ErrNotMember, got %v", err)
	}
	leaver, _ := signup(t, ctx, st, uniq("trr-leaver")+"@x.com")
	joinEnterprise(t, ctx, st, entID, rootUser, leaver, authstore.RoleMember)
	if err := st.RemoveMember(ctx, entID, leaver, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.TransferRoot(ctx, entID, rootUser, leaver); !errors.Is(err, authstore.ErrNotMember) {
		t.Fatalf("tombstoned target: want ErrNotMember, got %v", err)
	}

	// Every rejection above left ownership where it was.
	wantRole(t, ctx, st, rootUser, entID, authstore.RoleRoot)
	wantRole(t, ctx, st, adminUser, entID, authstore.RoleAdmin)
	if got, _ := st.RootUserID(ctx, entID); got != rootUser {
		t.Fatalf("RootUserId = %q, want unchanged %q", got, rootUser)
	}
}

// TestForceTransferRoot covers the operator path: the orphaned-root case the
// authorized RPC cannot serve, including the sole-member-departed variant where
// there is no existing member to transfer to.
func TestForceTransferRoot(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	rootUser, entID := signup(t, ctx, st, uniq("ftr-root")+"@x.com")
	memberUser, _ := signup(t, ctx, st, uniq("ftr-mem")+"@x.com")
	joinEnterprise(t, ctx, st, entID, rootUser, memberUser, authstore.RoleMember)

	// No caller at all: the departed-root case.
	if err := st.ForceTransferRoot(ctx, entID, memberUser, false); err != nil {
		t.Fatalf("ForceTransferRoot: %v", err)
	}
	wantRole(t, ctx, st, memberUser, entID, authstore.RoleRoot)
	wantRole(t, ctx, st, rootUser, entID, authstore.RoleAdmin)
	if got, _ := st.RootUserID(ctx, entID); got != memberUser {
		t.Fatalf("RootUserId = %q, want %q", got, memberUser)
	}

	// Without allowNonMember the operator path is as strict as the RPC.
	outsider, _ := signup(t, ctx, st, uniq("ftr-out")+"@x.com")
	if err := st.ForceTransferRoot(ctx, entID, outsider, false); !errors.Is(err, authstore.ErrNotMember) {
		t.Fatalf("non-member without flag: want ErrNotMember, got %v", err)
	}
	// With it, the membership is created — the sole-member-departed case.
	if err := st.ForceTransferRoot(ctx, entID, outsider, true); err != nil {
		t.Fatalf("ForceTransferRoot(allowNonMember): %v", err)
	}
	wantRole(t, ctx, st, outsider, entID, authstore.RoleRoot)
	wantRole(t, ctx, st, memberUser, entID, authstore.RoleAdmin)

	// Transferring to the user who is already root is refused, not a silent no-op.
	if err := st.ForceTransferRoot(ctx, entID, outsider, false); !errors.Is(err, authstore.ErrSameUser) {
		t.Fatalf("already-root target: want ErrSameUser, got %v", err)
	}
	// An unknown enterprise is reported as such rather than partially applied.
	if err := st.ForceTransferRoot(ctx, uniq("no-ent"), memberUser, true); !errors.Is(err, authstore.ErrEnterpriseNotFound) {
		t.Fatalf("unknown enterprise: want ErrEnterpriseNotFound, got %v", err)
	}
}

// TestUserByEmail covers the operator CLI's --to-email resolution.
func TestUserByEmail(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)

	email := uniq("ube") + "@x.com"
	userID, _ := signup(t, ctx, st, email)

	for _, in := range []string{email, strings.ToUpper(email), "  " + email + "  "} {
		got, err := st.UserByEmail(ctx, in)
		if err != nil {
			t.Fatalf("UserByEmail(%q): %v", in, err)
		}
		if got != userID {
			t.Fatalf("UserByEmail(%q) = %q, want %q", in, got, userID)
		}
	}
	if _, err := st.UserByEmail(ctx, uniq("nobody")+"@x.com"); !errors.Is(err, authstore.ErrUserNotFound) {
		t.Fatalf("unknown email: want ErrUserNotFound, got %v", err)
	}
}

// readEnterpriseTimes reads LastActiveAt and UpdatedAt straight from the row.
func readEnterpriseTimes(t *testing.T, ctx context.Context, db, entID string) (lastActive, updated spanner.NullTime) {
	t.Helper()
	sc, err := spanner.NewClient(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer sc.Close()
	row, err := sc.Single().ReadRow(ctx, "Enterprises", spanner.Key{entID}, []string{"LastActiveAt", "UpdatedAt"})
	if err != nil {
		t.Fatal(err)
	}
	if err := row.Columns(&lastActive, &updated); err != nil {
		t.Fatal(err)
	}
	return lastActive, updated
}

// TouchEnterprise writes LastActiveAt once per coalescing window per process, and
// never UpdatedAt, which is what the control-plane cache poller emits deltas on
// (add-free-tier).
func TestTouchEnterpriseCoalescesAndSkipsUpdatedAt(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-touch"), Email: "t@b.com", EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	ent := acc.ActiveEnterpriseID
	_, updatedBefore := readEnterpriseTimes(t, ctx, db, ent)

	st.TouchEnterprise(ctx, ent)
	first, updated := readEnterpriseTimes(t, ctx, db, ent)
	if !first.Valid {
		t.Fatal("the first touch must write LastActiveAt")
	}
	if !updated.Time.Equal(updatedBefore.Time) {
		t.Fatalf("TouchEnterprise moved UpdatedAt (%v -> %v); the cache poller would emit a delta", updatedBefore.Time, updated.Time)
	}
	for i := 0; i < 99; i++ {
		st.TouchEnterprise(ctx, ent)
	}
	again, _ := readEnterpriseTimes(t, ctx, db, ent)
	if !again.Time.Equal(first.Time) {
		t.Fatalf("99 more touches in one window wrote again (%v -> %v), want one write", first.Time, again.Time)
	}
	// A missing enterprise is not an error.
	st.TouchEnterprise(ctx, "no-such-enterprise-"+uniq("x"))
}

// A sign-in and a refresh (including an enterprise switch) each advance the
// enterprise's LastActiveAt inside their own transaction (add-free-tier).
func TestSignInAndRefreshAdvanceLastActive(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	st := newStore(t, ctx, db)
	in := authstore.UpsertInput{Provider: "google", ProviderUID: uniq("sub-active"), Email: "a@b.com", EmailVerified: true}
	acc, err := st.UpsertAccount(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	ent := acc.ActiveEnterpriseID
	signup, _ := readEnterpriseTimes(t, ctx, db, ent)
	if !signup.Valid {
		t.Fatal("signup must stamp LastActiveAt")
	}

	time.Sleep(20 * time.Millisecond)
	if _, err := st.UpsertAccount(ctx, in); err != nil {
		t.Fatal(err)
	}
	login, _ := readEnterpriseTimes(t, ctx, db, ent)
	if !login.Time.After(signup.Time) {
		t.Fatalf("a returning sign-in did not advance LastActiveAt: %v -> %v", signup.Time, login.Time)
	}

	oldHash, newHash := uniq("h-old"), uniq("h-new")
	if err := st.CreateSession(ctx, oldHash, acc.UserID, ent, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := st.RotateSession(ctx, oldHash, newHash, ent, time.Now()); err != nil {
		t.Fatal(err)
	}
	refresh, _ := readEnterpriseTimes(t, ctx, db, ent)
	if !refresh.Time.After(login.Time) {
		t.Fatalf("a refresh did not advance LastActiveAt: %v -> %v", login.Time, refresh.Time)
	}
	if got, err := st.LastActiveFor(ctx, ent); err != nil || !got.Equal(refresh.Time) {
		t.Fatalf("LastActiveFor = %v, %v; want %v", got, err, refresh.Time)
	}
}
