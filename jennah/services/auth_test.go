package services

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/internal/spannertest"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authorizemw"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/token"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestWhoAmI_NoIdentity(t *testing.T) {
	s := &service{appdata: &app.Data{}}
	_, err := s.WhoAmI(context.Background(), &authpb.WhoAmIRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("want Unauthenticated when ctx has no identity, got %v", err)
	}
}

func TestWhoAmI_ReturnsCaller(t *testing.T) {
	s := &service{appdata: &app.Data{}}
	trialEnd := time.Now().Add(24 * time.Hour)
	ctx := authctx.With(context.Background(), &authctx.Identity{
		UserID:       "user-9",
		Email:        "x@y.com",
		Provider:     "github",
		EnterpriseID: "ent-1",
		Tier:         "trial",
		TrialEndsAt:  trialEnd,
	})
	resp, err := s.WhoAmI(ctx, &authpb.WhoAmIRequest{})
	if err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	id := resp.GetIdentity()
	if id.GetUserId() != "user-9" || id.GetEmail() != "x@y.com" || id.GetProvider() != authpb.Provider_PROVIDER_GITHUB {
		t.Fatalf("identity mismatch: %+v", id)
	}
	if id.GetActiveEnterpriseId() != "ent-1" {
		t.Fatalf("active enterprise: want ent-1, got %q", id.GetActiveEnterpriseId())
	}
	ent := resp.GetEntitlement()
	if ent.GetTier() != "trial" || !ent.GetTrialActive() {
		t.Fatalf("entitlement: want tier=trial active=true, got %+v", ent)
	}
	if !ent.GetTrialEndsAt().AsTime().Equal(trialEnd.UTC().Truncate(time.Nanosecond)) {
		t.Fatalf("trial_ends_at: want %v, got %v", trialEnd.UTC(), ent.GetTrialEndsAt().AsTime())
	}
}

func TestWhoAmI_ExpiredTrialReportsFree(t *testing.T) {
	s := &service{appdata: &app.Data{}}
	ctx := authctx.With(context.Background(), &authctx.Identity{
		UserID:       "user-9",
		EnterpriseID: "ent-1",
		Tier:         "trial",
		TrialEndsAt:  time.Now().Add(-time.Hour), // lapsed
	})
	resp, err := s.WhoAmI(ctx, &authpb.WhoAmIRequest{})
	if err != nil {
		t.Fatalf("WhoAmI should still succeed for an expired trial (it is exempt): %v", err)
	}
	// A lapsed trial is on Free (add-free-tier): WhoAmI reports the effective tier,
	// and trial_active (which means "usable", and is what the console's blocked
	// banner keys on) is true.
	if ent := resp.GetEntitlement(); ent.GetTier() != "free" || !ent.GetTrialActive() {
		t.Fatalf("a lapsed trial should report tier=free trial_active=true, got %+v", ent)
	}
}

func TestRoleEnum(t *testing.T) {
	cases := map[string]authpb.Role{
		"root":     authpb.Role_ROLE_ROOT,
		"admin":    authpb.Role_ROLE_ADMIN,
		"member":   authpb.Role_ROLE_MEMBER,
		"":         authpb.Role_ROLE_UNSPECIFIED,
		"nonsense": authpb.Role_ROLE_UNSPECIFIED,
	}
	for in, want := range cases {
		if got := roleEnum(in); got != want {
			t.Errorf("roleEnum(%q) = %v, want %v", in, got, want)
		}
	}
}

// --- Enterprise invites end-to-end (handler level, emulator-backed) ---------

// newAuthService builds an emulator-backed AuthService for handler-level tests,
// gated like the authstore integration tests on SPANNER_EMULATOR_HOST +
// TEST_SPANNER_DB. It applies authstore.DDL (idempotent) and wires a real store,
// an ed25519 token signer, and token lifetimes.
func newAuthService(t *testing.T, ctx context.Context) *service {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator handler test")
	}
	db := os.Getenv("TEST_SPANNER_DB")
	if db == "" {
		t.Skip("TEST_SPANNER_DB not set; skipping emulator handler test")
	}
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

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := token.NewSigner(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "jennah", "jennah", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return &service{appdata: &app.Data{
		AuthStore:   authstore.New(sc),
		TokenSigner: signer,
		AccessTTL:   time.Hour,
		RefreshTTL:  720 * time.Hour,
	}}
}

// ctxAs returns a context carrying an authenticated JWT-style identity. It
// deliberately does NOT attach a permission set: that is the authorization
// interceptor's job, and a test that hand-injects one asserts against its own
// fixture instead of production behavior. Route calls through callVia to get the
// real thing.
func ctxAs(userID, enterpriseID, email string) context.Context {
	return authctx.With(context.Background(), &authctx.Identity{
		UserID: userID, EnterpriseID: enterpriseID, Email: email, Provider: "google", Tier: "trial",
	})
}

// callVia invokes h through the real authorizemw interceptor, so a call in a test
// is authorized exactly as a served RPC is: a user principal's permissions are
// resolved from live state, an API-key principal's come from its scopes, and the
// method→permission registry is enforced before the handler runs.
//
// Calling handlers directly instead is what made the authorization assertions here
// vacuous: with no permission set in the context every caller looked
// permission-less, so "a member cannot invite" passed for the wrong reason while
// "root can invite" failed outright — the anti-escalation check in
// checkAssignableBuiltin reads the set the interceptor is supposed to have attached.
//
// A context with no identity (RefreshToken and friends) passes through untouched,
// exactly as authmw-allowlisted methods do in production.
func callVia[Req, Res any](t *testing.T, mw grpc.UnaryServerInterceptor, ctx context.Context,
	method string, req Req, h func(context.Context, Req) (Res, error)) (Res, error) {
	t.Helper()
	res, err := mw(ctx, req, &grpc.UnaryServerInfo{FullMethod: method},
		func(ctx context.Context, r any) (any, error) { return h(ctx, r.(Req)) })
	if err != nil {
		var zero Res
		return zero, err
	}
	typed, ok := res.(Res)
	if !ok {
		t.Fatalf("callVia(%s): handler returned %T, want %T", method, res, typed)
	}
	return typed, nil
}

func uniqEmail(p string) string { return p + "-" + uuid.NewString() + "@x.com" }

// TestEnterpriseInvites_E2E drives the full lifecycle through the gRPC handlers:
// invite -> accept from a second account -> list -> switch (RefreshToken) ->
// change role -> remove -> confirm the removed member can mint no new token.
func TestEnterpriseInvites_E2E(t *testing.T) {
	ctx := context.Background()
	s := newAuthService(t, ctx)
	st := s.appdata.AuthStore
	now := time.Now()

	// Two accounts, each owning its own root enterprise.
	rootEmail := uniqEmail("root")
	root, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uuid.NewString(), Email: rootEmail, EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	inviteeEmail := uniqEmail("invitee")
	invitee, err := st.UpsertAccount(ctx, authstore.UpsertInput{Provider: "google", ProviderUID: uuid.NewString(), Email: inviteeEmail, EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	entA, entB := root.ActiveEnterpriseID, invitee.ActiveEnterpriseID
	rootCtx := ctxAs(root.UserID, entA, rootEmail)
	inviteeCtx := ctxAs(invitee.UserID, entB, inviteeEmail)

	// Authorize through the production interceptor, resolving permissions from the
	// same store the handlers write to.
	mw := authorizemw.UnaryInterceptor(st)
	invite := func(ctx context.Context, in *authpb.InviteMemberRequest) (*authpb.InviteMemberResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_InviteMember_FullMethodName, in, s.InviteMember)
	}

	// A ROLE_ROOT grant is rejected at the handler.
	if _, err := invite(rootCtx, &authpb.InviteMemberRequest{Email: uniqEmail("x"), Role: authpb.Role_ROLE_ROOT}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invite root role: want InvalidArgument, got %v", err)
	}
	// An API-key principal cannot manage members: an unscoped key resolves to the
	// member permission set, which does not carry iam.members:invite.
	keyCtx := authctx.With(context.Background(), &authctx.Identity{UserID: root.UserID, EnterpriseID: entA, ViaAPIKey: true})
	if _, err := invite(keyCtx, &authpb.InviteMemberRequest{Email: uniqEmail("x"), Role: authpb.Role_ROLE_MEMBER}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("invite via api key: want PermissionDenied, got %v", err)
	}

	// Root invites the invitee into entA as a member.
	inv, err := invite(rootCtx, &authpb.InviteMemberRequest{Email: inviteeEmail, Role: authpb.Role_ROLE_MEMBER})
	if err != nil {
		t.Fatalf("InviteMember: %v", err)
	}
	if inv.GetToken() == "" || inv.GetInvitation().GetStatus() != authpb.InvitationStatus_INVITATION_STATUS_PENDING {
		t.Fatalf("InviteMember response: %+v", inv)
	}
	// A duplicate pending invite is rejected.
	if _, err := invite(rootCtx, &authpb.InviteMemberRequest{Email: inviteeEmail, Role: authpb.Role_ROLE_MEMBER}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("duplicate invite: want AlreadyExists, got %v", err)
	}

	// The invitee accepts from THEIR account; the target enterprise comes from the
	// invite, not their token.
	accept := func(ctx context.Context, in *authpb.AcceptInvitationRequest) (*authpb.AcceptInvitationResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_AcceptInvitation_FullMethodName, in, s.AcceptInvitation)
	}
	acc, err := accept(inviteeCtx, &authpb.AcceptInvitationRequest{Token: inv.GetToken()})
	if err != nil {
		t.Fatalf("AcceptInvitation: %v", err)
	}
	if acc.GetEnterpriseId() != entA || acc.GetRole() != authpb.Role_ROLE_MEMBER || acc.GetAlreadyMember() {
		t.Fatalf("AcceptInvitation response: %+v (want ent=%s member, already=false)", acc, entA)
	}
	// Reusing the token now fails.
	if _, err := accept(inviteeCtx, &authpb.AcceptInvitationRequest{Token: inv.GetToken()}); status.Code(err) != codes.NotFound {
		t.Fatalf("reuse token: want NotFound, got %v", err)
	}

	// A plain member cannot invite (invitee is only a member of entA): the registry
	// gates InviteMember on iam.members:invite, which the member role lacks.
	memberInEntA := ctxAs(invitee.UserID, entA, inviteeEmail)
	if _, err := invite(memberInEntA, &authpb.InviteMemberRequest{Email: uniqEmail("x"), Role: authpb.Role_ROLE_MEMBER}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member invite: want PermissionDenied, got %v", err)
	}

	// Root lists members: root + invitee.
	members, err := callVia(t, mw, rootCtx, authpb.AuthService_ListMembers_FullMethodName,
		&authpb.ListMembersRequest{}, s.ListMembers)
	if err != nil || len(members.GetMembers()) != 2 {
		t.Fatalf("ListMembers: %+v err=%v, want 2", members.GetMembers(), err)
	}

	// The invitee switches into entA via RefreshToken(enterprise_id=entA), proving
	// the new membership is usable. Seed a refresh session scoped to entB first.
	rawB, hashB, err := token.NewRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSession(ctx, hashB, invitee.UserID, entB, now.Add(720*time.Hour)); err != nil {
		t.Fatal(err)
	}
	sw, err := s.RefreshToken(ctx, &authpb.RefreshTokenRequest{RefreshToken: rawB, EnterpriseId: entA})
	if err != nil || sw.GetAccessToken() == "" || sw.GetRefreshToken() == "" {
		t.Fatalf("RefreshToken switch: resp=%+v err=%v", sw, err)
	}
	switchedHash := token.HashRefreshToken(sw.GetRefreshToken())
	if sess, err := st.VerifySession(ctx, switchedHash, now); err != nil || sess.EnterpriseID != entA {
		t.Fatalf("switched session: %+v err=%v, want ent=%s", sess, err, entA)
	}
	// Switching to an enterprise the caller does not belong to is refused.
	rawB2, hashB2, _ := token.NewRefreshToken()
	if err := st.CreateSession(ctx, hashB2, invitee.UserID, entB, now.Add(720*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RefreshToken(ctx, &authpb.RefreshTokenRequest{RefreshToken: rawB2, EnterpriseId: uuid.NewString()}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("switch to non-member ent: want PermissionDenied, got %v", err)
	}

	// Root promotes the invitee to admin.
	changeRole := func(ctx context.Context, in *authpb.ChangeMemberRoleRequest) (*authpb.ChangeMemberRoleResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_ChangeMemberRole_FullMethodName, in, s.ChangeMemberRole)
	}
	if _, err := changeRole(rootCtx, &authpb.ChangeMemberRoleRequest{UserId: invitee.UserID, Role: authpb.Role_ROLE_ADMIN}); err != nil {
		t.Fatalf("ChangeMemberRole: %v", err)
	}
	// The root's own role cannot be changed.
	if _, err := changeRole(rootCtx, &authpb.ChangeMemberRoleRequest{UserId: root.UserID, Role: authpb.Role_ROLE_MEMBER}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("change root role: want FailedPrecondition, got %v", err)
	}

	// Root removes the invitee: membership gone AND their entA-scoped refresh
	// session (from the switch) is revoked, so it can mint no new access token.
	removeMember := func(ctx context.Context, in *authpb.RemoveMemberRequest) (*authpb.RemoveMemberResponse, error) {
		return callVia(t, mw, ctx, authpb.AuthService_RemoveMember_FullMethodName, in, s.RemoveMember)
	}
	if _, err := removeMember(rootCtx, &authpb.RemoveMemberRequest{UserId: invitee.UserID}); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if _, err := st.RoleFor(ctx, invitee.UserID, entA); err != authstore.ErrNotMember {
		t.Fatalf("after remove: want ErrNotMember, got %v", err)
	}
	if _, err := s.RefreshToken(ctx, &authpb.RefreshTokenRequest{RefreshToken: sw.GetRefreshToken()}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("removed member refresh: want Unauthenticated (session revoked), got %v", err)
	}
	// The enterprise owner cannot be removed.
	if _, err := removeMember(rootCtx, &authpb.RemoveMemberRequest{UserId: root.UserID}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("remove root: want FailedPrecondition, got %v", err)
	}
}

// TestTransferRoot_E2E drives ownership transfer through the gRPC handler. Its
// main job is to pin that a plain ROLE_MEMBER is a valid target — the operation
// requires a live member, NOT an admin — and that every refusal comes back as the
// code the console maps to a message.
func TestTransferRoot_E2E(t *testing.T) {
	ctx := context.Background()
	s := newAuthService(t, ctx)
	st := s.appdata.AuthStore
	now := time.Now()

	mk := func(prefix string) (userID, entID, email string) {
		email = uniqEmail(prefix)
		acc, err := st.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: uuid.NewString(), Email: email, EmailVerified: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return acc.UserID, acc.ActiveEnterpriseID, email
	}
	// join brings joiner into entID as role via a real invite + accept.
	join := func(entID, byUserID, joinerUserID, joinerEmail, role string) {
		raw, hash, err := token.NewInviteToken()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: joinerEmail, Role: role, InvitedByUserID: byUserID,
			TokenHash: hash, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.AcceptInvitation(ctx, token.HashInviteToken(raw), joinerUserID, now); err != nil {
			t.Fatal(err)
		}
	}

	rootID, entA, rootEmail := mk("tr-root")
	memberID, _, memberEmail := mk("tr-member")
	join(entA, rootID, memberID, memberEmail, authstore.RoleMember)
	rootCtx := ctxAs(rootID, entA, rootEmail)
	memberCtx := ctxAs(memberID, entA, memberEmail)

	// A member (not an admin) cannot transfer: identity, not permissions, decides.
	if _, err := s.TransferRoot(memberCtx, &authpb.TransferRootRequest{NewRootUserId: rootID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("member transfers: want PermissionDenied, got %v", err)
	}
	// An API key cannot, even one whose UserId is the root's.
	keyCtx := authctx.With(context.Background(), &authctx.Identity{UserID: rootID, EnterpriseID: entA, ViaAPIKey: true})
	if _, err := s.TransferRoot(keyCtx, &authpb.TransferRootRequest{NewRootUserId: memberID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("api key transfers: want PermissionDenied, got %v", err)
	}
	// Missing target → InvalidArgument; self-target → InvalidArgument.
	if _, err := s.TransferRoot(rootCtx, &authpb.TransferRootRequest{}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty target: want InvalidArgument, got %v", err)
	}
	if _, err := s.TransferRoot(rootCtx, &authpb.TransferRootRequest{NewRootUserId: rootID}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("self target: want InvalidArgument, got %v", err)
	}
	// A user who is not a member of THIS enterprise → NotFound (this is the 404 the
	// console must explain: "no longer a member", not "endpoint missing").
	outsiderID, _, _ := mk("tr-outsider")
	if _, err := s.TransferRoot(rootCtx, &authpb.TransferRootRequest{NewRootUserId: outsiderID}); status.Code(err) != codes.NotFound {
		t.Fatalf("outsider target: want NotFound, got %v", err)
	}

	// The point of the test: a plain ROLE_MEMBER target succeeds. No admin step is
	// required, and this must not regress into a 404.
	res, err := s.TransferRoot(rootCtx, &authpb.TransferRootRequest{NewRootUserId: memberID})
	if err != nil {
		t.Fatalf("transfer to a ROLE_MEMBER target: %v", err)
	}
	if res.GetNewRoot().GetUserId() != memberID || res.GetNewRoot().GetRole() != authpb.Role_ROLE_ROOT {
		t.Fatalf("new_root = %+v, want %s as ROLE_ROOT", res.GetNewRoot(), memberID)
	}
	if res.GetPreviousRoot().GetUserId() != rootID || res.GetPreviousRoot().GetRole() != authpb.Role_ROLE_ADMIN {
		t.Fatalf("previous_root = %+v, want %s as ROLE_ADMIN", res.GetPreviousRoot(), rootID)
	}

	// ListMembers reflects the swap, with exactly one root.
	lm, err := s.ListMembers(memberCtx, &authpb.ListMembersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	roots := 0
	for _, m := range lm.GetMembers() {
		if m.GetRole() == authpb.Role_ROLE_ROOT {
			roots++
			if m.GetUserId() != memberID {
				t.Fatalf("root is %s, want %s", m.GetUserId(), memberID)
			}
		}
	}
	if roots != 1 {
		t.Fatalf("root count = %d, want 1 (members=%+v)", roots, lm.GetMembers())
	}
	// The former root, now an admin, is refused a second transfer.
	if _, err := s.TransferRoot(rootCtx, &authpb.TransferRootRequest{NewRootUserId: memberID}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("former root transfers again: want PermissionDenied, got %v", err)
	}
}
