package subcmds

import (
	"context"
	"fmt"
	"strings"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// allowlistListPageSize is the page size the allowlist walk asks for. An
// enterprise's allowlist is small by construction (it holds only the
// non-members it has admitted), so one page is nearly always the whole thing.
const allowlistListPageSize = 100

// approverAllowlistCmd is the parent for the enterprise's approver allowlist.
//
// IT IS NESTED UNDER `approvals`, THOUGH ITS ROUTE IS TOP-LEVEL. Two reasons. The
// list is meaningless outside approvals: it exists solely to decide who
// `jnh approvals create --approver` may name. And "approver" is already a word on
// this surface with a different referent: an Approver is the per-approval record
// with a delivery state, printed directly above this by `jnh approvals get`, so a
// top-level `jnh approvers` would collide with the thing on screen beside it.
//
// The platform calls it an allowlist in its spec, its store and its errors. So
// does this.
func approverAllowlistCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "allowlist",
		Short: "Manage which non-members this enterprise may name as approvers",
		Long: `Read and edit the approver allowlist.

MEMBERS ARE NOT ON THIS LIST AND NEED NO ENTRY: membership is what makes them
addressable. The allowlist is only about non-members (a client, a vendor's
on-call), and an empty one is the correct state for an enterprise that asks only
its own people.

Editing it is management-class: no API key can ever do it, whoever minted the
key. Widening who the platform will send mail on your behalf always has a
human's name on it.`,
	}
	cmd.AddCommand(allowlistListCmd(), allowlistAddCmd(), allowlistRemoveCmd())
	return cmd
}

func allowlistListCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the non-members this enterprise may address",
		Long: `List the approver allowlist: the addresses and domains this enterprise
may name as approvers despite their not being members.

Each entry records the human who added it, because widening who the platform
will email is an act that should stay attributable.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			entries, token, err := walkApprovers(cmd.Context(), cl, creds, allowlistListPageSize, limit)
			if err != nil {
				return err
			}
			return printListing(allowlistEntryView, entries, nil, listNotes{
				// Emptiness here is INFORMATION, not an absence to be reported
				// flatly. An operator told only "no entries" reads it as
				// "nobody can be asked" and admits every colleague, widening
				// the addressable set of non-members for nothing.
				empty:     "No entries. Members are addressable without one; this list only admits non-members.",
				truncated: limitNote(token, limit),
				footer:    "\nmembers of this enterprise are absent from this list on purpose: they need no entry.",
			})
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "stop after this many entries (default: every entry)")
	return cmd
}

func allowlistAddCmd() *cobra.Command {
	var kind string
	cmd := &cobra.Command{
		Use:   "add <email-or-domain> --kind email|domain",
		Short: "Admit one address, or a whole domain, as addressable",
		Long: `Admit a non-member so approvals may name them.

--kind IS REQUIRED AND IS NOT INFERRED from the value. ` + "`user@example.com`" + ` and
` + "`example.com`" + ` differ by one character and by an enormous amount of authority:
a domain entry admits every address in that domain, INCLUDING ADDRESSES THAT DO
NOT EXIST YET. A truncated paste that silently became a domain grant would look
exactly like an intended one.

Adding an entry that already exists is not an error: you are asking for a state,
not an event, and the original entry and its original adder are returned
unchanged.

The platform normalises what it stores (lower-cased; a domain written "@example.com"
is corrected to "example.com"), and this prints the value as STORED, so a
correction is visible rather than assumed.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := parseAllowlistKind(kind)
			if err != nil {
				return err
			}
			value := strings.TrimSpace(args[0])
			if value == "" {
				return fmt.Errorf("an address or domain is required")
			}

			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "change the approver allowlist"); err != nil {
				return err
			}
			var out approvalpb.AddApproverResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.addApprover(cmd.Context(), tok, &approvalpb.AddApproverRequest{
					Kind:  k,
					Value: value,
				}, &out)
			}); err != nil {
				return err
			}
			if err := printRecord(allowlistEntryView, out.GetEntry(), &out); err != nil {
				return err
			}
			if stored := out.GetEntry().GetValue(); stored != "" && stored != value {
				note(fmt.Sprintf("\nstored as %q, not %q: the platform normalises an entry so it can match.", stored, value))
			}
			if k == approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN {
				note("\nthis admits EVERY address in that domain, including ones that do not exist yet.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "what the value admits: email (one address) or domain (every address in it)")
	return cmd
}

func allowlistRemoveCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "remove <entry-id>",
		Short: "Withdraw an allowlist entry (prompts unless --yes)",
		Long: `Withdraw an allowlist entry, so approvals may no longer name it.

THIS NARROWS FUTURE ADDRESSING ONLY. Approvals already created keep their
approvers and their live links: somebody part-way through deciding is not made
undecidable by an administrative edit. If you meant to stop an outstanding
request, cancel the approval.

It prompts because the entry records who admitted it and when, and re-adding it
does not restore that provenance. Adding an entry is not gated the same way,
because removing it undoes it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			if err := refuseManagementByKey(creds, "change the approver allowlist"); err != nil {
				return err
			}
			// A dry run sends nothing, so there is nothing to confirm there.
			if !yes && !params.DryRun {
				if err := confirmAllowlistRemove(args[0]); err != nil {
					return err
				}
			}
			var out approvalpb.RemoveApproverResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.removeApprover(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				fmt.Fprintf(stdout, "Withdrew allowlist entry %s. Approvals already created are unaffected.\n", args[0])
			})
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "assert the intent without being asked (required when stdin cannot answer)")
	return cmd
}

// confirmAllowlistRemove says what the removal does, and what it does NOT do,
// before asking.
//
// The second half is the half that matters. An operator reaching for this
// because an outstanding request went to the wrong person has taken the wrong
// action, and the moment to tell them is before it is sent, not after.
func confirmAllowlistRemove(entryID string) error {
	fmt.Fprintf(stderr, "About to withdraw allowlist entry %s.\n", entryID)
	fmt.Fprintln(stderr, "This narrows FUTURE addressing only. Approvals already created keep their approvers,")
	fmt.Fprintln(stderr, "and links already emailed stay usable. Cancel the approval if that is what you meant.")
	return confirmRevoke(fmt.Sprintf("withdraw entry %q", entryID))
}

// parseAllowlistKind maps the required --kind flag onto the enum. An absent or
// unrecognised value is refused rather than defaulted, for the reason the
// command's help gives: the two kinds are not close in effect, so guessing
// between them is not a convenience.
func parseAllowlistKind(v string) (approvalpb.AllowlistKind, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "email", "address":
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_EMAIL, nil
	case "domain":
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN, nil
	case "":
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_UNSPECIFIED,
			fmt.Errorf("--kind is required (email or domain): a domain admits every address in it, including ones that do not exist yet, so it is never inferred")
	default:
		return approvalpb.AllowlistKind_ALLOWLIST_KIND_UNSPECIFIED,
			fmt.Errorf("unknown --kind %q (want email or domain)", v)
	}
}

// walkApprovers pages the allowlist, on the same terms as the other walks:
// exhaustively unless --limit bounds it, returning the token that proves a
// bounded listing was cut short.
func walkApprovers(ctx context.Context, cl *apiClient, creds *Credentials, pageSize, limit int) ([]*approvalpb.ApproverAllowlistEntry, string, error) {
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var all []*approvalpb.ApproverAllowlistEntry
	token := ""
	for {
		var page approvalpb.ListApproversResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listApprovers(ctx, tok, pageParams(pageSize, token), &page)
		}); err != nil {
			return nil, "", err
		}
		all = append(all, page.GetEntries()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, "", nil
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], token, nil
		}
	}
}

// allowlistEntryView is how one allowlist entry presents. The adder is a column
// rather than a detail: an entry is a standing permission to mail somebody, and
// who granted it is the first thing anyone auditing the list wants.
var allowlistEntryView = view[*approvalpb.ApproverAllowlistEntry]{
	id: "entryId",
	cols: []column[*approvalpb.ApproverAllowlistEntry]{
		{name: "entryId", header: "ENTRY", value: func(e *approvalpb.ApproverAllowlistEntry) string { return e.GetEntryId() }},
		{name: "kind", header: "KIND", value: func(e *approvalpb.ApproverAllowlistEntry) string {
			return allowlistKindLabel(e.GetKind())
		}},
		{name: "value", header: "VALUE", value: func(e *approvalpb.ApproverAllowlistEntry) string { return e.GetValue() }},
		{name: "addedBy", header: "ADDED BY", value: func(e *approvalpb.ApproverAllowlistEntry) string {
			return dashIfEmpty(e.GetAddedByUserId())
		}},
		{name: "createdAt", header: "ADDED", value: func(e *approvalpb.ApproverAllowlistEntry) string {
			return dashIfEmpty(formatTimestamp(e.GetCreatedAt()))
		}},
	},
}

// allowlistKindLabel maps a kind to a friendly label, passing anything
// unrecognized through as its enum name so a newly added kind is still shown.
func allowlistKindLabel(kind approvalpb.AllowlistKind) string {
	switch kind {
	case approvalpb.AllowlistKind_ALLOWLIST_KIND_EMAIL:
		return "email"
	case approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN:
		return "domain"
	case approvalpb.AllowlistKind_ALLOWLIST_KIND_UNSPECIFIED:
		return "-"
	default:
		return kind.String()
	}
}
