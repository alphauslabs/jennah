package mcpsurface

// describe_reach and the managed-agent tools (rebuild-mcp-surface): what a
// connection can read and write, and what the managed agents it can read are.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/pkg/managedagents"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// reachListMax caps each kind of resource describe_reach lists (design D4).
const reachListMax = 100

// approvalReadPermission widens approval reads from "addressed to me" to the
// enterprise.
const approvalReadPermission = "approval.requests:read"

const (
	gatewayPoliciesReadPermission = "gateway.policies:read"
	gatewayBudgetsReadPermission  = "gateway.budgets:read"
	gatewayEventsReadPermission   = "gateway.events:read"
)

func hasEffectivePermission(who *authpb.WhoAmIResponse, perm string) bool {
	if !slices.Contains(who.GetPermissions(), perm) {
		return false
	}
	if key := who.GetApiKey(); key != nil && !slices.Contains(key.GetScopes(), perm) {
		return false
	}
	if grant := who.GetOauthGrant(); grant != nil && !slices.Contains(grant.GetScopes(), perm) {
		return false
	}
	return true
}

type ScopeSummary struct {
	ScopeID string `json:"scopeId"`
	Kind    string `json:"kind" jsonschema:"agent (an agent workspace) or subject"`
	Name    string `json:"name,omitempty"`
}

type ReachOutput struct {
	Caller         string         `json:"caller" jsonschema:"who this connection acts as"`
	MemoryScopes   []ScopeSummary `json:"memoryScopes" jsonschema:"memory scopes this credential reads"`
	MoreScopes     bool           `json:"moreScopes,omitempty" jsonschema:"true when more scopes are reachable than listed"`
	Datasets       []string       `json:"datasets" jsonschema:"datasets this credential reads"`
	MoreDatasets   bool           `json:"moreDatasets,omitempty" jsonschema:"true when more datasets are reachable than listed"`
	Approvals      string         `json:"approvals" jsonschema:"which approvals this credential reads"`
	Gateway        []string       `json:"gateway" jsonschema:"Agent Gateway read groups this credential holds: subset of policies, budgets, and events"`
	RemembersTo    string         `json:"remembersTo,omitempty" jsonschema:"the memory scope remember_conversation writes to; absent when remembering is not available"`
	ApprovalsPutTo []string       `json:"approvalsPutTo,omitempty" jsonschema:"who request_approval asks; absent when requesting approvals is not available"`
	ManagedAgents  []string       `json:"managedAgents,omitempty" jsonschema:"managed agents with an installation this credential reads"`
	Tools          []string       `json:"tools" jsonschema:"the tools this connection publishes"`
	Notes          []string       `json:"notes,omitempty" jsonschema:"what isn't available and how to make it so"`
	SkippedErrors  []string       `json:"skippedErrors,omitempty" jsonschema:"parts of the reach that could not be read"`
}

func (s *surface) describeReach(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ReachOutput, error) {
	who, err := s.b.WhoAmI(ctx)
	if err != nil {
		return nil, ReachOutput{}, toolError("describe reach", err)
	}
	out := ReachOutput{MemoryScopes: []ScopeSummary{}, Datasets: []string{}, Gateway: []string{}, Tools: Published(s.cfg)}
	if s.cfg.IncludeManagedAgents {
		out.ManagedAgents = []string{}
	}
	key := who.GetApiKey()
	grant := who.GetOauthGrant()
	switch {
	case key != nil:
		out.Caller = fmt.Sprintf("API key %q (ending %s)", key.GetLabel(), key.GetLast4())
	case grant != nil:
		appName := grant.GetClientName()
		if appName == "" {
			appName = grant.GetClientId()
		}
		if email := who.GetIdentity().GetEmail(); email != "" {
			out.Caller = fmt.Sprintf("OAuth app %q (%s)", appName, email)
		} else {
			out.Caller = fmt.Sprintf("OAuth app %q", appName)
		}
	case who.GetIdentity().GetEmail() != "":
		out.Caller = who.GetIdentity().GetEmail()
	default:
		out.Caller = "a signed-in user"
	}

	if r, err := s.b.ListScopes(ctx, reachListMax, ""); err != nil {
		out.SkippedErrors = append(out.SkippedErrors, toolError("listing memory scopes", err).Error())
	} else {
		for _, sc := range r.GetScopes() {
			kind := "subject"
			if sc.GetKind() == agentpb.ScopeKind_SCOPE_KIND_AGENT {
				kind = "agent"
			}
			out.MemoryScopes = append(out.MemoryScopes, ScopeSummary{ScopeID: sc.GetScopeId(), Kind: kind, Name: sc.GetScopeName()})
		}
		out.MoreScopes = r.GetNextPageToken() != ""
	}
	if r, err := s.b.ListDatasets(ctx, reachListMax, ""); err != nil {
		out.SkippedErrors = append(out.SkippedErrors, toolError("listing datasets", err).Error())
	} else {
		for _, d := range r.GetDatasets() {
			out.Datasets = append(out.Datasets, d.GetDatasetId())
		}
		out.MoreDatasets = r.GetNextPageToken() != ""
	}
	if s.cfg.IncludeManagedAgents {
		for _, m := range managedagents.All() {
			if len(m.Installs(out.Datasets)) > 0 {
				out.ManagedAgents = append(out.ManagedAgents, m.ID)
			}
		}
	}

	readsAll := hasEffectivePermission(who, approvalReadPermission)
	switch {
	case readsAll:
		out.Approvals = "every approval request in the enterprise"
	case key != nil:
		out.Approvals = "none: this API key lacks " + approvalReadPermission
		out.Notes = append(out.Notes, "Reading approvals needs an API key with "+approvalReadPermission+".")
	case grant != nil:
		out.Approvals = "none: this OAuth grant lacks " + approvalReadPermission
		out.Notes = append(out.Notes, "Reading approvals needs an OAuth grant with "+approvalReadPermission+".")
	default:
		out.Approvals = "only requests addressed to you as an approver"
	}

	var missingGateway []string
	for _, g := range []struct {
		group string
		perm  string
	}{
		{"policies", gatewayPoliciesReadPermission},
		{"budgets", gatewayBudgetsReadPermission},
		{"events", gatewayEventsReadPermission},
	} {
		if hasEffectivePermission(who, g.perm) {
			out.Gateway = append(out.Gateway, g.group)
		} else {
			missingGateway = append(missingGateway, g.perm)
		}
	}
	if len(missingGateway) > 0 {
		out.Notes = append(out.Notes, "Reading all Agent Gateway data needs "+joinEnglish(missingGateway)+".")
	}

	if s.cfg.Memory != "" {
		out.RemembersTo = s.cfg.Memory
	} else {
		out.Notes = append(out.Notes, "Remembering is not available: this connection names no memory scope to write to (the memory query parameter, or jnh mcp --memory).")
	}
	if len(s.cfg.Approvers) > 0 {
		out.ApprovalsPutTo = append([]string(nil), s.cfg.Approvers...)
	} else {
		out.Notes = append(out.Notes, "Requesting approvals is not available: this connection names no approvers (the approver query parameter, or jnh mcp --approver).")
	}
	return nil, out, nil
}

func joinEnglish(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	case 2:
		return items[0] + " and " + items[1]
	default:
		return strings.Join(items[:len(items)-1], ", ") + ", and " + items[len(items)-1]
	}
}

// --- managed agents -----------------------------------------------------------

type ManagedAgentSummary struct {
	ID            string                  `json:"id"`
	Name          string                  `json:"name"`
	Summary       string                  `json:"summary"`
	Installations []managedagents.Install `json:"installations" jsonschema:"installations whose datasets this credential reads"`
}

type ListManagedAgentsOutput struct {
	Agents []ManagedAgentSummary `json:"agents"`
	Note   string                `json:"note,omitempty"`
}

// readableDatasets lists the dataset ids this credential reads, up to a bound.
func (s *surface) readableDatasets(ctx context.Context) ([]string, bool, error) {
	var ids []string
	token := ""
	for range 10 {
		r, err := s.b.ListDatasets(ctx, listDatasetsMax, token)
		if err != nil {
			return nil, false, err
		}
		for _, d := range r.GetDatasets() {
			ids = append(ids, d.GetDatasetId())
		}
		if token = r.GetNextPageToken(); token == "" {
			return ids, false, nil
		}
	}
	return ids, true, nil
}

func (s *surface) listManagedAgents(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ListManagedAgentsOutput, error) {
	ids, cut, err := s.readableDatasets(ctx)
	out := ListManagedAgentsOutput{Agents: []ManagedAgentSummary{}}
	if err != nil {
		out.Note = toolError("listing datasets", err).Error() + "; installations are not shown."
	} else if cut {
		out.Note = "This credential reads more datasets than were checked, so some installations may be missing."
	}
	for _, m := range managedagents.All() {
		out.Agents = append(out.Agents, ManagedAgentSummary{ID: m.ID, Name: m.Name, Summary: m.Summary, Installations: m.Installs(ids)})
	}
	return nil, out, nil
}

type DescribeManagedAgentInput struct {
	ID string `json:"id" jsonschema:"the managed agent's id, as list_managed_agents gave it, such as aws-spend-guardrail"`
}

type DescribeManagedAgentOutput struct {
	managedagents.Manifest
	Installations []managedagents.Install `json:"installations" jsonschema:"installations whose datasets this credential reads"`
}

func (s *surface) describeManagedAgent(ctx context.Context, _ *mcp.CallToolRequest, in DescribeManagedAgentInput) (*mcp.CallToolResult, DescribeManagedAgentOutput, error) {
	id := strings.TrimSpace(in.ID)
	m, ok := managedagents.Get(id)
	if !ok {
		var known []string
		for _, x := range managedagents.All() {
			known = append(known, x.ID)
		}
		return nil, DescribeManagedAgentOutput{}, fmt.Errorf("no managed agent %q; the managed agents are: %s", id, strings.Join(known, ", "))
	}
	out := DescribeManagedAgentOutput{Manifest: m, Installations: []managedagents.Install{}}
	if ids, _, err := s.readableDatasets(ctx); err == nil {
		out.Installations = m.Installs(ids)
	}
	return nil, out, nil
}
