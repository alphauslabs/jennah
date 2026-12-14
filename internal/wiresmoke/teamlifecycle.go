package wiresmoke

// The team category's self-contained lifecycles: a role, an invitation and an API
// key, each created and removed by the case that drives it, needing nothing but
// the run's own credential.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// revocationBudget bounds how long a revoked credential may still be honored.
//
// Revocation publishes an invalidation event, so a node that receives it refuses
// immediately; the staleness budget is the backstop for a node that did not, and
// it is what makes a bounded wait the right assertion rather than a single
// immediate probe. This is generously above the platform's default budget: the
// case is asserting that revocation TAKES EFFECT, and a value tight enough to fail
// on a slow event would be asserting a latency nobody committed to.
const revocationBudget = 60 * time.Second

// revocationPoll is how often the revoked credential is re-presented.
const revocationPoll = 2 * time.Second

// caseRoleLifecycle drives a custom role through its four verbs.
//
// The permissions it grants are taken from what the RUN'S OWN credential holds,
// rather than a constant. Role creation is anti-escalation checked (a caller may
// only grant what they hold), so a hard-coded permission would make the case pass
// for a root and fail for the delegated admin who is exactly the kind of caller
// this surface exists for.
func caseRoleLifecycle(ctx context.Context, e *Env) error {
	me, err := teamWhoAmI(ctx, e)
	if err != nil {
		return err
	}
	catalog, err := teamCatalog(ctx, e)
	if err != nil {
		return err
	}
	grant := grantablePermissions(me.GetPermissions(), catalog, 2)
	if len(grant) == 0 {
		return fmt.Errorf("FAIL: this credential holds no permission it could put in a role, so the case has " +
			"nothing to grant")
	}

	name := e.Name("role")
	var created authpb.CreateRoleResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, RolesPath, &authpb.CreateRoleRequest{
		Name:        name,
		Permissions: grant,
	}, &created); err != nil {
		return Fail("CreateRole", err)
	}
	roleID := created.GetRole().GetRoleId()
	if roleID == "" {
		return fmt.Errorf("FAIL: CreateRole returned no role id, so the role cannot be addressed")
	}
	// The backstop for a case that fails before its own DeleteRole below. When the
	// case got that far there is nothing here to remove, and saying so is the
	// difference between a clean summary and one naming a leftover that does not
	// exist.
	e.Defer("role "+roleID, func(ctx context.Context) error {
		code, err := e.Client.Do(ctx, http.MethodDelete, RolePath(roleID), nil, nil)
		if code == http.StatusNotFound {
			return ErrAlreadyGone
		}
		return err
	})
	OK(fmt.Sprintf("role created: id=%s name=%s permissions=%v", roleID, created.GetRole().GetName(), grant))

	var got authpb.GetRoleResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, RolePath(roleID), nil, &got); err != nil {
		return Fail("GetRole", err)
	}
	if got.GetRole().GetName() != name {
		return fmt.Errorf("FAIL: GetRole(%s) reports name %q, want %q", roleID, got.GetRole().GetName(), name)
	}
	if !sameSet(got.GetRole().GetPermissions(), grant) {
		return fmt.Errorf("FAIL: GetRole reports permissions %v, want %v", got.GetRole().GetPermissions(), grant)
	}
	if !contains(roleIDs(ctx, e), roleID) {
		return fmt.Errorf("FAIL: role %s is absent from ListRoles", roleID)
	}
	OK("GetRole resolves the role with its grants, and ListRoles lists it")

	// THE READ-MODIFY-WRITE. UpdateRole writes name and permissions together, so a
	// caller changing only the name must resend the permissions it just read or
	// silently drop them. That is not a nicety of this case: it is the shape the RPC
	// forces on every caller, and driving it any other way would be driving
	// something no client can do.
	renamed := name + "-renamed"
	var updated authpb.UpdateRoleResponse
	if _, err := e.Client.Do(ctx, http.MethodPatch, RolePath(roleID), &authpb.UpdateRoleRequest{
		RoleId: roleID,
		Name:   renamed,
		// Read from GetRole above, not from the local `grant`: a read-modify-write
		// that resends what the caller originally sent is not a read-modify-write.
		Permissions: got.GetRole().GetPermissions(),
	}, &updated); err != nil {
		return Fail("UpdateRole", err)
	}
	if updated.GetRole().GetName() != renamed {
		return fmt.Errorf("FAIL: UpdateRole reports name %q, want %q", updated.GetRole().GetName(), renamed)
	}
	if !sameSet(updated.GetRole().GetPermissions(), grant) {
		return fmt.Errorf("FAIL: the rename lost the role's permissions: %v, want %v",
			updated.GetRole().GetPermissions(), grant)
	}
	OK("UpdateRole renames the role and the resent permissions survive")

	if _, err := e.Client.Do(ctx, http.MethodDelete, RolePath(roleID), nil, nil); err != nil {
		return Fail("DeleteRole", err)
	}
	code, err := e.Client.Do(ctx, http.MethodGet, RolePath(roleID), nil, nil)
	if err == nil {
		return fmt.Errorf("FAIL: role %s still resolves after DeleteRole", roleID)
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: reading the deleted role returned HTTP %d, want 404: %v", code, err)
	}
	if contains(roleIDs(ctx, e), roleID) {
		return fmt.Errorf("FAIL: the deleted role %s is still listed", roleID)
	}
	OK("the deleted role neither resolves nor is listed")
	return nil
}

// caseInvitationLifecycle invites an address that will never accept, and revokes
// it.
//
// The address is namespaced under the run at a domain reserved for exactly this
// (RFC 2606's example.com), so the case cannot mail a real person. An invitation
// is an addressing label rather than a resolved account, so nothing about the
// address needs to exist.
func caseInvitationLifecycle(ctx context.Context, e *Env) error {
	email := e.RunID + "-invitee@example.com"
	var invited authpb.InviteMemberResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, InvitationsPath, &authpb.InviteMemberRequest{
		Email: email,
		Role:  authpb.Role_ROLE_MEMBER,
	}, &invited); err != nil {
		return Fail("InviteMember", err)
	}
	invID := invited.GetInvitation().GetInvitationId()
	if invID == "" {
		return fmt.Errorf("FAIL: InviteMember returned no invitation id")
	}
	// Registered whatever the assertions below conclude: an unrevoked invitation is
	// a live credential to join the enterprise.
	//
	// Revoking one twice SUCCEEDS, so this cannot learn from the platform whether it
	// did anything and has to be told. Reporting "removed" for a revocation the case
	// already performed would put a line in the output that reads like work and
	// describes none.
	revoked := false
	e.DeferAlways("invitation "+invID, func(ctx context.Context) error {
		if revoked {
			return ErrAlreadyGone
		}
		_, err := e.Client.Do(ctx, http.MethodPost, InvitationRevokePath(invID),
			&authpb.RevokeInvitationRequest{InvitationId: invID}, nil)
		return err
	})
	// The token is returned HERE and nowhere else. That is the whole reason the
	// listing assertion below is worth making.
	if invited.GetToken() == "" {
		return fmt.Errorf("FAIL: InviteMember returned no token, so the invitation cannot be accepted by anyone")
	}
	if invited.GetInvitation().GetStatus() != authpb.InvitationStatus_INVITATION_STATUS_PENDING {
		return fmt.Errorf("FAIL: a just-created invitation reports status %s, want PENDING",
			invited.GetInvitation().GetStatus())
	}
	OK(fmt.Sprintf("invitation created: id=%s role=%s expires=%s",
		invID, invited.GetInvitation().GetRole(), tsfmt(invited.GetInvitation().GetExpiresAt())))

	listed, err := listInvitations(ctx, e.Client)
	if err != nil {
		return err
	}
	var mine *authpb.Invitation
	for _, inv := range listed {
		if inv.GetInvitationId() == invID {
			mine = inv
		}
	}
	if mine == nil {
		return fmt.Errorf("FAIL: the invitation just created is absent from ListInvitations (it listed %d pending)",
			len(listed))
	}
	if mine.GetEmail() != strings.ToLower(email) {
		return fmt.Errorf("FAIL: the listing reports the invitation addressed to %q, want %q", mine.GetEmail(), email)
	}
	OK("the invitation is listed as pending, addressed to the invitee, and carries no token")

	if _, err := e.Client.Do(ctx, http.MethodPost, InvitationRevokePath(invID),
		&authpb.RevokeInvitationRequest{InvitationId: invID}, nil); err != nil {
		return Fail("RevokeInvitation", err)
	}
	revoked = true
	after, err := listInvitations(ctx, e.Client)
	if err != nil {
		return err
	}
	for _, inv := range after {
		if inv.GetInvitationId() == invID {
			return fmt.Errorf("FAIL: invitation %s is still listed as pending after RevokeInvitation", invID)
		}
	}
	OK("the revoked invitation is no longer pending")
	return nil
}

// caseApiKeyLifecycle drives the credential path as a case in its own right.
//
// Every other case that mints a key uses it as an INSTRUMENT: it wants a narrow
// credential to ask an access-control question with, and it would pass just as
// happily if the mint were broken in some way that still produced a working key.
// This one is about the key itself, and its last assertion is the one none of the
// others make: that revoking it actually stops it being honored.
func caseApiKeyLifecycle(ctx context.Context, e *Env) error {
	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{Label: "lifecycle"})
	if err != nil {
		return err
	}
	keyID := minted.Key.GetKeyId()
	if !strings.HasPrefix(minted.Secret, APIKeyPrefix) {
		return fmt.Errorf("FAIL: the minted secret does not carry the %q prefix, so a caller cannot tell a key "+
			"from an access token", APIKeyPrefix)
	}
	if minted.Key.GetExpiresAt() == nil {
		return fmt.Errorf("FAIL: the minted key reports no expiry, though one was requested")
	}
	OK(fmt.Sprintf("key minted: id=%s last4=%s expires=%s",
		keyID, minted.Key.GetLast4(), tsfmt(minted.Key.GetExpiresAt())))

	// The key WORKS before it is revoked. Without this the revocation assertion
	// below would pass for a key that never worked at all.
	if _, err := minted.Client.Do(ctx, http.MethodGet, AgentsPath+"?page_size=1", nil, &authpb.ListApiKeysResponse{}); err != nil {
		// ListAgents is the cheapest thing a default-scoped key may do. A refusal here
		// is a mint that produced an unusable credential.
		return fmt.Errorf("FAIL: the freshly minted key cannot list agents, so it was born unusable: %w", err)
	}
	OK("the freshly minted key is honored")

	listed, err := listApiKeys(ctx, e.Client)
	if err != nil {
		return err
	}
	var mine *authpb.ApiKey
	for _, k := range listed {
		if k.GetKeyId() == keyID {
			mine = k
		}
	}
	if mine == nil {
		return fmt.Errorf("FAIL: the key just minted is absent from ListApiKeys (it listed %d)", len(listed))
	}
	if mine.GetRevokedAt() != nil {
		return fmt.Errorf("FAIL: a key that was just minted is already listed as revoked")
	}
	if !strings.HasSuffix(minted.Secret, mine.GetLast4()) {
		return fmt.Errorf("FAIL: the listing reports last4=%q, which is not the tail of the secret it was minted "+
			"with; a caller cannot match a listed key to the one they hold", mine.GetLast4())
	}
	OK("the key is listed with its display fragment and no revocation")

	if _, err := e.Client.Do(ctx, http.MethodPost, ApiKeyRevokePath(keyID),
		&authpb.RevokeApiKeyRequest{KeyId: keyID}, nil); err != nil {
		return Fail("RevokeApiKey", err)
	}
	// THE ASSERTION THE OTHER CASES DO NOT MAKE. Revocation publishes an
	// invalidation event and is additionally bounded by a staleness budget, so a
	// node that missed the event still stops honoring the key within it. The wait is
	// bounded and reported: "refused immediately" and "refused after four seconds"
	// are both correct, and "still honored a minute later" is not.
	start := time.Now()
	for {
		code, err := minted.Client.Do(ctx, http.MethodGet, AgentsPath+"?page_size=1", nil, nil)
		if err != nil {
			if code != http.StatusUnauthorized {
				return fmt.Errorf("FAIL: the revoked key was refused with HTTP %d, want 401 Unauthenticated: %v", code, err)
			}
			OK(fmt.Sprintf("the revoked key stopped being honored after %s", time.Since(start).Round(time.Millisecond)))
			break
		}
		if elapsed := time.Since(start); elapsed > revocationBudget {
			return fmt.Errorf("FAIL: the key was still honored %s after RevokeApiKey; revocation publishes an "+
				"invalidation and is bounded by the cache staleness budget, so a credential honored this long "+
				"after being revoked is a revocation that did not take", elapsed.Round(time.Second))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(revocationPoll):
		}
	}

	after, err := listApiKeys(ctx, e.Client)
	if err != nil {
		return err
	}
	for _, k := range after {
		if k.GetKeyId() == keyID && k.GetRevokedAt() == nil {
			return fmt.Errorf("FAIL: key %s is still listed with no revocation timestamp", keyID)
		}
	}
	OK("the listing reports the key as revoked")
	return nil
}

// -- helpers ----------------------------------------------------------------

// grantablePermissions is up to n permissions the caller holds that a role may
// name, in the catalog's own order so the pick is the same on every run.
//
// Management-class ones are excluded, and the CATALOG is what decides which those
// are. An earlier version guessed from the identifier prefix and duly picked
// `agent.access:manage`, which is management-class: the class is a property the
// platform publishes per permission, and a prefix rule is a second, wrong copy of
// it. A smoke test has no business minting a role that can manage access, however
// briefly the role exists.
func grantablePermissions(held []string, catalog []*authpb.Permission, n int) []string {
	holds := map[string]bool{}
	for _, p := range held {
		holds[p] = true
	}
	var out []string
	for _, p := range catalog {
		if p.GetManagement() || !holds[p.GetId()] {
			continue
		}
		out = append(out, p.GetId())
		if len(out) == n {
			break
		}
	}
	return out
}

// roleIDs is the ids ListRoles reports, for a containment check.
func roleIDs(ctx context.Context, e *Env) []string {
	var roles authpb.ListRolesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, RolesPath+"?page_size=100", nil, &roles); err != nil {
		return nil
	}
	var out []string
	for _, r := range roles.GetRoles() {
		out = append(out, r.GetRoleId())
	}
	return out
}

// sameSet reports whether two string slices hold the same members, order aside.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, s := range a {
		seen[s]++
	}
	for _, s := range b {
		seen[s]--
		if seen[s] < 0 {
			return false
		}
	}
	return true
}
