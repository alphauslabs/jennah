// Package mailer is the platform's only outbound email path.
//
// WHY A SEAM AT ALL. Before this package there was no way to send mail from
// jennah: `internal/slacknotify` posts signup pings to a webhook, and
// `InviteMember` hands the raw invite token back to its caller rather than mailing
// it. What looked like a mail path — `internal/emailnotify`, an unused copy of
// another product's DynamoDB-queue helper — was deleted along with `internal/awssvc`
// before this package was written, so there was nothing to migrate off. That makes
// this the platform's first mail path AND its last chance to keep provider choice
// out of feature code: every caller sends a Message through a Sender, and nobody
// outside this package's sesv2 subdirectory names AWS, its SDK, its credentials, or
// its error types. Swapping SES for Resend, Postmark, or an SMTP relay is a new
// implementation of one two-method interface, not a refactor of every caller.
//
// WHAT THIS PACKAGE IS NOT. It is not a queue and it is not a retry loop. The
// obligation to send lives in the caller's own table, written in the same
// transaction as the fact that justifies the mail, and the caller's sweep decides
// when to try again. This package's whole job is: hand one message to a provider,
// and say clearly whether failing was worth retrying.
//
// THAT CLASSIFICATION IS THE POINT OF THE SEAM. A retry policy is meaningless
// without it — retrying a nonexistent address forever is how a sender's reputation
// dies, and giving up on a throttle is how a legitimate approver never hears from
// you. Classification happens at the seam's EDGE, inside the implementation that
// knows the provider's error vocabulary, so no caller ever pattern-matches a
// provider error string.
package mailer

import (
	"context"
	"errors"
	"fmt"
)

// Message is one email, already rendered.
//
// There is no From field, and that is deliberate: the sending identity is a
// property of the DEPLOYMENT (a verified domain, a DKIM key, a configuration set),
// not of the feature raising the message. A caller that could set From could send
// as anyone, which is exactly the abuse this platform is trying not to become.
//
// Text is required and HTML is optional. That ordering is not an accident either —
// a message that renders only as HTML is unreadable in a plain-text client and
// scores worse with spam filters, so the text part is the message and the HTML is
// an alternative rendering OF THE SAME DATA.
type Message struct {
	// To is a single recipient address. One message, one recipient, on purpose:
	// per-recipient delivery state is the feature that makes "never reached"
	// distinguishable from "has not answered", and a batched send collapses it.
	To string
	// Subject is the message subject, already rendered and already redacted.
	Subject string
	// Text is the plain-text body. Required.
	Text string
	// HTML is an optional alternative rendering of the same content. A provider
	// that receives both sends a multipart message and lets the client choose.
	HTML string
}

// Validate reports whether the message is well-formed enough to hand to a
// provider. It is deliberately shallow — it checks that the required parts are
// present, not that the address exists, because only the provider can answer that
// and its answer is a permanent Error.
func (m Message) Validate() error {
	switch {
	case m.To == "":
		return fmt.Errorf("mailer: message has no recipient")
	case m.Subject == "":
		return fmt.Errorf("mailer: message has no subject")
	case m.Text == "":
		return fmt.Errorf("mailer: message has no text body")
	}
	return nil
}

// Sender hands one message to a provider.
//
// An implementation MUST return either nil or an *Error, so a caller's retry
// decision never depends on knowing which implementation it holds.
type Sender interface {
	// Send delivers m, or returns an *Error saying whether trying again could
	// work. A nil error means the provider ACCEPTED the message — which is
	// handoff, not proof it reached a human. Nothing in this package processes
	// bounces or read receipts.
	Send(ctx context.Context, m Message) error

	// Name identifies the implementation for logs and for the startup line that
	// tells an operator whether this deployment can send mail at all.
	Name() string
}

// Error is the only failure type a Sender returns. Transient is the whole reason
// it exists: it is the seam's translation of a provider's error vocabulary into
// the one bit a retry policy needs.
type Error struct {
	// Op names what failed, for logs ("sesv2.SendEmail").
	Op string
	// Transient is true when the same message might succeed if sent again later:
	// throttling, a timeout, a provider 5xx. It is false for anything a retry
	// cannot fix — a malformed or nonexistent address, a suppressed recipient, a
	// rejected sending identity, a message the provider refuses outright.
	//
	// UNRECOGNIZED ERRORS ARE TRANSIENT. That is the safer default in this
	// direction: a wrongly-transient error costs a bounded number of retries and
	// then ends terminally anyway, while a wrongly-permanent one silently strands
	// a human who is waiting to be asked something. Fail-closed on the approval
	// means fail-retryable on the mail.
	Transient bool
	// Recipient is true when a PERMANENT failure is about the destination address
	// (the provider would not deliver to it), and false when it is about the
	// platform's own sending: its identity, its account, a resource it named. The
	// approval's delivery reason tells the reader to check the address in the
	// first case and to contact support in the second (fix-approval-delivery-
	// error-text). Meaningless when Transient is true.
	Recipient bool
	// Err is the provider's own error, wrapped rather than flattened so a log line
	// can carry the provider's detail without any caller having to type it.
	Err error
}

func (e *Error) Error() string {
	kind := "permanent"
	if e.Transient {
		kind = "transient"
	}
	return fmt.Sprintf("mailer: %s failed (%s): %v", e.Op, kind, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Transient reports whether err is worth retrying.
//
// A nil error is not transient (there is nothing to retry), and an error that is
// not an *Error at all is treated as transient for the same fail-retryable reason
// documented on Error.Transient: an unclassified failure is an unknown one, and
// giving up on an unknown failure strands a human.
func Transient(err error) bool {
	if err == nil {
		return false
	}
	var me *Error
	if errors.As(err, &me) {
		return me.Transient
	}
	return true
}

// Transientf and Permanentf build classified errors. Implementations use these so
// that every error crossing the seam carries the bit, and none carries a raw
// provider type.
func Transientf(op string, err error) *Error { return &Error{Op: op, Transient: true, Err: err} }
func Permanentf(op string, err error) *Error { return &Error{Op: op, Transient: false, Err: err} }

// RecipientRejectedf builds a permanent error about the destination address.
func RecipientRejectedf(op string, err error) *Error {
	return &Error{Op: op, Transient: false, Recipient: true, Err: err}
}

// Recipient reports whether err is a permanent refusal of the destination address.
// An error that is not an *Error is not: unclassified failures are transient (see
// Transient), and nothing about them says the address was at fault.
func Recipient(err error) bool {
	var me *Error
	if errors.As(err, &me) {
		return !me.Transient && me.Recipient
	}
	return false
}
