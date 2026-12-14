package wiresmoke

// Memory formation over the wire: `memory:form`.
//
// WHAT THIS CASE IS FOR, AND WHAT IT DELIBERATELY DOES NOT CHECK. The defect this
// suite exists to catch is the one that leaves every other guard quiet: a served
// RPC with no route, because a `Register...Handler` line was missing. `jennah
// dp-smoke --formation` covers formation end to end, but it builds the service
// in-process and never touches the gateway, so it cannot see that. This can, and
// that is most of its value.
//
// It asserts nothing about WHAT was extracted. Every run makes two live generative
// calls and the answer is a model's judgement, so a case that asserted the
// candidates would fail on a sampling difference and report it as a platform fault.
// What holds regardless: the route exists, it authenticates, it refuses a malformed
// request the way the contract says, and a well-formed one comes back with a
// receipt that explains itself.
//
// OPT-IN, because it spends real money. Every other case in this suite is free to
// run, and a post-deploy check that quietly bills per invocation is one an operator
// learns to skip. `--formation` is the deliberate act.

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

func init() {
	Register(
		Case{
			ID:           "memory-form-round-trip",
			Category:     CategoryMemory,
			Title:        "memory:form is routed, forms memory from turns, and explains itself",
			Covers:       []string{agentpb.MemoryService_FormMemory_FullMethodName},
			Precondition: preFormation,
			Run:          caseFormMemory,
		},
		Case{
			ID:       "memory-form-refusals",
			Category: CategoryMemory,
			Title:    "memory:form refuses turns it cannot form from, before spending anything",
			Covers:   []string{agentpb.MemoryService_FormMemory_FullMethodName},
			// NO precondition: every refusal here is rejected before the model is
			// called, so this half of the surface is free to check and runs on every
			// memory run. That split is the point. The expensive case is opt-in and
			// the cheap one is not, so a routine run still proves the route exists.
			Run: caseFormMemoryRefusals,
		},
	)
}

// preFormation gates the paying case on the operator's opt-in.
func preFormation(_ context.Context, e *Env) (bool, string) {
	if !e.Cfg.Formation {
		return true, "formation cases spend real model tokens; pass --formation to run them"
	}
	return false, ""
}

// caseFormMemory drives one formation and reads the memory back.
func caseFormMemory(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	var receipt agentpb.FormMemoryResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "form"), &agentpb.FormMemoryRequest{
		ScopeId: agentID,
		Turns: []*agentpb.ConversationTurn{
			{
				Role:    agentpb.TurnRole_TURN_ROLE_USER,
				Content: "For the record: the wire-smoke probe is stationed in Reykjavik.",
			},
			{
				Role:    agentpb.TurnRole_TURN_ROLE_ASSISTANT,
				Content: "Understood, I will remember that.",
			},
		},
	}, &receipt); err != nil {
		return Fail("FormMemory", err)
	}

	// The receipt has to EXPLAIN the formation, whatever it decided. A response
	// carrying neither candidates nor a commit is indistinguishable from a handler
	// that returned an empty message, which is the failure mode a route stub has.
	if len(receipt.GetCandidates()) == 0 {
		return fmt.Errorf("FAIL: the receipt names no candidates, so a caller cannot tell a formation that " +
			"found nothing from one that never ran")
	}
	for i, c := range receipt.GetCandidates() {
		if c.GetDecision() == agentpb.MemoryDecision_MEMORY_DECISION_UNSPECIFIED {
			return fmt.Errorf("FAIL: candidate %d (%q) carries no decision; every candidate must say what became of it",
				i, c.GetText())
		}
		if c.GetCandidateId() == "" {
			return fmt.Errorf("FAIL: candidate %d carries no id, so the receipt cannot be correlated with what was written", i)
		}
	}
	if receipt.GetScopeId() != agentID {
		return fmt.Errorf("FAIL: the receipt names scope %q, not the route's %q", receipt.GetScopeId(), agentID)
	}
	OK(fmt.Sprintf("formed %d candidate(s): %s", len(receipt.GetCandidates()), decisionSummary(&receipt)))

	// A formation that decided to write must actually have written, and the turns
	// must be recoverable. Both are asserted only when something was committed:
	// a formation that judged everything already-known is a legitimate outcome and
	// writes nothing.
	if receipt.GetCommitTimestamp() == nil {
		OK("nothing was committed (every candidate was known or refused), which is a legitimate outcome")
		return nil
	}
	if receipt.GetExecutionLogRows() != 1 {
		return fmt.Errorf("FAIL: the commit wrote %d log row(s), want the 1 carrying the submitted turns; "+
			"without it a formation cannot be audited against its input", receipt.GetExecutionLogRows())
	}
	OK(fmt.Sprintf("committed at %s (vectors=%d nodes=%d edges=%d)", tsfmt(receipt.GetCommitTimestamp()),
		receipt.GetVectorRows(), receipt.GetGraphNodeRows(), receipt.GetGraphEdgeRows()))

	// The formed memory is reachable through the ORDINARY read path, which is the
	// point of forming it: a caller that never calls memory:form must be able to
	// read what one produced.
	if receipt.GetVectorRows() > 0 {
		var q agentpb.QueryMemoryResponse
		if _, err := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "query"), &agentpb.QueryMemoryRequest{
			ScopeId:  agentID,
			Semantic: &agentpb.SemanticQuery{QueryText: "where is the wire-smoke probe stationed", Limit: 5},
		}, &q); err != nil {
			return Fail("QueryMemory(formed memory)", err)
		}
		if len(q.GetSemantic().GetMatches()) == 0 {
			return fmt.Errorf("FAIL: the formation wrote %d chunk(s) but an ordinary semantic query recalls none of them",
				receipt.GetVectorRows())
		}
		OK("the formed memory is recalled by an ordinary semantic query")
	}
	return nil
}

// caseFormMemoryRefusals drives the refusals that happen BEFORE the model call.
//
// Free to run, and that is deliberate: it proves the route is served and reachable
// on every memory run, not only on the runs an operator opted into paying for. A
// route that 404s fails here exactly as it would in the paying case.
func caseFormMemoryRefusals(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	// No turns: there is nothing to form from.
	var out agentpb.FormMemoryResponse
	code, cerr := e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "form"), &agentpb.FormMemoryRequest{
		ScopeId: agentID,
	}, &out)
	if cerr == nil {
		return fmt.Errorf("FAIL: a formation with no turns was accepted")
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("FAIL: POST %s returned 404, so memory:form is not routed. This is the defect this "+
			"suite exists to catch: the RPC is served and every other coverage guard is quiet, because the "+
			"gateway handler was never registered", MemoryPath(agentID, "form"))
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a formation with no turns returned HTTP %d, want 400: %v", code, cerr)
	}
	OK("a formation with no turns is refused with 400 (and the route is served)")

	// A turn with no role. Refused rather than defaulted: who said a thing is most
	// of what decides whether it is worth remembering, so guessing the speaker
	// changes what gets stored.
	code, cerr = e.Client.Do(ctx, http.MethodPost, MemoryPath(agentID, "form"), &agentpb.FormMemoryRequest{
		ScopeId: agentID,
		Turns:   []*agentpb.ConversationTurn{{Content: "a turn attributed to nobody"}},
	}, &out)
	if cerr == nil {
		return fmt.Errorf("FAIL: a turn with no role was accepted; the speaker would have been guessed")
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a turn with no role returned HTTP %d, want 400: %v", code, cerr)
	}
	OK("a turn with no role is refused with 400")

	return nil
}

// decisionSummary renders the decisions a receipt carried, for the case's own
// output. Reported rather than asserted: what the model decided is a judgement,
// and an operator reading a run wants to see it without the run depending on it.
func decisionSummary(r *agentpb.FormMemoryResponse) string {
	counts := map[agentpb.MemoryDecision]int{}
	for _, c := range r.GetCandidates() {
		counts[c.GetDecision()]++
	}
	out := ""
	for _, d := range []agentpb.MemoryDecision{
		agentpb.MemoryDecision_MEMORY_DECISION_NEW,
		agentpb.MemoryDecision_MEMORY_DECISION_REVISED,
		agentpb.MemoryDecision_MEMORY_DECISION_KNOWN,
		agentpb.MemoryDecision_MEMORY_DECISION_REJECTED,
	} {
		if n := counts[d]; n > 0 {
			if out != "" {
				out += ", "
			}
			out += fmt.Sprintf("%d %s", n, strings.ToLower(strings.TrimPrefix(d.String(), "MEMORY_DECISION_")))
		}
	}
	return out
}
