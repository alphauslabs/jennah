package wiresmoke

// The team category: AuthService over the wire, minus the login flow.
//
// AuthService is the largest routed service the platform serves, 19 methods, and
// the suite drove two of them: minting and revoking the narrow keys the memory
// cases use as instruments. Everything else (the roster, the roles, the
// invitations, the enterprise itself) had never been reached through the gateway.
//
// The category splits three ways by what a case needs:
//
// Every case here runs on the run's own credential alone. Five auth methods are
// deliberately NOT driven (TransferRoot, UpdateEnterprise, AcceptInvitation,
// ChangeMemberRole and RemoveMember), because each one either rewrites state the
// run does not own or needs a second real identity the suite must not fabricate.
// See wireExempt in jennah/subcmds/wirecoverage_test.go for the reason on each.
//
// The category creates a role, an invitation and an API key, each named under the
// run, and removes every one of them. Nothing it touches belongs to anyone else,
// and no case can change another person's membership.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// The fixture keys the team cases memoize under.
const (
	fixtureWhoAmI  = "team.whoami"
	fixtureCatalog = "team.catalog"
)

func init() {
	Register(
		Case{
			ID:       "team-identity-and-catalog",
			Category: CategoryTeam,
			Title:    "WhoAmI reports the caller, and every permission it claims is in the ListPermissions catalog",
			Covers: []string{
				authpb.AuthService_WhoAmI_FullMethodName,
				authpb.AuthService_ListPermissions_FullMethodName,
			},
			Run: caseIdentityAndCatalog,
		},
		Case{
			ID:       "team-members-list",
			Category: CategoryTeam,
			Title:    "ListMembers holds the caller, at the role WhoAmI reports",
			Covers:   []string{authpb.AuthService_ListMembers_FullMethodName},
			Run:      caseMembersList,
		},
		Case{
			ID:       "team-listings-withhold-secrets",
			Category: CategoryTeam,
			Title:    "the three team listings answer, and none of them returns a credential",
			Covers: []string{
				authpb.AuthService_ListRoles_FullMethodName,
				authpb.AuthService_ListApiKeys_FullMethodName,
				authpb.AuthService_ListInvitations_FullMethodName,
			},
			Run: caseListingsWithholdSecrets,
		},
		Case{
			ID:       "team-role-lifecycle",
			Category: CategoryTeam,
			Title:    "CreateRole, GetRole, UpdateRole as a read-modify-write, DeleteRole",
			Covers: []string{
				authpb.AuthService_CreateRole_FullMethodName,
				authpb.AuthService_GetRole_FullMethodName,
				authpb.AuthService_UpdateRole_FullMethodName,
				authpb.AuthService_DeleteRole_FullMethodName,
				authpb.AuthService_ListRoles_FullMethodName,
			},
			Run: caseRoleLifecycle,
		},
		Case{
			ID:       "team-invitation-lifecycle",
			Category: CategoryTeam,
			Title:    "InviteMember, the invitation listed without its token, RevokeInvitation",
			Covers: []string{
				authpb.AuthService_InviteMember_FullMethodName,
				authpb.AuthService_ListInvitations_FullMethodName,
				authpb.AuthService_RevokeInvitation_FullMethodName,
			},
			Run: caseInvitationLifecycle,
		},
		Case{
			ID:       "team-apikey-lifecycle",
			Category: CategoryTeam,
			Title:    "CreateApiKey, listed, RevokeApiKey, and the revoked key stops being honored",
			Covers: []string{
				authpb.AuthService_CreateApiKey_FullMethodName,
				authpb.AuthService_ListApiKeys_FullMethodName,
				authpb.AuthService_RevokeApiKey_FullMethodName,
			},
			Precondition: preCanMintKey,
			Run:          caseApiKeyLifecycle,
		},
	)
}

// -- fixtures ---------------------------------------------------------------

// teamWhoAmI is the run's own identity, read once.
func teamWhoAmI(ctx context.Context, e *Env) (*authpb.WhoAmIResponse, error) {
	v, err := e.Once(ctx, fixtureWhoAmI, func(ctx context.Context) (any, error) {
		var me authpb.WhoAmIResponse
		if _, err := e.Client.Do(ctx, http.MethodGet, WhoAmIPath, nil, &me); err != nil {
			return nil, Fail("WhoAmI", err)
		}
		return &me, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*authpb.WhoAmIResponse), nil
}

// teamCatalog is the permission catalog, read once. It is a fixture rather than a
// per-case read because the role case needs to know which permissions are
// MANAGEMENT-class, and the catalog is the only thing that actually knows: the
// class is a property the platform publishes, not something a prefix implies.
func teamCatalog(ctx context.Context, e *Env) ([]*authpb.Permission, error) {
	v, err := e.Once(ctx, fixtureCatalog, func(ctx context.Context) (any, error) {
		var catalog authpb.ListPermissionsResponse
		if _, err := e.Client.Do(ctx, http.MethodGet, PermissionsPath, nil, &catalog); err != nil {
			return nil, Fail("ListPermissions", err)
		}
		return catalog.GetPermissions(), nil
	})
	if err != nil {
		return nil, err
	}
	return v.([]*authpb.Permission), nil
}

// activeMembership is the caller's membership in the enterprise the credential
// resolves to, which is the only one any of these cases acts on.
func activeMembership(me *authpb.WhoAmIResponse) *authpb.Membership {
	active := me.GetIdentity().GetActiveEnterpriseId()
	for _, m := range me.GetIdentity().GetMemberships() {
		if m.GetEnterpriseId() == active {
			return m
		}
	}
	return nil
}

// -- cases ------------------------------------------------------------------

// caseIdentityAndCatalog reads the caller and the permission catalog together,
// because the interesting assertion is between them: WhoAmI reports the
// permissions this credential EFFECTIVELY holds, ListPermissions reports what
// exists to hold, and a permission in the first that is absent from the second is a
// grant naming something the platform cannot explain.
func caseIdentityAndCatalog(ctx context.Context, e *Env) error {
	me, err := teamWhoAmI(ctx, e)
	if err != nil {
		return err
	}
	ident := me.GetIdentity()
	if ident.GetUserId() == "" {
		return fmt.Errorf("FAIL: WhoAmI returned no user id, so the credential resolves to nobody")
	}
	active := ident.GetActiveEnterpriseId()
	if active == "" {
		return fmt.Errorf("FAIL: WhoAmI returned no active enterprise; the access token is enterprise-scoped, " +
			"so every later case would be acting on an enterprise nobody named")
	}
	membership := activeMembership(me)
	if membership == nil {
		return fmt.Errorf("FAIL: WhoAmI reports active enterprise %s but no membership in it (it listed %d)",
			active, len(ident.GetMemberships()))
	}
	OK(fmt.Sprintf("WhoAmI: user=%s enterprise=%s role=%s permissions=%d",
		ident.GetUserId(), active, membership.GetRole(), len(me.GetPermissions())))

	catalog, err := teamCatalog(ctx, e)
	if err != nil {
		return err
	}
	known := map[string]*authpb.Permission{}
	management := 0
	for _, p := range catalog {
		known[p.GetId()] = p
		if p.GetManagement() {
			management++
		}
		// The id is the canonical spelling of the other three fields, and a caller
		// writing a role sends the id. If they disagree, a grant means one thing in a
		// listing and another in a role.
		if want := p.GetGroup() + "." + p.GetResource() + ":" + p.GetAction(); want != p.GetId() {
			return fmt.Errorf("FAIL: permission %q decomposes to %q, so its parts and its id disagree", p.GetId(), want)
		}
	}
	if len(known) == 0 {
		return fmt.Errorf("FAIL: the permission catalog is empty, so no role could name anything")
	}
	if management == 0 {
		return fmt.Errorf("FAIL: no permission in the catalog is management-class; the class is what keeps an " +
			"API key from managing keys, members, roles and enterprise settings, and a catalog that reports " +
			"none has lost the distinction")
	}
	for _, held := range me.GetPermissions() {
		if _, ok := known[held]; !ok {
			return fmt.Errorf("FAIL: WhoAmI says this credential holds %q, which is not in the catalog "+
				"ListPermissions returns", held)
		}
	}
	OK(fmt.Sprintf("the catalog holds %d permissions (%d management-class), and every permission the caller "+
		"holds is one of them", len(known), management))
	return nil
}

func caseMembersList(ctx context.Context, e *Env) error {
	me, err := teamWhoAmI(ctx, e)
	if err != nil {
		return err
	}
	members, err := listMembers(ctx, e.Client)
	if err != nil {
		return err
	}
	var self *authpb.Member
	roots := 0
	for _, m := range members {
		if m.GetUserId() == me.GetIdentity().GetUserId() {
			self = m
		}
		if m.GetRole() == authpb.Role_ROLE_ROOT {
			roots++
		}
	}
	if self == nil {
		return fmt.Errorf("FAIL: the caller is not in the roster of their own enterprise (it listed %d members)",
			len(members))
	}
	// The two surfaces read the same membership row, and a caller who is told one
	// role by WhoAmI and another by the roster cannot act on either.
	if want := activeMembership(me).GetRole(); self.GetRole() != want {
		return fmt.Errorf("FAIL: the roster reports the caller as %s while WhoAmI reports %s", self.GetRole(), want)
	}
	// Exactly one owner, which is a property of the enterprise rather than of this
	// run, and the one roster fact that is safe to assert on a live shared team.
	if roots != 1 {
		return fmt.Errorf("FAIL: the roster holds %d members with ROLE_ROOT; an enterprise has exactly one owner", roots)
	}
	OK(fmt.Sprintf("the roster holds the caller as %s, and exactly one owner among its %d members",
		self.GetRole(), len(members)))
	return nil
}

// caseListingsWithholdSecrets drives the three team listings and asserts what they
// must NOT contain.
//
// An empty listing is a correct answer for all three, so there is nothing to assert
// about their contents on a live enterprise. What IS assertable, and is the thing
// worth a case, is that neither the key listing nor the invitation listing hands
// back the credential it is a listing of: an API key's secret exists only in the
// mint response, and an invitation's token only in the invite response.
func caseListingsWithholdSecrets(ctx context.Context, e *Env) error {
	var roles authpb.ListRolesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, RolesPath, nil, &roles); err != nil {
		return Fail("ListRoles", err)
	}
	keys, err := listApiKeys(ctx, e.Client)
	if err != nil {
		return err
	}
	for _, k := range keys {
		// Last4 is the non-secret display fragment. Anything longer coming back where
		// a secret could be is the failure this looks for.
		if len(k.GetLast4()) > 8 {
			return fmt.Errorf("FAIL: key %s reports a %d-character display fragment; the listing carries "+
				"non-secret metadata only", k.GetKeyId(), len(k.GetLast4()))
		}
		if strings.Contains(k.GetLabel(), APIKeyPrefix) {
			return fmt.Errorf("FAIL: key %s carries what looks like a raw secret in its label", k.GetKeyId())
		}
	}
	invites, err := listInvitations(ctx, e.Client)
	if err != nil {
		return err
	}
	for _, inv := range invites {
		if strings.Contains(inv.GetEmail(), "jennah_inv_") {
			return fmt.Errorf("FAIL: invitation %s carries what looks like a raw invite token", inv.GetInvitationId())
		}
	}
	OK(fmt.Sprintf("the three listings answer (%d roles, %d keys, %d pending invitations) and none returns a "+
		"credential", len(roles.GetRoles()), len(keys), len(invites)))
	return nil
}

// -- listing helpers --------------------------------------------------------

func listMembers(ctx context.Context, c *Client) ([]*authpb.Member, error) {
	var out []*authpb.Member
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if token != "" {
			q.Set("page_token", token)
		}
		var page authpb.ListMembersResponse
		if _, err := c.Do(ctx, http.MethodGet, MembersPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListMembers", err)
		}
		out = append(out, page.GetMembers()...)
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 100 {
			return nil, fmt.Errorf("FAIL: ListMembers pagination did not terminate after %d pages", i)
		}
	}
}

func listApiKeys(ctx context.Context, c *Client) ([]*authpb.ApiKey, error) {
	var out []*authpb.ApiKey
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if token != "" {
			q.Set("page_token", token)
		}
		var page authpb.ListApiKeysResponse
		if _, err := c.Do(ctx, http.MethodGet, ApiKeysPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListApiKeys", err)
		}
		out = append(out, page.GetKeys()...)
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 100 {
			return nil, fmt.Errorf("FAIL: ListApiKeys pagination did not terminate after %d pages", i)
		}
	}
}

func listInvitations(ctx context.Context, c *Client) ([]*authpb.Invitation, error) {
	var out []*authpb.Invitation
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if token != "" {
			q.Set("page_token", token)
		}
		var page authpb.ListInvitationsResponse
		if _, err := c.Do(ctx, http.MethodGet, InvitationsPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListInvitations", err)
		}
		out = append(out, page.GetInvitations()...)
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 100 {
			return nil, fmt.Errorf("FAIL: ListInvitations pagination did not terminate after %d pages", i)
		}
	}
}
