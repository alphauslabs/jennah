package wiresmoke

// Submitted formations over the wire (add-remote-mcp): SubmitFormation and
// GetFormation.
//
// The same split as memory:form, for the same reasons. The refusals are free and
// run on every memory run, so a missing route fails a routine run. The round trip
// makes live generative calls, so it is opt-in under --formation, and it asserts
// the shape of what came back rather than what a model decided.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

func init() {
	Register(
		Case{
			ID:           "memory-submit-round-trip",
			Category:     CategoryMemory,
			Title:        "a submitted formation is accepted at once, runs on its own, and finishes with a receipt",
			Covers:       []string{agentpb.MemoryService_SubmitFormation_FullMethodName, agentpb.MemoryService_GetFormation_FullMethodName},
			Precondition: preFormation,
			Run:          caseSubmitFormation,
		},
		Case{
			ID:       "memory-submit-refusals",
			Category: CategoryMemory,
			Title:    "a submission is refused before it is accepted, and an unknown formation is not found",
			Covers:   []string{agentpb.MemoryService_SubmitFormation_FullMethodName, agentpb.MemoryService_GetFormation_FullMethodName},
			Run:      caseSubmitFormationRefusals,
		},
	)
}

// submitPollFor bounds how long the round trip waits for a formation to finish:
// the worst case of a region at the default model bound, with room to spare.
const submitPollFor = 5 * time.Minute

func caseSubmitFormation(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	start := time.Now()
	var sub agentpb.SubmitFormationResponse
	if _, err := e.Client.Do(ctx, http.MethodPost, FormationsPath(agentID), &agentpb.SubmitFormationRequest{
		ScopeId: agentID,
		Turns: []*agentpb.ConversationTurn{
			{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "For the record: the wire-smoke submit probe is stationed in Tromso."},
			{Role: agentpb.TurnRole_TURN_ROLE_ASSISTANT, Content: "Understood, I will remember that."},
		},
		FormationKey: fmt.Sprintf("wiresmoke-submit-%d", start.UnixNano()),
	}, &sub); err != nil {
		return Fail("SubmitFormation", err)
	}
	f := sub.GetFormation()
	if f.GetFormationId() == "" || f.GetScopeId() != agentID {
		return fmt.Errorf("FAIL: the submission returned formation %q in scope %q; want an id in %q",
			f.GetFormationId(), f.GetScopeId(), agentID)
	}
	if f.GetReceipt() != nil {
		return fmt.Errorf("FAIL: a fresh submission carried a receipt, so it was formed before it returned")
	}
	OK(fmt.Sprintf("accepted formation %s in %s (%s)", f.GetFormationId(), time.Since(start).Round(time.Millisecond), f.GetState()))

	deadline := time.Now().Add(submitPollFor)
	for {
		var got agentpb.GetFormationResponse
		if _, err := e.Client.Do(ctx, http.MethodGet, FormationPath(agentID, f.GetFormationId()), nil, &got); err != nil {
			return Fail("GetFormation", err)
		}
		g := got.GetFormation()
		switch g.GetState() {
		case agentpb.FormationState_FORMATION_STATE_FINISHED:
			if g.GetReceipt() == nil || g.GetFinishedAt() == nil {
				return fmt.Errorf("FAIL: a finished formation carries no receipt or no finish time")
			}
			if len(g.GetReceipt().GetCandidates()) == 0 {
				return fmt.Errorf("FAIL: the finished formation's receipt names no candidates")
			}
			OK(fmt.Sprintf("finished in %s: %s", time.Since(start).Round(time.Second), decisionSummary(g.GetReceipt())))
			return nil
		case agentpb.FormationState_FORMATION_STATE_FAILED:
			return fmt.Errorf("FAIL: the formation failed: %s: %s", g.GetFailureReason(), g.GetFailureMessage())
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("FAIL: the formation was still %s after %s", g.GetState(), submitPollFor)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func caseSubmitFormationRefusals(ctx context.Context, e *Env) error {
	agentID, err := memAgentID(ctx, e)
	if err != nil {
		return err
	}

	// No turns: refused before anything is accepted, exactly as memory:form refuses it.
	var out agentpb.SubmitFormationResponse
	code, cerr := e.Client.Do(ctx, http.MethodPost, FormationsPath(agentID), &agentpb.SubmitFormationRequest{ScopeId: agentID}, &out)
	if cerr == nil {
		return fmt.Errorf("FAIL: a submission with no turns was accepted")
	}
	if code == http.StatusNotFound {
		return fmt.Errorf("FAIL: POST %s returned 404, so SubmitFormation is not routed", FormationsPath(agentID))
	}
	if code != http.StatusBadRequest {
		return fmt.Errorf("FAIL: a submission with no turns returned HTTP %d, want 400: %v", code, cerr)
	}
	OK("a submission with no turns is refused with 400 (and the route is served)")

	// An id this workspace never issued.
	var got agentpb.GetFormationResponse
	code, cerr = e.Client.Do(ctx, http.MethodGet, FormationPath(agentID, "no-such-formation"), nil, &got)
	if cerr == nil {
		return fmt.Errorf("FAIL: an unknown formation id was answered")
	}
	if code != http.StatusNotFound {
		return fmt.Errorf("FAIL: an unknown formation id returned HTTP %d, want 404: %v", code, cerr)
	}
	OK("an unknown formation id is not found")
	return nil
}
