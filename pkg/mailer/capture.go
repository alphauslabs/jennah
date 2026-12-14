package mailer

import (
	"context"
	"strings"
	"sync"
)

// Capture records messages in memory instead of sending them, so a test can
// assert on what WOULD have been mailed.
//
// Every test in this repo that exercises a notification path uses this and makes
// no external request. That is not only about speed: a test that could reach a
// real provider is a test that can send mail to a real person from a laptop, and
// the one thing worse than a flaky test is a flaky test that emails a customer.
//
// Safe for concurrent use, because the delivery sweep is concurrent by design and
// a test that runs it needs to assert on the result without racing it.
type Capture struct {
	mu   sync.Mutex
	sent []Message
	// fail, when set, is consulted before recording: a test that needs a transient
	// failure followed by a success sets it and clears it.
	fail func(Message) error
}

var _ Sender = (*Capture)(nil)

// NewCapture returns an in-memory recorder.
func NewCapture() *Capture { return &Capture{} }

func (c *Capture) Name() string { return "capture" }

func (c *Capture) Send(_ context.Context, m Message) error {
	if err := m.Validate(); err != nil {
		return Permanentf("capture.Send", err)
	}
	c.mu.Lock()
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		if err := fail(m); err != nil {
			// A failed attempt is deliberately NOT recorded as sent. The retry
			// tests assert "one message eventually arrived", and counting the
			// failures would make that assertion pass for a broken sweep that
			// delivered three.
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, m)
	return nil
}

// FailWith installs a hook consulted on every Send before the message is
// recorded. Pass nil to clear it. The hook returns nil to let the send succeed,
// or a classified *Error (see Transientf / Permanentf) to fail it.
func (c *Capture) FailWith(fn func(Message) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fail = fn
}

// Sent returns a copy of every recorded message, in send order.
func (c *Capture) Sent() []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Message, len(c.sent))
	copy(out, c.sent)
	return out
}

// Count returns how many messages were recorded. The idempotency tests are
// written against this: a replayed create must leave it unchanged.
func (c *Capture) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sent)
}

// To returns every message recorded for one recipient, in send order.
func (c *Capture) To(addr string) []Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []Message
	for _, m := range c.sent {
		if strings.EqualFold(m.To, addr) {
			out = append(out, m)
		}
	}
	return out
}

// Last returns the most recently recorded message and whether there was one.
func (c *Capture) Last() (Message, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.sent) == 0 {
		return Message{}, false
	}
	return c.sent[len(c.sent)-1], true
}

// ContainsAny reports whether any recorded message's subject or either body
// contains needle. It is the assertion behind the redaction tests — "no secret
// reached a mail body" is a claim about every part of every message, and a test
// that checked only the text part would miss the HTML alternative.
func (c *Capture) ContainsAny(needle string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range c.sent {
		if strings.Contains(m.Subject, needle) ||
			strings.Contains(m.Text, needle) ||
			strings.Contains(m.HTML, needle) {
			return true
		}
	}
	return false
}

// Reset drops every recorded message.
func (c *Capture) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = nil
}
