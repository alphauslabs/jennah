package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"text/tabwriter"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// agentPollInterval is how often create --wait re-checks GetAgent.
const agentPollInterval = 2 * time.Second

// AgentsCmd is the parent for agent-workspace lifecycle commands
// (create/get/list/delete), mapping to the AgentService REST surface under
// /v1/agents. Every subcommand is authenticated with the stored session and
// transparently refreshes the access token on a 401.
func AgentsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Example: `  # Workspaces you can reach
  jnh agents list

  # One workspace, verbatim, for a program
  jnh agents get my.agent -o json

  # Every agent id, one per line
  jnh agents list -o name

  # Follow an agent's memory as a parseable stream
  jnh scopes memory inspect my.agent --tail -o ndjson | jq -r '.record.chunkId'

  # Delete, with the guard skipped for a script
  jnh agents delete my.agent --yes`,
		Use:   "agents",
		Short: "Manage agent workspaces",
		Long: `Create, inspect, list, and delete agent workspaces, and read and write
their memory.

An agent workspace is a memory scope of kind ` + "`agent`" + `. This surface is the
agent-kind view of ` + "`jnh scopes`" + `: it creates, lists and deletes agent
workspaces only, and a subject scope is not visible or actionable through it.`,
	}
	cmd.AddCommand(agentRegionsCmd(), agentCreateCmd(), agentGetCmd(), agentListCmd(), agentDeleteCmd(), memoryCmd(agentMemoryFamily()))
	return cmd
}

// agentRegionsCmd lists the places an agent workspace can be created in, marking
// the default. It reads the platform listing (GET /v1/locations) and shows only the
// entries that actually serve AGENTS — the listing also covers dataset-only
// locations, and offering one here would produce a spawn the platform rejects.
//
// The allowlist is operator topology the client can't otherwise discover, so this
// is the companion to `create --region`. It is a public endpoint, so it works
// without a login: when logged in it targets the stored session endpoint (honoring
// a custom origin); otherwise it uses the --endpoint flag. No credential is sent.
func agentRegionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "regions",
		Short: "List the Jennah regions you can create agent workspaces in (no login required)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			// Endpoint precedence: an explicit --endpoint wins; else the logged-in
			// session's endpoint (honoring a custom origin); else the flag default.
			endpoint := params.Endpoint
			if !cmd.Flags().Changed("endpoint") {
				if creds, err := loadCredentials(); err == nil && creds.Endpoint != "" {
					endpoint = creds.Endpoint
				}
			}
			var out platformpb.ListLocationsResponse
			if err := newClient(endpoint).listLocations(cmd.Context(), &out); err != nil {
				return err
			}
			locations := agentLocations(&out)
			return printListing(locationView, locations,
				&platformpb.ListLocationsResponse{Locations: locations},
				listNotes{empty: "No regions serve agent workspaces."})
		},
	}
}

func agentCreateCmd() *cobra.Command {
	var name, region string
	var wait bool
	var waitTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "create <agent-instance-id>",
		Short: "Create an agent workspace",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			in := &agentpb.CreateAgentRequest{AgentInstanceId: args[0], AgentName: name, Region: region}
			var out agentpb.CreateAgentResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createAgent(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			agent := out.GetAgent()
			// --wait polls GetAgent until the agent leaves PROVISIONING. Against
			// today's backend (create returns ACTIVE synchronously) the create
			// response is already terminal, so this returns without polling.
			if wait {
				agent, err = waitForAgent(ctx, cl, creds, args[0], agent, waitTimeout)
				if err != nil {
					return err
				}
			}
			return printRecord(agentView, agent, agent)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "human-readable agent name")
	cmd.Flags().StringVar(&region, "region", "", "Jennah region id (run: jnh agents regions); default region when empty")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the agent workspace to finish provisioning (poll until ACTIVE/FAILED)")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "how long --wait polls before giving up")
	return cmd
}

// waitForAgent polls GetAgent until the agent reaches a terminal status,
// returning the final response. created is the CreateAgent response, inspected
// first so an already-terminal agent (today's synchronous ACTIVE) needs no
// polling. A transient NotFound is tolerated while the data-plane row lands.
func waitForAgent(ctx context.Context, cl *apiClient, creds *Credentials, id string, created *agentpb.AgentInstance, timeout time.Duration) (*agentpb.AgentInstance, error) {
	if done, err := agentTerminal(created); done || err != nil {
		return created, err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(agentPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out after %s waiting for agent workspace %q to become active", timeout, id)
			}
			return nil, ctx.Err() // parent cancelled (e.g. Ctrl-C)
		case <-ticker.C:
		}

		var out agentpb.GetAgentResponse
		err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.getAgent(ctx, tok, id, &out)
		})
		if err != nil {
			// The row may not be visible yet while provisioning; keep waiting.
			var ae *apiError
			if errors.As(err, &ae) && ae.status == http.StatusNotFound {
				continue
			}
			return nil, err
		}
		if done, err := agentTerminal(out.GetAgent()); done || err != nil {
			return out.GetAgent(), err
		}
	}
}

// agentTerminal inspects a Create/Get response. done is true once the agent has
// reached a terminal status: ACTIVE is success; FAILED returns an error carrying
// status_detail. PROVISIONING (or a missing/unknown status) is not yet terminal.
func agentTerminal(agent *agentpb.AgentInstance) (bool, error) {
	if agent == nil {
		return false, nil
	}
	switch agent.GetStatus() {
	case agentpb.AgentStatus_AGENT_STATUS_ACTIVE:
		return true, nil
	case agentpb.AgentStatus_AGENT_STATUS_FAILED:
		detail := agent.GetStatusDetail()
		if detail == "" {
			detail = "no detail provided"
		}
		return true, fmt.Errorf("agent workspace %q provisioning failed: %s", agent.GetAgentInstanceId(), detail)
	default:
		return false, nil
	}
}

func agentGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:               "get <agent-instance-id>",
		Short:             "Show one agent workspace",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeAgentIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out agentpb.GetAgentResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.getAgent(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printRecord(agentView, out.GetAgent(), &out)
		},
	}
}

func agentListCmd() *cobra.Command {
	var pageSize int
	var pageToken string
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your agent workspaces",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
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
			var out agentpb.ListAgentsResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.listAgents(cmd.Context(), tok, q, &out)
			}); err != nil {
				return err
			}
			return printListing(agentListView, out.GetAgents(), &out,
				listNotes{
					empty:     "No agent workspaces reachable (the listing is filtered to what your agent selectors reach).",
					truncated: pageBoundaryNote(out.GetNextPageToken()),
				})
		},
	}
	cmd.Flags().IntVar(&pageSize, "page-size", 0, "max agent workspaces to return (server default when 0)")
	cmd.Flags().StringVar(&pageToken, "page-token", "", "next_page_token from a prior response")
	return cmd
}

func agentDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <agent-instance-id>",
		Short: "Delete an agent workspace and all of its memory (prompts unless --yes)",
		Long: `Delete an agent workspace, cascading to every memory row beneath it:
its vector chunks, its graph nodes and edges, and its execution log. The platform
performs this as a single transaction at a single instant, and there is no undo
and no backup to restore from.

This prompts before acting. It prints the workspace it is about to erase and asks
you to type 'yes', so a wrong id that happens to exist is caught by reading the
name and region back rather than by the memory being gone. Pass --yes to skip the
prompt in a script.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeAgentIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			// A dry run sends nothing, so there is nothing to confirm.
			if !yes && !params.DryRun {
				if err := confirmAgentDelete(cmd.Context(), cl, creds, args[0]); err != nil {
					return err
				}
			}
			var out agentpb.DeleteAgentResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.deleteAgent(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() {
				// The receipt attests that the workspace and everything interleaved
				// beneath it were erased in one transaction at one instant. It
				// reports no per-type counts, and the platform makes no itemised
				// erasure claim on any surface (drop-erasure-counts).
				fmt.Fprintf(stdout, "Deleted agent workspace %s and all of its memory at %s\n",
					args[0], formatTimestamp(out.GetDeletedAt()))
			})
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt (required when stdin is not a terminal)")
	return cmd
}

// confirmAgentDelete identifies the workspace and asks the caller to confirm it.
//
// It reads the agent first and prints what it found, because the mistake this
// guards against is a wrong id that EXISTS: typing the id back would only repeat
// the same wrong id, while the name, region, and creation time are what tell a
// caller they are about to erase something else. That is the same reasoning
// `keys revoke` uses, and the opposite of `datasets delete`, where the id is
// short enough that retyping it is itself the recognition.
//
// A failed read stops the command. Falling through to an unguarded delete would
// turn the guard into an illusion in exactly the case it exists for.
func confirmAgentDelete(ctx context.Context, cl *apiClient, creds *Credentials, id string) error {
	var out agentpb.GetAgentResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getAgent(ctx, tok, id, &out)
	}); err != nil {
		return fmt.Errorf("could not read agent %q to confirm what would be erased: %w (pass --yes to delete without the check)", id, err)
	}

	fmt.Fprintln(stderr, "About to delete:")
	a := out.GetAgent()
	w := tabwriter.NewWriter(stderr, 0, 2, 2, ' ', 0)
	fmt.Fprintf(w, "  AGENT\t%s\n", a.GetAgentInstanceId())
	fmt.Fprintf(w, "  NAME\t%s\n", cell(dashIfEmpty(a.GetAgentName())))
	fmt.Fprintf(w, "  REGION\t%s\n", a.GetRegion())
	fmt.Fprintf(w, "  CREATED\t%s\n", formatTimestamp(a.GetCreatedAt()))
	w.Flush()
	fmt.Fprintln(stderr, "This erases the workspace and ALL of its memory (chunks, graph, execution log)")
	fmt.Fprintln(stderr, "in one transaction. This cannot be undone.")

	return confirmRevoke(fmt.Sprintf("delete agent workspace %q", id))
}

// session resolves the credentials to use — an API key when one is set,
// otherwise the stored login — and a client bound to their endpoint, or a
// friendly not-logged-in error.
func session() (*apiClient, *Credentials, error) {
	creds, err := resolveCredentials()
	if err != nil {
		return nil, nil, errors.New("not logged in (run: jnh login), or set --api-key / $JENNAH_API_KEY")
	}
	return newClient(creds.Endpoint), creds, nil
}

// agentView is the single declaration of how an agent workspace presents.
var agentView = view[*agentpb.AgentInstance]{
	id: "agentInstanceId",
	cols: []column[*agentpb.AgentInstance]{
		{name: "agentInstanceId", header: "AGENT", value: func(a *agentpb.AgentInstance) string { return a.GetAgentInstanceId() }},
		{name: "agentName", header: "NAME", omitEmpty: true, value: func(a *agentpb.AgentInstance) string { return a.GetAgentName() }},
		{name: "status", header: "STATUS", value: func(a *agentpb.AgentInstance) string { return agentStatusLabel(a.GetStatus()) }},
		{name: "region", header: "REGION", value: func(a *agentpb.AgentInstance) string { return a.GetRegion() }},
		{name: "volume", header: "CHUNKS", value: func(a *agentpb.AgentInstance) string { return volumeLabel(a.GetVolume()) }},
		{name: "enterpriseId", header: "ENTERPRISE", value: func(a *agentpb.AgentInstance) string { return a.GetEnterpriseId() }},
		{name: "createdAt", header: "CREATED", value: func(a *agentpb.AgentInstance) string { return formatTimestamp(a.GetCreatedAt()) }},
	},
}

// agentListView drops the enterprise, which is the caller's own on every row.
var agentListView = agentView.selecting("agentInstanceId", "agentName", "status", "region", "volume", "createdAt")

// completeAgentIDs offers the caller's reachable agent instance ids, bounded to
// one page for the reason completeDatasetIDs is.
func completeAgentIDs(cmd *cobra.Command) ([]string, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("pageSize", strconv.Itoa(agentCompletionPageSize))
	var out agentpb.ListAgentsResponse
	if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
		return cl.listAgents(cmd.Context(), tok, q, &out)
	}); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.GetAgents()))
	for _, a := range out.GetAgents() {
		ids = append(ids, a.GetAgentInstanceId())
	}
	return ids, nil
}

// agentCompletionPageSize bounds a completion listing.
const agentCompletionPageSize = 100

// agentStatusLabel maps an agent status to a friendly label, passing anything
// unrecognized through as its enum name so a newly added status is still shown.
func agentStatusLabel(status agentpb.AgentStatus) string {
	switch status {
	case agentpb.AgentStatus_AGENT_STATUS_ACTIVE:
		return "active"
	case agentpb.AgentStatus_AGENT_STATUS_PROVISIONING:
		return "provisioning"
	case agentpb.AgentStatus_AGENT_STATUS_FAILED:
		return "failed"
	case agentpb.AgentStatus_AGENT_STATUS_UNSPECIFIED:
		return "unknown"
	default:
		return status.String()
	}
}

// pageBoundaryNote is the human rendering's version of a continuation token: a
// listing that stopped at a page boundary must not read as a complete one. The
// structured formats need no note, because they carry the token itself.
func pageBoundaryNote(token string) string {
	if token == "" {
		return ""
	}
	return "\nMore remain: this is one page, not the whole listing. Pass --page-token " + token
}
