package services

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/mailer"
)

// fix-delivery-double-send: A BATCH SENDS ONLY WITHIN ITS CLAIM.
//
// A claim holds a row for a fixed time. A batch that kept sending past it sent rows
// another sweeper had claimed again, so sendClaims runs under a budget shorter
// than the hold, with a timeout on each send, and gives back what it did not reach.

const reasonRetry = "Email delivery failed temporarily and will be retried automatically."

// blockingSender holds every send until its context ends, as a throttled or
// unreachable provider does, and counts the sends it was handed.
type blockingSender struct{ calls atomic.Int32 }

func (b *blockingSender) Send(ctx context.Context, _ mailer.Message) error {
	b.calls.Add(1)
	select {
	case <-ctx.Done():
		return mailer.Transientf("test", ctx.Err())
	case <-time.After(3 * time.Second):
		// A bound for the code before the budget existed, so the test fails
		// rather than hangs.
		return mailer.Transientf("test", context.DeadlineExceeded)
	}
}
func (b *blockingSender) Name() string { return "blocking" }

// hungSender never returns and ignores its context, the worst a provider client
// can do. It is released when the test ends.
type hungSender struct{ release chan struct{} }

func (h hungSender) Send(context.Context, mailer.Message) error { <-h.release; return nil }
func (h hungSender) Name() string                               { return "hung" }

func withSendTiming(t *testing.T, budget, timeout time.Duration) {
	t.Helper()
	oldBudget, oldTimeout := sendBudget, sendTimeout
	sendBudget, sendTimeout = budget, timeout
	t.Cleanup(func() { sendBudget, sendTimeout = oldBudget, oldTimeout })
}

// reclaim re-arms an approval's delivery and claims it, as a resend does, and
// returns the claims without sending them.
func reclaim(t *testing.T, f *approvalFixture, approvalID string) []*approvals.Delivery {
	t.Helper()
	ctx := context.Background()
	rearmed, err := f.store.Resend(ctx, f.entID, approvalID, "")
	if err != nil {
		t.Fatalf("Resend: %v", err)
	}
	ids := make([]string, 0, len(rearmed))
	for _, ap := range rearmed {
		ids = append(ids, ap.ApproverID)
	}
	claims, err := f.store.ClaimApproval(ctx, f.entID, approvalID, ids)
	if err != nil || len(claims) != 1 {
		t.Fatalf("ClaimApproval = (%d, %v), want 1", len(claims), err)
	}
	return claims
}

func storedApprover(t *testing.T, f *approvalFixture, approvalID string) *approvals.Approver {
	t.Helper()
	got, err := f.store.Get(context.Background(), f.entID, approvalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return got.Approval.Approvers[0]
}

// Past the budget, sendClaims sends nothing more and gives back the claims it did
// not reach, so the next pass sends them instead of another sweeper doing it late.
func TestApprovalSendClaimsStopsAtTheBudget(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	first := f.create(t, "k-budget-1").GetApprovalId()
	second := f.create(t, "k-budget-2").GetApprovalId()
	t.Cleanup(func() { retire(t, f, first); retire(t, f, second) })

	claims := append(reclaim(t, f, first), reclaim(t, f, second)...)
	withSendTiming(t, 300*time.Millisecond, 10*time.Second)
	blocker := &blockingSender{}
	f.svc.appdata.Mailer = blocker

	start := time.Now()
	f.svc.sendClaims(ctx, claims)
	elapsed := time.Since(start)

	if n := blocker.calls.Load(); n != 1 {
		t.Errorf("the provider was handed %d message(s), want 1: nothing is sent after the budget", n)
	}
	if elapsed > 2*time.Second {
		t.Errorf("sendClaims took %v with a %v budget", elapsed, sendBudget)
	}

	// The one in flight when the budget ended failed temporarily and is retried
	// after the backoff.
	a := storedApprover(t, f, first)
	if a.DeliveryState != approvals.DeliveryPending || a.LastDeliveryError != reasonRetry {
		t.Errorf("attempted row = {state:%s reason:%q}, want PENDING and the retry reason", a.DeliveryState, a.LastDeliveryError)
	}
	if !a.DeliverAfter.After(time.Now()) {
		t.Errorf("attempted row is due at %v; a temporary failure waits for the backoff", a.DeliverAfter)
	}

	// The one never reached is due now, not held for the rest of the claim.
	b := storedApprover(t, f, second)
	if b.DeliveryState != approvals.DeliveryPending || b.LastDeliveryError != "" {
		t.Errorf("unreached row = {state:%s reason:%q}, want PENDING with no reason", b.DeliveryState, b.LastDeliveryError)
	}
	if b.DeliverAfter.IsZero() || b.DeliverAfter.After(time.Now()) {
		t.Errorf("unreached row's DeliverAfter = %v, want due now: its claim was given back", b.DeliverAfter)
	}
}

// A send the provider never answers ends at sendTimeout as a temporary failure, so
// a hung client cannot hold the batch past its claim.
func TestApprovalSendTimesOutAHungProvider(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	id := f.create(t, "k-hung").GetApprovalId()
	t.Cleanup(func() { retire(t, f, id) })

	claims := reclaim(t, f, id)
	withSendTiming(t, 10*time.Second, 200*time.Millisecond)
	hung := hungSender{release: make(chan struct{})}
	t.Cleanup(func() { close(hung.release) })
	f.svc.appdata.Mailer = hung

	done := make(chan struct{})
	go func() {
		f.svc.sendClaims(ctx, claims)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sendClaims did not return; a hung provider holds the batch past its claim")
	}

	ap := storedApprover(t, f, id)
	if ap.DeliveryState != approvals.DeliveryPending || ap.LastDeliveryError != reasonRetry {
		t.Errorf("row = {state:%s reason:%q}, want PENDING and the retry reason", ap.DeliveryState, ap.LastDeliveryError)
	}
	if !ap.DeliverAfter.After(time.Now()) {
		t.Errorf("row is due at %v; a timed-out send waits for the backoff", ap.DeliverAfter)
	}
}
