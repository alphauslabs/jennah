package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/spf13/cobra"
)

// EnterpriseCmd is the parent for enterprise-scope commands. The CLI's stored
// access token is scoped to exactly one active enterprise at a time (it carries
// the enterprise id as a claim); `list` shows every enterprise the caller
// belongs to, and `switch` re-mints the stored token scoped to another one
// (via the backend's RefreshToken enterprise switch). Both authenticate with
// the stored session and transparently refresh on a 401.
func EnterpriseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "enterprise",
		Aliases: []string{"ent"},
		Short:   "List, switch, and rename the active enterprise",
		Long: `List the enterprises you belong to, switch the active one for
this session, and rename the active enterprise.`,
	}
	cmd.AddCommand(enterpriseListCmd(), enterpriseSwitchCmd(), enterpriseRenameCmd())
	return cmd
}

func enterpriseListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the enterprises you belong to",
		RunE: func(cmd *cobra.Command, args []string) error {
			creds, err := resolveCredentials()
			if err != nil {
				return errors.New("not logged in (run: jnh login)")
			}
			cl := newClient(creds.Endpoint)
			resp, err := whoAmIWithRefresh(cmd.Context(), cl, creds)
			if err != nil {
				return err
			}
			active, memberships := activeAndMemberships(resp)
			names, resolveErr := resolveActiveRoleName(cmd.Context(), cl, creds, active, memberships)
			// The raw form is the WhoAmI response this listing is read out of:
			// there is no ListEnterprises route, so publishing a synthesized
			// message here would name a response the API does not have.
			if err := printListing(membershipView(active, names), memberships, resp,
				listNotes{empty: "No enterprise memberships found."}); err != nil {
				return err
			}
			if resolveErr != nil {
				note(unresolvedRoleNote)
			}
			return nil
		},
	}
}

func enterpriseSwitchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "switch <enterprise-id>",
		Short: "Switch the active enterprise for this session",
		Long: `Switch the active enterprise for this session.

Re-mints the stored access token scoped to the given enterprise, which you
must be a member of (see: jnh enterprise list). Subsequent commands act in
that enterprise.`,
		Args:        cobra.ExactArgs(1),
		Annotations: noStructuredOutput(),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := args[0]
			// Switching re-mints the stored session's token for another enterprise;
			// an API key is scoped to a single enterprise and cannot be re-minted.
			if APIKey() != "" {
				return errors.New("enterprise switch is unavailable with an API key (a key is scoped to one enterprise); run: jnh login")
			}
			creds, err := loadCredentials()
			if err != nil {
				return errors.New("not logged in (run: jnh login)")
			}
			if creds.RefreshToken == "" {
				return errors.New("session expired (run: jnh login)")
			}
			cl := newClient(creds.Endpoint)
			tok, err := cl.refreshTo(cmd.Context(), creds.RefreshToken, target)
			if err != nil {
				var ae *apiError
				if errors.As(err, &ae) && ae.status == http.StatusForbidden {
					return fmt.Errorf("you are not a member of enterprise %q (see: jnh enterprise list)", target)
				}
				return err
			}
			creds.AccessToken = tok.AccessToken
			if tok.RefreshToken != "" {
				creds.RefreshToken = tok.RefreshToken
			}
			creds.ExpiresAt = time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second).Unix()
			if err := saveCredentials(creds); err != nil {
				return fmt.Errorf("save switched credentials: %w", err)
			}
			fmt.Fprintf(stdout, "Active enterprise is now %s.\n", target)
			return nil
		},
	}
}

var enterpriseView = view[*authpb.Enterprise]{
	id: "enterpriseId",
	cols: []column[*authpb.Enterprise]{
		{name: "enterpriseId", header: "ENTERPRISE", value: func(e *authpb.Enterprise) string { return e.GetEnterpriseId() }},
		{name: "name", header: "NAME", value: func(e *authpb.Enterprise) string { return dashIfEmpty(e.GetName()) }},
	},
}

func enterpriseRenameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rename <name>",
		Short: "Rename the active enterprise",
		Long: `Update the display name of your active enterprise.

Surrounding whitespace is trimmed and blank names are refused locally. Renaming
is a management-class operation and is unavailable with an API key.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if name == "" {
				return errors.New("enterprise name cannot be blank")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "rename the enterprise"); err != nil {
				return err
			}
			in := &authpb.UpdateEnterpriseRequest{Name: name}
			var out authpb.UpdateEnterpriseResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.updateEnterprise(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			return printRecord(enterpriseView, out.GetEnterprise(), &out)
		},
	}
}

// membershipView presents one enterprise membership. The active marker is
// computed against the session's active enterprise rather than carried on the
// message, so the view is built per invocation. names resolves custom roles in
// the active enterprise only; a custom role elsewhere shows as its marked id.
func membershipView(active string, names map[string]string) view[*authpb.Membership] {
	return view[*authpb.Membership]{
		id: "enterpriseId",
		cols: []column[*authpb.Membership]{
			{name: "active", header: "ACTIVE", value: func(m *authpb.Membership) string {
				if m.GetEnterpriseId() == active {
					return "*"
				}
				return ""
			}},
			{name: "enterpriseId", header: "ENTERPRISE", value: func(m *authpb.Membership) string { return m.GetEnterpriseId() }},
			{name: "enterpriseName", header: "NAME", value: func(m *authpb.Membership) string { return dashIfEmpty(m.GetEnterpriseName()) }},
			{name: "role", header: "ROLE", value: func(m *authpb.Membership) string {
				if m.GetEnterpriseId() != active {
					return assignedRoleLabel(m.GetRole(), m.GetCustomRoleId(), nil)
				}
				return assignedRoleLabel(m.GetRole(), m.GetCustomRoleId(), names)
			}},
		},
	}
}

// activeAndMemberships reads the active enterprise id and the membership list
// straight off the WhoAmI response.
//
// This replaced a hand-written parser that had to accept both camelCase and
// snake_case spellings of every field, because it was reading a decoded JSON map
// and could not know which marshaler produced it. Decoding into the published
// message removes the question: there is one field, and the generated accessor
// finds it.
func activeAndMemberships(resp *authpb.WhoAmIResponse) (string, []*authpb.Membership) {
	id := resp.GetIdentity()
	return id.GetActiveEnterpriseId(), id.GetMemberships()
}

// resolveActiveRoleName maps the active membership's custom role id to its name,
// returning the map and the error that stopped it, on the terms of
// resolveRoleNames.
//
// Only the active enterprise is looked up: the role listing is scoped to the
// token's enterprise, so a custom role held anywhere else stays an id. The call
// is skipped when the active role is a built-in, and when the output never shows
// a resolved name: -o name prints only the id, -o json or -o ndjson without
// --fields prints the raw response, and a --fields projection without role has
// no ROLE column. Skipping the last case also keeps a failed read from printing
// a note about a role the caller never asked to see.
func resolveActiveRoleName(ctx context.Context, cl *apiClient, creds *Credentials, active string, memberships []*authpb.Membership) (map[string]string, error) {
	if pres.format == FormatName || (pres.format.structured() && len(pres.fields) == 0) {
		return nil, nil
	}
	// Matched the way columnsFor matches a field, ignoring case.
	if len(pres.fields) > 0 && !slices.ContainsFunc(pres.fields, func(f string) bool { return strings.EqualFold(f, "role") }) {
		return nil, nil
	}
	for _, m := range memberships {
		if m.GetEnterpriseId() != active || m.GetCustomRoleId() == "" {
			continue
		}
		roles, _, err := walkRoles(ctx, cl, creds, teamListPageSize, 0)
		if err != nil {
			return nil, err
		}
		names := make(map[string]string, len(roles))
		for _, r := range roles {
			names[r.GetRoleId()] = r.GetName()
		}
		return names, nil
	}
	return nil, nil
}

// unresolvedRoleNote is printed, in table output only, when the caller's custom
// role could not be named, so a marked id is not taken for the whole answer.
const unresolvedRoleNote = "\nyour custom role's name could not be read (needs iam.roles:read); its role id is shown instead."

// roleLabel maps a role enum to a friendly label, passing an unrecognized value
// through as its enum name so a newly added role is still shown.
func roleLabel(role authpb.Role) string {
	switch role {
	case authpb.Role_ROLE_ROOT:
		return "owner"
	case authpb.Role_ROLE_ADMIN:
		return "admin"
	case authpb.Role_ROLE_MEMBER:
		return "member"
	default:
		return role.String()
	}
}
