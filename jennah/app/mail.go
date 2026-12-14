package app

import (
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer/sesv2"
	smtpmail "github.com/alphauslabs/jennah/pkg/mailer/smtp"
)

// Known sender implementations, as written in `mail.sender`.
const (
	// MailSenderLog logs a message and sends nothing. The default.
	MailSenderLog = "logsender"
	// MailSenderSES sends through Amazon SES v2.
	MailSenderSES = "sesv2"
	// MailSenderSMTP sends through a standard SMTP server (STARTTLS, TLS, or plain).
	MailSenderSMTP = "smtp"
)

// MailConfig configures the platform's single outbound mail path.
//
// THE WHOLE BLOCK IS OPTIONAL AND DEFAULTS TO NOT SENDING. With no `mail` block —
// or with `sender` unset — the platform selects the logging sender and says so at
// startup. That default is a safety property: an approval whose notification went
// out through an unverified sending identity fails silently, and silent
// non-delivery is indistinguishable to a requester from an approver who has not
// answered. Making mail work is an explicit act.
//
// IT IS FLEET-UNIFORM, AND DELIBERATELY NOT A REGION-OVERLAY KEY. The sending
// identity is a property of the product, not of a deployment region: a verified
// domain, its DKIM keys, and the address customers see must be the same wherever
// the message is sent from, or an approver receives mail from an address that
// varies by which region happened to handle their request. `mail.ses.region` is
// the SES region the identity is verified in — also a fleet-wide fact, and not the
// jennah region serving the request.
type MailConfig struct {
	// Sender selects the implementation: "logsender" (default), "sesv2", or "smtp".
	Sender string `yaml:"sender"`

	// From is the address recipients see, e.g.
	// "Jennah <notifications@mail.example.com>". Required when Sender sends.
	// It must be an identity the provider has verified.
	From string `yaml:"from"`

	// ReplyTo is optional and worth setting to a monitored address. An approver
	// who replies to an approval request is a human trying to answer; a reply that
	// bounces into nowhere is a support failure. Nothing parses inbound mail —
	// reply-to-approve is spoofable and is a permanent non-goal.
	ReplyTo string `yaml:"replyTo"`

	// ConsoleApprovalURL is the console page an emailed approval link points at,
	// e.g. "https://app.jennah.example.com/approvals". The capability token is
	// appended as a URL FRAGMENT (`#t=<token>`), never a path or query component,
	// so it reaches the approver's browser and no server log along the way.
	//
	// It lives under `mail` rather than in an approvals block because the mail
	// templates are what render it, and a link the platform cannot build is a
	// message it must not send.
	ConsoleApprovalURL string `yaml:"consoleApprovalURL"`

	// SES configures the "sesv2" sender. Ignored by any other sender.
	SES *SESConfig `yaml:"ses"`

	// SMTP configures the "smtp" sender. Ignored by any other sender.
	SMTP *SMTPConfig `yaml:"smtp"`
}

// SMTPConfig is the standard SMTP sender's configuration. It works with Amazon
// SES SMTP endpoints, corporate relays, Mailpit, Google Workspace, Microsoft
// 365, Resend, Postmark, Mailgun, and SendGrid.
type SMTPConfig struct {
	// Host is the SMTP server hostname or IP address (required).
	Host string `yaml:"host"`

	// Port is the SMTP TCP port. When zero, defaults to 587 for starttls, 465
	// for tls, and 25 for none.
	Port int `yaml:"port"`

	// Username and Password are optional SMTP AUTH credentials. Both accept
	// literal values or secret refs (env://, file://, aws-sm://, aws-ssm://,
	// or gcp-sm://). Setting exactly one is a configuration error.
	Username string `yaml:"username"`
	Password string `yaml:"password"`

	// TLSMode selects transport security: "starttls" (default), "tls"
	// (implicit TLS, e.g. port 465), or "none" (unencrypted, for local relays
	// such as Mailpit).
	TLSMode string `yaml:"tlsMode"`

	// InsecureSkipVerify disables TLS certificate verification. Use only for
	// self-signed internal relays.
	InsecureSkipVerify bool `yaml:"insecureSkipVerify"`

	// Timeout bounds dialing and the SMTP transaction as a Go duration (e.g.
	// "15s"). Defaults to 15s when empty.
	Timeout string `yaml:"timeout"`

	// LocalName is the hostname sent in EHLO/HELO. Defaults to "localhost".
	LocalName string `yaml:"localName"`
}

// SESConfig is the Amazon SES v2 sender's configuration.
type SESConfig struct {
	// Region is where the sending identity is verified. Unlike the marketplace
	// APIs (pinned to us-east-1 regardless of where jennah runs), this is a real
	// choice, and it must match where the domain was verified.
	Region string `yaml:"region"`

	// ConfigurationSet carries the event destinations (bounces, complaints,
	// deliveries) and reputation options for this traffic. Optional to send, and
	// the thing that keeps a sending domain deliverable over time.
	ConfigurationSet string `yaml:"configurationSet"`

	// AccessKeyID / SecretAccessKey are Secret Manager references (or literal
	// values in dev), resolved at startup. Leave both empty to fall through to the
	// AWS SDK's default credential chain, which is what a local developer with a
	// configured profile wants. Setting exactly one is a configuration error, not
	// a fallback.
	AccessKeyID     string `yaml:"accessKeyID"`
	SecretAccessKey string `yaml:"secretAccessKey"`

	// RoleARN, when set, is assumed using the credentials above before any mail is
	// sent, so the key pair needs only sts:AssumeRole and the ses:SendEmail grant
	// lives on the role.
	//
	// A plain literal, unlike the key pair above: an ARN is an identifier rather
	// than a secret, and the AWS account id it carries is already visible elsewhere
	// in this file (see billing.awsMarketplace). Routing it through Secret Manager
	// would add a paid secret and a resolution step to protect nothing.
	//
	// PREFER THIS SHAPE. The key jennah holds is long-lived with no rotation story;
	// chaining keeps its capability to one action, so the sending permission can be
	// rescoped or revoked by editing the role rather than re-issuing a credential,
	// and a leaked key grants nothing unless the role's trust policy also admits
	// whoever holds it.
	//
	// Valid with or without a key pair: without one, the SDK's default chain (an
	// instance role, a developer profile) becomes the assuming identity.
	RoleARN string `yaml:"roleARN"`

	// RoleSessionName labels the assumed session in CloudTrail so a send is
	// attributable to this service. Optional; the sender defaults it.
	RoleSessionName string `yaml:"roleSessionName"`
}

// MailSender returns the configured sender name, defaulting to the non-sending
// implementation. Every caller goes through this rather than reading the field, so
// "unset means do not send" is expressed once.
func (c *Config) MailSender() string {
	if c.Mail == nil || strings.TrimSpace(c.Mail.Sender) == "" {
		return MailSenderLog
	}
	return strings.TrimSpace(c.Mail.Sender)
}

// MailEnabled reports whether this deployment can actually deliver mail. It is
// false for the logging sender, which is what the startup line and the approvals
// wiring key on.
func (c *Config) MailEnabled() bool { return c.MailSender() != MailSenderLog }

// ValidateMail checks the mail block for the mistakes that are cheap to catch at
// startup and expensive to discover from a customer's missing email.
//
// It validates nothing that only the provider can answer — whether the sending
// domain is verified, whether the account is out of the SES sandbox. Those are
// rollout steps, and per-recipient delivery state is how they surface when missed.
func (c *Config) ValidateMail() error {
	// No block at all is valid and means "do not send".
	if c.Mail == nil {
		return nil
	}
	m := c.Mail

	// The sender name is settled first, so a typo reports itself rather than being
	// buried under a complaint about some other field.
	sender := c.MailSender()
	switch sender {
	case MailSenderLog, MailSenderSES, MailSenderSMTP:
	default:
		// An unrecognized name must not degrade to the default. A deployment that
		// meant to send and typed the name wrong would then run for weeks looking
		// healthy while delivering nothing.
		return fmt.Errorf("mail: unknown sender %q (want %q, %q, or %q)", m.Sender, MailSenderLog, MailSenderSES, MailSenderSMTP)
	}

	// THE CONSOLE URL IS REQUIRED FOR EVERY SENDER, logsender included.
	//
	// It is not a property of how a message is DELIVERED, it is a property of
	// whether a message can be BUILT: the templates render the approval link from
	// it, and rendering happens before any sender is involved. Scoping this to the
	// sending case (which it was, originally) meant a logsender deployment passed
	// startup and then failed at RENDER on every single notification, marking each
	// approver terminally undelivered. That is precisely the discover-it-at-the-
	// first-send failure this function exists to prevent, and it is worse than a bad
	// sender config because it presents as a mail problem when it is one missing
	// line of configuration.
	if err := validateConsoleApprovalURL(m.ConsoleApprovalURL); err != nil {
		return err
	}

	// logsender reaches no provider, so nothing below applies to it. A From or an
	// SES block left configured alongside it is not an error — it is exactly what a
	// deployment staged for cutover looks like.
	if sender == MailSenderLog {
		return nil
	}

	switch sender {
	case MailSenderSES:
		if m.SES == nil || strings.TrimSpace(m.SES.Region) == "" {
			return fmt.Errorf("mail: ses.region is required for sender %q", MailSenderSES)
		}
		if (m.SES.AccessKeyID == "") != (m.SES.SecretAccessKey == "") {
			// Half a key pair would otherwise fall silently through to whatever ambient
			// AWS identity the process finds and send as that.
			return fmt.Errorf("mail: ses.accessKeyID and ses.secretAccessKey must be set together")
		}
		// Shape-checked here because it is free, and a typo is otherwise discovered from
		// a per-approver delivery failure hours later.
		//
		// Whether the role EXISTS, and whether its trust policy admits the assuming
		// identity, are answered by STS at the first send. Checking that here would make
		// every instance's startup depend on STS being reachable, so a transient AWS blip
		// would stop a MIG bringing up new instances over a feature that is not on the
		// critical path.
		if arn := strings.TrimSpace(m.SES.RoleARN); arn != "" {
			if err := sesv2.ValidateRoleARN(arn); err != nil {
				return fmt.Errorf("mail: ses.roleARN: %w", err)
			}
		}

	case MailSenderSMTP:
		if m.SMTP == nil || strings.TrimSpace(m.SMTP.Host) == "" {
			return fmt.Errorf("mail: smtp.host is required for sender %q", MailSenderSMTP)
		}
		if _, err := smtpmail.ValidateTLSMode(m.SMTP.TLSMode); err != nil {
			return fmt.Errorf("mail: %w", err)
		}
		if m.SMTP.Port < 0 || m.SMTP.Port > 65535 {
			return fmt.Errorf("mail: smtp.port %d must be between 0 and 65535", m.SMTP.Port)
		}
		if (m.SMTP.Username == "") != (m.SMTP.Password == "") {
			return fmt.Errorf("mail: smtp.username and smtp.password must be set together")
		}
		if raw := strings.TrimSpace(m.SMTP.Timeout); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				return fmt.Errorf("mail: smtp.timeout %q must be a positive Go duration", m.SMTP.Timeout)
			}
		}
	}
	if strings.TrimSpace(m.From) == "" {
		return fmt.Errorf("mail: from is required for sender %q", sender)
	}
	if _, err := mail.ParseAddress(m.From); err != nil {
		return fmt.Errorf("mail: from %q is not a valid address: %w", m.From, err)
	}
	if m.ReplyTo != "" {
		if _, err := mail.ParseAddress(m.ReplyTo); err != nil {
			return fmt.Errorf("mail: replyTo %q is not a valid address: %w", m.ReplyTo, err)
		}
	}
	return nil
}

// validateConsoleApprovalURL checks the one field every sender needs, because it
// feeds the TEMPLATE rather than the transport.
func validateConsoleApprovalURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("mail: consoleApprovalURL is required whenever a mail block is present " +
			"(the approval templates render the link from it, so a notification cannot be built without it)")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("mail: consoleApprovalURL %q is not a valid URL: %w", raw, err)
	}
	if u.Host == "" || (u.Scheme != "https" && !(u.Scheme == "http" && isLoopbackHost(u.Hostname()))) {
		// http on non-loopback hosts would put a capability token on the wire in
		// clear text, and the token is the whole credential. Loopback http is
		// allowed for local development stacks such as Docker Compose + Mailpit.
		return fmt.Errorf("mail: consoleApprovalURL must be an absolute https URL (or http on loopback for local dev), got %q", raw)
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		// The fragment is where the token goes. A configured one would be
		// overwritten, so a deployment that set it believed something false about
		// the link it was about to mail.
		return fmt.Errorf("mail: consoleApprovalURL must not carry a fragment; the capability token is appended as one")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
