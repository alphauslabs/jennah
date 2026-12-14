package services

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestApprovalErrorInvalidRequest verifies a creation refused for its own
// content reaches the caller as INVALID_ARGUMENT carrying the reason, even when
// wrapped, rather than falling through to INTERNAL.
func TestApprovalErrorInvalidRequest(t *testing.T) {
	err := fmt.Errorf("create: %w", &approvals.InvalidRequestError{Reason: "26 approvers exceeds the per-approval cap of 25"})
	s, _ := status.FromError(approvalError(err))
	if s.Code() != codes.InvalidArgument {
		t.Fatalf("code = %v, want InvalidArgument", s.Code())
	}
	if !strings.Contains(s.Message(), "cap of 25") {
		t.Errorf("message = %q, want the reason", s.Message())
	}
	// The ErrorInfo reason a client keys on to tell an invalid request (or answer)
	// apart from an already-decided one, which also arrives as a bad request.
	var reason string
	for _, d := range s.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok {
			reason = info.GetReason()
		}
	}
	if reason != ReasonApprovalInvalid {
		t.Errorf("reason = %q, want %q", reason, ReasonApprovalInvalid)
	}
}

// Every refusal questions add maps to a typed code: shape and answer validation
// to INVALID_ARGUMENT, an unresolvable stored pair to FAILED_PRECONDITION.
func TestApprovalErrorQuestionRefusals(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want codes.Code
	}{
		{&approvals.InvalidRequestError{Reason: "choice \"z\" was not offered by this question"}, codes.InvalidArgument},
		{&approvals.InvalidRequestError{Reason: "a question does not accept the decision APPROVE"}, codes.InvalidArgument},
		{&approvals.InvalidRequestError{Reason: "kind QUESTION does not accept quorum ALL"}, codes.InvalidArgument},
		{fmt.Errorf("decide: %w", approvals.ErrKindRuleMismatch), codes.FailedPrecondition},
	} {
		if got := status.Code(approvalError(tc.err)); got != tc.want {
			t.Errorf("approvalError(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
