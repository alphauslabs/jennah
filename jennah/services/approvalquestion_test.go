package services

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The release gate refuses creating a question while it is off, and only that.
// The store has no database behind it: the request is missing its request key,
// which the store refuses before any read, so passing the gate shows up as
// InvalidArgument and being stopped by it as FailedPrecondition.
func TestQuestionCreationIsGatedBySwitch(t *testing.T) {
	ctx := authctx.With(context.Background(), &authctx.Identity{EnterpriseID: "ent-1", UserID: "u-1"})
	req := &approvalpb.CreateApprovalRequest{
		Title:     "Which plan?",
		Kind:      approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION,
		Question:  &approvalpb.Question{Choices: []*approvalpb.QuestionChoice{{Id: "a", Label: "A"}}},
		Approvers: []*approvalpb.ApproverSpec{{Email: "a@example.com"}},
	}
	for _, tc := range []struct {
		name    string
		cfg     *app.Config
		want    codes.Code
		message string
	}{
		{"absent block", &app.Config{}, codes.FailedPrecondition, "not enabled"},
		{"off", &app.Config{Approvals: &app.ApprovalsConfig{QuestionsEnabled: false}}, codes.FailedPrecondition, "not enabled"},
		{"on", &app.Config{Approvals: &app.ApprovalsConfig{QuestionsEnabled: true}}, codes.InvalidArgument, "request_key"},
	} {
		svc := &approvalService{appdata: &app.Data{Config: *tc.cfg, ApprovalStore: approvals.New(nil)}}
		_, err := svc.CreateApproval(ctx, req)
		s, _ := status.FromError(err)
		if s.Code() != tc.want || !strings.Contains(s.Message(), tc.message) {
			t.Errorf("%s: CreateApproval = %v %q, want %v mentioning %q", tc.name, s.Code(), s.Message(), tc.want, tc.message)
		}
	}

	// An approval is not gated: with the switch off it reaches the store's own
	// validation, exactly as before.
	svc := &approvalService{appdata: &app.Data{Config: app.Config{}, ApprovalStore: approvals.New(nil)}}
	ap := &approvalpb.CreateApprovalRequest{Title: "Ship?", Quorum: approvalpb.Quorum_QUORUM_ANY_ONE,
		Approvers: []*approvalpb.ApproverSpec{{Email: "a@example.com"}}}
	if _, err := svc.CreateApproval(ctx, ap); status.Code(err) != codes.InvalidArgument {
		t.Errorf("approval with the switch off = %v, want InvalidArgument from the store", err)
	}
}

func TestQuestionConversions(t *testing.T) {
	// Kind: unspecified is left for the store's default; unknown is refused.
	if k, err := kindFromProto(approvalpb.ApprovalKind_APPROVAL_KIND_UNSPECIFIED); err != nil || k != "" {
		t.Errorf("kind UNSPECIFIED = (%q, %v)", k, err)
	}
	if k, err := kindFromProto(approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION); err != nil || k != approvals.KindQuestion {
		t.Errorf("kind QUESTION = (%q, %v)", k, err)
	}
	if _, err := kindFromProto(approvalpb.ApprovalKind(99)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("unknown kind = %v, want InvalidArgument", err)
	}
	if kindToProto("POLL") != approvalpb.ApprovalKind_APPROVAL_KIND_UNSPECIFIED {
		t.Error("an unrecognized stored kind was reported as a known one")
	}

	// Quorum: a question may leave it unset; an approval may not.
	if q, err := quorumFromProto(approvalpb.Quorum_QUORUM_UNSPECIFIED, approvals.KindQuestion); err != nil || q != "" {
		t.Errorf("question with no rule = (%q, %v), want the store to choose", q, err)
	}
	for _, kind := range []string{"", approvals.KindApproval} {
		if _, err := quorumFromProto(approvalpb.Quorum_QUORUM_UNSPECIFIED, kind); status.Code(err) != codes.InvalidArgument {
			t.Errorf("approval (kind %q) with no rule = %v, want InvalidArgument", kind, err)
		}
	}
	if q, _ := quorumFromProto(approvalpb.Quorum_QUORUM_FIRST_ANSWER, approvals.KindQuestion); q != approvals.QuorumFirstAnswer {
		t.Errorf("FIRST_ANSWER converted to %q", q)
	}
	if quorumToProto(approvals.QuorumFirstAnswer) != approvalpb.Quorum_QUORUM_FIRST_ANSWER {
		t.Error("stored FIRST_ANSWER not reported")
	}

	// On-expire: unspecified is the store's to default by kind.
	if v, err := onExpireFromProto(approvalpb.OnExpire_ON_EXPIRE_UNSPECIFIED); err != nil || v != "" {
		t.Errorf("on_expire UNSPECIFIED = (%q, %v)", v, err)
	}

	// Status and decision, both directions.
	if approvalStatusToProto(approvals.StatusAnswered) != approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED ||
		approvalStatusFromProto(approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED) != approvals.StatusAnswered {
		t.Error("ANSWERED does not round-trip")
	}
	if d, err := decisionFromProto(approvalpb.DecisionValue_DECISION_VALUE_ANSWER); err != nil || d != approvals.DecisionAnswer {
		t.Errorf("ANSWER = (%q, %v)", d, err)
	}
	if decisionValueToProto(approvals.DecisionAnswer) != approvalpb.DecisionValue_DECISION_VALUE_ANSWER {
		t.Error("stored ANSWER not reported")
	}

	// A submitted answer carries only ids and text; labels are the server's.
	in := answerFromProto(&approvalpb.Answer{ChoiceIds: []string{"a"}, ChoiceLabels: []string{"forged"}, Text: "t", ApproverId: "x"})
	if len(in.ChoiceLabels) != 0 || in.ApproverID != "" || in.Text != "t" {
		t.Errorf("submitted answer converted to %+v; only ids and text may be read", in)
	}

	// The approval carries kind, question, and answer on reads.
	at := time.Date(2026, 10, 13, 1, 2, 3, 0, time.UTC)
	p := approvalToProto(&approvals.Approval{
		Kind:     approvals.KindQuestion,
		Quorum:   approvals.QuorumFirstAnswer,
		Question: &approvals.Question{Choices: []approvals.Choice{{ID: "a", Label: "A", Description: "d"}}, AllowFreeText: true},
		Answer:   &approvals.Answer{ChoiceIDs: []string{"a"}, ChoiceLabels: []string{"A"}, Text: "why", ApproverID: "ap-1", AnsweredAt: at},
	}, approvals.StatusAnswered)
	if p.GetKind() != approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION || p.GetStatus() != approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED {
		t.Errorf("kind/status = %v/%v", p.GetKind(), p.GetStatus())
	}
	if c := p.GetQuestion().GetChoices(); len(c) != 1 || c[0].GetDescription() != "d" || !p.GetQuestion().GetAllowFreeText() {
		t.Errorf("question = %v", p.GetQuestion())
	}
	if a := p.GetAnswer(); a.GetText() != "why" || a.GetChoiceLabels()[0] != "A" || a.GetApproverId() != "ap-1" || !a.GetAnsweredAt().AsTime().Equal(at) {
		t.Errorf("answer = %v", a)
	}
	// An approval carries neither.
	if p := approvalToProto(&approvals.Approval{Kind: approvals.KindApproval}, approvals.StatusApproved); p.GetQuestion() != nil || p.GetAnswer() != nil {
		t.Error("an approval carries a question or an answer")
	}
}

// The rendered digest of an approval is pinned to the pre-change value; a
// question's covers its choices, their order, and its flags.
func TestRenderedDigestCoversQuestionsOnly(t *testing.T) {
	p, _ := structpb.NewStruct(map[string]any{"amount": 4200})
	base := func() *approvalpb.DescribeApprovalByTokenResponse {
		return &approvalpb.DescribeApprovalByTokenResponse{
			ApprovalId: "apr-1", EnterpriseName: "Acme", Title: "Refund order 1234", Summary: "full refund",
			Payload: p, ApproverEmail: "dana@acme.example", ExpiresAt: &timestamppb.Timestamp{Seconds: 1786611600},
			Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING, RequiredApprovals: 1, Decidable: true,
		}
	}
	const golden = "f67b88c43f1857f202d2655bc84c5b219f9f30570327af62ccfcbbbde63e2a4b"
	if got := renderedDigest(base()); got != golden {
		t.Errorf("approval rendered digest = %s, want the pre-change %s", got, golden)
	}
	explicit := base()
	explicit.Kind = approvalpb.ApprovalKind_APPROVAL_KIND_APPROVAL
	if got := renderedDigest(explicit); got != golden {
		t.Errorf("an explicit APPROVAL kind moved the rendered digest to %s", got)
	}

	q := func() *approvalpb.DescribeApprovalByTokenResponse {
		r := base()
		r.Kind = approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION
		r.Question = &approvalpb.Question{Choices: []*approvalpb.QuestionChoice{{Id: "a", Label: "A"}, {Id: "b", Label: "B", Description: "d"}}}
		return r
	}
	ref := renderedDigest(q())
	if ref == golden {
		t.Fatal("a question and an approval share a rendered digest")
	}
	for name, mutate := range map[string]func(*approvalpb.DescribeApprovalByTokenResponse){
		"order": func(r *approvalpb.DescribeApprovalByTokenResponse) {
			c := r.Question.Choices
			c[0], c[1] = c[1], c[0]
		},
		"label":       func(r *approvalpb.DescribeApprovalByTokenResponse) { r.Question.Choices[0].Label = "A2" },
		"description": func(r *approvalpb.DescribeApprovalByTokenResponse) { r.Question.Choices[1].Description = "d2" },
		"multi":       func(r *approvalpb.DescribeApprovalByTokenResponse) { r.Question.MultiSelect = true },
		"free text":   func(r *approvalpb.DescribeApprovalByTokenResponse) { r.Question.AllowFreeText = true },
	} {
		r := q()
		mutate(r)
		if renderedDigest(r) == ref {
			t.Errorf("changing the question's %s did not change the rendered digest", name)
		}
	}
	// What moves as others act is not covered, for questions as for approvals.
	moved := q()
	moved.Status, moved.Decidable = approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED, false
	moved.Answer = &approvalpb.Answer{Text: "x"}
	if renderedDigest(moved) != ref {
		t.Error("the rendered digest moved with the outcome; an honest echo would look like a mismatch")
	}
}

// The memory step for an answer carries the labels and the text, and a retried
// write builds the identical step, so it collides on the step id rather than
// appending a second one.
func TestAnswerMemoryStep(t *testing.T) {
	res := &approvals.DecideResult{
		Approval: &approvals.Approval{ApprovalID: "apr-1", AgentID: "agent-1", Kind: approvals.KindQuestion, Title: "Which plan?"},
		Decision: &approvals.Decision{
			DecisionID: "dec-1", ApproverID: "ap-1", ActorUserID: "u-1", Decision: approvals.DecisionAnswer,
			Answer: &approvals.Answer{ChoiceIDs: []string{"a", "c"}, ChoiceLabels: []string{"Canary", "Rollback plan"}, Text: "ship monday"},
		},
		Status: approvals.StatusAnswered,
	}
	step, err := decisionMemoryStep(res)
	if err != nil {
		t.Fatalf("decisionMemoryStep: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(step.ToolOutput), &body); err != nil {
		t.Fatalf("step body: %v", err)
	}
	if got, _ := json.Marshal(body["answer_choices"]); string(got) != `["Canary","Rollback plan"]` {
		t.Errorf("answer_choices = %s, want the labels", got)
	}
	if body["answer_text"] != "ship monday" || body["outcome"] != approvals.StatusAnswered {
		t.Errorf("body = %v", body)
	}
	if !strings.Contains(step.ThoughtProcess, "answered the question") || !strings.Contains(step.ThoughtProcess, "Rollback plan") ||
		!strings.Contains(step.ThoughtProcess, `"ship monday"`) {
		t.Errorf("thought = %q", step.ThoughtProcess)
	}
	again, _ := decisionMemoryStep(res)
	if again.StepID != step.StepID || again.ToolOutput != step.ToolOutput {
		t.Error("a retried write builds a different step; it would append a duplicate")
	}

	// A declined question says so, and an approval's step reads as before.
	res.Decision.Decision, res.Decision.Answer, res.Status = approvals.DecisionReject, nil, approvals.StatusRejected
	if s, _ := decisionMemoryStep(res); !strings.Contains(s.ThoughtProcess, "declined to answer") || strings.Contains(s.ToolOutput, "answer_") {
		t.Errorf("declined step = %q %s", s.ThoughtProcess, s.ToolOutput)
	}
	res.Approval.Kind, res.Decision.Decision = approvals.KindApproval, approvals.DecisionApprove
	if s, _ := decisionMemoryStep(res); s.ThoughtProcess != `A human approved the approval request "Which plan?".` {
		t.Errorf("approval step thought = %q", s.ThoughtProcess)
	}
}
