package approvals

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fix-approval-delivery-error-text: A DELIVERY FAILURE REASON IS WRITTEN FOR THE
// READER.
//
// LastDeliveryError is served to anyone who can read the approval, through the API,
// the CLI and the console. It used to hold the raw error ("render failed:
// mail.consoleApprovalURL is not configured", or the mailer's wrapping of an AWS
// SDK error); it now holds one of these texts, and the raw error goes to the log.
// The texts are pinned here as the contract a reader sees.
const (
	reasonRenderText       = "The approval email could not be prepared because of a problem on the platform's side. Contact support; resending will not help until it is fixed."
	reasonRecipientText    = "The mail provider did not accept this address. Check the address, or name a different approver."
	reasonPlatformText     = "The platform could not send email because of a problem on its side. Contact support."
	reasonUnconfiguredText = "Outbound email is not configured on this deployment. Approvers can still review and decide this request in the console."
	reasonRetryText        = "Email delivery failed temporarily and will be retried automatically."
	reasonStoppedText      = "Email delivery kept failing temporarily and was stopped after 6 attempts. Resend to try again."
)

var rawTells = []string{"mailer:", "render failed", "sesv2", "RequestID", "consoleApprovalURL"}

func TestDeliveryFailureReason(t *testing.T) {
	cases := []struct {
		name     string
		kind     DeliveryFailure
		terminal bool
		want     string
	}{
		{"render", FailureRender, true, reasonRenderText},
		{"recipient", FailureRecipient, true, reasonRecipientText},
		{"platform", FailurePlatform, true, reasonPlatformText},
		{"unconfigured", FailureUnconfigured, true, reasonUnconfiguredText},
		{"transient retrying", FailureTransient, false, reasonRetryText},
		{"transient terminal", FailureTransient, true, reasonStoppedText},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DeliveryFailureReason(c.kind, c.terminal)
			if got != c.want {
				t.Errorf("DeliveryFailureReason(%d, %t) = %q, want %q", c.kind, c.terminal, got, c.want)
			}
			for _, tell := range rawTells {
				if strings.Contains(got, tell) {
					t.Errorf("DeliveryFailureReason %q carries raw detail %q", got, tell)
				}
			}
		})
	}
}

func TestEmuDeliveryReasonByKind(t *testing.T) {
	raw := errors.New("mailer: sesv2.SendEmail failed (permanent): RequestID: abc, render failed: mail.consoleApprovalURL is not configured")
	cases := []struct {
		name     string
		kind     DeliveryFailure
		attempts int64
		state    string
		want     string
	}{
		{"render", FailureRender, 0, DeliveryFailed, reasonRenderText},
		{"recipient", FailureRecipient, 0, DeliveryFailed, reasonRecipientText},
		{"platform", FailurePlatform, 0, DeliveryFailed, reasonPlatformText},
		{"unconfigured", FailureUnconfigured, 0, DeliveryFailed, reasonUnconfiguredText},
		{"transient with attempts left", FailureTransient, 0, DeliveryPending, reasonRetryText},
		{"transient at the bound", FailureTransient, MaxDeliveryAttempts - 1, DeliveryFailed, reasonStoppedText},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := newEmulatorStore(t)
			ctx := context.Background()
			seedMember(t, s, entA, "u-dana", "dana@acme.example")
			res, err := s.Create(ctx, baseInput(entA, "k-reason-"+string(rune('a'+i)), "dana@acme.example"))
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			pastHold(s, time.Now())
			claims, err := s.ClaimDeliveries(ctx, 10)
			if err != nil || len(claims) == 0 {
				t.Fatalf("ClaimDeliveries: %v (%d claims)", err, len(claims))
			}
			d := claims[0]
			if err := s.MarkFailed(ctx, d.EnterpriseID, d.ApprovalID, d.ApproverID, c.attempts, c.kind, raw); err != nil {
				t.Fatalf("MarkFailed: %v", err)
			}
			got, err := s.Get(ctx, entA, res.Approval.ApprovalID)
			if err != nil {
				t.Fatalf("Get: %v", err)
			}
			ap := got.Approval.Approvers[0]
			if ap.DeliveryState != c.state {
				t.Errorf("delivery state = %s, want %s", ap.DeliveryState, c.state)
			}
			if ap.LastDeliveryError != c.want {
				t.Errorf("LastDeliveryError = %q, want %q", ap.LastDeliveryError, c.want)
			}
			for _, tell := range rawTells {
				if strings.Contains(ap.LastDeliveryError, tell) {
					t.Errorf("LastDeliveryError %q carries raw detail %q", ap.LastDeliveryError, tell)
				}
			}
		})
	}
}
