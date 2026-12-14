package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fix-approvals-cognition-error-text: APPROVAL, FORMATION AND FORMATION-MODEL
// REFUSALS NAME NOTHING INTERNAL TO THE PLATFORM.
//
// These handlers forward the approvals and cognition packages' error text, so a
// caller used to see `approvals: ...` or `cognition: ...`, and a formation model
// with a bad thinking_level was refused naming the server config key
// generativeThinking.

var internalNames = []string{"approvals:", "cognition:", "generativeThinking", "generativeMaxOutputTokens"}

func wantNoInternalNames(t *testing.T, name string, err error, code codes.Code) string {
	t.Helper()
	st := status.Convert(err)
	if st.Code() != code {
		t.Fatalf("%s: code = %v (%v), want %v", name, st.Code(), err, code)
	}
	for _, bad := range internalNames {
		if strings.Contains(st.Message(), bad) {
			t.Errorf("%s: message %q contains %q", name, st.Message(), bad)
		}
	}
	return st.Message()
}

func TestApprovalCognitionErrorText_QuorumMismatch(t *testing.T) {
	ctx := authctx.With(context.Background(), &authctx.Identity{EnterpriseID: "ent-1", UserID: "u-1"})
	svc := &approvalService{appdata: &app.Data{Config: app.Config{}, ApprovalStore: approvals.New(nil)}}
	_, err := svc.CreateApproval(ctx, &approvalpb.CreateApprovalRequest{
		Title: "Ship?", RequestKey: "k1", Quorum: approvalpb.Quorum_QUORUM_ANY_ONE, RequiredApprovals: 2,
		Approvers: []*approvalpb.ApproverSpec{{Email: "a@example.com"}, {Email: "b@example.com"}},
	})
	msg := wantNoInternalNames(t, "quorum mismatch", err, codes.InvalidArgument)
	if !strings.Contains(msg, "required_approvals") {
		t.Errorf("quorum mismatch: message %q does not explain the disagreement", msg)
	}
}

// The model errors byoFormationError quotes as detail: the provider's message is
// the caller's own and stays; the package prefix in front of it goes.
func TestApprovalCognitionErrorText_BYOModelErrors(t *testing.T) {
	r := &byoRoute{endpoint: cognition.Endpoint{Provider: cognition.ProviderBedrock, AWSRegion: "us-east-1", Model: "m"}}
	for _, c := range []struct {
		sentinel error
		code     codes.Code
	}{
		{cognition.ErrModelAccessDenied, codes.FailedPrecondition},
		{cognition.ErrModelRejected, codes.FailedPrecondition},
		{cognition.ErrModelRefused, codes.FailedPrecondition},
		{cognition.ErrModelUnavailable, codes.Unavailable},
	} {
		mapped, ok := byoFormationError(fmt.Errorf("%w: provider says no", c.sentinel), r)
		if !ok {
			t.Fatalf("%v: not mapped", c.sentinel)
		}
		msg := wantNoInternalNames(t, c.sentinel.Error(), mapped, c.code)
		if !strings.Contains(msg, "provider says no") {
			t.Errorf("%v: message %q dropped the provider's own detail", c.sentinel, msg)
		}
	}
}

func TestApprovalCognitionErrorText_FormationModel(t *testing.T) {
	a := newModelAdmin(t, authstore.RoleRoot, &scriptedModel{
		answers: []string{usableProbe, ""},
		errs:    []error{nil, fmt.Errorf("%w: AccessDenied", cognition.ErrModelAccessDenied)},
	})
	s := a.fx.memory

	badThinking := bedrockRequest("m")
	badThinking.Model.ThinkingLevel = "enormous"
	_, err := s.SetFormationModel(a.ctx, badThinking)
	if msg := wantNoInternalNames(t, "bad thinking_level", err, codes.InvalidArgument); !strings.Contains(msg, "thinking_level") {
		t.Errorf("bad thinking_level: message %q does not name thinking_level", msg)
	}

	if _, err := s.PrepareFormationModel(a.ctx, prepareBedrock); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFormationModel(a.ctx, bedrockRequest("first-model")); err != nil {
		t.Fatalf("first set: %v", err)
	}
	// The second probe call fails with a model error, quoted as the check's detail.
	_, err = s.SetFormationModel(a.ctx, bedrockRequest("second-model"))
	wantNoInternalNames(t, "failed probe", err, codes.FailedPrecondition)
}

func TestApprovalCognitionErrorText_FormationBounds(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	turns := make([]*agentpb.ConversationTurn, cognition.DefaultLimits().MaxTurns+1)
	for i := range turns {
		turns[i] = &agentpb.ConversationTurn{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "hi"}
	}
	_, err := fx.memory.FormMemory(fx.caller, &agentpb.FormMemoryRequest{ScopeId: fx.scopeID, FormationKey: "fk-many", Turns: turns})
	wantNoInternalNames(t, "too many turns", err, codes.InvalidArgument)
}

func TestApprovalCognitionErrorText_EmptyFormation(t *testing.T) {
	fx := newTokenFixture(t, &scriptedModel{})
	_, err := fx.memory.FormMemory(fx.caller, &agentpb.FormMemoryRequest{ScopeId: fx.scopeID, FormationKey: "fk-empty"})
	wantNoInternalNames(t, "no turns", err, codes.InvalidArgument)
}
