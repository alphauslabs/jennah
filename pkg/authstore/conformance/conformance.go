// Package conformance verifies that any authstore.Backend satisfies Jennah's
// control-plane identity, RBAC, credential, tier, vocabulary, formation-model,
// and bundle-grant contracts across Cloud Spanner and PostgreSQL.
package conformance

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/google/uuid"
)

type sessionCounter interface {
	CountUserSessions(ctx context.Context, userID string) (int, error)
}

// Run executes the shared authstore.Backend conformance suite.
func Run(t *testing.T, newBackend func(t *testing.T) authstore.Backend) {
	t.Helper()
	ctx := context.Background()

	t.Run("AccountsEnterprisesAndDeletion", func(t *testing.T) {
		b := newBackend(t)
		uid := uuid.NewString()
		acc1, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider:       "google",
			ProviderUID:    "g-" + uid,
			Email:          "alice-" + uid + "@example.com",
			EmailVerified:  true,
			DisplayName:    "Alice",
			EnterpriseName: "Acme Corp",
		})
		if err != nil {
			t.Fatalf("UpsertAccount signup: %v", err)
		}
		if !acc1.IsNewUser || acc1.UserID == "" || acc1.ActiveEnterpriseID == "" {
			t.Fatalf("unexpected signup account: %+v", acc1)
		}

		// Returning login refreshes identity email and picks root enterprise.
		acc2, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider:      "google",
			ProviderUID:   "g-" + uid,
			Email:         "alice-new-" + uid + "@example.com",
			EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("UpsertAccount returning: %v", err)
		}
		if acc2.IsNewUser || acc2.UserID != acc1.UserID || acc2.ActiveEnterpriseID != acc1.ActiveEnterpriseID {
			t.Fatalf("unexpected returning account: %+v", acc2)
		}

		uinfo, err := b.UserInfo(ctx, acc1.UserID)
		if err != nil || uinfo.Provider != "google" || !uinfo.EmailVerified {
			t.Fatalf("UserInfo = (%+v, %v)", uinfo, err)
		}
		foundUID, err := b.UserByEmail(ctx, "ALICE-"+uid+"@EXAMPLE.COM")
		if err != nil || foundUID != acc1.UserID {
			t.Fatalf("UserByEmail = (%q, %v), want %q", foundUID, err, acc1.UserID)
		}

		role, err := b.RoleFor(ctx, acc1.UserID, acc1.ActiveEnterpriseID)
		if err != nil || role != authstore.RoleRoot {
			t.Fatalf("RoleFor = (%q, %v), want root", role, err)
		}
		cachedRole, err := b.RoleForCached(ctx, acc1.UserID, acc1.ActiveEnterpriseID)
		if err != nil || cachedRole != authstore.RoleRoot {
			t.Fatalf("RoleForCached = (%q, %v), want root", cachedRole, err)
		}
		rootUID, err := b.RootUserID(ctx, acc1.ActiveEnterpriseID)
		if err != nil || rootUID != acc1.UserID {
			t.Fatalf("RootUserID = (%q, %v), want %q", rootUID, err, acc1.UserID)
		}

		if err := b.UpdateEnterpriseName(ctx, acc1.ActiveEnterpriseID, "Acme Renamed"); err != nil {
			t.Fatalf("UpdateEnterpriseName: %v", err)
		}
		if got := b.EnterpriseName(ctx, acc1.ActiveEnterpriseID); got != "Acme Renamed" {
			t.Fatalf("EnterpriseName = %q, want Acme Renamed", got)
		}

		mems, err := b.MembershipsFor(ctx, acc1.UserID)
		if err != nil || len(mems) != 1 || mems[0].EnterpriseName != "Acme Renamed" {
			t.Fatalf("MembershipsFor = (%+v, %v)", mems, err)
		}

		newDeadline := time.Now().Add(45 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
		prevDeadline, err := b.SetTrialEndsAt(ctx, acc1.ActiveEnterpriseID, newDeadline)
		if err != nil || prevDeadline.IsZero() {
			t.Fatalf("SetTrialEndsAt = (%v, %v)", prevDeadline, err)
		}
		entState, err := b.EntitlementFor(ctx, acc1.ActiveEnterpriseID)
		if err != nil || entState.Tier != entitlements.TierTrial || !entState.TrialEndsAt.Equal(newDeadline) {
			t.Fatalf("EntitlementFor = (%+v, %v)", entState, err)
		}
		gotTrial, err := b.TrialEndsAtFor(ctx, acc1.ActiveEnterpriseID)
		if err != nil || !gotTrial.Equal(newDeadline) {
			t.Fatalf("TrialEndsAtFor = (%v, %v)", gotTrial, err)
		}

		b.TouchEnterprise(ctx, acc1.ActiveEnterpriseID)
		lastActive, err := b.LastActiveFor(ctx, acc1.ActiveEnterpriseID)
		if err != nil || lastActive.IsZero() {
			t.Fatalf("LastActiveFor = (%v, %v)", lastActive, err)
		}

		// DeleteEnterprise removes orphaned user and allows fresh re-signup.
		del, err := b.DeleteEnterprise(ctx, acc1.ActiveEnterpriseID)
		if err != nil {
			t.Fatalf("DeleteEnterprise: %v", err)
		}
		if del.Memberships != 1 || del.Users != 1 || del.Identities != 1 {
			t.Fatalf("unexpected EnterpriseDeletion: %+v", del)
		}
		if _, err := b.DeleteEnterprise(ctx, acc1.ActiveEnterpriseID); !errors.Is(err, authstore.ErrEnterpriseNotFound) {
			t.Fatalf("DeleteEnterprise twice err = %v, want ErrEnterpriseNotFound", err)
		}
		if _, err := b.RoleFor(ctx, acc1.UserID, acc1.ActiveEnterpriseID); !errors.Is(err, authstore.ErrNotMember) {
			t.Fatalf("RoleFor after delete err = %v, want ErrNotMember", err)
		}
	})

	t.Run("InvitationsMembersAndRootTransfer", func(t *testing.T) {
		b := newBackend(t)
		now := time.Now().UTC().Truncate(time.Microsecond)

		rootAcc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "github", ProviderUID: "gh-root-" + uuid.NewString(),
			Email: "root-" + uuid.NewString() + "@example.com", EmailVerified: true, EnterpriseName: "TeamOrg",
		})
		if err != nil {
			t.Fatalf("signup root: %v", err)
		}
		bobAcc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "github", ProviderUID: "gh-bob-" + uuid.NewString(),
			Email: "bob-" + uuid.NewString() + "@example.com", EmailVerified: true, EnterpriseName: "BobOrg",
		})
		if err != nil {
			t.Fatalf("signup bob: %v", err)
		}
		entID := rootAcc.ActiveEnterpriseID

		// Granting root via invite is refused.
		if _, err := b.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: "x@example.com", Role: authstore.RoleRoot,
			InvitedByUserID: rootAcc.UserID, TokenHash: "h-bad-" + uuid.NewString(), ExpiresAt: now.Add(time.Hour),
		}); !errors.Is(err, authstore.ErrInvalidRole) {
			t.Fatalf("InviteMember(root) err = %v, want ErrInvalidRole", err)
		}

		tokHash := "inv-" + uuid.NewString()
		inv, err := b.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: "Bob-Invite@example.com", Role: authstore.RoleMember,
			InvitedByUserID: rootAcc.UserID, TokenHash: tokHash, ExpiresAt: now.Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("InviteMember: %v", err)
		}
		if inv.Email != "bob-invite@example.com" || inv.Status != authstore.InviteStatusPending {
			t.Fatalf("unexpected Invitation: %+v", inv)
		}

		// Duplicate pending invite is refused.
		if _, err := b.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: "bob-invite@example.com", Role: authstore.RoleAdmin,
			InvitedByUserID: rootAcc.UserID, TokenHash: "dup-" + uuid.NewString(), ExpiresAt: now.Add(time.Hour),
		}); !errors.Is(err, authstore.ErrInvitePending) {
			t.Fatalf("duplicate InviteMember err = %v, want ErrInvitePending", err)
		}

		list, err := b.ListInvitations(ctx, entID)
		if err != nil || len(list) != 1 {
			t.Fatalf("ListInvitations = (%d, %v), want 1", len(list), err)
		}
		pendingCnt, err := b.CountPendingInvitations(ctx, entID, now)
		if err != nil || pendingCnt != 1 {
			t.Fatalf("CountPendingInvitations = (%d, %v), want 1", pendingCnt, err)
		}

		// Bob accepts the invite.
		accepted, already, err := b.AcceptInvitation(ctx, tokHash, bobAcc.UserID, now)
		if err != nil || already || accepted.InvitationID != inv.InvitationID {
			t.Fatalf("AcceptInvitation = (%+v, %v, %v)", accepted, already, err)
		}
		// Accepted invite cannot be revoked.
		if err := b.RevokeInvitation(ctx, entID, inv.InvitationID); !errors.Is(err, authstore.ErrInvitationInvalid) {
			t.Fatalf("RevokeInvitation(accepted) err = %v, want ErrInvitationInvalid", err)
		}

		members, err := b.ListMembers(ctx, entID)
		if err != nil || len(members) != 2 {
			t.Fatalf("ListMembers = (%d, %v), want 2", len(members), err)
		}
		cnt, err := b.CountMembers(ctx, entID)
		if err != nil || cnt != 2 {
			t.Fatalf("CountMembers = (%d, %v), want 2", cnt, err)
		}

		// Promote Bob to admin, refuse changing root.
		if err := b.ChangeMemberRole(ctx, entID, bobAcc.UserID, authstore.RoleAdmin); err != nil {
			t.Fatalf("ChangeMemberRole(bob -> admin): %v", err)
		}
		if err := b.ChangeMemberRole(ctx, entID, rootAcc.UserID, authstore.RoleMember); !errors.Is(err, authstore.ErrRootImmutable) {
			t.Fatalf("ChangeMemberRole(root) err = %v, want ErrRootImmutable", err)
		}

		// TransferRoot atomically swaps root -> admin and bob -> root.
		if err := b.TransferRoot(ctx, entID, bobAcc.UserID, rootAcc.UserID); !errors.Is(err, authstore.ErrNotRoot) {
			t.Fatalf("TransferRoot by non-root err = %v, want ErrNotRoot", err)
		}
		if err := b.TransferRoot(ctx, entID, rootAcc.UserID, bobAcc.UserID); err != nil {
			t.Fatalf("TransferRoot: %v", err)
		}
		if r, err := b.RoleFor(ctx, bobAcc.UserID, entID); err != nil || r != authstore.RoleRoot {
			t.Fatalf("Bob role after transfer = (%q, %v), want root", r, err)
		}
		if r, err := b.RoleFor(ctx, rootAcc.UserID, entID); err != nil || r != authstore.RoleAdmin {
			t.Fatalf("old root role after transfer = (%q, %v), want admin", r, err)
		}
		if ruid, err := b.RootUserID(ctx, entID); err != nil || ruid != bobAcc.UserID {
			t.Fatalf("RootUserID after transfer = (%q, %v), want %q", ruid, err, bobAcc.UserID)
		}

		// Remove old root (now admin) and verify their enterprise sessions are revoked.
		sessHash := "sess-rm-" + uuid.NewString()
		if err := b.CreateSession(ctx, sessHash, rootAcc.UserID, entID, now.Add(time.Hour)); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		if err := b.RemoveMember(ctx, entID, rootAcc.UserID, now); err != nil {
			t.Fatalf("RemoveMember: %v", err)
		}
		if _, err := b.VerifySession(ctx, sessHash, now); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("VerifySession after RemoveMember err = %v, want ErrSessionInvalid", err)
		}

		// ForceTransferRoot with allowNonMember=true revives removed member as root.
		if err := b.ForceTransferRoot(ctx, entID, rootAcc.UserID, true); err != nil {
			t.Fatalf("ForceTransferRoot(allowNonMember=true): %v", err)
		}
		if r, err := b.RoleFor(ctx, rootAcc.UserID, entID); err != nil || r != authstore.RoleRoot {
			t.Fatalf("revived root role = (%q, %v), want root", r, err)
		}
	})

	t.Run("RolesAndGrantResolution", func(t *testing.T) {
		b := newBackend(t)
		rootAcc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-roles-" + uuid.NewString(),
			Email: "roles-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup: %v", err)
		}
		memAcc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-roles-m-" + uuid.NewString(),
			Email: "roles-m-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup member: %v", err)
		}
		entID := rootAcc.ActiveEnterpriseID
		now := time.Now().UTC()
		invHash := "inv-r-" + uuid.NewString()
		if _, err := b.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: "mem@example.com", Role: authstore.RoleMember,
			InvitedByUserID: rootAcc.UserID, TokenHash: invHash, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("InviteMember: %v", err)
		}
		if _, _, err := b.AcceptInvitation(ctx, invHash, memAcc.UserID, now); err != nil {
			t.Fatalf("AcceptInvitation: %v", err)
		}

		// Reserved name refused.
		if _, err := b.CreateRole(ctx, entID, "admin", nil, nil); !errors.Is(err, authstore.ErrRoleNameReserved) {
			t.Fatalf("CreateRole(admin) err = %v, want ErrRoleNameReserved", err)
		}
		// Blank name refused.
		if _, err := b.CreateRole(ctx, entID, "   ", nil, nil); !errors.Is(err, authstore.ErrRoleNameBlank) {
			t.Fatalf("CreateRole(blank) err = %v, want ErrRoleNameBlank", err)
		}

		role, err := b.CreateRole(ctx, entID, " Analyst ", []string{string(authz.AgentMemoryRead)}, map[authz.Namespace][]string{
			authz.NamespaceAgent:   {"bot.alpha"},
			authz.NamespaceDataset: {"ds.sales"},
		})
		if err != nil {
			t.Fatalf("CreateRole: %v", err)
		}
		if role.Name != "Analyst" || !slices.Equal(role.AgentSelectors, []string{"bot.alpha"}) {
			t.Fatalf("unexpected created role: %+v", role)
		}

		// Partial UpdateRole renaming only must preserve permissions and selectors.
		newName := "Senior Analyst"
		updated, err := b.UpdateRole(ctx, entID, role.RoleID, authstore.RoleUpdate{Name: &newName})
		if err != nil {
			t.Fatalf("UpdateRole rename: %v", err)
		}
		if updated.Name != "Senior Analyst" || !slices.Equal(updated.Permissions, []string{string(authz.AgentMemoryRead)}) ||
			!slices.Equal(updated.DatasetSelectors, []string{"ds.sales"}) {
			t.Fatalf("partial UpdateRole clobbered omitted fields: %+v", updated)
		}

		byName, err := b.GetRoleByName(ctx, entID, "Senior Analyst")
		if err != nil || byName.RoleID != role.RoleID {
			t.Fatalf("GetRoleByName = (%+v, %v)", byName, err)
		}
		all, err := b.ListRoles(ctx, entID)
		if err != nil || len(all) != 1 {
			t.Fatalf("ListRoles = (%d, %v), want 1", len(all), err)
		}

		// Assign custom role to member and resolve grants.
		if err := b.ChangeMemberRole(ctx, entID, memAcc.UserID, role.RoleID); err != nil {
			t.Fatalf("ChangeMemberRole(custom): %v", err)
		}
		grant, err := b.ResolveForUser(ctx, memAcc.UserID, entID)
		if err != nil {
			t.Fatalf("ResolveForUser(custom): %v", err)
		}
		if !grant.Permissions.Has(authz.AgentMemoryRead) || grant.Permissions.Has(authz.AgentMemoryWrite) {
			t.Fatalf("unexpected custom role permissions: %v", grant.Permissions)
		}
		if !grant.Selectors.For(authz.NamespaceAgent).Match("bot.alpha") ||
			grant.Selectors.For(authz.NamespaceAgent).Match("bot.beta") {
			t.Fatalf("unexpected agent selectors in grant")
		}

		// DeleteRole refused while assigned, succeeds after reassignment, frees name.
		if err := b.DeleteRole(ctx, entID, role.RoleID); !errors.Is(err, authstore.ErrRoleInUse) {
			t.Fatalf("DeleteRole(in use) err = %v, want ErrRoleInUse", err)
		}
		if err := b.ChangeMemberRole(ctx, entID, memAcc.UserID, authstore.RoleMember); err != nil {
			t.Fatalf("reassign to member: %v", err)
		}
		if err := b.DeleteRole(ctx, entID, role.RoleID); err != nil {
			t.Fatalf("DeleteRole: %v", err)
		}
		if _, err := b.GetRole(ctx, entID, role.RoleID); !errors.Is(err, authstore.ErrRoleNotFound) {
			t.Fatalf("GetRole after delete err = %v, want ErrRoleNotFound", err)
		}
		// Name is now reusable.
		if _, err := b.CreateRole(ctx, entID, "Senior Analyst", nil, nil); err != nil {
			t.Fatalf("CreateRole reusing deleted name: %v", err)
		}
	})

	t.Run("SessionsOAuthDeviceGrantsAndAPIKeys", func(t *testing.T) {
		b := newBackend(t)
		now := time.Now().UTC().Truncate(time.Microsecond)
		aesKey := bytes.Repeat([]byte("k"), 32)

		acc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-creds-" + uuid.NewString(),
			Email: "creds-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup: %v", err)
		}
		entID := acc.ActiveEnterpriseID

		// Sessions: create -> verify -> rotate -> revoke.
		s1 := "s1-" + uuid.NewString()
		s2 := "s2-" + uuid.NewString()
		if err := b.CreateSession(ctx, s1, acc.UserID, entID, now.Add(time.Hour)); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		sess, err := b.VerifySession(ctx, s1, now)
		if err != nil || sess.UserID != acc.UserID || sess.EnterpriseID != entID {
			t.Fatalf("VerifySession = (%+v, %v)", sess, err)
		}
		if err := b.RotateSession(ctx, s1, s2, entID, now.Add(time.Minute)); err != nil {
			t.Fatalf("RotateSession: %v", err)
		}
		// Inside RotationGrace, the replaced token still verifies.
		if _, err := b.VerifySession(ctx, s1, now.Add(time.Minute)); err != nil {
			t.Fatalf("old session inside rotation grace err = %v, want nil", err)
		}
		// Once RotationGrace elapses, the replaced token fails.
		if _, err := b.VerifySession(ctx, s1, now.Add(time.Minute+authstore.RotationGrace)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("old session after rotation grace err = %v, want ErrSessionInvalid", err)
		}
		if _, err := b.VerifySession(ctx, s2, now.Add(time.Minute)); err != nil {
			t.Fatalf("new session after rotate: %v", err)
		}
		if err := b.RevokeSession(ctx, s2, now.Add(2*time.Minute)); err != nil {
			t.Fatalf("RevokeSession: %v", err)
		}
		if _, err := b.VerifySession(ctx, s2, now.Add(2*time.Minute)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("revoked session err = %v, want ErrSessionInvalid", err)
		}

		// OAuth state: single-use AES-GCM sealed round-trip.
		payload := []byte(`{"verifier":"abc"}`)
		stateID, err := b.CreateOAuthState(ctx, aesKey, payload, 5*time.Minute, now)
		if err != nil {
			t.Fatalf("CreateOAuthState: %v", err)
		}
		gotPayload, err := b.ConsumeOAuthState(ctx, aesKey, stateID, now.Add(time.Minute))
		if err != nil || !bytes.Equal(gotPayload, payload) {
			t.Fatalf("ConsumeOAuthState = (%q, %v)", gotPayload, err)
		}
		if _, err := b.ConsumeOAuthState(ctx, aesKey, stateID, now.Add(time.Minute)); !errors.Is(err, authstore.ErrStateExpired) {
			t.Fatalf("ConsumeOAuthState twice err = %v, want ErrStateExpired", err)
		}

		// Device grants: pending -> approve -> single-use poll.
		devCode, userCode, err := b.CreateDeviceGrant(ctx, "google", 10*time.Minute, now)
		if err != nil {
			t.Fatalf("CreateDeviceGrant: %v", err)
		}
		st, _, err := b.PollDeviceGrant(ctx, aesKey, devCode, now.Add(time.Minute))
		if err != nil || st != authstore.DeviceStatusPending {
			t.Fatalf("PollDeviceGrant(pending) = (%q, %v)", st, err)
		}
		grantPayload := []byte(`{"access":"tok"}`)
		if err := b.ApproveDeviceGrant(ctx, aesKey, userCode, grantPayload, now.Add(2*time.Minute)); err != nil {
			t.Fatalf("ApproveDeviceGrant: %v", err)
		}
		st, gotGrant, err := b.PollDeviceGrant(ctx, aesKey, devCode, now.Add(3*time.Minute))
		if err != nil || st != authstore.DeviceStatusApproved || !bytes.Equal(gotGrant, grantPayload) {
			t.Fatalf("PollDeviceGrant(approved) = (%q, %q, %v)", st, gotGrant, err)
		}
		if _, _, err := b.PollDeviceGrant(ctx, aesKey, devCode, now.Add(3*time.Minute)); !errors.Is(err, authstore.ErrDeviceGrantNotFound) {
			t.Fatalf("PollDeviceGrant after consume err = %v, want ErrDeviceGrantNotFound", err)
		}

		// API keys: create, list, resolve by hash and by id, touch, count, revoke.
		keyHash := "kh-" + uuid.NewString()
		exp := now.Add(24 * time.Hour)
		ak, err := b.CreateAPIKey(ctx, authstore.CreateAPIKeyInput{
			EnterpriseID:     entID,
			CreatedByUserID:  acc.UserID,
			Label:            "CI Bot",
			Last4:            "9999",
			KeyHash:          keyHash,
			ExpiresAt:        &exp,
			Scopes:           []string{string(authz.AgentMemoryRead)},
			AgentSelectors:   []string{"bot.*"},
			DatasetSelectors: []string{"ds.main"},
			SubjectSelectors: []string{"subj.1"},
		})
		if err != nil {
			t.Fatalf("CreateAPIKey: %v", err)
		}
		keys, err := b.ListAPIKeys(ctx, entID)
		if err != nil || len(keys) != 1 || keys[0].KeyID != ak.KeyID {
			t.Fatalf("ListAPIKeys = (%+v, %v)", keys, err)
		}
		rk, err := b.ResolveAPIKey(ctx, keyHash, now)
		if err != nil || rk.KeyID != ak.KeyID || !slices.Equal(rk.SubjectSelectors, []string{"subj.1"}) {
			t.Fatalf("ResolveAPIKey = (%+v, %v)", rk, err)
		}
		rkByID, err := b.ResolveAPIKeyByID(ctx, ak.KeyID, now)
		if err != nil || rkByID.EnterpriseID != entID {
			t.Fatalf("ResolveAPIKeyByID = (%+v, %v)", rkByID, err)
		}
		activeKeys, err := b.CountActiveAPIKeys(ctx, entID, now)
		if err != nil || activeKeys != 1 {
			t.Fatalf("CountActiveAPIKeys = (%d, %v), want 1", activeKeys, err)
		}
		b.TouchAPIKey(ctx, ak.KeyID)
		if _, err := b.RevokeAPIKey(ctx, entID+"-other", ak.KeyID, now); !errors.Is(err, authstore.ErrAPIKeyNotFound) {
			t.Fatalf("cross-tenant RevokeAPIKey err = %v, want ErrAPIKeyNotFound", err)
		}
		if _, err := b.RevokeAPIKey(ctx, entID, ak.KeyID, now); err != nil {
			t.Fatalf("RevokeAPIKey: %v", err)
		}
		if _, err := b.ResolveAPIKey(ctx, keyHash, now); !errors.Is(err, authstore.ErrAPIKeyInvalid) {
			t.Fatalf("ResolveAPIKey after revoke err = %v, want ErrAPIKeyInvalid", err)
		}
	})

	t.Run("SessionRotationGraceAndCleanup", func(t *testing.T) {
		b := newBackend(t)
		now := time.Now().UTC().Truncate(time.Microsecond)

		owner, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-rot-owner-" + uuid.NewString(),
			Email: "rot-owner-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup owner: %v", err)
		}
		entID := owner.ActiveEnterpriseID

		// Three rotations of one token inside the 30s grace all succeed, each
		// new token verifies, and a rotation 31s after the first fails.
		orig := "rot-orig-" + uuid.NewString()
		n1 := "rot-n1-" + uuid.NewString()
		n2 := "rot-n2-" + uuid.NewString()
		n3 := "rot-n3-" + uuid.NewString()
		hardExp := now.Add(24 * time.Hour)
		if err := b.CreateSession(ctx, orig, owner.UserID, entID, hardExp); err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		for i, tc := range []struct {
			hash string
			at   time.Time
		}{
			{n1, now},
			{n2, now.Add(10 * time.Second)},
			{n3, now.Add(20 * time.Second)},
		} {
			if err := b.RotateSession(ctx, orig, tc.hash, entID, tc.at); err != nil {
				t.Fatalf("rotation %d inside grace: %v", i+1, err)
			}
			if _, err := b.VerifySession(ctx, tc.hash, tc.at); err != nil {
				t.Fatalf("VerifySession(n%d): %v", i+1, err)
			}
		}
		if err := b.RotateSession(ctx, orig, "rot-late-"+uuid.NewString(), entID, now.Add(31*time.Second)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("RotateSession at +31s err = %v, want ErrSessionInvalid", err)
		}

		// Revoking one new sibling token leaves its siblings working.
		if err := b.RevokeSession(ctx, n1, now.Add(25*time.Second)); err != nil {
			t.Fatalf("RevokeSession(n1): %v", err)
		}
		if _, err := b.VerifySession(ctx, n1, now.Add(25*time.Second)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("VerifySession(revoked n1) err = %v, want ErrSessionInvalid", err)
		}
		if _, err := b.VerifySession(ctx, n2, now.Add(25*time.Second)); err != nil {
			t.Fatalf("VerifySession(sibling n2) after revoking n1: %v", err)
		}
		if _, err := b.VerifySession(ctx, n3, now.Add(25*time.Second)); err != nil {
			t.Fatalf("VerifySession(sibling n3) after revoking n1: %v", err)
		}

		// Grace does not extend the login's hard expiry.
		expOld := "rot-exp-old-" + uuid.NewString()
		expNew := "rot-exp-new-" + uuid.NewString()
		shortExp := now.Add(10 * time.Second)
		if err := b.CreateSession(ctx, expOld, owner.UserID, entID, shortExp); err != nil {
			t.Fatalf("CreateSession(shortExp): %v", err)
		}
		if err := b.RotateSession(ctx, expOld, expNew, entID, now); err != nil {
			t.Fatalf("RotateSession(10s before expiry): %v", err)
		}
		afterExp := now.Add(15 * time.Second)
		if err := b.RotateSession(ctx, expOld, "rot-exp-late-"+uuid.NewString(), entID, afterExp); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("RotateSession past ExpiresAt inside grace err = %v, want ErrSessionInvalid", err)
		}
		if _, err := b.VerifySession(ctx, expNew, afterExp); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("VerifySession(new) past ExpiresAt err = %v, want ErrSessionInvalid", err)
		}

		// Removing a member invalidates a token rotated 5 seconds earlier.
		memberEmail := "rot-mem-" + uuid.NewString() + "@example.com"
		member, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-rot-mem-" + uuid.NewString(),
			Email: memberEmail, EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup member: %v", err)
		}
		invHash := "inv-rot-" + uuid.NewString()
		if _, err := b.InviteMember(ctx, authstore.InviteInput{
			EnterpriseID: entID, Email: memberEmail, Role: authstore.RoleMember,
			InvitedByUserID: owner.UserID, TokenHash: invHash, ExpiresAt: now.Add(time.Hour),
		}); err != nil {
			t.Fatalf("InviteMember: %v", err)
		}
		if _, _, err := b.AcceptInvitation(ctx, invHash, member.UserID, now); err != nil {
			t.Fatalf("AcceptInvitation: %v", err)
		}
		memOld := "rot-mem-old-" + uuid.NewString()
		memNew := "rot-mem-new-" + uuid.NewString()
		if err := b.CreateSession(ctx, memOld, member.UserID, entID, hardExp); err != nil {
			t.Fatalf("CreateSession(member): %v", err)
		}
		if err := b.RotateSession(ctx, memOld, memNew, entID, now); err != nil {
			t.Fatalf("RotateSession(member): %v", err)
		}
		if err := b.RemoveMember(ctx, entID, member.UserID, now.Add(5*time.Second)); err != nil {
			t.Fatalf("RemoveMember: %v", err)
		}
		if _, err := b.VerifySession(ctx, memOld, now.Add(5*time.Second)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("VerifySession(member rotated 5s before removal) err = %v, want ErrSessionInvalid", err)
		}
		if err := b.RotateSession(ctx, memOld, "rot-mem-x-"+uuid.NewString(), entID, now.Add(5*time.Second)); !errors.Is(err, authstore.ErrSessionInvalid) {
			t.Fatalf("RotateSession(member rotated 5s before removal) err = %v, want ErrSessionInvalid", err)
		}

		// Cleanup: rotating a login 24 times, an hour apart, leaves at most 2 rows.
		dayUser, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-rot-day-" + uuid.NewString(),
			Email: "rot-day-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup dayUser: %v", err)
		}
		cur := "rot-day-0-" + uuid.NewString()
		if err := b.CreateSession(ctx, cur, dayUser.UserID, dayUser.ActiveEnterpriseID, now.Add(720*time.Hour)); err != nil {
			t.Fatalf("CreateSession(dayUser): %v", err)
		}
		for i := 1; i <= 24; i++ {
			next := "rot-day-" + uuid.NewString()
			if err := b.RotateSession(ctx, cur, next, dayUser.ActiveEnterpriseID, now.Add(time.Duration(i)*time.Hour)); err != nil {
				t.Fatalf("dayUser rotation %d: %v", i, err)
			}
			cur = next
		}
		if sc, ok := b.(sessionCounter); ok {
			got, err := sc.CountUserSessions(ctx, dayUser.UserID)
			if err != nil {
				t.Fatalf("CountUserSessions: %v", err)
			}
			if got > 2 {
				t.Fatalf("CountUserSessions after 24 hourly rotations = %d, want <= 2", got)
			}
		}

		// Concurrent multi-login refreshes for the same user with spent rows
		// present must succeed without deadlocking.
		concUser, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-rot-conc-" + uuid.NewString(),
			Email: "rot-conc-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup concUser: %v", err)
		}
		loginA := "rot-conc-a-" + uuid.NewString()
		loginB := "rot-conc-b-" + uuid.NewString()
		if err := b.CreateSession(ctx, loginA, concUser.UserID, concUser.ActiveEnterpriseID, now.Add(720*time.Hour)); err != nil {
			t.Fatalf("CreateSession(loginA): %v", err)
		}
		if err := b.CreateSession(ctx, loginB, concUser.UserID, concUser.ActiveEnterpriseID, now.Add(720*time.Hour)); err != nil {
			t.Fatalf("CreateSession(loginB): %v", err)
		}
		for i := 0; i < 6; i++ {
			if err := b.CreateSession(ctx, "rot-conc-spent-"+uuid.NewString(), concUser.UserID, concUser.ActiveEnterpriseID, now.Add(-time.Hour)); err != nil {
				t.Fatalf("CreateSession(spent %d): %v", i, err)
			}
		}
		curA, curB := loginA, loginB
		for round := 0; round < 5; round++ {
			nextA := "rot-conc-a-" + uuid.NewString()
			nextB := "rot-conc-b-" + uuid.NewString()
			at := now.Add(time.Duration(round+1) * time.Minute)
			var (
				wg         sync.WaitGroup
				errA, errB error
			)
			wg.Add(2)
			go func() {
				defer wg.Done()
				errA = b.RotateSession(ctx, curA, nextA, concUser.ActiveEnterpriseID, at)
			}()
			go func() {
				defer wg.Done()
				errB = b.RotateSession(ctx, curB, nextB, concUser.ActiveEnterpriseID, at)
			}()
			wg.Wait()
			if errA != nil || errB != nil {
				t.Fatalf("concurrent round %d: errA=%v errB=%v", round, errA, errB)
			}
			curA, curB = nextA, nextB
		}
		if _, err := b.VerifySession(ctx, curA, now.Add(6*time.Minute)); err != nil {
			t.Fatalf("VerifySession(final curA): %v", err)
		}
		if _, err := b.VerifySession(ctx, curB, now.Add(6*time.Minute)); err != nil {
			t.Fatalf("VerifySession(final curB): %v", err)
		}
	})

	t.Run("GatewayGraceStart", func(t *testing.T) { gatewayGraceStart(t, newBackend(t)) })
	t.Run("OAuthLifecycle", func(t *testing.T) { oauthLifecycle(t, newBackend(t)) })
	t.Run("DomainTeamJoin", func(t *testing.T) { domainTeamJoin(t, newBackend(t)) })

	t.Run("TierLexicalVocabularyFormationModelsAndBundleGrants", func(t *testing.T) {
		b := newBackend(t)
		now := time.Now().UTC().Truncate(time.Microsecond)

		acc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-ext-" + uuid.NewString(),
			Email: "ext-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup: %v", err)
		}
		entID := acc.ActiveEnterpriseID

		// Tier provenance and ordering.
		res, err := b.SetTier(ctx, entID, authstore.TierChange{
			Tier: entitlements.TierPro, Source: "stripe", OrderingToken: 100,
		})
		if err != nil || !res.OwnershipAcquired || res.Tier != entitlements.TierPro {
			t.Fatalf("SetTier acquire = (%+v, %v)", res, err)
		}
		if _, err := b.SetTier(ctx, entID, authstore.TierChange{
			Tier: entitlements.TierFree, Source: "awsmp", OrderingToken: 200,
		}); !errors.Is(err, authstore.ErrTierNotOwned) {
			t.Fatalf("SetTier wrong owner err = %v, want ErrTierNotOwned", err)
		}
		if _, err := b.SetTier(ctx, entID, authstore.TierChange{
			Tier: entitlements.TierFree, Source: "stripe", OrderingToken: 100,
		}); !errors.Is(err, authstore.ErrTierStaleToken) {
			t.Fatalf("SetTier stale token err = %v, want ErrTierStaleToken", err)
		}
		own, err := b.TierOwnershipFor(ctx, entID)
		if err != nil || own.Tier != entitlements.TierPro || own.Source != "stripe" || own.OrderingToken != 100 {
			t.Fatalf("TierOwnershipFor = (%+v, %v)", own, err)
		}

		// Lexical flags: ready refused before enabled; disable clears ready.
		if _, err := b.SetLexicalReady(ctx, entID, true); !errors.Is(err, authstore.ErrLexicalNotEnabled) {
			t.Fatalf("SetLexicalReady before enabled err = %v, want ErrLexicalNotEnabled", err)
		}
		enAt, err := b.SetLexicalEnabled(ctx, entID, true)
		if err != nil || enAt.IsZero() {
			t.Fatalf("SetLexicalEnabled(true) = (%v, %v)", enAt, err)
		}
		rdAt, err := b.SetLexicalReady(ctx, entID, true)
		if err != nil || rdAt.IsZero() {
			t.Fatalf("SetLexicalReady(true) = (%v, %v)", rdAt, err)
		}
		gotEn, gotRd, err := b.LexicalEnabledAt(ctx, entID)
		if err != nil || gotEn.IsZero() || gotRd.IsZero() {
			t.Fatalf("LexicalEnabledAt = (%v, %v, %v)", gotEn, gotRd, err)
		}
		if _, err := b.SetLexicalEnabled(ctx, entID, false); err != nil {
			t.Fatalf("SetLexicalEnabled(false): %v", err)
		}
		gotEn, gotRd, err = b.LexicalEnabledAt(ctx, entID)
		if err != nil || !gotEn.IsZero() || !gotRd.IsZero() {
			t.Fatalf("LexicalEnabledAt after disable = (%v, %v, %v), want both zero", gotEn, gotRd, err)
		}

		// Vocabulary inheritance, override, explicit-empty opt-out, and remove.
		entVocab := authstore.Vocabulary{
			EntityClasses: []authstore.EntityClass{{Name: "Customer", Description: "Paying org"}},
		}
		if err := b.DeclareVocabulary(ctx, entID, authstore.EnterpriseScopeID, entVocab); err != nil {
			t.Fatalf("DeclareVocabulary(ent): %v", err)
		}
		resolved, ok, err := b.ResolveVocabulary(ctx, entID, "agent-1")
		if err != nil || !ok || len(resolved.EntityClasses) != 1 || resolved.EntityClasses[0].Name != "Customer" {
			t.Fatalf("ResolveVocabulary(inherit) = (%+v, %v, %v)", resolved, ok, err)
		}
		// Empty scope declaration turns off classification without falling back.
		if err := b.DeclareVocabulary(ctx, entID, "agent-1", authstore.Vocabulary{}); err != nil {
			t.Fatalf("DeclareVocabulary(empty): %v", err)
		}
		if _, ok, err := b.ResolveVocabulary(ctx, entID, "agent-1"); err != nil || ok {
			t.Fatalf("ResolveVocabulary(empty opt-out) = (ok=%v, err=%v), want (false, nil)", ok, err)
		}
		if err := b.RemoveVocabulary(ctx, entID, "agent-1"); err != nil {
			t.Fatalf("RemoveVocabulary: %v", err)
		}
		if _, err := b.GetVocabulary(ctx, entID, "agent-1"); !errors.Is(err, authstore.ErrVocabularyNotFound) {
			t.Fatalf("GetVocabulary after remove err = %v, want ErrVocabularyNotFound", err)
		}

		// BYO formation models: prepare -> set -> remove -> set increments version monotonically.
		if _, err := b.SetFormationModel(ctx, authstore.FormationModel{
			EnterpriseID: entID, Provider: authstore.FormationProviderBedrock,
			RoleARN: "arn:aws:iam::123456789012:role/test", Model: "anthropic.claude-3",
		}, acc.UserID); !errors.Is(err, authstore.ErrFormationModelNotPrepared) {
			t.Fatalf("SetFormationModel before prepare err = %v, want ErrFormationModelNotPrepared", err)
		}
		setup, err := b.PrepareFormationModel(ctx, entID, authstore.FormationProviderBedrock, nil)
		if err != nil || setup.ExternalID == "" {
			t.Fatalf("PrepareFormationModel(bedrock) = (%+v, %v)", setup, err)
		}
		m1, err := b.SetFormationModel(ctx, authstore.FormationModel{
			EnterpriseID: entID, Provider: authstore.FormationProviderBedrock,
			RoleARN: "arn:aws:iam::123456789012:role/test", AWSRegion: "us-east-1", Model: "claude-sonnet",
		}, acc.UserID)
		if err != nil || m1.Version != 1 || m1.ExternalID != setup.ExternalID {
			t.Fatalf("SetFormationModel v1 = (%+v, %v)", m1, err)
		}
		gotM, found, err := b.FormationModel(ctx, entID)
		if err != nil || !found || gotM.Version != 1 {
			t.Fatalf("FormationModel = (%+v, %v, %v)", gotM, found, err)
		}
		removedM, removed, err := b.RemoveFormationModelReturning(ctx, entID, acc.UserID)
		if err != nil || !removed || removedM.Version != 1 {
			t.Fatalf("RemoveFormationModelReturning = (%+v, %v, %v)", removedM, removed, err)
		}
		m2, err := b.SetFormationModel(ctx, authstore.FormationModel{
			EnterpriseID: entID, Provider: authstore.FormationProviderAnthropic,
			Model: "claude-sonnet-4", AnthropicSecretVersion: "projects/p/secrets/s/versions/1", AnthropicKeyHint: "abcd",
		}, acc.UserID)
		if err != nil || m2.Version != 2 {
			t.Fatalf("SetFormationModel v2 = (%+v, %v), want Version=2", m2, err)
		}
		keys, err := b.AnthropicFormationKeys(ctx)
		if err != nil || keys[entID] != "projects/p/secrets/s/versions/1" {
			t.Fatalf("AnthropicFormationKeys = (%v, %v)", keys, err)
		}
		// OpenAI-compatible model (no setup row required) stores base URL, ciphertext, and hint.
		m3, err := b.SetFormationModel(ctx, authstore.FormationModel{
			EnterpriseID: entID, Provider: authstore.FormationProviderOpenAICompatible,
			OpenAIBaseURL: "http://agentgateway:3000/v1", Model: "gpt-4.1-mini",
			OpenAIKeyCiphertext: []byte("sealed-key-bytes"), OpenAIKeyHint: "9999",
		}, acc.UserID)
		if err != nil || m3.Version != 3 {
			t.Fatalf("SetFormationModel v3 (openai_compat) = (%+v, %v), want Version=3", m3, err)
		}
		gotM3, found3, err := b.FormationModel(ctx, entID)
		if err != nil || !found3 || gotM3.OpenAIBaseURL != "http://agentgateway:3000/v1" ||
			string(gotM3.OpenAIKeyCiphertext) != "sealed-key-bytes" || gotM3.OpenAIKeyHint != "9999" ||
			gotM3.AnthropicSecretVersion != "" {
			t.Fatalf("FormationModel v3 = (%+v, %v, %v)", gotM3, found3, err)
		}
		// Ambient Bedrock (empty RoleARN) does not require FormationModelSetup and clears OpenAI columns.
		m4, err := b.SetFormationModel(ctx, authstore.FormationModel{
			EnterpriseID: entID, Provider: authstore.FormationProviderBedrock,
			AWSRegion: "us-east-1", Model: "global.anthropic.claude-sonnet-4",
		}, acc.UserID)
		if err != nil || m4.Version != 4 || m4.RoleARN != "" || m4.ExternalID != "" {
			t.Fatalf("SetFormationModel v4 (ambient bedrock) = (%+v, %v), want Version=4 empty RoleARN/ExternalID", m4, err)
		}
		gotM4, found4, err := b.FormationModel(ctx, entID)
		if err != nil || !found4 || gotM4.OpenAIBaseURL != "" || len(gotM4.OpenAIKeyCiphertext) != 0 {
			t.Fatalf("FormationModel v4 = (%+v, %v, %v), want cleared OpenAI fields", gotM4, found4, err)
		}
		changes, err := b.FormationModelChanges(ctx, entID, 10)
		if err != nil || len(changes) != 5 {
			t.Fatalf("FormationModelChanges = (%d, %v), want 5", len(changes), err)
		}

		// Bundle grants: set -> in-effect -> alert -> revoke.
		bg, err := b.SetBundleGrant(ctx, authstore.BundleGrantInput{
			EnterpriseID: entID, Grant: authstore.GrantManagedAgents, Source: authstore.GrantSourceRipple,
			ContractRef: "CTR-100", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(24 * time.Hour),
			GrantedBy: "ops@example.com", Reason: "contract",
		})
		if err != nil {
			t.Fatalf("SetBundleGrant: %v", err)
		}
		inEff, err := b.BundleGrantsInEffect(ctx, entID, now)
		if err != nil || len(inEff) != 1 || inEff[0].GrantID != bg.GrantID {
			t.Fatalf("BundleGrantsInEffect = (%+v, %v)", inEff, err)
		}
		if err := b.MarkBundleGrantAlerted(ctx, entID, bg.GrantID, authstore.GrantAlert30Days); err != nil {
			t.Fatalf("MarkBundleGrantAlerted: %v", err)
		}
		if err := b.RevokeBundleGrant(ctx, entID, bg.GrantID, "ops@example.com", "ended"); err != nil {
			t.Fatalf("RevokeBundleGrant: %v", err)
		}
		if err := b.RevokeBundleGrant(ctx, entID, bg.GrantID, "ops@example.com", "again"); !errors.Is(err, authstore.ErrGrantAlreadyRevoked) {
			t.Fatalf("RevokeBundleGrant twice err = %v, want ErrGrantAlreadyRevoked", err)
		}
	})
}

// gatewayGraceStart checks that SetTier records when a tier change takes the
// agent gateway away, clears it when the gateway comes back, and leaves it
// otherwise, and that GatewayGraceStart falls back to the trial's end
// (gateway-in-trial, design D3).
func gatewayGraceStart(t *testing.T, b authstore.Backend) {
	ctx := context.Background()
	signup := func() (string, time.Time) {
		acc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
			Provider: "google", ProviderUID: "g-gw-" + uuid.NewString(),
			Email: "gw-" + uuid.NewString() + "@example.com", EmailVerified: true,
		})
		if err != nil {
			t.Fatalf("signup: %v", err)
		}
		trialEnds := time.Now().UTC().Add(10 * 24 * time.Hour).Truncate(time.Second)
		if _, err := b.SetTrialEndsAt(ctx, acc.ActiveEnterpriseID, trialEnds); err != nil {
			t.Fatalf("SetTrialEndsAt: %v", err)
		}
		return acc.ActiveEnterpriseID, trialEnds
	}
	token := int64(0)
	set := func(entID string, tier entitlements.Tier) time.Time {
		t.Helper()
		token++
		before := time.Now().Add(-time.Second)
		if _, err := b.SetTier(ctx, entID, authstore.TierChange{Tier: tier, Source: "stripe", OrderingToken: token}); err != nil {
			t.Fatalf("SetTier %s: %v", tier, err)
		}
		return before
	}
	start := func(entID string) time.Time {
		t.Helper()
		got, err := b.GatewayGraceStart(ctx, entID)
		if err != nil {
			t.Fatalf("GatewayGraceStart: %v", err)
		}
		return got
	}
	recent := func(got, after time.Time) bool { return got.After(after) && got.Before(time.Now().Add(time.Second)) }

	// A trial that never had a paid plan: the trial's end.
	entID, trialEnds := signup()
	if got := start(entID); !got.Equal(trialEnds) {
		t.Fatalf("grace start on a trial = %v, want its end %v", got, trialEnds)
	}

	// Trial to Pro holds it; Pro to Scale and Scale to Pro keep holding it.
	set(entID, entitlements.TierPro)
	set(entID, entitlements.TierScale)
	set(entID, entitlements.TierPro)
	if got := start(entID); !got.Equal(trialEnds) {
		t.Fatalf("grace start on Pro = %v, want the trial's end (nothing recorded)", got)
	}

	// Pro to Cancelled loses it now.
	before := set(entID, entitlements.TierCancelled)
	lost := start(entID)
	if !recent(lost, before) {
		t.Fatalf("grace start after Pro to Cancelled = %v, want about now", lost)
	}
	// Cancelled to Free keeps it: neither tier has the gateway.
	set(entID, entitlements.TierFree)
	if got := start(entID); !got.Equal(lost) {
		t.Fatalf("grace start after Cancelled to Free = %v, want it kept at %v", got, lost)
	}
	// Free to Pro clears it, so the trial's end shows again.
	set(entID, entitlements.TierPro)
	if got := start(entID); !got.Equal(trialEnds) {
		t.Fatalf("grace start after a return to Pro = %v, want the record cleared", got)
	}

	// A running trial moved to Free loses it now.
	other, _ := signup()
	before = set(other, entitlements.TierFree)
	if got := start(other); !recent(got, before) {
		t.Fatalf("grace start after a running trial moved to Free = %v, want about now", got)
	}

	// A trial that has already ended does not lose it again when moved to Free:
	// its grace stays counted from its end.
	ended, _ := signup()
	endedAt := time.Now().UTC().Add(-3 * 24 * time.Hour).Truncate(time.Second)
	if _, err := b.SetTrialEndsAt(ctx, ended, endedAt); err != nil {
		t.Fatalf("SetTrialEndsAt: %v", err)
	}
	set(ended, entitlements.TierFree)
	if got := start(ended); !got.Equal(endedAt) {
		t.Fatalf("grace start after an ended trial moved to Free = %v, want its end %v", got, endedAt)
	}

	if got := start("missing-" + uuid.NewString()); !got.IsZero() {
		t.Fatalf("grace start of a missing enterprise = %v, want zero", got)
	}
}

func oauthLifecycle(t *testing.T, b authstore.Backend) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)

	acc, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider:       "google",
		ProviderUID:    "oauth-g-" + uuid.NewString(),
		Email:          "oauth-" + uuid.NewString() + "@example.com",
		EmailVerified:  true,
		DisplayName:    "OAuth User",
		EnterpriseName: "OAuth Org",
	})
	if err != nil {
		t.Fatalf("UpsertAccount: %v", err)
	}

	clientID := "cli-" + uuid.NewString()
	client := &authstore.OAuthClient{
		ClientID:        clientID,
		ClientName:      "Claude",
		ClientURI:       "https://claude.ai",
		RedirectURIs:    []string{"https://claude.ai/api/mcp/auth_callback"},
		TokenAuthMethod: "none",
		IsCIMD:          false,
		LastUsedAt:      now,
	}
	if err := b.UpsertOAuthClient(ctx, client); err != nil {
		t.Fatalf("UpsertOAuthClient: %v", err)
	}
	gotClient, err := b.GetOAuthClient(ctx, clientID)
	if err != nil || gotClient.ClientName != "Claude" || len(gotClient.RedirectURIs) != 1 {
		t.Fatalf("GetOAuthClient = (%+v, %v)", gotClient, err)
	}

	// Unused DCR client pruning removes ungranted old client while keeping granted ones.
	staleID := "stale-" + uuid.NewString()
	if err := b.UpsertOAuthClient(ctx, &authstore.OAuthClient{
		ClientID:        staleID,
		ClientName:      "Stale",
		RedirectURIs:    []string{"https://stale.example/cb"},
		TokenAuthMethod: "none",
		LastUsedAt:      now.Add(-48 * time.Hour),
	}); err != nil {
		t.Fatalf("UpsertOAuthClient stale: %v", err)
	}
	pruned, err := b.PruneUnusedOAuthClients(ctx, now.Add(-24*time.Hour), 50)
	if err != nil {
		t.Fatalf("PruneUnusedOAuthClients: %v", err)
	}
	if pruned < 1 {
		t.Fatalf("PruneUnusedOAuthClients deleted %d, want >= 1", pruned)
	}

	// Authorization request approval and single-use code consumption.
	reqID := "req-" + uuid.NewString()
	req := &authstore.OAuthAuthRequest{
		RequestID:           reqID,
		ClientID:            clientID,
		RedirectURI:         client.RedirectURIs[0],
		CodeChallenge:       "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		CodeChallengeMethod: "S256",
		State:               "state-1",
		Resource:            "https://jennah.example/mcp",
		ExpiresAt:           now.Add(10 * time.Minute),
	}
	if err := b.CreateOAuthAuthRequest(ctx, req); err != nil {
		t.Fatalf("CreateOAuthAuthRequest: %v", err)
	}
	grantID := "grant-" + uuid.NewString()
	grant := &authstore.OAuthGrant{
		GrantID:            grantID,
		UserID:             acc.UserID,
		EnterpriseID:       acc.ActiveEnterpriseID,
		ClientID:           clientID,
		ClientName:         "Claude",
		Scopes:             []string{"agent.agents:read", "agent.memory:read", "agent.memory:write"},
		AgentSelectors:     []string{"support.bot-01"},
		MemoryScope:        "support.bot-01",
		Approvers:          []string{"lead@example.com"},
		Quorum:             "any",
		ApprovalTTLSeconds: 3600,
		Resource:           "https://jennah.example/mcp",
	}
	codeHash := "ch-" + uuid.NewString()
	if err := b.ApproveOAuthAuthRequest(ctx, reqID, grant, codeHash, now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("ApproveOAuthAuthRequest: %v", err)
	}
	consumedReq, consumedGrant, err := b.ConsumeOAuthCode(ctx, codeHash, clientID, client.RedirectURIs[0], now)
	if err != nil || consumedReq.RequestID != reqID || consumedGrant.GrantID != grantID {
		t.Fatalf("ConsumeOAuthCode = (%+v, %+v, %v)", consumedReq, consumedGrant, err)
	}

	familyID := "fam-" + uuid.NewString()
	acc1 := &authstore.OAuthToken{TokenHash: "a1-" + uuid.NewString(), GrantID: grantID, Kind: authstore.OAuthTokenKindAccess, FamilyID: familyID, ExpiresAt: now.Add(time.Hour)}
	ref1 := &authstore.OAuthToken{TokenHash: "r1-" + uuid.NewString(), GrantID: grantID, Kind: authstore.OAuthTokenKindRefresh, FamilyID: familyID, ExpiresAt: now.Add(24 * time.Hour)}
	if err := b.IssueOAuthTokens(ctx, acc1, ref1); err != nil {
		t.Fatalf("IssueOAuthTokens: %v", err)
	}
	resolved, err := b.ResolveOAuthAccessToken(ctx, acc1.TokenHash, now)
	if err != nil || resolved.Grant.GrantID != grantID || resolved.Grant.MemoryScope != "support.bot-01" {
		t.Fatalf("ResolveOAuthAccessToken = (%+v, %v)", resolved, err)
	}

	// Refresh rotation succeeds once; replaying ref1 revokes the entire grant family.
	acc2 := &authstore.OAuthToken{TokenHash: "a2-" + uuid.NewString(), Kind: authstore.OAuthTokenKindAccess, ExpiresAt: now.Add(time.Hour)}
	ref2 := &authstore.OAuthToken{TokenHash: "r2-" + uuid.NewString(), Kind: authstore.OAuthTokenKindRefresh, ExpiresAt: now.Add(24 * time.Hour)}
	rotGrant, err := b.RotateOAuthRefreshToken(ctx, ref1.TokenHash, clientID, acc2, ref2, now)
	if err != nil || rotGrant.GrantID != grantID {
		t.Fatalf("RotateOAuthRefreshToken = (%+v, %v)", rotGrant, err)
	}
	if _, err := b.ResolveOAuthAccessToken(ctx, acc2.TokenHash, now); err != nil {
		t.Fatalf("ResolveOAuthAccessToken acc2: %v", err)
	}
	acc3 := &authstore.OAuthToken{TokenHash: "a3-" + uuid.NewString(), Kind: authstore.OAuthTokenKindAccess, ExpiresAt: now.Add(time.Hour)}
	ref3 := &authstore.OAuthToken{TokenHash: "r3-" + uuid.NewString(), Kind: authstore.OAuthTokenKindRefresh, ExpiresAt: now.Add(24 * time.Hour)}
	if _, err := b.RotateOAuthRefreshToken(ctx, ref1.TokenHash, clientID, acc3, ref3, now); !errors.Is(err, authstore.ErrOAuthTokenReused) {
		t.Fatalf("replayed RotateOAuthRefreshToken err = %v, want ErrOAuthTokenReused", err)
	}
	if _, err := b.ResolveOAuthAccessToken(ctx, acc2.TokenHash, now); !errors.Is(err, authstore.ErrOAuthTokenInvalid) {
		t.Fatalf("acc2 after reuse err = %v, want ErrOAuthTokenInvalid", err)
	}

	// Code replay also revokes a newly minted grant.
	req2ID := "req2-" + uuid.NewString()
	if err := b.CreateOAuthAuthRequest(ctx, &authstore.OAuthAuthRequest{
		RequestID:           req2ID,
		ClientID:            clientID,
		RedirectURI:         client.RedirectURIs[0],
		CodeChallenge:       "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		CodeChallengeMethod: "S256",
		ExpiresAt:           now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOAuthAuthRequest 2: %v", err)
	}
	grant2ID := "grant2-" + uuid.NewString()
	code2Hash := "ch2-" + uuid.NewString()
	if err := b.ApproveOAuthAuthRequest(ctx, req2ID, &authstore.OAuthGrant{
		GrantID:      grant2ID,
		UserID:       acc.UserID,
		EnterpriseID: acc.ActiveEnterpriseID,
		ClientID:     clientID,
		Scopes:       []string{"agent.agents:read"},
	}, code2Hash, now.Add(5*time.Minute), now); err != nil {
		t.Fatalf("ApproveOAuthAuthRequest 2: %v", err)
	}
	if _, _, err := b.ConsumeOAuthCode(ctx, code2Hash, clientID, client.RedirectURIs[0], now); err != nil {
		t.Fatalf("ConsumeOAuthCode 2: %v", err)
	}
	if _, _, err := b.ConsumeOAuthCode(ctx, code2Hash, clientID, client.RedirectURIs[0], now); !errors.Is(err, authstore.ErrOAuthCodeInvalid) {
		t.Fatalf("replayed ConsumeOAuthCode 2 err = %v, want ErrOAuthCodeInvalid", err)
	}
	g2, err := b.GetOAuthGrant(ctx, grant2ID)
	if err != nil || g2.RevokedAt.IsZero() {
		t.Fatalf("expected grant2 revoked on code replay, got (%+v, %v)", g2, err)
	}

	// List and explicit revoke, plus idempotent unknown-token revocation.
	list, err := b.ListOAuthGrants(ctx, acc.UserID, acc.ActiveEnterpriseID, false)
	if err != nil || len(list) < 2 {
		t.Fatalf("ListOAuthGrants = (%d, %v), want >= 2", len(list), err)
	}
	if err := b.RevokeOAuthToken(ctx, "unknown-hash", now); err != nil {
		t.Fatalf("RevokeOAuthToken unknown: %v", err)
	}

	// Deny flow.
	denyID := "deny-" + uuid.NewString()
	if err := b.CreateOAuthAuthRequest(ctx, &authstore.OAuthAuthRequest{
		RequestID:           denyID,
		ClientID:            clientID,
		RedirectURI:         client.RedirectURIs[0],
		CodeChallenge:       "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		CodeChallengeMethod: "S256",
		State:               "s-deny",
		ExpiresAt:           now.Add(10 * time.Minute),
	}); err != nil {
		t.Fatalf("CreateOAuthAuthRequest deny: %v", err)
	}
	denied, err := b.DenyOAuthAuthRequest(ctx, denyID, now)
	if err != nil || denied.State != "s-deny" {
		t.Fatalf("DenyOAuthAuthRequest = (%+v, %v)", denied, err)
	}
	if _, err := b.DenyOAuthAuthRequest(ctx, denyID, now); !errors.Is(err, authstore.ErrOAuthRequestConsumed) {
		t.Fatalf("second DenyOAuthAuthRequest err = %v, want ErrOAuthRequestConsumed", err)
	}
}

func domainTeamJoin(t *testing.T, b authstore.Backend) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	dom := "acme-" + uuid.NewString()[:8] + ".example"

	// Paid enterprise A and B both verify the same domain (many-to-1).
	adminA, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: "dom-a-" + uuid.NewString(),
		Email: "admin@" + dom, EmailVerified: true, HostedDomain: dom,
		EnterpriseName: "Acme Prod",
	})
	if err != nil {
		t.Fatalf("UpsertAccount adminA: %v", err)
	}
	if _, err := b.SetTier(ctx, adminA.ActiveEnterpriseID, authstore.TierChange{
		Tier: entitlements.TierPro, Source: "test", OrderingToken: 1,
	}); err != nil {
		t.Fatalf("SetTier A: %v", err)
	}
	adminB, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: "dom-b-" + uuid.NewString(),
		Email: "admin-b@" + dom, EmailVerified: true, HostedDomain: dom,
		EnterpriseName: "Acme Staging",
	})
	if err != nil {
		t.Fatalf("UpsertAccount adminB: %v", err)
	}
	if _, err := b.SetTier(ctx, adminB.ActiveEnterpriseID, authstore.TierChange{
		Tier: entitlements.TierTeam, Source: "test", OrderingToken: 1,
	}); err != nil {
		t.Fatalf("SetTier B: %v", err)
	}

	dA, err := b.AddEnterpriseDomain(ctx, adminA.ActiveEnterpriseID, dom, adminA.UserID)
	if err != nil {
		t.Fatalf("AddEnterpriseDomain A: %v", err)
	}
	if _, err := b.AddEnterpriseDomain(ctx, adminA.ActiveEnterpriseID, dom, adminA.UserID); !errors.Is(err, authstore.ErrDomainAlreadyExists) {
		t.Fatalf("duplicate domain A err = %v, want ErrDomainAlreadyExists", err)
	}
	dB, err := b.AddEnterpriseDomain(ctx, adminB.ActiveEnterpriseID, dom, adminB.UserID)
	if err != nil {
		t.Fatalf("AddEnterpriseDomain B: %v", err)
	}
	if dA.VerificationToken == dB.VerificationToken {
		t.Fatal("two enterprises must receive distinct verification tokens")
	}
	if _, err := b.MarkEnterpriseDomainVerified(ctx, adminA.ActiveEnterpriseID, dA.DomainID); err != nil {
		t.Fatalf("MarkEnterpriseDomainVerified A: %v", err)
	}
	if _, err := b.MarkEnterpriseDomainVerified(ctx, adminB.ActiveEnterpriseID, dB.DomainID); err != nil {
		t.Fatalf("MarkEnterpriseDomainVerified B: %v", err)
	}

	// Workspace user sees both enterprises; non-Workspace user sees none.
	wsUID := "dom-ws-" + uuid.NewString()
	wsUser, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: wsUID,
		Email: "alice@" + dom, EmailVerified: true, HostedDomain: dom,
	})
	if err != nil {
		t.Fatalf("UpsertAccount wsUser: %v", err)
	}
	ghUser, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "github", ProviderUID: "dom-gh-" + uuid.NewString(),
		Email: "bob@" + dom, EmailVerified: true, HostedDomain: dom,
	})
	if err != nil {
		t.Fatalf("UpsertAccount ghUser: %v", err)
	}
	if got, err := b.ListJoinableEnterprises(ctx, ghUser.UserID, now); err != nil || len(got) != 0 {
		t.Fatalf("github ListJoinableEnterprises = (%+v, %v), want empty", got, err)
	}
	joinable, err := b.ListJoinableEnterprises(ctx, wsUser.UserID, now)
	if err != nil || len(joinable) != 2 {
		t.Fatalf("wsUser ListJoinableEnterprises = (%+v, %v), want 2", joinable, err)
	}

	// Join A as built-in member, then remove -> tombstoned member cannot rediscover or rejoin.
	role, err := b.JoinEnterpriseByDomain(ctx, wsUser.UserID, adminA.ActiveEnterpriseID, now)
	if err != nil || role != authstore.RoleMember {
		t.Fatalf("JoinEnterpriseByDomain A = (%q, %v), want member", role, err)
	}
	if _, err := b.JoinEnterpriseByDomain(ctx, wsUser.UserID, adminA.ActiveEnterpriseID, now); !errors.Is(err, authstore.ErrAlreadyMember) {
		t.Fatalf("re-join while active err = %v, want ErrAlreadyMember", err)
	}
	if err := b.RemoveMember(ctx, adminA.ActiveEnterpriseID, wsUser.UserID, now); err != nil {
		t.Fatalf("RemoveMember: %v", err)
	}
	if _, err := b.JoinEnterpriseByDomain(ctx, wsUser.UserID, adminA.ActiveEnterpriseID, now); !errors.Is(err, authstore.ErrPreviouslyRemovedMember) {
		t.Fatalf("join after removal err = %v, want ErrPreviouslyRemovedMember", err)
	}
	afterRemove, err := b.ListJoinableEnterprises(ctx, wsUser.UserID, now)
	if err != nil || len(afterRemove) != 1 || afterRemove[0].EnterpriseID != adminB.ActiveEnterpriseID {
		t.Fatalf("after removal ListJoinableEnterprises = (%+v, %v), want only B", afterRemove, err)
	}

	// Downgrading B to free excludes it from discovery and refuses join.
	if _, err := b.SetTier(ctx, adminB.ActiveEnterpriseID, authstore.TierChange{
		Tier: entitlements.TierFree, Source: "test", OrderingToken: 2,
	}); err != nil {
		t.Fatalf("downgrade B: %v", err)
	}
	if got, err := b.ListJoinableEnterprises(ctx, wsUser.UserID, now); err != nil || len(got) != 0 {
		t.Fatalf("after downgrade ListJoinableEnterprises = (%+v, %v), want empty", got, err)
	}
	if _, err := b.JoinEnterpriseByDomain(ctx, wsUser.UserID, adminB.ActiveEnterpriseID, now); !errors.Is(err, authstore.ErrDomainNotJoinable) {
		t.Fatalf("join downgraded B err = %v, want ErrDomainNotJoinable", err)
	}

	// Returning Google user whose hd claim disappears loses VerifiedDomain.
	if _, err := b.UpsertAccount(ctx, authstore.UpsertInput{
		Provider: "google", ProviderUID: wsUID,
		Email: "alice@" + dom, EmailVerified: true, HostedDomain: "",
	}); err != nil {
		t.Fatalf("UpsertAccount clear hd: %v", err)
	}
	if _, err := b.SetTier(ctx, adminB.ActiveEnterpriseID, authstore.TierChange{
		Tier: entitlements.TierTeam, Source: "test", OrderingToken: 3,
	}); err != nil {
		t.Fatalf("upgrade B: %v", err)
	}
	if got, err := b.ListJoinableEnterprises(ctx, wsUser.UserID, now); err != nil || len(got) != 0 {
		t.Fatalf("after hd cleared ListJoinableEnterprises = (%+v, %v), want empty", got, err)
	}

	// DeleteEnterprise removes EnterpriseDomains rows.
	del, err := b.DeleteEnterprise(ctx, adminA.ActiveEnterpriseID)
	if err != nil {
		t.Fatalf("DeleteEnterprise A: %v", err)
	}
	if del.Domains != 1 {
		t.Fatalf("DeleteEnterprise A Domains = %d, want 1", del.Domains)
	}
}
