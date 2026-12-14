package mailer

import (
	"context"

	"github.com/golang/glog"
)

// LogSender logs a message and reports success without sending anything.
//
// IT IS THE DEFAULT, AND THAT IS A SAFETY PROPERTY RATHER THAN A CONVENIENCE.
// Deploying the approvals code with no `mail:` block sends no mail at all: a
// half-configured deployment cannot quietly attempt delivery through an
// unverified sending identity and produce silent non-delivery that looks like
// nobody answering. Turning mail ON is an explicit configuration act, and until it
// happens every startup logs that outbound mail is disabled.
//
// It logs the subject and recipient but NOT the body, because an approval body
// carries the caller's payload and the emailed capability token. A development
// convenience that writes tokens into a log file would defeat the entire reason
// the token is delivered in a URL fragment.
type LogSender struct{}

var _ Sender = (*LogSender)(nil)

// NewLogSender returns the non-sending development implementation.
func NewLogSender() *LogSender { return &LogSender{} }

func (s *LogSender) Name() string { return "logsender" }

func (s *LogSender) Send(_ context.Context, m Message) error {
	if err := m.Validate(); err != nil {
		// A malformed message is a caller bug, and it is permanent in every
		// implementation. Reporting it here rather than logging a success is what
		// makes the development sender useful: a template that renders an empty
		// subject fails the same way in dev as in production.
		return Permanentf("logsender.Send", err)
	}
	glog.Infof("[mail] (not sent: outbound mail is disabled) to=%s subject=%q text=%dB html=%dB",
		m.To, m.Subject, len(m.Text), len(m.HTML))
	return nil
}
