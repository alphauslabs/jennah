package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// teamListPageSize is the page size the membership walks ask for. Enterprises
// are small, so one page usually ends the walk; the loop exists for the ones
// that are not.
const teamListPageSize = 100

// TeamCmd is the surface over who is IN the active enterprise: its members, the
// invitations outstanding, and the roles available to assign.
//
// Named for the console's own page rather than for the permission group (iam) or
// the resource (members), because a person moving between the two surfaces should
// not have to learn a second word for one thing.
//
// `jnh enterprise` is the neighbouring and genuinely different subject: the
// caller's OWN memberships across enterprises, and switching between them.
func TeamCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "team",
		Short: "Members, invitations, and the roles you can assign",
		Long: `Read and manage who belongs to your active enterprise.

List custom roles with ` + "`jnh team roles`" + `, define and edit them with
` + "`jnh team roles create|update|delete`" + `, and assign them with ` + "`jnh team set-role`" + `.`,
	}
	cmd.AddCommand(
		teamListCmd(),
		teamRolesCmd(),
		teamInvitesCmd(),
		teamInviteCmd(),
		teamRevokeInviteCmd(),
		teamAcceptCmd(),
		teamSetRoleCmd(),
		teamRemoveCmd(),
		teamTransferRootCmd(),
		teamDomainCmd(),
		teamJoinableCmd(),
		teamJoinCmd(),
	)
	return cmd
}

// teamListCmd lists the enterprise's members.
func teamListCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the enterprise's members",
		Long: `List everyone in your active enterprise, with the role each one holds.

A member holding a CUSTOM role is shown that role's name, which costs one extra
read of the role listing. Reading roles needs iam.roles:read; without it the
member's role id is shown instead and the listing says so, rather than showing
the member as having no role at all.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			members, token, err := walkMembers(ctx, cl, creds, teamListPageSize, limit)
			if err != nil {
				return err
			}
			names, resolveErr := resolveRoleNames(ctx, cl, creds, members)
			rows := make([]*memberRow, 0, len(members))
			for _, m := range members {
				rows = append(rows, &memberRow{Member: m, roleNames: names})
			}
			if err := printListing(memberView, rows, nil, listNotes{
				empty:     "No members.",
				truncated: limitNote(token, limit),
			}); err != nil {
				return err
			}
			if resolveErr != nil {
				// Not fatal, and not silent: a raw id in the ROLE column is a
				// different fact from a role named, and the caller cannot tell which
				// they are looking at unless told.
				note("\nsome members hold custom roles whose names could not be read (needs iam.roles:read); their role ids are shown instead.")
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "stop after this many members (default: every member)")
	return cmd
}

// teamRolesCmd lists the enterprise's custom roles, read-only.
func teamRolesCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "roles",
		Short: "List the enterprise's custom roles (read-only)",
		Long: `List the custom roles defined in your active enterprise, with the
permissions they grant and the agents and datasets they reach.

The three built-in roles (owner, admin, member) are not listed: they are not rows
in this enterprise, they are the platform's own.

Define them with ` + "`jnh team roles create|update|delete`" + `, read one in full with
` + "`jnh team roles get`" + `, and assign one with ` + "`jnh team set-role`" + `.

An EMPTY selector column means one of two things and the API cannot tell them
apart: the role reaches nothing there, or you lack agent.access:read /
datastore.access:read and the field was omitted from the response.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			roles, token, err := walkRoles(ctx, cl, creds, teamListPageSize, limit)
			if err != nil {
				return err
			}
			if err := printListing(roleView, roles, nil, listNotes{
				empty:     "No custom roles. Every member holds a built-in role (owner, admin, member).",
				truncated: limitNote(token, limit),
			}); err != nil {
				return err
			}
			note("\n`jnh team roles get <role-id>` reads one in full; `jnh team set-role` assigns one.")
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "stop after this many roles (default: every role)")
	// `roles` both RUNS and PARENTS, which is the only command in jnh that does.
	// The alternative was making it a pure parent with a `list` child, which would
	// break `jnh team roles` as shipped for a purely cosmetic gain. There is
	// deliberately no `list` alias: two spellings of one listing is one too many.
	cmd.AddCommand(roleGetCmd(), roleCreateCmd(), roleUpdateCmd(), roleDeleteCmd())
	return cmd
}

// teamInvitesCmd lists pending invitations.
//
// A read behind a MANAGEMENT-class permission (iam.members:invite), which is why
// it is refused locally under an API key while `list` and `roles` are not.
func teamInvitesCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "invites",
		Short: "List pending invitations",
		Long: `List the invitations outstanding for your active enterprise.

Only PENDING invitations are listed, and no token value is ever returned by the
platform or shown here: an invite token is delivered once, when the invitation is
created.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "list invitations"); err != nil {
				return err
			}
			invites, token, err := walkInvitations(ctx, cl, creds, teamListPageSize, limit)
			if err != nil {
				return err
			}
			return printListing(invitationView, invites, nil, listNotes{
				empty:     "No pending invitations.",
				truncated: limitNote(token, limit),
			})
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "stop after this many invitations (default: every one)")
	return cmd
}

// teamInviteCmd creates an invitation and prints its one-time token.
func teamInviteCmd() *cobra.Command {
	var role string
	cmd := &cobra.Command{
		Use:   "invite <email> --role <member|admin>",
		Short: "Invite someone to the enterprise and print the one-time token",
		Long: `Create an invitation for an email address.

The invite TOKEN is returned exactly once, here, and is not stored anywhere
retrievable: a run whose output is lost has wasted the invitation, and the answer
is to revoke it and invite again. It is a bearer capability (whoever holds it can
join the enterprise with the role named), so share it the way you would a secret.

The email is an addressing label, not an account lookup: inviting an address that
has never signed in is normal, and the invitation waits.

ROLE_ROOT cannot be invited. Exactly one root exists per enterprise, and it moves
by transfer rather than by grant.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// Before anything is created: the token is shown once, so an output that
			// would drop it has to be refused while the invitation still does not
			// exist. Refusing afterwards would have already burned it.
			if pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"%s cannot be used when inviting: the token is shown exactly once and would be dropped",
					projectionFlag()).withHint("use -o json to capture the whole response, token included")
			}
			parsed, err := parseAssignableRole(role, "--role")
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "invite a member"); err != nil {
				return err
			}
			in := &authpb.InviteMemberRequest{Email: strings.TrimSpace(args[0]), Role: parsed}
			var out authpb.InviteMemberResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.inviteMember(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			if pres.format.structured() {
				// The response carries the token, and a caller who asked for
				// machine-readable output is not served by warning prose mixed into
				// it. Same choice `jnh keys create` makes.
				return printProto(&out)
			}
			printOneTimeInvite(&out)
			return nil
		},
	}
	cmd.Flags().StringVar(&role, "role", "member", "role granted on accept: member or admin")
	return cmd
}

// teamRevokeInviteCmd kills one pending invitation.
//
// No confirmation gate, unlike `keys revoke` and `agents delete`: a revoked
// invitation is restored by inviting again, so it is not the irreversible act the
// CLI-wide rule exists for. The token it kills was already a secret the holder
// may have lost.
func teamRevokeInviteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke-invite <invitation-id>",
		Short: "Revoke a pending invitation",
		Long: `Revoke an invitation that has not been accepted yet, killing its token.

Revoking is not destructive in the way removing a member is: nobody loses access
they already have, and inviting the same address again is a new invitation with a
new token.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "revoke an invitation"); err != nil {
				return err
			}
			var out authpb.RevokeInvitationResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.revokeInvitation(ctx, tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Revoked invitation %s. Its token no longer works.\n", args[0])
			})
		},
	}
}

// teamAcceptCmd redeems an invite token.
func teamAcceptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "accept <token>",
		Short: "Join an enterprise you were invited to",
		Long: `Redeem an invite token, joining the enterprise that issued it.

You must be signed in as the person joining: the token authorizes the join, and
your session decides who joins. Accepting an invitation you have already accepted
is a no-op rather than an error.

Accepting does NOT switch your active enterprise. Membership and session scope are
different things; run ` + "`jnh enterprise switch`" + ` to work in the enterprise
you just joined.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			in := &authpb.AcceptInvitationRequest{Token: strings.TrimSpace(args[0])}
			var out authpb.AcceptInvitationResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.acceptInvitation(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if out.GetAlreadyMember() {
					fmt.Fprintf(stdout, "Already a member of %s as %s; nothing changed.\n",
						out.GetEnterpriseId(), roleLabel(out.GetRole()))
				} else {
					fmt.Fprintf(stdout, "Joined %s as %s.\n", out.GetEnterpriseId(), roleLabel(out.GetRole()))
				}
				fmt.Fprintf(stdout, "\nYour active enterprise is unchanged. Run `jnh enterprise switch %s` to work there.\n",
					out.GetEnterpriseId())
			})
		},
	}
}

// teamSetRoleCmd assigns an existing role to a member.
func teamSetRoleCmd() *cobra.Command {
	var role, customRole string
	cmd := &cobra.Command{
		Use:   "set-role <user-id> --role <member|admin> | --custom-role <role-id>",
		Short: "Assign a built-in or custom role to a member",
		Long: `Change one member's role.

Pass EITHER --role, naming a built-in role, OR --custom-role, naming a custom role
that already exists in this enterprise (see ` + "`jnh team roles`" + `). Define and edit
custom roles with ` + "`jnh team roles create|update|delete`" + `, and assign one here.

ROLE_ROOT cannot be assigned. Exactly one root exists per enterprise and it moves
by transfer, not by grant.

Assignment takes effect within seconds and needs no new token: permissions are
resolved from the live membership on every request.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in, err := buildChangeRoleRequest(role, customRole)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "change a member's role"); err != nil {
				return err
			}
			var out authpb.ChangeMemberRoleResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.changeMemberRole(ctx, tok, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				m := out.GetMember()
				fmt.Fprintf(stdout, "%s (%s) now holds %s.\n", dashIfEmpty(m.GetEmail()), m.GetUserId(), assignedRoleLabel(m.GetRole(), m.GetCustomRoleId(), nil))
			})
		},
	}
	cmd.Flags().StringVar(&role, "role", "", "built-in role to assign: member or admin")
	cmd.Flags().StringVar(&customRole, "custom-role", "", "id of a custom role to assign (see `jnh team roles`)")
	return cmd
}

// teamRemoveCmd removes a member, or leaves the enterprise.
//
// One RPC, two acts. The platform authorizes them differently (self-removal needs
// no permission, removing anyone else needs iam.members:manage) and they are
// different mistakes, so the confirmation says which one is about to happen.
func teamRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "remove <user-id>",
		Short: "Remove a member from the enterprise (or leave it, if that member is you)",
		Long: `Remove someone from your active enterprise.

Removing YOURSELF is allowed and is how you leave an enterprise; it needs no
permission, while removing anyone else needs iam.members:manage. The confirmation
says which one you are about to do.

Removal ends that member's access within seconds. It is undone only by inviting
them again, which they must accept.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			// Establishing whether this is a SELF-removal is a read, and it decides
			// what the prompt says, so it happens before the gate. A dry run sends
			// nothing, so there is nothing to confirm there.
			self := ""
			if id, err := whoAmIWithRefresh(ctx, cl, creds); err == nil {
				self = id.GetIdentity().GetUserId()
			}
			if !yes && !params.DryRun {
				if err := confirmRemoval(args[0], self); err != nil {
					return err
				}
			}
			var out authpb.RemoveMemberResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.removeMember(ctx, tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				if args[0] == self {
					fmt.Fprintf(stdout, "You have left the enterprise. Run `jnh enterprise list` to see where you still belong.\n")
					return
				}
				fmt.Fprintf(stdout, "Removed %s from the enterprise.\n", args[0])
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// confirmRemoval prints what is about to happen and asks, wording it for WHICH
// act it is.
//
// One RPC, two mistakes. Removing a colleague by a mistyped id and removing
// yourself by typing your own are not the same accident, and the platform does
// not authorize them the same way either, so the prompt names the difference
// instead of describing both as "removing a member".
func confirmRemoval(target, self string) error {
	if target != "" && target == self {
		fmt.Fprintf(stderr, "About to remove YOURSELF (%s) from this enterprise.\n", target)
		fmt.Fprintln(stderr, "This ends YOUR OWN access to it, including everything in it you can currently reach.")
		fmt.Fprintln(stderr, "It is undone only by someone still inside inviting you back.")
		return confirmRevoke("leave the enterprise")
	}
	fmt.Fprintf(stderr, "About to remove member %s from this enterprise.\n", target)
	fmt.Fprintln(stderr, "This ends their access within seconds, and is undone only by inviting them again.")
	return confirmRevoke(fmt.Sprintf("remove member %q", target))
}

// teamTransferRootCmd transfers enterprise root ownership atomically to another
// live member. There is deliberately no -y shorthand: an irreversible ownership
// swap should always be spelled out explicitly.
func teamTransferRootCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "transfer-root <user-id>",
		Short: "Transfer enterprise root ownership to another member",
		Long: `Atomically transfer root ownership of your active enterprise to another
live member.

You will immediately become an admin, and only the new owner can reverse the
transfer. Root transfer is a management-class operation and is unavailable with
an API key.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target := strings.TrimSpace(args[0])
			if target == "" {
				return errors.New("target user id cannot be blank")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "transfer root ownership"); err != nil {
				return err
			}
			if !yes && !params.DryRun {
				if err := confirmRootTransfer(ctx, cl, creds, target); err != nil {
					return err
				}
			}
			in := &authpb.TransferRootRequest{NewRootUserId: target}
			var out authpb.TransferRootResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.transferRoot(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				nr := out.GetNewRoot()
				pr := out.GetPreviousRoot()
				fmt.Fprintf(stdout, "New owner: %s (%s), role %s.\n",
					dashIfEmpty(nr.GetEmail()), nr.GetUserId(), assignedRoleLabel(nr.GetRole(), nr.GetCustomRoleId(), nil))
				fmt.Fprintf(stdout, "Previous owner: %s (%s), role %s.\n",
					dashIfEmpty(pr.GetEmail()), pr.GetUserId(), assignedRoleLabel(pr.GetRole(), pr.GetCustomRoleId(), nil))
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

func confirmRootTransfer(ctx context.Context, cl *apiClient, creds *Credentials, target string) error {
	members, _, err := walkMembers(ctx, cl, creds, teamListPageSize, 0)
	if err != nil {
		return fmt.Errorf("could not list members to confirm who %q is: %w (verify the user id out-of-band, then pass --yes to transfer without the check)", target, err)
	}
	var found *authpb.Member
	for _, m := range members {
		if m.GetUserId() == target {
			found = m
			break
		}
	}
	if found == nil {
		return fmt.Errorf("no member with user id %q in this enterprise (run: jnh team list)", target)
	}
	names, _ := resolveRoleNames(ctx, cl, creds, []*authpb.Member{found})
	fmt.Fprintln(stderr, "About to transfer enterprise root ownership to:")
	w := tabwriter.NewWriter(stderr, 0, 2, 2, ' ', 0)
	fmt.Fprintf(w, "  USER ID\t%s\n", found.GetUserId())
	fmt.Fprintf(w, "  EMAIL\t%s\n", dashIfEmpty(found.GetEmail()))
	fmt.Fprintf(w, "  ROLE\t%s\n", assignedRoleLabel(found.GetRole(), found.GetCustomRoleId(), names))
	w.Flush()
	fmt.Fprintln(stderr, "They will become the enterprise owner, and you will immediately become an admin.")
	fmt.Fprintln(stderr, "Only the new owner can reverse this transfer.")
	return confirmRevoke(fmt.Sprintf("transfer root ownership to %q", target))
}

// buildChangeRoleRequest resolves the two role flags into a request, refusing
// locally what cannot be sent. Exactly one of the two must be given: neither
// leaves nothing to assign, and both would make the CLI pick, when the API's own
// rule (custom takes precedence) is not something a caller should have to know.
func buildChangeRoleRequest(role, customRole string) (*authpb.ChangeMemberRoleRequest, error) {
	role, customRole = strings.TrimSpace(role), strings.TrimSpace(customRole)
	switch {
	case role != "" && customRole != "":
		return nil, refuse(ReasonConflictingFlags,
			"pass either --role or --custom-role, not both: they name the same slot, and one would silently win")
	case role == "" && customRole == "":
		return nil, errors.New("--role or --custom-role is required: name the role to assign")
	case customRole != "":
		return &authpb.ChangeMemberRoleRequest{CustomRoleId: customRole}, nil
	}
	parsed, err := parseAssignableRole(role, "--role")
	if err != nil {
		return nil, err
	}
	return &authpb.ChangeMemberRoleRequest{Role: parsed}, nil
}

// parseAssignableRole maps a role name to the published enum, accepting only the
// two the platform will grant.
//
// `owner` is refused with the reason rather than passed through: the API rejects
// ROLE_ROOT, and refusing locally means the caller reads about the rule (one root,
// moved by transfer) instead of about an enum value.
func parseAssignableRole(name, flag string) (authpb.Role, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "member":
		return authpb.Role_ROLE_MEMBER, nil
	case "admin":
		return authpb.Role_ROLE_ADMIN, nil
	case "owner", "root":
		return authpb.Role_ROLE_UNSPECIFIED, refuse(ReasonConflictingFlags,
			"%s cannot be owner: an enterprise has exactly one root, and it moves by transfer rather than by grant", flag)
	case "":
		return authpb.Role_ROLE_UNSPECIFIED, fmt.Errorf("%s is required: member or admin", flag)
	}
	return authpb.Role_ROLE_UNSPECIFIED, fmt.Errorf("%s %q is not a role: use member or admin", flag, name)
}

// memberRow pairs a member with the role-name lookup, so the view can render a
// custom role by name without the lookup becoming a package-level variable.
type memberRow struct {
	*authpb.Member
	roleNames map[string]string
}

// walkMembers pages the membership to exhaustion, or to limit. It returns the
// continuation token when a bound stopped it early, which is what marks the
// listing incomplete.
func walkMembers(ctx context.Context, cl *apiClient, creds *Credentials, pageSize, limit int) ([]*authpb.Member, string, error) {
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var all []*authpb.Member
	token := ""
	for {
		var page authpb.ListMembersResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listMembers(ctx, tok, pageParams(pageSize, token), &page)
		}); err != nil {
			return nil, "", err
		}
		all = append(all, page.GetMembers()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, "", nil
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], token, nil
		}
	}
}

// walkInvitations pages pending invitations, on the same terms as walkMembers.
func walkInvitations(ctx context.Context, cl *apiClient, creds *Credentials, pageSize, limit int) ([]*authpb.Invitation, string, error) {
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var all []*authpb.Invitation
	token := ""
	for {
		var page authpb.ListInvitationsResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listInvitations(ctx, tok, pageParams(pageSize, token), &page)
		}); err != nil {
			return nil, "", err
		}
		all = append(all, page.GetInvitations()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, "", nil
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], token, nil
		}
	}
}

// walkRoles pages the custom roles, on the same terms as walkMembers.
func walkRoles(ctx context.Context, cl *apiClient, creds *Credentials, pageSize, limit int) ([]*authpb.CustomRole, string, error) {
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var all []*authpb.CustomRole
	token := ""
	for {
		var page authpb.ListRolesResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listRoles(ctx, tok, pageParams(pageSize, token), &page)
		}); err != nil {
			return nil, "", err
		}
		all = append(all, page.GetRoles()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, "", nil
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], token, nil
		}
	}
}

// pageParams builds the pagination query for a listing.
func pageParams(pageSize int, token string) url.Values {
	q := url.Values{}
	q.Set("pageSize", strconv.Itoa(pageSize))
	if token != "" {
		q.Set("pageToken", token)
	}
	return q
}

// resolveRoleNames maps custom role ids to role names for the members that hold
// one, returning the map and the error that stopped it.
//
// The call is SKIPPED when no member holds a custom role, which is the common
// case. Its failure is not the listing's failure: reading roles needs
// iam.roles:read, a caller may hold iam.members:read without it, and that
// combination must still produce a member listing.
func resolveRoleNames(ctx context.Context, cl *apiClient, creds *Credentials, members []*authpb.Member) (map[string]string, error) {
	wanted := false
	for _, m := range members {
		if m.GetCustomRoleId() != "" {
			wanted = true
			break
		}
	}
	if !wanted {
		return nil, nil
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

// assignedRoleLabel names the role a member or membership holds, whichever kind
// it is. It takes the two fields rather than a message because Member and
// Membership both carry them and both render the same way.
//
// role is ROLE_UNSPECIFIED exactly when a custom role is held, so the custom id
// is checked first. A name is preferred; the id is the fallback, and it is marked
// as an id so a caller can tell a resolved name from an unresolved one without
// counting on knowing what role names look like.
func assignedRoleLabel(role authpb.Role, customRoleID string, names map[string]string) string {
	if customRoleID != "" {
		if name, ok := names[customRoleID]; ok && name != "" {
			return name
		}
		return "role:" + customRoleID
	}
	return roleLabel(role)
}

// printOneTimeInvite prints the invite token exactly once, in the terms the
// one-time API key secret is printed in: the same claim (shown once, not
// retrievable) because it is the same kind of value.
func printOneTimeInvite(out *authpb.InviteMemberResponse) {
	inv := out.GetInvitation()
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "Invitation id: %s\n", inv.GetInvitationId())
	fmt.Fprintf(stdout, "Invited:       %s as %s\n", inv.GetEmail(), roleLabel(inv.GetRole()))
	if exp := inv.GetExpiresAt(); exp != nil {
		fmt.Fprintf(stdout, "Expires:       %s\n", formatTimestamp(exp))
	}
	fmt.Fprintf(stdout, "Token:         %s\n", out.GetToken())
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "This token is shown exactly once and cannot be retrieved again. Send it to the invitee now.")
	fmt.Fprintln(stdout, "Anyone holding it can join with the role above. They redeem it with:")
	fmt.Fprintln(stdout, "  jnh team accept "+out.GetToken())
}

// Views over the team records.
var (
	memberView = view[*memberRow]{
		id: "userId",
		cols: []column[*memberRow]{
			{name: "userId", header: "USER", value: func(m *memberRow) string { return m.GetUserId() }},
			{name: "email", header: "EMAIL", value: func(m *memberRow) string { return dashIfEmpty(m.GetEmail()) }},
			{name: "role", header: "ROLE", value: func(m *memberRow) string { return assignedRoleLabel(m.GetRole(), m.GetCustomRoleId(), m.roleNames) }},
			{name: "joinedAt", header: "JOINED", value: func(m *memberRow) string { return formatTimestamp(m.GetJoinedAt()) }},
		},
	}

	invitationView = view[*authpb.Invitation]{
		id: "invitationId",
		cols: []column[*authpb.Invitation]{
			{name: "invitationId", header: "INVITATION", value: func(i *authpb.Invitation) string { return i.GetInvitationId() }},
			{name: "email", header: "EMAIL", value: func(i *authpb.Invitation) string { return i.GetEmail() }},
			{name: "role", header: "ROLE", value: func(i *authpb.Invitation) string { return roleLabel(i.GetRole()) }},
			{name: "status", header: "STATUS", value: func(i *authpb.Invitation) string { return invitationStatusLabel(i.GetStatus()) }},
			{name: "invitedByUserId", header: "INVITED BY", value: func(i *authpb.Invitation) string { return dashIfEmpty(i.GetInvitedByUserId()) }},
			{name: "expiresAt", header: "EXPIRES", value: func(i *authpb.Invitation) string { return formatTimestamp(i.GetExpiresAt()) }},
		},
	}

	roleView = view[*authpb.CustomRole]{
		id: "roleId",
		cols: []column[*authpb.CustomRole]{
			{name: "roleId", header: "ROLE", value: func(r *authpb.CustomRole) string { return r.GetRoleId() }},
			{name: "name", header: "NAME", value: func(r *authpb.CustomRole) string { return dashIfEmpty(r.GetName()) }},
			{name: "permissions", header: "PERMISSIONS", value: func(r *authpb.CustomRole) string {
				return rolePermissionsCell(r.GetPermissions())
			}},
			{name: "agentSelectors", header: "AGENTS", value: func(r *authpb.CustomRole) string {
				return selectorCell(r.GetAgentSelectors())
			}},
			{name: "datasetSelectors", header: "DATASETS", value: func(r *authpb.CustomRole) string {
				return selectorCell(r.GetDatasetSelectors())
			}},
			{name: "subjectSelectors", header: "SUBJECTS", value: func(r *authpb.CustomRole) string {
				return selectorCell(r.GetSubjectSelectors())
			}},
		},
	}
)

// rolePermissionsCell renders a role's permissions on the same rule scopeCell
// uses for a key's: spell out a narrow grant, count a broad one. The member
// bundle alone runs to nineteen ids, which destroys any table it is inlined
// into, and the whole list is carried by -o json either way.
func rolePermissionsCell(permissions []string) string {
	if len(permissions) > scopeCellMax {
		return fmt.Sprintf("%d permissions", len(permissions))
	}
	return selectorCell(permissions)
}

// invitationStatusLabel renders an invitation's status, passing an unrecognized
// value through as its enum name so a status this build predates is still shown.
func invitationStatusLabel(s authpb.InvitationStatus) string {
	name := strings.TrimPrefix(s.String(), "INVITATION_STATUS_")
	if name == "" || name == "UNSPECIFIED" {
		return "-"
	}
	return strings.ToLower(name)
}
