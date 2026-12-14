package subcmds

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// roleGetCmd reads one custom role in full.
//
// The listing collapses a broad permission set to a count so a table row stays a
// row. This does not: it is the command you run when the count was the thing you
// wanted spelled out.
func roleGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <role-id>",
		Short: "Show one custom role with its permissions and reach",
		Long: `Show a custom role: its name, every permission it grants, and the agents,
datasets and subject scopes its holders may reach.

An EMPTY selector list means one of two things and the API cannot tell them
apart: the role reaches nothing there, or you lack that namespace's access:read
permission (agent.access:read, datastore.access:read, agent.subjects:read) and the
field was omitted from the response. The three are held independently, so one
namespace can be readable while another is not.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out authpb.GetRoleResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.getRole(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printRecord(roleDetailView, out.GetRole(), &out)
		},
	}
}

func roleCreateCmd() *cobra.Command {
	var (
		name        string
		permissions []string
		agents      []string
		datasets    []string
		subjects    []string
		yes         bool
	)
	cmd := &cobra.Command{
		Use:   "create --name <name>",
		Short: "Define a custom role",
		Long: `Define a custom role in your active enterprise.

The grant flags are the same ones ` + "`jnh keys create`" + ` takes, for the same
authorization model, and they default in the same directions:

  --permissions  omitted, the role grants NOTHING
  --agents       omitted, holders reach NO agent
  --datasets     omitted, holders reach NO dataset
  --subjects     omitted, holders reach NO subject scope

A selector is an exact id (support.tier1.bot-01), a prefix glob (support.*), or
* for every one of them. You can never grant more than you hold yourself: the
permission set must be a subset of your own, and the selectors must be contained
by your own reach IN THE SAME NAMESPACE. Each namespace also needs its own
management permission on top of iam.roles:manage: agent.access:manage for agent
reach, datastore.access:manage for dataset reach, agent.subjects:manage for
subject reach. Authority in one namespace funds no grant in another, and role
administration alone deliberately does not carry the power to widen who reaches
what.

Unlike an API key's scope, a role MAY grant a management-class permission. That
is how an enterprise delegates administration without handing out admin.

The reach is printed and confirmed before the role exists. Assign it with
` + "`jnh team set-role <user-id> --custom-role <role-id>`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(name) == "" {
				return fmt.Errorf("--name is required: a role is identified by its id but recognized by its name")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "define a role"); err != nil {
				return err
			}
			in := &authpb.CreateRoleRequest{
				Name:             strings.TrimSpace(name),
				Permissions:      nonEmpty(permissions),
				AgentSelectors:   nonEmpty(agents),
				DatasetSelectors: nonEmpty(datasets),
				SubjectSelectors: nonEmpty(subjects),
			}
			if err := checkRolePermissions(ctx, cl, creds, in.GetPermissions()); err != nil {
				return err
			}
			// A dry run sends nothing, so there is nothing to confirm there.
			if !yes && !params.DryRun {
				if err := confirmRoleCreate(in); err != nil {
					return err
				}
			}
			var out authpb.CreateRoleResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createRole(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			if err := printRecord(roleDetailView, out.GetRole(), &out); err != nil {
				return err
			}
			note(fmt.Sprintf("\nassign it with `jnh team set-role <user-id> --custom-role %s`.", out.GetRole().GetRoleId()))
			return nil
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	f.StringVar(&name, "name", "", "human-readable name, unique in the enterprise (required)")
	f.StringSliceVar(&permissions, "permissions", nil, "permissions to grant (repeatable, comma-separated); run: jnh keys permissions")
	f.StringSliceVar(&agents, "agents", nil, "agent selectors holders may reach (repeatable); omitted means none")
	f.StringSliceVar(&datasets, "datasets", nil, "dataset selectors holders may reach (repeatable); omitted means none")
	f.StringSliceVar(&subjects, "subjects", nil, "subject-scope selectors holders may reach (repeatable); omitted means none")
	f.BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

func roleUpdateCmd() *cobra.Command {
	var (
		u             roleEdit
		clearAgents   bool
		clearDatasets bool
		clearSubjects bool
		yes           bool
	)
	cmd := &cobra.Command{
		Use:   "update <role-id>",
		Short: "Change a custom role's name, permissions, or reach",
		Long: `Change a custom role. Anything you do not name is left as it is.

THIS READS THE ROLE BEFORE WRITING IT, and that is not an optimization. It sends
the name and permissions it read back, adjusted by what you asked for, which is
the only shape that is correct against every version of the platform: an older
one writes both unconditionally, so a request carrying only a new name would
empty every permission the role grants to the people holding it right now, and
answer successfully.

Selectors are sent only when you name them, because the platform tracks those by
presence. That matters beyond correctness: changing reach in a namespace needs
that namespace's access:manage on top of iam.roles:manage, and a rename should
not demand it.

  --permissions            replace the whole set
  --add-permission         add to it (repeatable)
  --remove-permission      take away from it (repeatable); absent is not an error
  --agents / --datasets /
  --subjects               replace one namespace's reach
  --clear-agents           reach no agent at all (distinct from not saying)
  --clear-datasets         reach no dataset at all
  --clear-subjects         reach no subject scope at all

Naming a replacement and an adjustment together is refused rather than resolved
by precedence: one would silently win, and which one is not something you should
have to know.

The change is printed field by field, old beside new, before it is made. Two
people editing one role at the same time can still lose an edit: a role carries
no version the platform checks.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			u.nameSet = f.Changed("name")
			u.permsSet = f.Changed("permissions")
			u.agentsSet = f.Changed("agents")
			u.datasetsSet = f.Changed("datasets")
			u.subjectsSet = f.Changed("subjects")
			u.clearAgents, u.clearDatasets, u.clearSubjects = clearAgents, clearDatasets, clearSubjects
			if err := u.check(); err != nil {
				return err
			}

			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "define a role"); err != nil {
				return err
			}
			// The read is what makes the write safe, so it happens before the
			// dry-run gate too: a dry run that could not show the complete request
			// would be showing something this command never sends.
			var cur authpb.GetRoleResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.getRole(ctx, tok, args[0], &cur)
			}); err != nil {
				return err
			}
			in, changes := u.apply(cur.GetRole())
			if len(changes) == 0 {
				return refuse(ReasonConflictingFlags, "nothing to change: every field you named already holds that value").
					withHint("run `jnh team roles get %s` to see the role as it stands", args[0])
			}
			if err := checkRolePermissions(ctx, cl, creds, in.GetPermissions()); err != nil {
				return err
			}
			if !yes && !params.DryRun {
				if err := confirmRoleUpdate(args[0], changes); err != nil {
					return err
				}
			}
			var out authpb.UpdateRoleResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.updateRole(ctx, tok, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printRecord(roleDetailView, out.GetRole(), &out)
		},
	}
	f := cmd.Flags()
	f.SortFlags = false
	f.StringVar(&u.name, "name", "", "rename the role")
	f.StringSliceVar(&u.permissions, "permissions", nil, "replace the permission set (repeatable, comma-separated)")
	f.StringSliceVar(&u.addPerms, "add-permission", nil, "add one permission to the set (repeatable)")
	f.StringSliceVar(&u.removePerms, "remove-permission", nil, "remove one permission from the set (repeatable)")
	f.StringSliceVar(&u.agents, "agents", nil, "replace the agent selectors (repeatable)")
	f.StringSliceVar(&u.datasets, "datasets", nil, "replace the dataset selectors (repeatable)")
	f.StringSliceVar(&u.subjects, "subjects", nil, "replace the subject-scope selectors (repeatable)")
	f.BoolVar(&clearAgents, "clear-agents", false, "leave holders reaching no agent workspace")
	f.BoolVar(&clearDatasets, "clear-datasets", false, "leave holders reaching no dataset")
	f.BoolVar(&clearSubjects, "clear-subjects", false, "leave holders reaching no subject scope")
	f.BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

func roleDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <role-id>",
		Short: "Delete a custom role nobody holds (prompts unless --yes)",
		Long: `Delete a custom role.

The platform refuses while ANY member still holds the role, and nothing
cascades: no membership is reassigned and no member is left role-less. That
refusal is the expected answer rather than a failure, and the way past it is to
move those members onto another role first.

Deletion is not reversible. A role of the same name can be created again, but it
is a different role with a different id, and every assignment must be redone.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "define a role"); err != nil {
				return err
			}
			if !yes && !params.DryRun {
				if err := confirmRoleDelete(ctx, cl, creds, args[0]); err != nil {
					return err
				}
			}
			var out authpb.DeleteRoleResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.deleteRole(ctx, tok, args[0], &out)
			}); err != nil {
				return roleDeleteError(err)
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Deleted role %s.\n", args[0])
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// roleDeleteError narrows the platform's in-use refusal to what to do about it.
//
// FAILED_PRECONDITION here is the EXPECTED answer for a role somebody holds, not
// a malfunction, and the next step is a different command. The status means
// something narrower on this surface than it does in general, which is exactly
// what withHint is for.
func roleDeleteError(err error) error {
	var ae *apiError
	if errors.As(err, &ae) && strings.Contains(strings.ToLower(ae.Error()), "assigned") {
		return ae.withHint("run `jnh team list` to see who holds it, then `jnh team set-role` to move them off it")
	}
	return err
}

// roleEdit is the requested change, as flags express it. The *Set fields record
// whether a flag was NAMED, which is the only thing that separates "make this
// empty" from "leave this alone" for a repeatable flag.
type roleEdit struct {
	name          string
	nameSet       bool
	permissions   []string
	permsSet      bool
	addPerms      []string
	removePerms   []string
	agents        []string
	agentsSet     bool
	clearAgents   bool
	datasets      []string
	datasetsSet   bool
	clearDatasets bool
	subjects      []string
	subjectsSet   bool
	clearSubjects bool
}

// check refuses the flag combinations that name one field twice. Each would
// otherwise be resolved by a precedence rule the caller has no reason to know.
func (u roleEdit) check() error {
	if u.permsSet && (len(u.addPerms) > 0 || len(u.removePerms) > 0) {
		return refuse(ReasonConflictingFlags,
			"pass either --permissions or --add-permission/--remove-permission, not both: they name the same set, and one would silently win")
	}
	if u.agentsSet && u.clearAgents {
		return refuse(ReasonConflictingFlags, "pass either --agents or --clear-agents, not both")
	}
	if u.datasetsSet && u.clearDatasets {
		return refuse(ReasonConflictingFlags, "pass either --datasets or --clear-datasets, not both")
	}
	if u.subjectsSet && u.clearSubjects {
		return refuse(ReasonConflictingFlags, "pass either --subjects or --clear-subjects, not both")
	}
	return nil
}

// apply turns the role as it stands plus the requested edit into the complete
// request to send, and the human-readable list of what changes.
//
// NAME AND PERMISSIONS ARE ALWAYS SENT, at their current values when the caller
// did not touch them. They have no presence on the wire and the platform writes
// both unconditionally, so omitting either is how a rename silently empties a
// role's permission set.
//
// THE SELECTOR FIELDS ARE SENT ONLY WHEN NAMED. There presence is exactly the
// signal: an absent field leaves the stored set alone, and a present one is a
// CHANGE, which costs that namespace's access:manage. Sending them unasked would
// make a rename demand permissions the caller has no reason to hold.
func (u roleEdit) apply(cur *authpb.CustomRole) (*authpb.UpdateRoleRequest, []roleChange) {
	in := &authpb.UpdateRoleRequest{
		RoleId: cur.GetRoleId(),
		Name:   cur.GetName(),
	}
	var changes []roleChange

	if u.nameSet && strings.TrimSpace(u.name) != cur.GetName() {
		in.Name = strings.TrimSpace(u.name)
		changes = append(changes, roleChange{"name", cur.GetName(), in.Name})
	}

	perms := normalizePermissions(cur.GetPermissions())
	switch {
	case u.permsSet:
		perms = normalizePermissions(u.permissions)
	case len(u.addPerms) > 0 || len(u.removePerms) > 0:
		perms = adjustPermissions(perms, u.addPerms, u.removePerms)
	}
	in.Permissions = perms
	// An EMPTY set has to be asked for explicitly. The platform reads an empty
	// `permissions` list as "unchanged", because a repeated field cannot signal the
	// difference between absent and empty and the safe reading of that ambiguity is
	// the one that cannot strip a live grant. So a caller who removed the last
	// permission would otherwise be told the role changed while nothing did.
	in.ClearPermissions = len(perms) == 0
	if !sameStrings(perms, normalizePermissions(cur.GetPermissions())) {
		changes = append(changes, roleChange{"permissions", selectorCell(cur.GetPermissions()), selectorCell(perms)})
	}

	// A named selector flag is always sent, even when its value matches what was
	// read back. The read cannot distinguish "reaches nothing" from "you may not
	// read the reach" (the field is omitted without access:read, and a repeated
	// field has no presence), so treating a match as a no-op could silently drop
	// the caller's actual intent.
	if u.agentsSet || u.clearAgents {
		in.AgentSelectors = &authpb.AgentSelectorList{Selectors: nonEmpty(u.agents)}
		changes = append(changes, roleChange{"agent reach", selectorCell(cur.GetAgentSelectors()), selectorCell(in.AgentSelectors.GetSelectors())})
	}
	if u.datasetsSet || u.clearDatasets {
		in.DatasetSelectors = &authpb.DatasetSelectorList{Selectors: nonEmpty(u.datasets)}
		changes = append(changes, roleChange{"dataset reach", selectorCell(cur.GetDatasetSelectors()), selectorCell(in.DatasetSelectors.GetSelectors())})
	}
	if u.subjectsSet || u.clearSubjects {
		in.SubjectSelectors = &authpb.SubjectSelectorList{Selectors: nonEmpty(u.subjects)}
		changes = append(changes, roleChange{"subject reach", selectorCell(cur.GetSubjectSelectors()), selectorCell(in.SubjectSelectors.GetSelectors())})
	}
	return in, changes
}

// roleChange is one field the update alters, for the confirmation block.
type roleChange struct {
	field string
	from  string
	to    string
}

// adjustPermissions applies the incremental flags to a set. Removing something
// the role does not hold is a NO-OP, not an error: the caller is asking for a
// state, and refusing would make re-running a corrected command fail on the half
// that already succeeded.
func adjustPermissions(cur, add, remove []string) []string {
	set := make(map[string]bool, len(cur)+len(add))
	for _, p := range cur {
		set[p] = true
	}
	for _, p := range add {
		if p = strings.TrimSpace(p); p != "" {
			set[p] = true
		}
	}
	for _, p := range remove {
		delete(set, strings.TrimSpace(p))
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// normalizePermissions sorts and deduplicates, so a comparison against the stored
// set answers "is this the same grant" rather than "was it typed in the same
// order". The platform normalizes selectors itself; permissions it stores as given.
func normalizePermissions(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		if p = strings.TrimSpace(p); p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// checkRolePermissions validates a role's permission set against the catalog
// before sending.
//
// Unlike a key's scope it does NOT refuse a management-class permission: a role
// may confer what no API key may hold. An unreadable catalog is a note and a send,
// not a refusal: /v1/permissions is gated more tightly than role administration
// is, so a caller who may define a role may be unable to read the catalog, and
// that must not make the operation impossible.
func checkRolePermissions(ctx context.Context, cl *apiClient, creds *Credentials, perms []string) error {
	if len(perms) == 0 {
		return nil
	}
	var cat authpb.ListPermissionsResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.listPermissions(ctx, tok, &cat)
	}); err != nil {
		fmt.Fprintf(stderr, "note: could not read the permission catalog to check --permissions locally (%v);\n"+
			"      sending the request anyway, the platform validates it authoritatively.\n", err)
		return nil
	}
	return validateRolePermissions(perms, cat.GetPermissions())
}

// validateRolePermissions reports every permission the catalog does not know, in
// one error rather than the first: a caller fixing a command line wants the whole
// list. An empty catalog is treated as no catalog and passes everything.
func validateRolePermissions(perms []string, catalog []*authpb.Permission) error {
	if len(catalog) == 0 {
		return nil
	}
	unknown, _ := partitionAgainstCatalog(perms, catalog)
	if len(unknown) > 0 {
		return fmt.Errorf("unknown permission(s): %s (run: jnh keys permissions)", strings.Join(unknown, ", "))
	}
	return nil
}

// confirmRoleCreate prints the reach about to be granted, then asks.
//
// This is the answer to the objection that a flag form makes the most
// consequential edit the least reviewable: the grant is on the screen, in the
// same words the listing will use to report it afterwards, before it exists.
func confirmRoleCreate(in *authpb.CreateRoleRequest) error {
	fmt.Fprintf(stderr, "About to create role %q, granting:\n", in.GetName())
	fmt.Fprintf(stderr, "  permissions    %s\n", selectorCell(in.GetPermissions()))
	fmt.Fprintf(stderr, "  agent reach    %s\n", selectorCell(in.GetAgentSelectors()))
	fmt.Fprintf(stderr, "  dataset reach  %s\n", selectorCell(in.GetDatasetSelectors()))
	fmt.Fprintf(stderr, "  subject reach  %s\n", selectorCell(in.GetSubjectSelectors()))
	fmt.Fprintln(stderr, "Everyone assigned this role gets exactly this, immediately.")
	return confirmRevoke(fmt.Sprintf("create role %q", in.GetName()))
}

// confirmRoleUpdate prints the change field by field, old beside new.
//
// Only what CHANGES is listed. A block that also recited the untouched fields
// would bury the one line the caller needs to check, which is the line they did
// not expect to see.
func confirmRoleUpdate(roleID string, changes []roleChange) error {
	fmt.Fprintf(stderr, "About to change role %s:\n", roleID)
	for _, c := range changes {
		fmt.Fprintf(stderr, "  %-14s %s\n", c.field, c.from)
		fmt.Fprintf(stderr, "  %-14s %s\n", "", "-> "+c.to)
	}
	fmt.Fprintln(stderr, "Nothing else about this role changes. It takes effect for every holder immediately.")
	return confirmRevoke(fmt.Sprintf("change role %q", roleID))
}

// confirmRoleDelete names the role by NAME as well as id where it can, since an
// id is a UUID nobody recognizes. A failed read is not fatal: the delete is still
// the caller's to confirm, and the platform is the one that decides it.
func confirmRoleDelete(ctx context.Context, cl *apiClient, creds *Credentials, roleID string) error {
	label := roleID
	var got authpb.GetRoleResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getRole(ctx, tok, roleID, &got)
	}); err == nil && got.GetRole().GetName() != "" {
		label = fmt.Sprintf("%q (%s)", got.GetRole().GetName(), roleID)
	}
	fmt.Fprintf(stderr, "About to delete role %s.\n", label)
	fmt.Fprintln(stderr, "This is refused while anyone still holds it, and nothing is reassigned.")
	fmt.Fprintln(stderr, "Recreating it later makes a DIFFERENT role: every assignment must be redone.")
	return confirmRevoke(fmt.Sprintf("delete role %q", roleID))
}

// roleDetailView is the record form of a role. It differs from roleView in one
// cell: the permissions are spelled out rather than collapsed to a count.
//
// The listing collapses because a table row has to stay one line and the member
// bundle alone runs to nineteen ids. A record is read DOWN the page, and this is
// the command whose entire purpose is seeing what the count stood for.
var roleDetailView = view[*authpb.CustomRole]{
	id: "roleId",
	cols: []column[*authpb.CustomRole]{
		{name: "roleId", header: "ROLE", value: func(r *authpb.CustomRole) string { return r.GetRoleId() }},
		{name: "name", header: "NAME", value: func(r *authpb.CustomRole) string { return dashIfEmpty(r.GetName()) }},
		{name: "permissions", header: "PERMISSIONS", value: func(r *authpb.CustomRole) string {
			return selectorCell(r.GetPermissions())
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
		{name: "createdAt", header: "CREATED", value: func(r *authpb.CustomRole) string {
			return dashIfEmpty(formatTimestamp(r.GetCreatedAt()))
		}},
		{name: "updatedAt", header: "UPDATED", omitEmpty: true, value: func(r *authpb.CustomRole) string {
			return formatTimestamp(r.GetUpdatedAt())
		}},
	},
}
