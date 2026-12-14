package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer"
	"github.com/alphauslabs/jennah/pkg/mailer/sesv2"
	smtpmail "github.com/alphauslabs/jennah/pkg/mailer/smtp"
	"github.com/alphauslabs/jennah/pkg/secrets"
	"github.com/golang/glog"
)

// NewMailSender builds the configured outbound sender, resolving any Secret
// Manager references on the way.
//
// It never returns nil with a nil error: an unconfigured deployment gets the
// logging sender, so no caller has to nil-check before sending and no feature has
// to grow a "mail is off" branch. The difference between a deployment that mails
// and one that does not is which implementation is behind the interface, and
// nothing above the seam can tell — which is exactly what makes the rollout's
// "deploy first, enable later" step safe.
//
// This is the only place in the tree outside internal/mailer/sesv2 that names a
// provider, and it is wiring rather than a feature caller.
func (c *Config) NewMailSender(ctx context.Context) (mailer.Sender, error) {
	if err := c.ValidateMail(); err != nil {
		return nil, err
	}
	switch c.MailSender() {
	case MailSenderLog:
		glog.Warningf("mail: no sending implementation configured; outbound mail is DISABLED " +
			"(approvals still create and decide through the console, but no notification is sent)")
		// A deployment with NO mail block at all skips ValidateMail's console-URL
		// check, because absence of the block means "I am not configuring mail" and
		// failing startup over it would break every deployment that does not use
		// approvals. The cost is that if such a deployment DOES raise an approval,
		// every notification fails at render — so say so once, loudly, rather than
		// letting it be discovered one terminally-failed approver at a time.
		if c.Mail == nil || strings.TrimSpace(c.Mail.ConsoleApprovalURL) == "" {
			glog.Warningf("mail: consoleApprovalURL is NOT SET, so approval notifications cannot be " +
				"rendered at all: every approver will be recorded as permanently undelivered. Set " +
				"mail.consoleApprovalURL to the console's decision page even while the sender is logsender.")
		}
		return mailer.NewLogSender(), nil

	case MailSenderSES:
		scfg := sesv2.Config{
			Region:           c.Mail.SES.Region,
			From:             c.Mail.From,
			ReplyTo:          c.Mail.ReplyTo,
			ConfigurationSet: c.Mail.SES.ConfigurationSet,
			RoleARN:          strings.TrimSpace(c.Mail.SES.RoleARN),
			RoleSessionName:  strings.TrimSpace(c.Mail.SES.RoleSessionName),
		}
		// Resolving the references here keeps internal/mailer/sesv2 free of any GCP
		// dependency, the same split awsmp uses: the adapter takes credential
		// VALUES and never learns where they came from.
		if c.Mail.SES.AccessKeyID != "" {
			key, err := secrets.Resolve(ctx, c.Mail.SES.AccessKeyID)
			if err != nil {
				return nil, fmt.Errorf("resolve mail ses.accessKeyID: %w", err)
			}
			secret, err := secrets.Resolve(ctx, c.Mail.SES.SecretAccessKey)
			if err != nil {
				return nil, fmt.Errorf("resolve mail ses.secretAccessKey: %w", err)
			}
			scfg.AccessKeyID = string(key)
			scfg.SecretAccessKey = string(secret)
		}
		s, err := sesv2.New(ctx, scfg)
		if err != nil {
			return nil, err
		}
		// Deliberately loud, and deliberately naming both the From identity and the
		// assumed role: this line is what an operator greps for when an approver says
		// they never got the mail. A verified-identity mismatch is the usual answer,
		// and with role chaining "which identity was this actually sending as" is not
		// answerable from the configured key alone.
		glog.Infof("mail: sender ENABLED (impl=%s region=%s from=%q configSet=%q role=%q)",
			s.Name(), scfg.Region, scfg.From, scfg.ConfigurationSet, scfg.RoleARN)
		return s, nil

	case MailSenderSMTP:
		tlsMode, _ := smtpmail.ValidateTLSMode(c.Mail.SMTP.TLSMode)
		var timeout time.Duration
		if raw := strings.TrimSpace(c.Mail.SMTP.Timeout); raw != "" {
			timeout, _ = time.ParseDuration(raw)
		}
		scfg := smtpmail.Config{
			Host:               strings.TrimSpace(c.Mail.SMTP.Host),
			Port:               c.Mail.SMTP.Port,
			From:               c.Mail.From,
			ReplyTo:            c.Mail.ReplyTo,
			TLSMode:            tlsMode,
			InsecureSkipVerify: c.Mail.SMTP.InsecureSkipVerify,
			Timeout:            timeout,
			LocalName:          strings.TrimSpace(c.Mail.SMTP.LocalName),
		}
		if c.Mail.SMTP.Username != "" {
			user, err := secrets.Resolve(ctx, c.Mail.SMTP.Username)
			if err != nil {
				return nil, fmt.Errorf("resolve mail smtp.username: %w", err)
			}
			pass, err := secrets.Resolve(ctx, c.Mail.SMTP.Password)
			if err != nil {
				return nil, fmt.Errorf("resolve mail smtp.password: %w", err)
			}
			scfg.Username = string(user)
			scfg.Password = string(pass)
		}
		s, err := smtpmail.New(scfg)
		if err != nil {
			return nil, err
		}
		port := scfg.Port
		if port == 0 {
			port = smtpmail.DefaultPort(tlsMode)
		}
		glog.Infof("mail: sender ENABLED (impl=%s host=%s port=%d tlsMode=%s from=%q auth=%v)",
			s.Name(), scfg.Host, port, tlsMode, scfg.From, scfg.Username != "")
		return s, nil
	}
	// Unreachable: ValidateMail rejects every other name. Stated anyway so a new
	// sender added to the switch above without a validation case fails here rather
	// than silently returning a nil interface.
	return nil, fmt.Errorf("mail: unhandled sender %q", c.MailSender())
}
