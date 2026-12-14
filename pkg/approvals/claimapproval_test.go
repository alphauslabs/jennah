package approvals

import (
	"context"
	"testing"
	"time"
)

// fix-resend-claim-scope: A RESEND CLAIMS ONLY WHAT IT RE-ARMED.
//
// The resend used to claim with ClaimDeliveries, the sweep's cross-enterprise
// claim, so any older due row (another enterprise's, another approval's, or an
// approver the resend did not name) was taken and sent in place of the one a
// human asked for.

func approverByEmail(t *testing.T, s *Store, entID, approvalID, email string) *Approver {
	t.Helper()
	got, err := s.Get(context.Background(), entID, approvalID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	for _, ap := range got.Approval.Approvers {
		if ap.Email == email {
			return ap
		}
	}
	t.Fatalf("no approver %s on %s", email, approvalID)
	return nil
}

func rearmedIDs(aps []*Approver) []string {
	ids := make([]string, 0, len(aps))
	for _, ap := range aps {
		ids = append(ids, ap.ApproverID)
	}
	return ids
}

// Another enterprise's delivery, due EARLIER, is neither claimed nor changed.
func TestEmuClaimApprovalIgnoresOtherEnterprise(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")
	seedMember(t, s, entB, "u-ed", "ed@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	older, err := s.Create(ctx, baseInput(entB, "k-older", "ed@acme.example"))
	if err != nil {
		t.Fatalf("Create entB: %v", err)
	}
	// Past entB's creation hold, so its row is due, and earlier than anything
	// the resend arms.
	later := base.Add(deliveryClaimHold + time.Minute)
	s.SetClock(func() time.Time { return later })
	res, err := s.Create(ctx, baseInput(entA, "k-resent", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create entA: %v", err)
	}

	rearmed, err := s.Resend(ctx, entA, res.Approval.ApprovalID, "")
	if err != nil {
		t.Fatalf("Resend: %v", err)
	}
	claims, err := s.ClaimApproval(ctx, entA, res.Approval.ApprovalID, rearmedIDs(rearmed))
	if err != nil {
		t.Fatalf("ClaimApproval: %v", err)
	}
	if len(claims) != 1 || claims[0].EnterpriseID != entA || claims[0].ApprovalID != res.Approval.ApprovalID {
		t.Fatalf("ClaimApproval = %+v, want only the resent approval's approver", claims)
	}
	if claims[0].RawToken == "" {
		t.Error("the scoped claim minted no token; the resend could not render a link")
	}

	ed := approverByEmail(t, s, entB, older.Approval.ApprovalID, "ed@acme.example")
	if ed.DeliveryAttempts != 0 {
		t.Errorf("other enterprise's attempts = %d, want 0: the resend counted an attempt on it", ed.DeliveryAttempts)
	}
	if want := base.Add(deliveryClaimHold); !ed.DeliverAfter.Equal(want) {
		t.Errorf("other enterprise's DeliverAfter = %v, want %v unchanged", ed.DeliverAfter, want)
	}
}

// A resend naming one approver claims only that approver, though the other is due too.
func TestEmuClaimApprovalNamedApproverOnly(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-a", "a@acme.example")
	seedMember(t, s, entA, "u-b", "b@acme.example")

	base := time.Now().Truncate(time.Microsecond)
	s.SetClock(func() time.Time { return base })
	res, err := s.Create(ctx, baseInput(entA, "k-named", "a@acme.example", "b@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	a := approverByEmail(t, s, entA, res.Approval.ApprovalID, "a@acme.example")

	// Past the creation hold, so b is due too.
	s.SetClock(func() time.Time { return base.Add(deliveryClaimHold + time.Minute) })
	rearmed, err := s.Resend(ctx, entA, res.Approval.ApprovalID, a.ApproverID)
	if err != nil {
		t.Fatalf("Resend: %v", err)
	}
	claims, err := s.ClaimApproval(ctx, entA, res.Approval.ApprovalID, rearmedIDs(rearmed))
	if err != nil {
		t.Fatalf("ClaimApproval: %v", err)
	}
	if len(claims) != 1 || claims[0].ApproverID != a.ApproverID {
		t.Fatalf("ClaimApproval = %+v, want only the named approver", claims)
	}

	b := approverByEmail(t, s, entA, res.Approval.ApprovalID, "b@acme.example")
	if want := base.Add(deliveryClaimHold); b.DeliveryAttempts != 0 || !b.DeliverAfter.Equal(want) {
		t.Errorf("unnamed approver changed: attempts=%d DeliverAfter=%v, want 0 and %v",
			b.DeliveryAttempts, b.DeliverAfter, want)
	}
}

// A re-armed row the sweep claimed first is not claimed (and so not sent) again.
func TestEmuClaimApprovalSkipsRowTheSweepTook(t *testing.T) {
	s := newEmulatorStore(t)
	ctx := context.Background()
	seedMember(t, s, entA, "u-dana", "dana@acme.example")

	res, err := s.Create(ctx, baseInput(entA, "k-raced", "dana@acme.example"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	rearmed, err := s.Resend(ctx, entA, res.Approval.ApprovalID, "")
	if err != nil {
		t.Fatalf("Resend: %v", err)
	}
	swept, err := s.ClaimDeliveries(ctx, 10)
	if err != nil || len(swept) != 1 {
		t.Fatalf("ClaimDeliveries = (%d, %v), want the re-armed row", len(swept), err)
	}
	claims, err := s.ClaimApproval(ctx, entA, res.Approval.ApprovalID, rearmedIDs(rearmed))
	if err != nil {
		t.Fatalf("ClaimApproval: %v", err)
	}
	if len(claims) != 0 {
		t.Errorf("ClaimApproval took %d row(s) the sweep already claimed; the approver would get two messages", len(claims))
	}
	if ap := approverByEmail(t, s, entA, res.Approval.ApprovalID, "dana@acme.example"); ap.DeliveryAttempts != 1 {
		t.Errorf("attempts = %d, want 1 (the sweep's claim only)", ap.DeliveryAttempts)
	}
}
