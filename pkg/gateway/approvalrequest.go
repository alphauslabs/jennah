package gateway

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// ErrApprovalNotConfigured means that a policy holds a call but nobody can be
// asked: it names no approvers, or one that the enterprise cannot ask.
var ErrApprovalNotConfigured = errors.New("the policy has no approvers who can be asked")

// ApprovalRequester asks the approvers of a policy about a held tool call.
type ApprovalRequester interface {
	// RequestApproval creates the approval, or returns the one that a concurrent
	// request created. It does not wait for the approvers to be notified.
	RequestApproval(ctx context.Context, req ApprovalRequest) (*approvals.Approval, error)
}

// ApprovalRequest is one held tool call and the policy terms it is held under.
type ApprovalRequest struct {
	Caller   *authctx.Identity
	PolicyID string
	Terms    gatewaystore.ApprovalTerms
	// Digest identifies the call, the caller, and the terms.
	Digest string
	// PreviousID is the newest approval with the same digest, empty when there is
	// none.
	PreviousID string

	Host      string
	Path      string
	Tool      string
	Arguments json.RawMessage
}
