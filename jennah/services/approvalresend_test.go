package services

import (
	"context"
	"errors"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/mailer"
)

// fix-resend-claim-scope: A RESEND SENDS THE APPROVAL THAT WAS RESENT.
//
// The resend's immediate claim used to be the sweep's cross-enterprise one, so
// an older due row anywhere on the platform was sent in its place and the
// resent approval waited for the next sweep.
func TestApprovalResendIsNotDisplacedByOlderDueRow(t *testing.T) {
	ctx := context.Background()

	// Another enterprise's approval whose inline send failed temporarily: its
	// row stays owed, due since its creation, so it sorts ahead of any resend.
	other := newApprovalService(t, ctx)
	other.svc.appdata.Mailer = failingSender{&mailer.Error{Op: "sesv2.SendEmail", Transient: true, Err: errors.New("throttled")}}
	older := other.create(t, "k-resend-older")
	before, err := other.store.Get(ctx, other.entID, older.GetApprovalId())
	if err != nil {
		t.Fatalf("Get older: %v", err)
	}
	olderAp := before.Approval.Approvers[0]
	if olderAp.DeliverAfter.IsZero() {
		t.Fatal("precondition: the older approval's delivery is not owed")
	}

	f := newApprovalService(t, ctx)
	ap := f.create(t, "k-resend-displaced")
	sent := len(f.mail.To(f.email))

	res, err := f.svc.ResendApprovalNotification(f.keyCtx(), &approvalpb.ResendApprovalNotificationRequest{ApprovalId: ap.GetApprovalId()})
	if err != nil {
		t.Fatalf("ResendApprovalNotification: %v", err)
	}
	if got := len(f.mail.To(f.email)); got != sent+1 {
		t.Errorf("messages to the resent approval's approver = %d, want %d: the resend sent other mail in its place", got, sent+1)
	}
	if got := len(f.mail.To(other.email)); got != 0 {
		t.Errorf("the resend sent %d message(s) owed by another enterprise", got)
	}
	if aps := res.GetApprovers(); len(aps) != 1 || aps[0].GetDeliveryState() != approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED {
		t.Errorf("resend response approvers = %v, want one DELIVERED", aps)
	}

	after, err := other.store.Get(ctx, other.entID, older.GetApprovalId())
	if err != nil {
		t.Fatalf("Get older: %v", err)
	}
	if a := after.Approval.Approvers[0]; a.DeliveryAttempts != olderAp.DeliveryAttempts || !a.DeliverAfter.Equal(olderAp.DeliverAfter) {
		t.Errorf("older row changed by the resend: attempts %d -> %d, DeliverAfter %v -> %v",
			olderAp.DeliveryAttempts, a.DeliveryAttempts, olderAp.DeliverAfter, a.DeliverAfter)
	}

	retire(t, other, older.GetApprovalId())
	retire(t, f, ap.GetApprovalId())
}
