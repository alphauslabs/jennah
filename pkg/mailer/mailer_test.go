package mailer

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// The retry policy is the only consumer of the transient bit, so these cases are
// the contract.
func TestTransientClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil is not retryable", nil, false},
		{"transient", Transientf("op", errors.New("throttled")), true},
		{"permanent", Permanentf("op", errors.New("bad address")), false},
		{"wrapped transient", fmt.Errorf("send: %w", Transientf("op", errors.New("5xx"))), true},
		{"wrapped permanent", fmt.Errorf("send: %w", Permanentf("op", errors.New("rejected"))), false},
		// An unclassified error is an UNKNOWN one, and giving up on an unknown
		// failure strands a human waiting to be asked something. Over-retrying
		// costs a bounded number of attempts and then ends terminally anyway.
		{"unclassified defaults to retryable", errors.New("who knows"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Transient(tc.err); got != tc.want {
				t.Errorf("Transient(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestErrorMessageNamesTheClassification(t *testing.T) {
	if s := Transientf("sesv2.SendEmail", errors.New("boom")).Error(); !contains(s, "transient") {
		t.Errorf("transient error text does not say so: %q", s)
	}
	if s := Permanentf("sesv2.SendEmail", errors.New("boom")).Error(); !contains(s, "permanent") {
		t.Errorf("permanent error text does not say so: %q", s)
	}
	// The provider's own error must survive wrapping, or a log line loses the only
	// detail that explains a failure.
	inner := errors.New("the actual reason")
	if !errors.Is(Transientf("op", inner), inner) {
		t.Error("provider error does not survive Unwrap")
	}
}

// A malformed message is a caller bug, and it fails the same way in development as
// in production. A dev sender that logged a success for an empty subject would let
// a broken template ship.
func TestMalformedMessagesFailPermanently(t *testing.T) {
	senders := map[string]Sender{"logsender": NewLogSender(), "capture": NewCapture()}
	bad := map[string]Message{
		"no recipient": {Subject: "s", Text: "t"},
		"no subject":   {To: "a@b.example", Text: "t"},
		"no text body": {To: "a@b.example", Subject: "s"},
	}
	for sname, s := range senders {
		for mname, m := range bad {
			err := s.Send(context.Background(), m)
			if err == nil {
				t.Errorf("%s accepted a message with %s", sname, mname)
				continue
			}
			if Transient(err) {
				t.Errorf("%s classified %q as retryable; no retry fixes a malformed message", sname, mname)
			}
		}
	}
}

// The capture sender is what every notification test asserts against, so its own
// behavior is worth pinning: a failed send is not recorded as sent, or the retry
// tests would pass for a sweep that delivered three copies.
func TestCaptureDoesNotRecordFailedSends(t *testing.T) {
	c := NewCapture()
	ok := Message{To: "a@b.example", Subject: "s", Text: "t"}

	c.FailWith(func(Message) error { return Transientf("test", errors.New("nope")) })
	if err := c.Send(context.Background(), ok); err == nil {
		t.Fatal("Send() = nil with a failure hook installed")
	}
	if c.Count() != 0 {
		t.Errorf("Count() = %d after a failed send, want 0", c.Count())
	}

	c.FailWith(nil)
	if err := c.Send(context.Background(), ok); err != nil {
		t.Fatalf("Send() = %v after clearing the hook", err)
	}
	if c.Count() != 1 {
		t.Errorf("Count() = %d, want 1", c.Count())
	}
	if got := c.To("A@B.EXAMPLE"); len(got) != 1 {
		t.Errorf("To() should match the recipient case-insensitively, got %d messages", len(got))
	}
	// ContainsAny spans both bodies and the subject: "no secret reached a mail
	// body" is a claim about every part of every message.
	if !c.ContainsAny("s") {
		t.Error("ContainsAny did not find content that is present")
	}
	if c.ContainsAny("jennah_apr_") {
		t.Error("ContainsAny found content that is not present")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
