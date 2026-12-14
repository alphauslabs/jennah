package approvals

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fix-delivery-double-send: A CLAIM EXCLUDES EVERY OTHER SENDER FOR AS LONG AS THE
// ATTEMPT CAN TAKE.
//
// DeliverAfter is both the work marker and the claim. It used to be held for the
// retry backoff (30 seconds on a first attempt), and creation armed it due now
// while the creating request sent inline, so a sweep could claim and send a
// message another path was still sending.

// pastHold moves the store's clock to just after a claim made at from has ended,
// for a test that creates an approval and then claims it as the sweep would. The
// creating request holds each row for its inline attempt until then.
func pastHold(s *Store, from time.Time) time.Time {
	at := from.Add(deliveryClaimHold + time.Second)
	s.SetClock(func() time.Time { return at })
	return at
}

// Creation holds the claim for its inline attempt: the sweep cannot take the row
// until the hold ends, and then it can (the crash case).
func TestEmuCreateHoldsTheInlineClaim(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-hold-create", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got, want := res.Approval.Approvers[0].DeliverAfter, base.Add(deliveryClaimHold); !got.Equal(want) {
		t.Errorf("created approver's DeliverAfter = %v, want the claim hold %v", got, want)
	}

	for _, at := range []time.Duration{0, backoffFor(0) + time.Second, deliveryClaimHold - time.Second} {
		s.SetClock(func() time.Time { return base.Add(at) })
		claims, err := s.ClaimDeliveries(ctx, 10)
		if err != nil {
			t.Fatalf("ClaimDeliveries at +%v: %v", at, err)
		}
		if len(claims) != 0 {
			t.Fatalf("the sweep claimed %d row(s) at +%v while the creating request held them", len(claims), at)
		}
	}

	// The process died before the inline send: the message is still owed, and the
	// sweep takes it once the hold ends.
	s.SetClock(func() time.Time { return base.Add(deliveryClaimHold + time.Second) })
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries after the hold: %v", err)
	}
	if len(claims) != 1 || claims[0].ApprovalID != res.Approval.ApprovalID {
		t.Fatalf("after the hold the sweep claimed %d row(s), want the created one", len(claims))
	}
}

// An approval that requires an authenticated decider has no inline attempt (no
// token, nothing to render a link from), so its row is not held: the sweep sends
// its first message as soon as it runs.
func TestEmuCreateWithoutInlineAttemptIsDueNow(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	in := baseInput(entA, "k-hold-authdecider", "dana@acme.example")
	in.RequireAuthenticatedDecider = true
	if _, err := s.Create(ctx, in); err != nil {
		t.Fatalf("Create: %v", err)
	}
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries: %v", err)
	}
	if len(claims) != 1 {
		t.Fatalf("claimed %d row(s), want 1: nothing sends this approval's first message inline", len(claims))
	}
}

// A claim holds past the first retry backoff, so a second sweeper does not take a
// row the first is still sending in a slow batch.
func TestEmuClaimHoldsPastTheBackoff(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-hold-claim", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	claimedAt := base.Add(deliveryClaimHold + time.Second)
	s.SetClock(func() time.Time { return claimedAt })
	first, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("ClaimDeliveries = (%d, %v), want 1", len(first), err)
	}
	if want := claimedAt.Add(deliveryClaimHold); !first[0].ClaimedUntil.Equal(want) {
		t.Errorf("ClaimedUntil = %v, want %v", first[0].ClaimedUntil, want)
	}
	if ap := approverByEmail(t, s, entA, res.Approval.ApprovalID, "dana@acme.example"); !ap.DeliverAfter.Equal(first[0].ClaimedUntil) {
		t.Errorf("stored DeliverAfter = %v, want the claim's ClaimedUntil %v", ap.DeliverAfter, first[0].ClaimedUntil)
	}

	s.SetClock(func() time.Time { return claimedAt.Add(backoffFor(0) + time.Second) })
	second, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("second ClaimDeliveries: %v", err)
	}
	if len(second) != 0 {
		t.Errorf("a second sweeper claimed %d row(s) past the backoff but within the hold; the approver would get two messages", len(second))
	}
}

// The attempt's outcome schedules the retry, measured from the failure, with the
// same backoff as before the hold existed.
func TestEmuTransientFailureSchedulesTheBackoff(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-hold-backoff", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The inline attempt (attempts=0) fails temporarily 10 seconds in.
	failedAt := base.Add(10 * time.Second)
	s.SetClock(func() time.Time { return failedAt })
	if err := s.MarkFailed(ctx, entA, res.Approval.ApprovalID, res.Approval.Approvers[0].ApproverID, 0, FailureTransient, errors.New("throttled")); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	ap := approverByEmail(t, s, entA, res.Approval.ApprovalID, "dana@acme.example")
	if want := failedAt.Add(backoffFor(0)); !ap.DeliverAfter.Equal(want) {
		t.Errorf("DeliverAfter = %v after a temporary failure, want %v (the backoff from the failure)", ap.DeliverAfter, want)
	}
	if ap.DeliveryState != DeliveryPending {
		t.Errorf("state = %s, want PENDING", ap.DeliveryState)
	}

	// A claimed attempt that fails schedules from its own attempt count.
	claimedAt := failedAt.Add(backoffFor(0) + time.Second)
	s.SetClock(func() time.Time { return claimedAt })
	claims, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(claims) != 1 {
		t.Fatalf("retry claim = (%d, %v), want 1", len(claims), err)
	}
	d := claims[0]
	failedAgain := claimedAt.Add(5 * time.Second)
	s.SetClock(func() time.Time { return failedAgain })
	if err := s.MarkFailed(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID, d.Attempts, FailureTransient, errors.New("throttled again")); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	ap = approverByEmail(t, s, entA, res.Approval.ApprovalID, "dana@acme.example")
	if want := failedAgain.Add(backoffFor(d.Attempts)); !ap.DeliverAfter.Equal(want) {
		t.Errorf("DeliverAfter = %v after the retry failed, want %v", ap.DeliverAfter, want)
	}
}

// A late failure from another attempt does not turn a delivery into a failure.
func TestEmuDeliveredStaysDelivered(t *testing.T) {
	for _, c := range []struct {
		name     string
		kind     DeliveryFailure
		attempts int64
	}{
		{"terminal", FailureRecipient, 0},
		{"temporary", FailureTransient, 0},
		{"temporary at the bound", FailureTransient, MaxDeliveryAttempts - 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newEmulatorStore(t)
			ctx := context.Background()
			seedMember(t, s, entA, "u-dana", "dana@acme.example")

			res, err := s.Create(ctx, baseInput(entA, "k-stays-delivered", "dana@acme.example"))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			id := res.Approval.Approvers[0].ApproverID
			if err := s.MarkDelivered(ctx, entA, res.Approval.ApprovalID, id); err != nil {
				t.Fatalf("MarkDelivered: %v", err)
			}
			if err := s.MarkFailed(ctx, entA, res.Approval.ApprovalID, id, c.attempts, c.kind, errors.New("late failure")); err != nil {
				t.Fatalf("MarkFailed: %v", err)
			}
			ap := approverByEmail(t, s, entA, res.Approval.ApprovalID, "dana@acme.example")
			if ap.DeliveryState != DeliveryDelivered {
				t.Errorf("state = %s, want DELIVERED: the approver was reached", ap.DeliveryState)
			}
			if ap.LastDeliveryError != "" {
				t.Errorf("LastDeliveryError = %q, want none", ap.LastDeliveryError)
			}
			if !ap.DeliverAfter.IsZero() {
				t.Errorf("DeliverAfter = %v, want NULL: a delivered message is not retried", ap.DeliverAfter)
			}
		})
	}
}

// A release makes due only the rows that still hold this claim; a row claimed
// again since is someone else's attempt and is left alone.
func TestEmuReleaseClaimsReleasesOnlyItsOwn(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	in := baseInput(entA, "k-release", "a@acme.example", "b@acme.example")
	in.Quorum = QuorumAll
	res, err := s.Create(ctx, in)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	t1 := base.Add(deliveryClaimHold + time.Second)
	s.SetClock(func() time.Time { return t1 })
	first, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(first) != 2 {
		t.Fatalf("ClaimDeliveries = (%d, %v), want 2", len(first), err)
	}

	// b's claim runs out and b is claimed again by another sender.
	b := approverByEmail(t, s, entA, res.Approval.ApprovalID, "b@acme.example")
	t2 := t1.Add(deliveryClaimHold + time.Second)
	s.SetClock(func() time.Time { return t2 })
	again, err := s.ClaimApproval(ctx, entA, res.Approval.ApprovalID, []string{b.ApproverID})
	if err != nil || len(again) != 1 {
		t.Fatalf("re-claim of b = (%d, %v), want 1", len(again), err)
	}

	// The first sender gives up both of its claims.
	t3 := t2.Add(time.Second)
	s.SetClock(func() time.Time { return t3 })
	n, err := s.ReleaseClaims(ctx, first)
	if err != nil {
		t.Fatalf("ReleaseClaims: %v", err)
	}
	if n != 1 {
		t.Errorf("released %d row(s), want 1 (only a)", n)
	}

	a := approverByEmail(t, s, entA, res.Approval.ApprovalID, "a@acme.example")
	if !a.DeliverAfter.Equal(t3) {
		t.Errorf("a's DeliverAfter = %v, want %v (due now)", a.DeliverAfter, t3)
	}
	if a.DeliveryState != DeliveryPending || a.DeliveryAttempts != 1 {
		t.Errorf("a = {state:%s attempts:%d}, want {PENDING 1}: a release keeps the attempt", a.DeliveryState, a.DeliveryAttempts)
	}
	b = approverByEmail(t, s, entA, res.Approval.ApprovalID, "b@acme.example")
	if !b.DeliverAfter.Equal(again[0].ClaimedUntil) {
		t.Errorf("b's DeliverAfter = %v, want the second claim's %v untouched", b.DeliverAfter, again[0].ClaimedUntil)
	}

	// A released row is due: the next pass takes it, and only it.
	next, err := s.ClaimDeliveries(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDeliveries after release: %v", err)
	}
	if len(next) != 1 || next[0].ApproverID != a.ApproverID {
		t.Fatalf("after the release the sweep claimed %d row(s), want a only", len(next))
	}
}
