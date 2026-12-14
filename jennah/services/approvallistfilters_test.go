package services

import (
	"context"
	"strings"
	"testing"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// add-approval-list-filters: the handler's share of the listing filters, which is
// validation, mapping, agent reach in settlement order, and the resume token on the
// wire.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 TEST_SPANNER_DB=... go test ./jennah/services/ -run ApprovalListFilters

// reachKeyCtx is an API key that may read approvals and reaches only the agents
// matching selectors.
func (f *approvalFixture) reachKeyCtx(t *testing.T, selectors ...string) context.Context {
	t.Helper()
	set, err := authz.ParseSelectorSet(authz.NamespaceAgent, selectors)
	if err != nil {
		t.Fatalf("selectors %v: %v", selectors, err)
	}
	ctx := authz.WithPermissions(context.Background(), authz.NewSet(authz.ApprovalRequestsRead))
	ctx = authz.WithSelectors(ctx, authz.AgentGrants(set))
	return authctx.With(ctx, &authctx.Identity{
		UserID: f.userID, EnterpriseID: f.entID, ViaAPIKey: true, Tier: "trial",
	})
}

// storeCreate creates an approval about agentID directly in the store, so the test
// controls the agent without going through the create path's own reach check.
func (f *approvalFixture) storeCreate(t *testing.T, key, agentID string) string {
	t.Helper()
	res, err := f.store.Create(context.Background(), approvals.CreateInput{
		EnterpriseID:   f.entID,
		AgentID:        agentID,
		RequestKey:     key,
		Title:          "Refund order 1234",
		Approvers:      []approvals.ApproverInput{{Email: f.email}},
		Quorum:         approvals.QuorumAnyOne,
		TTL:            time.Hour,
		OnExpire:       approvals.OnExpireDeny,
		CreatedByKeyID: "key-1",
	})
	if err != nil {
		t.Fatalf("create %s: %v", key, err)
	}
	return res.Approval.ApprovalID
}

func TestApprovalListFiltersRefusals(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)

	_, err := f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{
		DecidedAfter: timestamppb.New(time.Now().Add(-time.Hour)),
		Status:       approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING,
	})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("decided_after with PENDING = %v, want InvalidArgument", err)
	}

	_, err = f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{
		RequestKeyPrefix: strings.Repeat("p", 129),
	})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(status.Convert(err).Message(), "request_key_prefix") {
		t.Errorf("129-byte prefix = %v, want InvalidArgument naming request_key_prefix", err)
	}

	// 128 bytes, the column width, is accepted.
	if _, err := f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{
		RequestKeyPrefix: strings.Repeat("p", 128),
	}); err != nil {
		t.Errorf("128-byte prefix: %v", err)
	}
}

func TestApprovalListFiltersReachInSettlementOrder(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	start := time.Now().Add(-time.Hour)

	hidden := f.storeCreate(t, "rc-hidden", "finance.ledger")
	visible := f.storeCreate(t, "rc-visible", "support.bot")
	for _, id := range []string{hidden, visible} {
		if _, err := f.store.Cancel(ctx, f.entID, id); err != nil {
			t.Fatalf("cancel: %v", err)
		}
	}
	kctx := f.reachKeyCtx(t, "support.*")

	// Page size 1: the first page holds only the out-of-reach approval, which is
	// dropped, and the resume token must still move past it.
	res, err := f.svc.ListApprovals(kctx, &approvalpb.ListApprovalsRequest{
		DecidedAfter: timestamppb.New(start), PageSize: 1,
	})
	if err != nil {
		t.Fatalf("ListApprovals: %v", err)
	}
	if len(res.GetApprovals()) != 0 {
		t.Fatalf("first page listed %d approvals, want the out-of-reach one dropped", len(res.GetApprovals()))
	}
	if res.GetResumeToken() == "" || res.GetNextPageToken() != res.GetResumeToken() {
		t.Fatalf("resume=%q next=%q, want equal and set", res.GetResumeToken(), res.GetNextPageToken())
	}
	res, err = f.svc.ListApprovals(kctx, &approvalpb.ListApprovalsRequest{PageToken: res.GetResumeToken(), PageSize: 1})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(res.GetApprovals()) != 1 || res.GetApprovals()[0].GetApprovalId() != visible {
		t.Fatalf("resumed page = %v, want only %s", res.GetApprovals(), visible)
	}
}

func TestApprovalListFiltersResumeTokenOnTheWire(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	f.create(t, "rt-1")

	// An empty settlement page still carries a resume token.
	res, err := f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{
		DecidedAfter: timestamppb.New(time.Now().Add(-time.Hour)),
	})
	if err != nil {
		t.Fatalf("settlement order: %v", err)
	}
	if len(res.GetApprovals()) != 0 || res.GetResumeToken() == "" || res.GetNextPageToken() != "" {
		t.Errorf("empty settlement page: %d approvals, resume=%q next=%q; want none, set, unset",
			len(res.GetApprovals()), res.GetResumeToken(), res.GetNextPageToken())
	}

	// A newest-first page carries none.
	res, err = f.svc.ListApprovals(f.keyCtx(), &approvalpb.ListApprovalsRequest{})
	if err != nil {
		t.Fatalf("newest first: %v", err)
	}
	if len(res.GetApprovals()) != 1 || res.GetResumeToken() != "" {
		t.Errorf("newest-first page: %d approvals, resume=%q; want 1 and unset", len(res.GetApprovals()), res.GetResumeToken())
	}
}
