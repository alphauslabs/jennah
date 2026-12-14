package mcpsurface

// The approval tools (rebuild-mcp-surface): list_approvals and get_approval read
// requests and their decisions, which are Jennah's record of what people decided;
// request_approval puts a question to the humans the server's operator configured,
// and is published only when approvers are configured.
//
// WHO IS ASKED IS CONFIGURATION. The approver set,
// the quorum rule and the lifetime come from what a human wrote into the host's
// configuration, and no tool can name, add or remove an approver or change the
// rule. A prompt injected into the conversation can therefore change what an
// approval SAYS, which the approver reads before deciding, and nothing about who
// decides it or how.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/types/known/structpb"
)

// --- request ----------------------------------------------------------------

type RequestApprovalInput struct {
	Title   string         `json:"title" jsonschema:"a short name for the action, as the approver will see it"`
	Summary string         `json:"summary" jsonschema:"what you intend to do and why, in markdown; the approver decides on this"`
	Payload map[string]any `json:"payload,omitempty" jsonschema:"the action's exact parameters, such as an amount or a target, shown to the approver alongside the summary"`
}

type RequestApprovalOutput struct {
	ApprovalID string `json:"approvalId" jsonschema:"pass this to get_approval to learn the decision"`
	Status     string `json:"status" jsonschema:"pending until a person decides"`
	ExpiresAt  string `json:"expiresAt,omitempty" jsonschema:"when the request stops being answerable; unanswered by then means no"`
	Note       string `json:"note" jsonschema:"how to read this result"`
}

// requestKeyPrefix identifies request keys minted by this surface.
const requestKeyPrefix = "mcp-"

// RequestKey derives an approval's request key from the configured policy and
// the submitted content, and from nothing else: no timestamp, counter or session.
// The platform answers a repeated key with the first approval, so a retried call
// asks once, and any change to who is asked, how it is decided, or what is asked
// is a different request.
func RequestKey(cfg Config, title, summary string, payload map[string]any) (string, error) {
	approvers := append([]string(nil), cfg.Approvers...)
	for i := range approvers {
		approvers[i] = strings.ToLower(strings.TrimSpace(approvers[i]))
	}
	sort.Strings(approvers)
	// encoding/json writes map keys in sorted order, so equal payloads encode to
	// equal bytes however they were built.
	pj, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("payload is not representable as JSON: %w", err)
	}
	h := sha256.New()
	write := func(s string) { fmt.Fprintf(h, "%d:%s|", len(s), s) }
	write("v1")
	write(cfg.Memory)
	write(strings.Join(approvers, ","))
	write(cfg.Quorum.String())
	write(cfg.ApprovalTTL.String())
	write(title)
	write(summary)
	write(string(pj))
	return requestKeyPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

func (s *surface) requestApproval(ctx context.Context, _ *mcp.CallToolRequest, in RequestApprovalInput) (*mcp.CallToolResult, RequestApprovalOutput, error) {
	title := strings.TrimSpace(in.Title)
	summary := strings.TrimSpace(in.Summary)
	if title == "" || summary == "" {
		return nil, RequestApprovalOutput{}, fmt.Errorf("title and summary are required: the approver decides on them")
	}
	key, err := RequestKey(s.cfg, title, summary, in.Payload)
	if err != nil {
		return nil, RequestApprovalOutput{}, err
	}
	req := &approvalpb.CreateApprovalRequest{
		RequestKey: key,
		AgentId:    s.approvalAgent(ctx),
		Title:      title,
		Summary:    summary,
		Quorum:     s.cfg.Quorum,
	}
	if req.Quorum == approvalpb.Quorum_QUORUM_UNSPECIFIED {
		req.Quorum = approvalpb.Quorum_QUORUM_ANY_ONE
	}
	if s.cfg.ApprovalTTL > 0 {
		req.TtlSeconds = int32(s.cfg.ApprovalTTL.Seconds())
	}
	if len(in.Payload) > 0 {
		p, err := structpb.NewStruct(in.Payload)
		if err != nil {
			return nil, RequestApprovalOutput{}, fmt.Errorf("payload is not representable: %w", err)
		}
		req.Payload = p
	}
	for _, a := range s.cfg.Approvers {
		req.Approvers = append(req.Approvers, &approvalpb.ApproverSpec{
			Email: strings.TrimSpace(a), Channel: approvalpb.ApproverChannel_APPROVER_CHANNEL_EMAIL,
		})
	}

	a, err := s.b.CreateApproval(ctx, req)
	if err != nil {
		return nil, RequestApprovalOutput{}, toolError("request approval", err)
	}
	out := RequestApprovalOutput{
		ApprovalID: a.GetApprovalId(),
		Status:     approvalStatusLabel(a.GetStatus()),
		ExpiresAt:  formatTimestamp(a.GetExpiresAt()),
	}
	if a.GetStatus() == approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING {
		out.Note = "Sent. Not approved yet: do not take the action until " + ToolGetApproval + " reports approved."
	} else {
		out.Note = "This exact request was made before and has been decided; see the status. Take the action only if it is approved."
	}
	return nil, out, nil
}

// approvalAgent is the agent an approval is raised against: the configured
// memory scope when it is an agent workspace, else none. A subject scope is not an
// agent, and the platform refuses one as an approval's agent.
func (s *surface) approvalAgent(ctx context.Context) string {
	if s.cfg.Memory == "" {
		return ""
	}
	sc, err := s.b.GetScope(ctx, s.cfg.Memory)
	if err != nil || sc.GetKind() != agentpb.ScopeKind_SCOPE_KIND_AGENT {
		return ""
	}
	return s.cfg.Memory
}

// --- read -------------------------------------------------------------------

type GetApprovalInput struct {
	ApprovalID string `json:"approvalId" jsonschema:"the approval's id, as request_approval or list_approvals gave it"`
}

type ApprovalApprover struct {
	Email    string `json:"email" jsonschema:"who the request was put to"`
	Reached  string `json:"reached" jsonschema:"whether the notification reached them: delivered, failed, or pending"`
	Answered bool   `json:"answered" jsonschema:"true once they decided"`
}

type ApprovalDecision struct {
	Approver  string `json:"approver" jsonschema:"who decided"`
	Decision  string `json:"decision" jsonschema:"approve, reject, or answer"`
	Comment   string `json:"comment,omitempty" jsonschema:"what they said, if anything"`
	DecidedAt string `json:"decidedAt" jsonschema:"when they decided"`
	Via       string `json:"via" jsonschema:"emailed link or signed in"`
}

type GetApprovalOutput struct {
	ApprovalID string             `json:"approvalId"`
	Title      string             `json:"title"`
	Summary    string             `json:"summary" jsonschema:"what was asked, as the approver saw it"`
	Status     string             `json:"status" jsonschema:"pending, approved, rejected, expired, cancelled, or answered; only approved permits a gated action"`
	Agent      string             `json:"agent,omitempty" jsonschema:"the agent the request was raised for, if any"`
	CreatedAt  string             `json:"createdAt"`
	ExpiresAt  string             `json:"expiresAt,omitempty"`
	DecidedAt  string             `json:"decidedAt,omitempty"`
	Approvers  []ApprovalApprover `json:"approvers"`
	Decisions  []ApprovalDecision `json:"decisions" jsonschema:"each recorded decision, in the order they were made"`
	Note       string             `json:"note" jsonschema:"what this status permits"`
}

// getApproval reads one approval and its decisions. It never waits: the
// platform's wait is a long poll a host would cancel, and the right move while a
// person has not decided is to say so.
func (s *surface) getApproval(ctx context.Context, _ *mcp.CallToolRequest, in GetApprovalInput) (*mcp.CallToolResult, GetApprovalOutput, error) {
	id := strings.TrimSpace(in.ApprovalID)
	if id == "" {
		return nil, GetApprovalOutput{}, fmt.Errorf("approvalId is required")
	}
	r, err := s.b.GetApproval(ctx, id)
	if err != nil {
		return nil, GetApprovalOutput{}, toolError("get approval", err)
	}
	a := r.GetApproval()
	emails := map[string]string{}
	out := GetApprovalOutput{
		ApprovalID: a.GetApprovalId(),
		Title:      a.GetTitle(),
		Summary:    a.GetSummary(),
		Status:     approvalStatusLabel(a.GetStatus()),
		Agent:      a.GetAgentId(),
		CreatedAt:  formatTimestamp(a.GetCreatedAt()),
		ExpiresAt:  formatTimestamp(a.GetExpiresAt()),
		DecidedAt:  formatTimestamp(a.GetDecidedAt()),
		Approvers:  []ApprovalApprover{},
		Decisions:  make([]ApprovalDecision, 0, len(r.GetDecisions())),
	}
	for _, ap := range a.GetApprovers() {
		emails[ap.GetApproverId()] = ap.GetEmail()
		out.Approvers = append(out.Approvers, ApprovalApprover{Email: ap.GetEmail(), Reached: deliveryLabel(ap.GetDeliveryState()), Answered: ap.GetDecided()})
	}
	for _, d := range r.GetDecisions() {
		dec := "reject"
		switch d.GetDecision() {
		case approvalpb.DecisionValue_DECISION_VALUE_APPROVE:
			dec = "approve"
		case approvalpb.DecisionValue_DECISION_VALUE_ANSWER:
			dec = "answer"
		}
		via := "signed in"
		if d.GetViaToken() {
			via = "emailed link"
		}
		out.Decisions = append(out.Decisions, ApprovalDecision{
			Approver: emails[d.GetApproverId()], Decision: dec, Comment: d.GetComment(),
			DecidedAt: formatTimestamp(d.GetDecidedAt()), Via: via,
		})
	}
	switch a.GetStatus() {
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED:
		out.Note = "Approved: a gated action may be taken exactly as it was described."
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING:
		out.Note = "Waiting on a person. Do not take the gated action; tell the user it is pending approval."
	default:
		out.Note = "Not approved. Do not take the gated action."
	}
	return nil, out, nil
}

// listApprovalsMax caps one page of list_approvals.
const listApprovalsMax = 50

type ListApprovalsInput struct {
	Status    string `json:"status,omitempty" jsonschema:"only approvals in this status: pending, approved, rejected, expired, cancelled, or answered"`
	PageToken string `json:"pageToken,omitempty" jsonschema:"the nextPageToken of an earlier call, for older approvals"`
}

type ApprovalSummary struct {
	ApprovalID string `json:"approvalId"`
	Title      string `json:"title"`
	Status     string `json:"status"`
	Agent      string `json:"agent,omitempty"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt,omitempty"`
}

type ListApprovalsOutput struct {
	Approvals     []ApprovalSummary `json:"approvals" jsonschema:"newest first"`
	NextPageToken string            `json:"nextPageToken,omitempty" jsonschema:"set when older approvals remain; pass it back for the next page"`
}

func (s *surface) listApprovals(ctx context.Context, _ *mcp.CallToolRequest, in ListApprovalsInput) (*mcp.CallToolResult, ListApprovalsOutput, error) {
	req := &approvalpb.ListApprovalsRequest{PageSize: listApprovalsMax, PageToken: strings.TrimSpace(in.PageToken)}
	if v := strings.TrimSpace(in.Status); v != "" {
		st, ok := approvalStatusOf(v)
		if !ok {
			return nil, ListApprovalsOutput{}, fmt.Errorf("status %q is not one of pending, approved, rejected, expired, cancelled, answered", v)
		}
		req.Status = st
	}
	r, err := s.b.ListApprovals(ctx, req)
	if err != nil {
		return nil, ListApprovalsOutput{}, toolError("list approvals", err)
	}
	out := ListApprovalsOutput{Approvals: make([]ApprovalSummary, 0, len(r.GetApprovals())), NextPageToken: r.GetNextPageToken()}
	for _, a := range r.GetApprovals() {
		out.Approvals = append(out.Approvals, ApprovalSummary{
			ApprovalID: a.GetApprovalId(), Title: a.GetTitle(), Status: approvalStatusLabel(a.GetStatus()),
			Agent: a.GetAgentId(), CreatedAt: formatTimestamp(a.GetCreatedAt()), ExpiresAt: formatTimestamp(a.GetExpiresAt()),
		})
	}
	return nil, out, nil
}

func approvalStatusOf(s string) (approvalpb.ApprovalStatus, bool) {
	for _, st := range []approvalpb.ApprovalStatus{
		approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING, approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED,
		approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED, approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED,
		approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED, approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED,
	} {
		if approvalStatusLabel(st) == strings.ToLower(s) {
			return st, true
		}
	}
	return 0, false
}

func deliveryLabel(st approvalpb.DeliveryState) string {
	switch st {
	case approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED:
		return "delivered"
	case approvalpb.DeliveryState_DELIVERY_STATE_FAILED:
		return "failed"
	}
	return "pending"
}

func approvalStatusLabel(st approvalpb.ApprovalStatus) string {
	switch st {
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING:
		return "pending"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_APPROVED:
		return "approved"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_REJECTED:
		return "rejected"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_EXPIRED:
		return "expired"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_CANCELLED:
		return "cancelled"
	case approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED:
		return "answered"
	}
	return "unknown"
}
