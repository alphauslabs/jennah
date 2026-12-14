package services

import (
	"os"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/entitlements"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-human-approvals §11.9b — the two approval ceilings on either side of the
// report-only switch.
//
// WHY THESE EXIST WHILE BOTH LIMITS ARE REPORT-ONLY. The refusal path is
// unreachable in a normal run today, so without a test that drives the switch it
// would ship never having executed, and the flip in rollout.md §6 would be the
// first time anyone found out whether it works. The point of shipping report-only
// is that the flip is a small reviewable step; that is only true if the enforcing
// behavior is already proven.
//
// These exercise the shared seam (checkCeiling / checkCeilingN) with the real
// catalog's numbers rather than the handler, because ApprovalStore is a concrete
// Spanner type. What is handler-specific — that the check runs BEFORE the row is
// written — is guarded separately at the bottom of this file.

var approvalLimits = []struct {
	name  string
	lim   entitlements.Limit
	maxOf func(entitlements.Entitlements) int64
}{
	{"pending approvals", entitlements.LimitPendingApprovals,
		func(e entitlements.Entitlements) int64 { return e.MaxPendingApprovals }},
	{"approval notifications", entitlements.LimitApprovalNotifications,
		func(e entitlements.Entitlements) int64 { return e.MaxApprovalNotificationsPerMonth }},
}

// Once enforcing, an enterprise at either ceiling is refused with
// ResourceExhausted, and one below it is admitted.
func TestApprovalCeilingsRefuseWhenEnforcing(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)

	for _, l := range approvalLimits {
		t.Run(l.name, func(t *testing.T) {
			max := l.maxOf(ent)
			if max <= 0 {
				t.Fatalf("the base tier declares no %s ceiling (%d); this test needs a finite one", l.name, max)
			}
			if err := checkCeiling(ctx, l.lim, l.maxOf, countStub(max-1), l.name); err != nil {
				t.Fatalf("one below the ceiling was refused: %v", err)
			}
			for _, current := range []int64{max, max + 1, max + 100} {
				err := checkCeiling(ctx, l.lim, l.maxOf, countStub(current), l.name)
				if got := status.Code(err); got != codes.ResourceExhausted {
					t.Fatalf("count %d of %d: want ResourceExhausted, got %v (err=%v)", current, max, got, err)
				}
			}
		})
	}
}

// THE ONE THAT MATTERS FOR NOTIFICATIONS. A creation sends one message per
// approver, so the ceiling is weighed against the WHOLE batch. Checking room for
// one more would let a request with ten approvers land nine messages past the
// ceiling — and worse, it would send some of them before discovering it, leaving
// an approval whose approvers were partly asked.
//
// This is why checkNotificationCeiling calls checkCeilingN rather than
// checkCeiling.
func TestNotificationCeilingWeighsTheWholeBatch(t *testing.T) {
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)
	max := ent.MaxApprovalNotificationsPerMonth
	maxOf := func(e entitlements.Entitlements) int64 { return e.MaxApprovalNotificationsPerMonth }
	if max <= 2 {
		t.Fatalf("the base tier's notification ceiling (%d) is too small for this test", max)
	}

	// Nothing sent yet, and a batch that exactly fills the month is admitted.
	if err := checkCeilingN(ctx, entitlements.LimitApprovalNotifications, maxOf,
		countStub(0), max, "approval notifications this month"); err != nil {
		t.Fatalf("a batch filling the ceiling exactly was refused: %v", err)
	}
	// One more approver on the same request, and the whole request is refused —
	// even though every individual message would have fitted.
	err := checkCeilingN(ctx, entitlements.LimitApprovalNotifications, maxOf,
		countStub(0), max+1, "approval notifications this month")
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a batch exceeding the ceiling was admitted: %v", err)
	}
	// The same, near the end of a month: 3 approvers with 2 messages of headroom.
	err = checkCeilingN(ctx, entitlements.LimitApprovalNotifications, maxOf,
		countStub(max-2), 3, "approval notifications this month")
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a batch crossing the ceiling mid-month was admitted: %v", err)
	}
	// Exactly the headroom left is still allowed.
	if err := checkCeilingN(ctx, entitlements.LimitApprovalNotifications, maxOf,
		countStub(max-2), 2, "approval notifications this month"); err != nil {
		t.Fatalf("a batch fitting the remaining headroom was refused: %v", err)
	}
}

// While report-only, the same over-ceiling call is admitted: the would-be refusal
// is recorded, not applied. Both approval limits ship this way, because their tier
// values are marked UNDECIDED in the catalog and no production distribution has
// been measured.
func TestApprovalCeilingsAreReportOnlyToday(t *testing.T) {
	setCeilingEnforced(t, false)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)

	for _, l := range approvalLimits {
		t.Run(l.name, func(t *testing.T) {
			max := l.maxOf(ent)
			for _, current := range []int64{max, max + 1, max + 1000} {
				if err := checkCeiling(ctx, l.lim, l.maxOf, countStub(current), l.name); err != nil {
					t.Fatalf("report-only must admit (count=%d of %d), got %v", current, max, err)
				}
			}
		})
	}
	// And the real switch agrees. When this fails, someone flipped a limit: that is
	// rollout.md §6, and it needs the notification undercount closed first.
	for _, l := range approvalLimits {
		if entitlements.Enforced(l.lim) {
			t.Errorf("limit %s is enforcing, but its tier values are unmeasured placeholders (rollout.md §5-6)", l.lim)
		}
	}
}

// A refused creation must leave NOTHING behind: no approval row, and no message
// sent. The spec states it as one requirement because the halves fail together —
// an approval created and then refused would be an unanswerable question in the
// enterprise's list, and a message sent past the ceiling is the abuse the ceiling
// exists to stop.
//
// WHY A SOURCE SCAN. The property is an ORDERING inside CreateApproval, and the
// defect is an absence: someone moves the ceiling check below the store call, or
// after the inline delivery, and every behavioral test still passes because the
// limits are report-only and nothing is refused in a normal run.
func TestApprovalCeilingsAreCheckedBeforeAnythingIsWritten(t *testing.T) {
	src, err := os.ReadFile("approval.go")
	if err != nil {
		t.Fatalf("read approval.go: %v", err)
	}
	body := string(src)
	create := body[strings.Index(body, "func (s *approvalService) CreateApproval"):]
	if i := strings.Index(create[1:], "\nfunc "); i >= 0 {
		create = create[:i+1]
	}

	ceiling := strings.Index(create, "checkApprovalCeilings")
	write := strings.Index(create, "st.Create(ctx")
	deliver := strings.Index(create, "deliverInline")
	switch {
	case ceiling < 0:
		t.Fatal("CreateApproval no longer consults the approval ceilings")
	case write < 0:
		t.Fatal("could not find the store create in CreateApproval; this guard needs updating")
	case deliver < 0:
		t.Fatal("could not find the inline delivery in CreateApproval; this guard needs updating")
	case ceiling > write:
		t.Error("the ceiling check runs AFTER the approval row is written: a refusal would " +
			"leave a partially created approval behind")
	case ceiling > deliver:
		t.Error("the ceiling check runs AFTER notifications are sent: the notification ceiling " +
			"would be counted only once the mail it bounds had already gone out")
	}
}

// add-approval-questions: a question IS an approval to the ceilings, with no code
// of its own. The store's pending count is kind-agnostic (an emulator test in
// internal/approvals proves a pending question is counted), and this pins the
// handler half: the ceiling check sits at the top level of CreateApproval, not
// inside any branch that a kind could steer around.
func TestQuestionsCountAgainstTheApprovalCeilings(t *testing.T) {
	src, err := os.ReadFile("approval.go")
	if err != nil {
		t.Fatalf("read approval.go: %v", err)
	}
	body := string(src)
	create := body[strings.Index(body, "func (s *approvalService) CreateApproval"):]
	if i := strings.Index(create[1:], "\nfunc "); i >= 0 {
		create = create[:i+1]
	}
	if !strings.Contains(create, "\n\tif err := s.checkApprovalCeilings(") {
		t.Fatal("the ceiling check in CreateApproval is not an unconditional top-level statement; " +
			"a question must be counted exactly as an approval is")
	}

	// And at the seam, a pending ceiling that is reached refuses whatever is being
	// created. Nothing the kind changes reaches checkCeiling.
	setCeilingEnforced(t, true)
	ctx := trialTierCtx(t)
	ent, _ := entitlements.For(entitlements.TierTrial)
	maxOf := func(e entitlements.Entitlements) int64 { return e.MaxPendingApprovals }
	err = checkCeiling(ctx, entitlements.LimitPendingApprovals, maxOf, countStub(ent.MaxPendingApprovals), "pending approvals")
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a question at the pending ceiling was admitted: %v", err)
	}
}
