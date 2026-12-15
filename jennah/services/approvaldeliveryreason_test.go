package services

import (
	"context"
	"errors"
	"strings"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/pkg/mailer"
)

// fix-approval-delivery-error-text: THE REASON A READER SEES, through the
// handlers.
//
// A failed approval email used to leave the raw error on the approver
// ("render failed: mail.consoleApprovalURL is not configured", or the mailer's
// wrapping of an AWS SDK error), and every reader of the approval saw it. These
// drive creation and resend with a failing renderer or sender and read the
// approval back the way a caller does.

type failingSender struct{ err error }

func (f failingSender) Send(context.Context, mailer.Message) error { return f.err }
func (f failingSender) Name() string                               { return "failing" }

func lastDeliveryError(t *testing.T, f *approvalFixture, approvalID string) string {
	t.Helper()
	got, err := f.svc.GetApproval(f.keyCtx(), &approvalpb.GetApprovalRequest{ApprovalId: approvalID})
	if err != nil {
		t.Fatalf("GetApproval: %v", err)
	}
	aps := got.GetApproval().GetApprovers()
	if len(aps) != 1 {
		t.Fatalf("approvers = %d, want 1", len(aps))
	}
	return aps[0].GetLastDeliveryError()
}

// drainDue claims every due delivery in the shared database without sending
// it, which drops the ones whose approval is no longer pending.
func drainDue(t *testing.T, f *approvalFixture) {
	t.Helper()
	for {
		claims, err := f.store.ClaimDeliveries(context.Background(), 500)
		if err != nil {
			t.Fatalf("ClaimDeliveries: %v", err)
		}
		if len(claims) == 0 {
			return
		}
	}
}

// retire cancels a test's approval and drains, so its still-owed delivery is
// dropped rather than merely pushed forward: a claimed row comes due again
// after the backoff and would be sent by a later run's sweep.
func retire(t *testing.T, f *approvalFixture, approvalID string) {
	t.Helper()
	if _, err := f.store.Cancel(context.Background(), f.entID, approvalID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	drainDue(t, f)
}

func wantReason(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: last_delivery_error = %q, want %q", name, got, want)
	}
	for _, tell := range []string{"mailer:", "render failed", "sesv2", "RequestID", "consoleApprovalURL"} {
		if strings.Contains(got, tell) {
			t.Errorf("%s: last_delivery_error %q carries raw detail %q", name, got, tell)
		}
	}
}

func TestApprovalDeliveryReason_OnCreate(t *testing.T) {
	provider := errors.New("operation error SESv2: SendEmail, RequestID: abc, MessageRejected: no")
	cases := []struct {
		name         string
		sender       mailer.Sender
		render       bool
		unconfigured bool
		want         string
	}{
		{"recipient refused", failingSender{&mailer.Error{Op: "sesv2.SendEmail", Recipient: true, Err: provider}},
			false, false, "The mail provider did not accept this address. Check the address, or name a different approver."},
		{"platform refused", failingSender{&mailer.Error{Op: "sesv2.SendEmail", Err: provider}},
			false, false, "The platform could not send email because of a problem on its side. Contact support."},
		{"temporary", failingSender{&mailer.Error{Op: "sesv2.SendEmail", Transient: true, Err: provider}},
			false, false, "Email delivery failed temporarily and will be retried automatically."},
		{"render", nil, true, false,
			"The approval email could not be prepared because of a problem on the platform's side. Contact support; resending will not help until it is fixed."},
		{"mail unconfigured", nil, false, true,
			"Outbound email is not configured on this deployment. Approvers can still review and decide this request in the console."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newApprovalService(t, ctx)
			if c.sender != nil {
				f.svc.appdata.Mailer = c.sender
			}
			if c.render {
				f.svc.appdata.Config.Mail.ConsoleApprovalURL = ""
			}
			if c.unconfigured {
				f.svc.appdata.Config.Mail = nil
			}
			ap := f.create(t, "k-reason-"+strings.ReplaceAll(c.name, " ", "-"))
			wantReason(t, c.name, lastDeliveryError(t, f, ap.GetApprovalId()), c.want)
			// The temporary case leaves its delivery owed.
			retire(t, f, ap.GetApprovalId())
		})
	}
}

// The resend and retry path (sendClaims) records the same reasons.
func TestApprovalDeliveryReason_OnResend(t *testing.T) {
	ctx := context.Background()
	f := newApprovalService(t, ctx)
	ap := f.create(t, "k-reason-resend")
	f.svc.appdata.Mailer = failingSender{&mailer.Error{Op: "sesv2.SendEmail", Err: errors.New("AccountSuspendedException: RequestID: abc")}}
	if _, err := f.svc.ResendApprovalNotification(f.keyCtx(), &approvalpb.ResendApprovalNotificationRequest{ApprovalId: ap.GetApprovalId()}); err != nil {
		t.Fatalf("ResendApprovalNotification: %v", err)
	}
	wantReason(t, "resend, platform refused", lastDeliveryError(t, f, ap.GetApprovalId()),
		"The platform could not send email because of a problem on its side. Contact support.")
}
