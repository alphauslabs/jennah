package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// scopePollInterval is how often `scopes create --wait` re-checks GetScope.
// A variable so unit tests can shorten it without sleeping two seconds per poll.
var scopePollInterval = agentPollInterval

// ScopesCmd is the parent for memory-scope commands, mapping to the ScopeService
// REST surface under /v1/scopes.
//
// A memory scope is the platform's unit of memory, and there are two kinds of
// them: an `agent` workspace, which is what `jnh agents` creates, and a `subject`
// scope, a durable principal (typically an end user) whose memory outlives any one
// agent. Both are rows in one table under one identifier space, so this surface
// sees both, while `jnh agents` remains the agent-kind view and never shows a
// subject.
//
// It also carries the canonical spelling of the memory commands, which address a
// scope of either kind; `jnh agents memory` is the agent-shaped spelling of the
// same operations (see memoryFamily).
func ScopesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scopes",
		Short: "Manage memory scopes (agent workspaces and subject scopes)",
		Long: `Create, inspect, list and destroy memory scopes, and read and write their
memory.

A memory scope is what owns memory. There are two kinds:

  agent    an autonomous worker's workspace, the same thing ` + "`jnh agents`" + ` creates
  subject  a durable principal, typically an end user, whose memory is owned by no
           single agent and follows them across every agent that may reach it

The kind is fixed when the scope is created and cannot be changed afterwards,
because the kind decides which selector namespace authorizes access to it. Reach
over subject scopes is granted separately from reach over agents: no amount of
agent authority funds it.

Both kinds share one identifier space per enterprise, so an id names at most one
scope of at most one kind.

What a scope's formed memory is typed against is declared separately, at the
enterprise level or per scope: see ` + "`jnh vocabulary get --scope <id>`" + `.`,
		Example: `  # A subject scope for an end user, in the default region
  jnh scopes create acme.user.4821 --kind subject

  # Only the subject scopes
  jnh scopes list --kind subject

  # What the platform holds about that person, in full
  jnh scopes memory inspect acme.user.4821 --all

  # An agent recalling its own memory and the subject's together
  jnh scopes memory query support.bot-01 --scope acme.user.4821 --log-limit 20

  # Erase the memory that scope holds, with the guard skipped for a script
  jnh scopes delete acme.user.4821 --yes`,
	}
	cmd.AddCommand(
		scopeCreateCmd(),
		scopeGetCmd(),
		scopeListCmd(),
		scopeDeleteCmd(),
		memoryCmd(scopeMemoryFamily()),
	)
	return cmd
}

func scopeCreateCmd() *cobra.Command {
	var name, region, kind string
	var wait bool
	var waitTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "create <scope-id> --kind subject|agent",
		Short: "Create a memory scope of either kind",
		Long: `Create a memory scope. The kind is required.

--kind is never defaulted and is never inferred from the id you chose, because
the kind decides which selector namespace authorizes access to the scope, and a
naming convention that decided that would make the convention load-bearing for
authorization. It cannot be changed after creation.

  --kind subject   a durable principal, typically an end user
  --kind agent     an agent workspace, the same thing ` + "`jnh agents create`" + ` makes

The id must be free across BOTH kinds within your enterprise: an id that already
names an agent workspace cannot be reused for a subject scope, and the platform
refuses it as a conflict rather than creating a second thing with one name.

A scope is pinned to one region at creation and its memory lives only there, which
is what makes a residency commitment about a person hold regardless of which agent
reads them. Run ` + "`jnh agents regions`" + ` for the places that serve scopes; the
default region is used when --region is omitted.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			parsed, err := parseScopeKind(kind, true)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			in := &agentpb.CreateScopeRequest{ScopeId: args[0], ScopeName: name, Kind: parsed, Region: region}
			var out agentpb.CreateScopeResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createScope(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			scope := out.GetScope()
			if wait {
				scope, err = waitForScope(ctx, cl, creds, args[0], scope, waitTimeout)
				if err != nil {
					return err
				}
				out.Scope = scope
			}
			return printRecord(scopeView, scope, &out)
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "scope kind: subject or agent (required, and fixed for the life of the scope)")
	cmd.Flags().StringVar(&name, "name", "", "human-readable scope name")
	cmd.Flags().StringVar(&region, "region", "", "Jennah region id (run: jnh agents regions); default region when empty")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the memory scope to finish provisioning (poll until ACTIVE/FAILED)")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "how long --wait polls before giving up")
	return cmd
}

// waitForScope polls GetScope until the scope reaches a terminal status,
// returning the final MemoryScope. created is inspected first so an
// already-terminal scope returns without polling. Transient NotFound responses
// are tolerated while the data-plane row lands.
func waitForScope(ctx context.Context, cl *apiClient, creds *Credentials, id string, created *agentpb.MemoryScope, timeout time.Duration) (*agentpb.MemoryScope, error) {
	if done, err := scopeTerminal(id, created); done || err != nil {
		return created, err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(scopePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out after %s waiting for scope %q to become active", timeout, id)
			}
			return nil, ctx.Err()
		case <-ticker.C:
		}

		var out agentpb.GetScopeResponse
		err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.getScope(ctx, tok, id, &out)
		})
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out after %s waiting for scope %q to become active", timeout, id)
			}
			var ae *apiError
			if errors.As(err, &ae) && ae.status == http.StatusNotFound {
				continue
			}
			return nil, err
		}
		if done, err := scopeTerminal(id, out.GetScope()); done || err != nil {
			return out.GetScope(), err
		}
	}
}

// scopeTerminal inspects a Create/Get scope response. ACTIVE is success; FAILED
// returns an error carrying status_detail; PROVISIONING or unknown is not yet
// terminal.
func scopeTerminal(id string, scope *agentpb.MemoryScope) (bool, error) {
	if scope == nil {
		return false, nil
	}
	switch scope.GetStatus() {
	case agentpb.AgentStatus_AGENT_STATUS_ACTIVE:
		return true, nil
	case agentpb.AgentStatus_AGENT_STATUS_FAILED:
		detail := scope.GetStatusDetail()
		if detail == "" {
			detail = "no detail provided"
		}
		name := scope.GetScopeId()
		if name == "" {
			name = id
		}
		return true, fmt.Errorf("scope %q provisioning failed: %s", name, detail)
	default:
		return false, nil
	}
}

func scopeGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "get <scope-id>",
		Short:             "Show one memory scope of either kind",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeScopeIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.GetScopeResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.getScope(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printRecord(scopeView, out.GetScope(), &out)
		},
	}
}

func scopeListCmd() *cobra.Command {
	var pageSize int
	var pageToken, kind string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your memory scopes, of both kinds or one",
		Long: `List the memory scopes you can reach.

Both kinds are listed by default, with their kind shown, so the two are
distinguishable without reading it out of the id. --kind subject or --kind agent
narrows it.

The listing is filtered by your reach IN EACH NAMESPACE: agent selectors decide
which workspaces appear and subject selectors decide which subject scopes do, and
they are independent. An empty listing therefore means "nothing you can reach",
not "nothing exists".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			parsed, err := parseScopeKind(kind, false)
			if err != nil {
				return err
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			q := url.Values{}
			if pageSize > 0 {
				q.Set("pageSize", strconv.Itoa(pageSize))
			}
			if pageToken != "" {
				q.Set("pageToken", pageToken)
			}
			if parsed != agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED {
				q.Set("kind", parsed.String())
			}
			var out agentpb.ListScopesResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.listScopes(cmd.Context(), tok, q, &out)
			}); err != nil {
				return err
			}
			return printListing(scopeListView, out.GetScopes(), &out,
				listNotes{
					empty:     scopeListEmptyNote(parsed),
					truncated: pageBoundaryNote(out.GetNextPageToken()),
				})
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "list only this kind: subject or agent (both when empty)")
	cmd.Flags().IntVar(&pageSize, "page-size", 0, "max scopes to return (server default when 0)")
	cmd.Flags().StringVar(&pageToken, "page-token", "", "next_page_token from a prior response")
	return cmd
}

// scopeListEmptyNote says what an empty listing was filtered by, which differs by
// kind because the two namespaces are granted independently: a caller with agent
// reach and no subject reach sees an empty subject listing that is about their
// grants rather than about the enterprise.
func scopeListEmptyNote(kind agentpb.ScopeKind) string {
	switch kind {
	case agentpb.ScopeKind_SCOPE_KIND_SUBJECT:
		return "No subject scopes reachable (the listing is filtered to what your subject selectors reach, which are granted separately from agent reach)."
	case agentpb.ScopeKind_SCOPE_KIND_AGENT:
		return "No agent workspaces reachable (the listing is filtered to what your agent selectors reach)."
	default:
		return "No scopes reachable (the listing is filtered to what your agent and subject selectors reach, which are granted independently)."
	}
}

func scopeDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <scope-id>",
		Short: "Destroy a memory scope and all of its memory (prompts unless --yes)",
		Long: `Destroy a memory scope, cascading to every memory row beneath it: its
vector chunks, its graph nodes and edges, and its execution log. The platform
performs this as a single transaction at a single instant, and there is no undo
and no backup to restore from.

This prompts before acting. It prints the scope it is about to erase, including
its kind, and asks you to type 'yes', so a wrong id that happens to exist is
caught by reading the kind, name and region back rather than by the memory being
gone. Pass --yes to skip the prompt in a script.

WHAT ERASING A SUBJECT SCOPE DOES NOT REACH

It erases the memory held IN THAT SCOPE. It does not reach memory an agent
workspace independently recorded about the same person: that lives in the
workspace's own scope and is untouched here. If answering a
right-to-be-forgotten request, that other memory has to be dealt with on its own,
and the way to avoid the problem next time is to write what you learn about a
person INTO their subject scope rather than into the agent's.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeScopeIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			// A dry run sends nothing, so there is nothing to confirm.
			if !yes && !params.DryRun {
				if err := confirmScopeDelete(cmd.Context(), cl, creds, args[0]); err != nil {
					return err
				}
			}
			var out agentpb.DeleteScopeResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.deleteScope(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				// The receipt attests that the scope and everything interleaved
				// beneath it were erased in one transaction at one instant. It
				// reports no per-type counts, and the platform makes no itemised
				// erasure claim on any surface (drop-erasure-counts).
				fmt.Fprintf(stdout, "Deleted scope %s and all of its memory at %s\n",
					args[0], formatTimestamp(out.GetDeletedAt()))
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt (required when stdin is not a terminal)")
	return cmd
}

// confirmScopeDelete identifies the scope and asks the caller to confirm it, on
// the same terms as confirmAgentDelete: the read-back is what tells a caller they
// are about to erase something other than what they meant, since retyping the id
// would only repeat the same mistake.
//
// The kind is part of the read-back rather than decoration. "Destroy acme.user.4821"
// reads the same whether that id turned out to be a subject scope or an agent
// workspace somebody named after a person, and those are very different acts.
//
// A failed read stops the command, for the reason it does there: falling through
// to an unguarded delete would turn the guard into an illusion in exactly the case
// it exists for.
func confirmScopeDelete(ctx context.Context, cl *apiClient, creds *Credentials, id string) error {
	var out agentpb.GetScopeResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getScope(ctx, tok, id, &out)
	}); err != nil {
		return fmt.Errorf("could not read scope %q to confirm what would be erased: %w (pass --yes to delete without the check)", id, err)
	}

	fmt.Fprintln(stderr, "About to delete:")
	s := out.GetScope()
	w := tabwriter.NewWriter(stderr, 0, 2, 2, ' ', 0)
	fmt.Fprintf(w, "  SCOPE\t%s\n", s.GetScopeId())
	fmt.Fprintf(w, "  KIND\t%s\n", scopeKindLabel(s.GetKind()))
	fmt.Fprintf(w, "  NAME\t%s\n", cell(dashIfEmpty(s.GetScopeName())))
	fmt.Fprintf(w, "  REGION\t%s\n", s.GetRegion())
	fmt.Fprintf(w, "  CREATED\t%s\n", formatTimestamp(s.GetCreatedAt()))
	w.Flush()
	fmt.Fprintln(stderr, "This erases the scope and ALL of its memory (chunks, graph, execution log)")
	fmt.Fprintln(stderr, "in one transaction. This cannot be undone.")
	if s.GetKind() == agentpb.ScopeKind_SCOPE_KIND_SUBJECT {
		fmt.Fprintln(stderr, "It erases what THIS SCOPE holds. Memory an agent workspace recorded about the")
		fmt.Fprintln(stderr, "same person lives in that workspace and is NOT touched here.")
	}

	return confirmRevoke(fmt.Sprintf("delete scope %q", id))
}

// parseScopeKind resolves the --kind flag. required distinguishes creation, where
// the platform rejects an unspecified kind, from a listing, where an absent kind
// means both.
//
// The refusal is local and names both accepted values, because a caller who
// spelled it wrong wants the spelling, not a round trip. This is a statement about
// the command line, which is the one thing the CLI is the authority on: nothing
// here resolves a scope's kind, which only the platform can answer.
func parseScopeKind(kind string, required bool) (agentpb.ScopeKind, error) {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "subject":
		return agentpb.ScopeKind_SCOPE_KIND_SUBJECT, nil
	case "agent":
		return agentpb.ScopeKind_SCOPE_KIND_AGENT, nil
	case "":
		if required {
			return agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED, errors.New(
				"--kind is required: it decides which selector namespace authorizes access to the scope and is fixed at creation, " +
					"so the CLI will not guess it (pass subject for an end user, or agent for a workspace)")
		}
		return agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED, nil
	default:
		return agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED, fmt.Errorf("--kind %q is not a scope kind: pass subject or agent", kind)
	}
}

// scopeKindLabel maps a scope kind to a friendly label, passing anything
// unrecognized through as its enum name so a newly added kind is still shown.
//
// An unset kind reads as `agent`, matching the platform: a scope recorded before
// the kind existed could only have been an agent workspace, and both the
// authoritative row and the routing directory resolve it that way.
func scopeKindLabel(kind agentpb.ScopeKind) string {
	switch kind {
	case agentpb.ScopeKind_SCOPE_KIND_SUBJECT:
		return "subject"
	case agentpb.ScopeKind_SCOPE_KIND_AGENT, agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED:
		return "agent"
	default:
		return kind.String()
	}
}

// volumeLabel renders a scope's semantic volume (add-scope-volume-bounds): the
// chunk rows it holds, which is what the per-scope ceiling and the query scan budget
// are measured against. "uncounted" is a scope that predates the counter, whose
// volume is UNKNOWN rather than zero, and "-" is a server that did not report one.
// The count includes chunks retired by supersession, so it can exceed what a query
// returns.
func volumeLabel(v *agentpb.ScopeVolume) string {
	switch {
	case v == nil:
		return "-"
	case !v.GetCounted():
		return "uncounted"
	default:
		return strconv.FormatInt(v.GetChunkCount(), 10)
	}
}

// scopeView is the single declaration of how a memory scope presents. It mirrors
// agentView, which is the same row seen through the agent-kind surface, plus the
// kind that surface does not need because it has only one.
var scopeView = view[*agentpb.MemoryScope]{
	id: "scopeId",
	cols: []column[*agentpb.MemoryScope]{
		{name: "scopeId", header: "SCOPE", value: func(s *agentpb.MemoryScope) string { return s.GetScopeId() }},
		{name: "kind", header: "KIND", value: func(s *agentpb.MemoryScope) string { return scopeKindLabel(s.GetKind()) }},
		{name: "scopeName", header: "NAME", omitEmpty: true, value: func(s *agentpb.MemoryScope) string { return s.GetScopeName() }},
		{name: "status", header: "STATUS", value: func(s *agentpb.MemoryScope) string { return agentStatusLabel(s.GetStatus()) }},
		{name: "region", header: "REGION", value: func(s *agentpb.MemoryScope) string { return s.GetRegion() }},
		{name: "volume", header: "CHUNKS", value: func(s *agentpb.MemoryScope) string { return volumeLabel(s.GetVolume()) }},
		{name: "enterpriseId", header: "ENTERPRISE", value: func(s *agentpb.MemoryScope) string { return s.GetEnterpriseId() }},
		{name: "createdAt", header: "CREATED", value: func(s *agentpb.MemoryScope) string { return formatTimestamp(s.GetCreatedAt()) }},
	},
}

// scopeListView drops the enterprise, which is the caller's own on every row.
var scopeListView = scopeView.selecting("scopeId", "kind", "scopeName", "status", "region", "volume", "createdAt")

// completeScopeIDs offers the caller's reachable scope ids of BOTH kinds, bounded
// to one page for the reason completeAgentIDs is.
func completeScopeIDs(cmd *cobra.Command) ([]string, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("pageSize", strconv.Itoa(agentCompletionPageSize))
	var out agentpb.ListScopesResponse
	if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
		return cl.listScopes(cmd.Context(), tok, q, &out)
	}); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.GetScopes()))
	for _, s := range out.GetScopes() {
		ids = append(ids, s.GetScopeId())
	}
	return ids, nil
}
