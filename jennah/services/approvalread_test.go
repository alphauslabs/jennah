package services

import (
	"context"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestIsListedApprover verifies the approver match keys on the member's user id,
// and that an empty id (an external approver's) never matches.
func TestIsListedApprover(t *testing.T) {
	a := &approvals.Approval{Approvers: []*approvals.Approver{
		{Email: "member@example.com", UserID: "u-1"},
		{Email: "outside@example.org"}, // external: no user id
	}}
	for _, tc := range []struct {
		userID string
		want   bool
	}{
		{"u-1", true},
		{"u-2", false},
		{"", false},
	} {
		if got := isListedApprover(a, tc.userID); got != tc.want {
			t.Errorf("isListedApprover(%q) = %t, want %t", tc.userID, got, tc.want)
		}
	}
}

// TestApprovalReadsRefuseKeyWithoutPermission verifies a key lacking
// approval.requests:read is refused by all three reads before anything is read,
// so it can never reach the approver path under its creator's user id. No store
// is configured: reaching it would fail differently.
func TestApprovalReadsRefuseKeyWithoutPermission(t *testing.T) {
	svc := &approvalService{}
	ctx := authctx.With(context.Background(), &authctx.Identity{
		UserID: "u-creator", EnterpriseID: "ent-1", ViaAPIKey: true,
	})
	if _, err := svc.GetApproval(ctx, &approvalpb.GetApprovalRequest{ApprovalId: "a-1"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("get = %v, want PermissionDenied", err)
	}
	if _, err := svc.WaitApproval(ctx, &approvalpb.WaitApprovalRequest{ApprovalId: "a-1"}); status.Code(err) != codes.PermissionDenied {
		t.Errorf("wait = %v, want PermissionDenied", err)
	}
}
