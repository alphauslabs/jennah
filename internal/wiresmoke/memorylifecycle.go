package wiresmoke

// The memory category's read side: resolving one scope by id, enumerating them,
// and the pair of refusals that must be indistinguishable from each other.
//
// These complete the group rather than extend it. The cases moved from the single
// wire-smoke command drive the write path and the access-control clamp; nothing
// drove GetAgent, ListAgents or GetScope, so a route that stopped resolving would
// have shown up only as somebody's 404 in production.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
)

// caseAgentGetAndList resolves the run's own workspace by id and finds it in the
// listing.
//
// The listing assertion is about THE RUN'S OWN agents and nothing else: these run
// against a live shared enterprise, possibly beside another operator's run, so a
// count or an ordering over everything the enterprise holds would be a case that
// fails for reasons that have nothing to do with the platform.
func caseAgentGetAndList(ctx context.Context, e *Env) error {
	created, err := memAgent(ctx, e)
	if err != nil {
		return err
	}
	agentID := created.GetAgentInstanceId()

	var got agentpb.GetAgentResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, AgentPath(agentID), nil, &got); err != nil {
		return Fail("GetAgent", err)
	}
	fetched := got.GetAgent()
	if fetched.GetAgentInstanceId() != agentID {
		return fmt.Errorf("FAIL: GetAgent(%s) answered with agent %q", agentID, fetched.GetAgentInstanceId())
	}
	// The create response and the read of the same row have to agree. A read that
	// resolved the right id while reporting another workspace's region would route
	// a later request to the wrong database.
	if fetched.GetRegion() != created.GetRegion() {
		return fmt.Errorf("FAIL: GetAgent reports region %q, but the create response said %q",
			fetched.GetRegion(), created.GetRegion())
	}
	if fetched.GetEnterpriseId() == "" {
		return fmt.Errorf("FAIL: GetAgent returned no enterprise_id, so the response does not say whose workspace it is")
	}
	OK(fmt.Sprintf("GetAgent resolves the workspace: id=%s status=%s region=%s",
		fetched.GetAgentInstanceId(), fetched.GetStatus(), fetched.GetRegion()))

	ids, err := listAgentIDs(ctx, e.Client)
	if err != nil {
		return err
	}
	if !contains(ids, agentID) {
		return fmt.Errorf("FAIL: the run's own workspace %s is absent from /v1/agents (the walk saw %d agents, %d of them this run's)",
			agentID, len(ids), len(withPrefix(ids, e.RunID)))
	}
	OK(fmt.Sprintf("ListAgents lists the run's workspace (%d of the %d listed agents are this run's)",
		len(withPrefix(ids, e.RunID)), len(ids)))
	return nil
}

// caseGetScopeBothKinds asserts a scope resolves by id as the kind it was created
// as, for both kinds.
//
// The kind is the whole point. It is not decoration on a row: it is what decides
// which selector namespace governs the scope, so a GetScope that reported the
// wrong kind would be reporting the wrong access-control rule for it.
func caseGetScopeBothKinds(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}

	// The agent workspace, through the general scope route: a workspace IS a scope
	// of agent kind, and the two surfaces are one row seen two ways.
	var asScope agentpb.GetScopeResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, ScopePath(agentID), nil, &asScope); err != nil {
		return Fail("GetScope(agent workspace)", err)
	}
	if got := asScope.GetScope().GetScopeId(); got != agentID {
		return fmt.Errorf("FAIL: GetScope(%s) answered with scope %q", agentID, got)
	}
	if got := asScope.GetScope().GetKind(); got != agentpb.ScopeKind_SCOPE_KIND_AGENT {
		return fmt.Errorf("FAIL: the agent workspace resolves as kind %v, want AGENT; the kind is what selects "+
			"the namespace that governs it", got)
	}
	OK("GetScope resolves the agent workspace as kind AGENT")

	var asSubject agentpb.GetScopeResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, ScopePath(subj.GetScopeId()), nil, &asSubject); err != nil {
		return Fail("GetScope(subject)", err)
	}
	if got := asSubject.GetScope().GetScopeId(); got != subj.GetScopeId() {
		return fmt.Errorf("FAIL: GetScope(%s) answered with scope %q", subj.GetScopeId(), got)
	}
	if got := asSubject.GetScope().GetKind(); got != agentpb.ScopeKind_SCOPE_KIND_SUBJECT {
		return fmt.Errorf("FAIL: the subject scope resolves as kind %v, want SUBJECT", got)
	}
	if got, want := asSubject.GetScope().GetRegion(), subj.GetRegion(); got != want {
		return fmt.Errorf("FAIL: GetScope reports region %q for the subject, but the create response said %q", got, want)
	}
	OK("GetScope resolves the subject scope as kind SUBJECT, and the region round-trips")
	return nil
}

// caseScopeExistenceRefusalPair is the read verb's half of the existence contract
// (fix-scope-existence-disclosure), on GetScope.
//
// The subject-only-key case already compares the pair on memory:query and on
// destroy. This one is not a duplicate of it: the contract is per-verb on purpose,
// since a caller who can probe with ONE verb needs no other, and GetScope is the
// verb whose entire job is to answer questions about a named scope. It is also the
// cheapest place for a regression to hide, because returning 403 there reads as
// helpful diagnostics rather than as a leak.
//
// The two refusals are compared TO EACH OTHER rather than each checked for being
// an error. Checking each independently passes just as happily when reach has
// collapsed into a permission denial that names the scope it refused to resolve.
func caseScopeExistenceRefusalPair(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}
	subj, err := memSubject(ctx, e)
	if err != nil {
		return err
	}
	subjectID := subj.GetScopeId()

	minted, err := e.MintKey(ctx, &authpb.CreateApiKeyRequest{
		Label: "scope-existence",
		// Reach over the subject scope and nothing else. The agent workspace is then
		// an EXISTING scope this credential cannot reach, which is the first half of
		// the pair; the second half is an id that names nothing at all.
		SubjectSelectors: []string{subjectID},
	})
	if err != nil {
		return err
	}
	scoped := minted.Client

	// The positive control. Without it the case would pass on a credential that
	// reaches nothing at all, where every id answers 404 for the wrong reason.
	var reachable agentpb.GetScopeResponse
	if _, err := scoped.Do(ctx, http.MethodGet, ScopePath(subjectID), nil, &reachable); err != nil {
		return fmt.Errorf("FAIL: a key holding subject reach over %s cannot GetScope it: %w\n\n"+
			"    Without this read succeeding, the refusals below prove nothing: a credential\n"+
			"    that reaches no scope refuses every id for a reason that is not the one\n"+
			"    under test.", subjectID, err)
	}
	OK("the minted key resolves the scope it reaches, so the refusals below are about reach")

	unreachCode, unreachErr := scoped.Do(ctx, http.MethodGet, ScopePath(agentID), nil, nil)
	if unreachErr == nil {
		return fmt.Errorf("FAIL: a key with no agent reach resolved agent workspace %s", agentID)
	}
	absentID := e.Name("no-such-scope-get")
	absentCode, absentErr := scoped.Do(ctx, http.MethodGet, ScopePath(absentID), nil, nil)
	if absentErr == nil {
		return fmt.Errorf("FAIL: GetScope on an id that does not exist succeeded")
	}
	if unreachCode != http.StatusNotFound {
		return fmt.Errorf("FAIL: GetScope of an unreachable scope returned HTTP %d, want 404: a 403 here tells a "+
			"caller holding no reach that %s exists: %v", unreachCode, agentID, unreachErr)
	}
	if unreachCode != absentCode {
		return fmt.Errorf("FAIL: an unreachable scope answered HTTP %d while an absent id answered HTTP %d; "+
			"the pair enumerates which scope ids are real", unreachCode, absentCode)
	}
	if got, want := RefusalMessage(unreachErr), RefusalMessage(absentErr); got != want {
		return fmt.Errorf("FAIL: an unreachable scope and an absent id differ by MESSAGE, so GetScope still "+
			"enumerates: unreachable=%q absent=%q", got, want)
	}
	OK("GetScope answers an unreachable scope and an absent id identically, status and message alike")
	return nil
}

// listAgentIDs walks /v1/agents to exhaustion and returns the ids it saw. Paging
// to the end matters: a defect that dropped an agent from one page but not the
// next would otherwise read as absence.
func listAgentIDs(ctx context.Context, c *Client) ([]string, error) {
	var out []string
	token := ""
	for i := 0; ; i++ {
		q := url.Values{}
		q.Set("page_size", "50")
		if token != "" {
			q.Set("page_token", token)
		}
		var page agentpb.ListAgentsResponse
		if _, err := c.Do(ctx, http.MethodGet, AgentsPath+"?"+q.Encode(), nil, &page); err != nil {
			return nil, Fail("ListAgents", err)
		}
		for _, a := range page.GetAgents() {
			out = append(out, a.GetAgentInstanceId())
		}
		token = page.GetNextPageToken()
		if token == "" {
			return out, nil
		}
		if i > 200 {
			return nil, fmt.Errorf("FAIL: ListAgents pagination did not terminate after %d pages", i)
		}
	}
}

// withPrefix is the subset of ids belonging to one run, for a message that says
// how much of a listing was this run's own doing.
func withPrefix(ids []string, prefix string) []string {
	var out []string
	for _, id := range ids {
		if strings.HasPrefix(id, prefix) {
			out = append(out, id)
		}
	}
	return out
}
