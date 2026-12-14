package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/golang/glog"
)

// recordDecisionToMemory writes the terminal outcome into the agent's execution log,
// so an agent's own context carries "a human approved X at T" without the caller
// making a second call.
//
// THREE PROPERTIES, ALL OF THEM LOAD-BEARING:
//
//  1. It runs AFTER the decision transaction has committed, never inside it. A
//     memory write reaches a DIFFERENT database (the agent's regional data plane),
//     so it could not join that transaction even if we wanted it to — and we do not
//     want it to, because a data-plane outage must not be able to prevent a human's
//     decision from being recorded.
//
//  2. It is BEST-EFFORT. Every failure here is logged and swallowed. The decision
//     is already durable and already returned to the approver; failing the RPC now
//     would tell them their answer was not recorded when it was, and would invite a
//     retry that cannot help.
//
//  3. It is IDEMPOTENT, via a step id derived deterministically from
//     (ApprovalId, DecisionId). Execution-log steps are append-only, so a retried
//     write collides on the primary key and returns AlreadyExists — which is
//     tolerated as success rather than producing a second step. Without the derived
//     id, a retry after a timeout would append a duplicate "a human approved this"
//     to the agent's memory, which is exactly the kind of thing an agent would then
//     reason about twice.
func (s *approvalService) recordDecisionToMemory(ctx context.Context, res *approvals.DecideResult) {
	a, d := res.Approval, res.Decision
	if a == nil || d == nil || a.AgentID == "" {
		return
	}
	if s.appdata.AgentStore == nil || s.appdata.Config.DataPlane == nil {
		// A deployment serving approvals without an agent plane is a legitimate
		// shape; there is simply nowhere to write.
		return
	}

	agent, err := s.appdata.AgentStore.GetAgent(ctx, a.EnterpriseID, a.AgentID)
	if err != nil {
		if errors.Is(err, agentstore.ErrAgentNotFound) {
			// The agent reference is a SOFT one: an approval outlives the agent it
			// named. Nothing to write, and nothing wrong.
			return
		}
		glog.Warningf("approvals: memory record skipped for %s: agent lookup failed: %v", a.ApprovalID, err)
		return
	}
	_, rc, err := s.appdata.Config.DataPlane.ResolveRegion(agent.Region)
	if err != nil {
		glog.Warningf("approvals: memory record skipped for %s: region %q: %v", a.ApprovalID, agent.Region, err)
		return
	}

	step, err := decisionMemoryStep(res)
	if err != nil {
		glog.Warningf("approvals: memory record skipped for %s: encode: %v", a.ApprovalID, err)
		return
	}
	stepID := step.StepID

	// TrustedScope, not an admission: this write has no caller to authorize. The
	// scope id is the agent named by the stored approval row, which the platform
	// wrote when the request was raised, so there is no request field to launder
	// and nothing for a selector match to decide.
	_, err = s.appdata.AgentStore.CommitMemory(ctx, rc.Database, a.EnterpriseID, agentstore.TrustedScope(a.AgentID), &agentstore.MemoryCommit{Log: step})
	switch {
	case err == nil:
		glog.Infof("approvals: recorded decision for %s into agent %s memory (step=%s)", a.ApprovalID, a.AgentID, stepID)
	case errors.Is(err, agentstore.ErrAlreadyExists):
		// The retry case, and the reason the step id is derived. Not an error.
		glog.Infof("approvals: memory step %s already present for %s; nothing appended", stepID, a.ApprovalID)
	default:
		// Swallowed on purpose: see property 2 above.
		glog.Warningf("approvals: memory record failed for %s (the decision is unaffected): %v", a.ApprovalID, err)
	}
}

// decisionMemoryStep builds the execution-log step for one decision. Pure, so the
// step a retry writes is provably the same step.
func decisionMemoryStep(res *approvals.DecideResult) (*agentstore.LogStep, error) {
	a, d := res.Approval, res.Decision

	// Deterministic, and derived from both ids: the approval alone would collide
	// across the several decisions an ALL-quorum approval records.
	stepID := fmt.Sprintf("approval-%s-%s", a.ApprovalID, d.DecisionID)

	// The approver is identified the way the audit row identifies them: a member by
	// user id, an external approver by their approver-record id. The EMAIL is
	// deliberately not written into agent memory — the agent does not need it, and
	// memory is queried, embedded, and re-served far more widely than an audit row.
	approver := d.ActorUserID
	if approver == "" {
		approver = "approver:" + d.ApproverID
	}
	out := map[string]any{
		"approval_id": a.ApprovalID,
		"outcome":     res.Status,
		"decision":    d.Decision,
		"approver":    approver,
		"via_token":   d.ViaToken,
		"decided_at":  a.DecidedAt.UTC().Format("2006-01-02T15:04:05Z07:00"),
		"title":       a.Title,
	}
	if d.Comment != "" {
		out["comment"] = d.Comment
	}
	// An answer carries its meaning, not only its status (design D9): the labels
	// as offered, because ids are caller-chosen tokens that may not say what was
	// chosen, and the approver's text. Both are the human's words to the agent.
	if d.Answer != nil {
		out["answer_choices"] = d.Answer.ChoiceLabels
		if d.Answer.Text != "" {
			out["answer_text"] = d.Answer.Text
		}
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return &agentstore.LogStep{
		StepID:         stepID,
		ThoughtProcess: memoryThought(d, a),
		ToolUsed:       "jennah.approvals",
		ToolInput:      a.ApprovalID,
		ToolOutput:     string(payload),
	}, nil
}

func pastTense(decision string) string {
	if decision == approvals.DecisionApprove {
		return "approved"
	}
	return "rejected"
}

// memoryThought is the step's one-line account of what the human did. A question
// says what was answered, or that it was declined; an approval reads exactly as
// it did before questions.
func memoryThought(d *approvals.Decision, a *approvals.Approval) string {
	if a.Kind == approvals.KindQuestion {
		if d.Decision == approvals.DecisionAnswer && d.Answer != nil {
			parts := append([]string{}, d.Answer.ChoiceLabels...)
			if d.Answer.Text != "" {
				parts = append(parts, fmt.Sprintf("%q", d.Answer.Text))
			}
			return fmt.Sprintf("A human answered the question %q: %s.", a.Title, strings.Join(parts, "; "))
		}
		return fmt.Sprintf("A human declined to answer the question %q.", a.Title)
	}
	return fmt.Sprintf("A human %s the approval request %q.", pastTense(d.Decision), a.Title)
}
