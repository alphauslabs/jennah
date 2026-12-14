package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	yaml "github.com/goccy/go-yaml"
)

// The default with no configuration is the non-sending implementation, and an
// empty `sender` is the same as no block. This is the property the whole rollout
// leans on: step 2 deploys the mail code and sends nothing.
func TestMailDefaultsToNotSending(t *testing.T) {
	const consoleURL = "https://app.example.com/approvals/decide"
	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"no block", Config{}},
		{"empty sender", Config{Mail: &MailConfig{ConsoleApprovalURL: consoleURL}}},
		{"blank sender", Config{Mail: &MailConfig{Sender: "   ", ConsoleApprovalURL: consoleURL}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.MailSender(); got != MailSenderLog {
				t.Errorf("MailSender() = %q, want %q", got, MailSenderLog)
			}
			if tc.cfg.MailEnabled() {
				t.Error("MailEnabled() = true with no configured sender; a deployment would attempt real delivery")
			}
			if err := tc.cfg.ValidateMail(); err != nil {
				t.Errorf("ValidateMail() = %v, want nil (an unconfigured deployment is valid)", err)
			}
		})
	}
}

// THE CONSOLE URL IS NEEDED BY THE TEMPLATE, NOT THE TRANSPORT, so it is required
// even for the non-sending implementation.
//
// This is a regression test for a real production failure: with the check scoped to
// the sending case, a logsender deployment started cleanly and then failed at render
// on every notification, recording each approver as permanently undelivered. Startup
// is the only place that is cheap to notice.
func TestConsoleURLIsRequiredEvenForLogsender(t *testing.T) {
	c := Config{Mail: &MailConfig{Sender: MailSenderLog}}
	err := c.ValidateMail()
	if err == nil {
		t.Fatal("ValidateMail() = nil for a logsender deployment with no consoleApprovalURL; " +
			"every approval notification would fail at render instead")
	}
	if !strings.Contains(err.Error(), "consoleApprovalURL") {
		t.Errorf("error should name the missing field, got %v", err)
	}

	// The same URL rules apply, whichever sender is configured.
	for _, bad := range []string{"http://app.example.com/x", "/relative", "https://app.example.com/x#frag"} {
		c := Config{Mail: &MailConfig{Sender: MailSenderLog, ConsoleApprovalURL: bad}}
		if err := c.ValidateMail(); err == nil {
			t.Errorf("ValidateMail() accepted %q under logsender", bad)
		}
	}

	// And a complete logsender block is valid, which is the staged-for-cutover state.
	ok := Config{Mail: &MailConfig{
		Sender:             MailSenderLog,
		ConsoleApprovalURL: "https://app.example.com/approvals/decide",
	}}
	if err := ok.ValidateMail(); err != nil {
		t.Errorf("ValidateMail() = %v for a complete logsender block", err)
	}
}

// A sender name that is not one this build knows must fail startup rather than
// degrade to the default. A deployment that meant to send and mistyped the name
// would otherwise run for weeks looking healthy while delivering nothing.
func TestMailUnknownSenderIsRejected(t *testing.T) {
	c := Config{Mail: &MailConfig{
		Sender:             "postmark",
		ConsoleApprovalURL: "https://app.example.com/approvals/decide",
	}}
	err := c.ValidateMail()
	if err == nil {
		t.Fatal("ValidateMail() = nil for an unknown sender; it would silently not send")
	}
	if !strings.Contains(err.Error(), "postmark") {
		t.Errorf("error should name the offending value, got %v", err)
	}
}

func validSES() *MailConfig {
	return &MailConfig{
		Sender:             MailSenderSES,
		From:               "Jennah <notifications@mail.example.com>",
		ConsoleApprovalURL: "https://app.example.com/approvals",
		SES:                &SESConfig{Region: "us-east-1"},
	}
}

func TestMailSESValidation(t *testing.T) {
	if err := (&Config{Mail: validSES()}).ValidateMail(); err != nil {
		t.Fatalf("valid SES config rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*MailConfig)
		want   string
	}{
		{"no region", func(m *MailConfig) { m.SES.Region = "" }, "ses.region"},
		{"no ses block", func(m *MailConfig) { m.SES = nil }, "ses.region"},
		{"no from", func(m *MailConfig) { m.From = "" }, "from is required"},
		{"malformed from", func(m *MailConfig) { m.From = "not an address" }, "not a valid address"},
		{"malformed replyTo", func(m *MailConfig) { m.ReplyTo = "@@" }, "not a valid address"},
		{"no console url", func(m *MailConfig) { m.ConsoleApprovalURL = "" }, "consoleApprovalURL is required"},
		// http would put the capability token on the wire in clear text, and the
		// token is the entire credential.
		{"plaintext console url", func(m *MailConfig) { m.ConsoleApprovalURL = "http://app.example.com/approvals" }, "absolute https"},
		{"relative console url", func(m *MailConfig) { m.ConsoleApprovalURL = "/approvals" }, "absolute https"},
		// A configured fragment would be overwritten by the token, so the
		// deployment believed something false about the link it was about to mail.
		{"console url with fragment", func(m *MailConfig) { m.ConsoleApprovalURL = "https://app.example.com/approvals#x" }, "must not carry a fragment"},
		// Half a key pair falls through to whatever ambient AWS identity the
		// process finds and sends as that.
		{"half a key pair", func(m *MailConfig) { m.SES.AccessKeyID = "AKIA..." }, "must be set together"},
		{"other half", func(m *MailConfig) { m.SES.SecretAccessKey = "shh" }, "must be set together"},
		// A typo'd role ARN is free to catch here and expensive to discover from a
		// per-approver delivery failure hours later.
		{"role arn not an arn", func(m *MailConfig) { m.SES.RoleARN = "jennah-ses" }, "roleARN"},
		{"role arn wrong service", func(m *MailConfig) { m.SES.RoleARN = "arn:aws:sts::1:assumed-role/x" }, "roleARN"},
		{"role arn is a user", func(m *MailConfig) { m.SES.RoleARN = "arn:aws:iam::1:user/x" }, "roleARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validSES()
			tc.mutate(m)
			err := (&Config{Mail: m}).ValidateMail()
			if err == nil {
				t.Fatalf("ValidateMail() = nil, want an error mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateMail() = %v, want an error mentioning %q", err, tc.want)
			}
		})
	}
}

// ROLE CHAINING is the preferred credential shape: the static key holds only
// sts:AssumeRole and the ses:SendEmail grant lives on the role, so the sending
// permission can be rescoped without re-issuing the credential jennah holds.
//
// It is valid both with a key pair (the key is the assuming identity) and without
// one (the SDK's default chain is), so neither combination may be rejected.
func TestMailSESRoleChaining(t *testing.T) {
	const roleARN = "arn:aws:iam::123456789012:role/jennah-ses"

	withKeys := validSES()
	withKeys.SES.AccessKeyID = "projects/p/secrets/id/versions/latest"
	withKeys.SES.SecretAccessKey = "projects/p/secrets/secret/versions/latest"
	withKeys.SES.RoleARN = roleARN
	if err := (&Config{Mail: withKeys}).ValidateMail(); err != nil {
		t.Errorf("key pair + roleARN rejected: %v", err)
	}

	// No key pair: the default chain assumes the role. Valid, and the shape a
	// deployment with an instance role would use.
	withoutKeys := validSES()
	withoutKeys.SES.RoleARN = roleARN
	if err := (&Config{Mail: withoutKeys}).ValidateMail(); err != nil {
		t.Errorf("roleARN with no key pair rejected: %v", err)
	}

	// And omitting it entirely stays valid, so this is additive.
	if err := (&Config{Mail: validSES()}).ValidateMail(); err != nil {
		t.Errorf("no roleARN rejected: %v", err)
	}

	// A session name is optional; the sender defaults it.
	named := validSES()
	named.SES.RoleARN = roleARN
	named.SES.RoleSessionName = "jennah-mail-prod"
	if err := (&Config{Mail: named}).ValidateMail(); err != nil {
		t.Errorf("roleSessionName rejected: %v", err)
	}
}

// A deployment staged for cutover — the SES identity configured, the sender still
// on the logging implementation — is a valid configuration, not an error. That is
// exactly what the rollout's "deploy with logsender, verify SES, then flip"
// sequence produces.
func TestMailStagedForCutoverIsValid(t *testing.T) {
	m := validSES()
	m.Sender = MailSenderLog
	if err := (&Config{Mail: m}).ValidateMail(); err != nil {
		t.Fatalf("staged-for-cutover config rejected: %v", err)
	}
}

func validSMTP() *MailConfig {
	return &MailConfig{
		Sender:             MailSenderSMTP,
		From:               "Jennah <notifications@mail.example.com>",
		ConsoleApprovalURL: "https://app.example.com/approvals",
		SMTP: &SMTPConfig{
			Host:    "email-smtp.us-east-1.amazonaws.com",
			Port:    587,
			TLSMode: "starttls",
		},
	}
}

func TestMailSMTPValidationAndBuild(t *testing.T) {
	if err := (&Config{Mail: validSMTP()}).ValidateMail(); err != nil {
		t.Fatalf("valid SMTP config rejected: %v", err)
	}

	// Loopback HTTP consoleApprovalURL is allowed for local development stacks
	// (such as Docker Compose + Mailpit), while non-loopback HTTP stays rejected.
	for _, localURL := range []string{
		"http://localhost:3000/approvals",
		"http://127.0.0.1:3000/approvals",
		"http://[::1]:3000/approvals",
	} {
		m := validSMTP()
		m.ConsoleApprovalURL = localURL
		m.SMTP.TLSMode = "none"
		m.SMTP.Host = "mailpit"
		m.SMTP.Port = 1025
		if err := (&Config{Mail: m}).ValidateMail(); err != nil {
			t.Errorf("loopback consoleApprovalURL %q rejected: %v", localURL, err)
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*MailConfig)
		want   string
	}{
		{"no smtp block", func(m *MailConfig) { m.SMTP = nil }, "smtp.host"},
		{"no host", func(m *MailConfig) { m.SMTP.Host = "" }, "smtp.host"},
		{"bad tls mode", func(m *MailConfig) { m.SMTP.TLSMode = "ssl" }, "unknown tlsMode"},
		{"port out of range", func(m *MailConfig) { m.SMTP.Port = 70000 }, "smtp.port"},
		{"half credentials user", func(m *MailConfig) { m.SMTP.Username = "u" }, "must be set together"},
		{"half credentials pass", func(m *MailConfig) { m.SMTP.Password = "p" }, "must be set together"},
		{"bad timeout", func(m *MailConfig) { m.SMTP.Timeout = "not-a-duration" }, "smtp.timeout"},
		{"zero timeout", func(m *MailConfig) { m.SMTP.Timeout = "0s" }, "smtp.timeout"},
		{"no from", func(m *MailConfig) { m.From = "" }, "from is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := validSMTP()
			tc.mutate(m)
			err := (&Config{Mail: m}).ValidateMail()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("ValidateMail() = %v, want substring %q", err, tc.want)
			}
		})
	}

	t.Setenv("TEST_SMTP_USER", "ses-user")
	t.Setenv("TEST_SMTP_PASS", "ses-pass")
	m := validSMTP()
	m.SMTP.Username = "env://TEST_SMTP_USER"
	m.SMTP.Password = "env://TEST_SMTP_PASS"
	m.SMTP.Timeout = "10s"
	s, err := (&Config{Mail: m}).NewMailSender(context.Background())
	if err != nil {
		t.Fatalf("NewMailSender(smtp): %v", err)
	}
	if s.Name() != "smtp" {
		t.Errorf("sender.Name() = %q, want smtp", s.Name())
	}
}

// The committed config.yaml must decode into Config and pass validation. Without
// this, a mail block whose shape has drifted from the struct is discovered at
// rollout instead of in CI.
func TestCommittedConfigMailBlockIsValid(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config.yaml"))
	if os.IsNotExist(err) {
		t.Skip("no repo-root config.yaml in OSS checkout")
	}
	if err != nil {
		t.Fatalf("read config.yaml: %v", err)
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatalf("decode config.yaml: %v", err)
	}
	if c.Mail == nil {
		t.Fatal("config.yaml has no mail block")
	}
	if err := c.ValidateMail(); err != nil {
		t.Fatalf("committed config.yaml fails mail validation: %v", err)
	}
	// NO ASSERTION ON WHETHER IT SENDS, in either direction.
	//
	// This used to require the committed config to be on `logsender`, so the
	// checked-in default could not ship a live sender by accident. That guard did its
	// job through the whole build-out and was deliberately retired when SES was
	// enabled; asserting the opposite now would be worse, because flipping back to
	// `logsender` is the documented rollback and a test must not stand in its way.
	//
	// What still matters is above: the block decodes and VALIDATES. With a live
	// sender that check carries more weight than it did, since ValidateMail is what
	// requires a From, a region, a whole key pair, and a console URL — each of which
	// is a way to ship a config that starts cleanly and mails nobody.
}

// `mail` is fleet-uniform: the sending identity customers see must not vary by
// which region handled the request. A region overlay that sets it would produce
// mail from different addresses for the same product.
//
// Overlays are not implemented yet (add-region-config-overlays), so today this
// scans an overlay directory that does not exist and passes vacuously. It is
// written now anyway, because the moment that directory appears this is the check
// nobody would think to add.
func TestMailIsNotARegionOverlayKey(t *testing.T) {
	dir := filepath.Join("..", "..", "deploy", "regions")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		t.Skipf("%s does not exist yet (add-region-config-overlays has not landed)", dir)
	}
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read overlay %s: %v", e.Name(), err)
		}
		var overlay map[string]any
		if err := yaml.Unmarshal(b, &overlay); err != nil {
			t.Fatalf("decode overlay %s: %v", e.Name(), err)
		}
		if _, ok := overlay["mail"]; ok {
			t.Errorf("region overlay %s sets `mail`, but the sending identity is fleet-uniform: "+
				"an approver would receive mail from a different address depending on which region "+
				"handled their request", e.Name())
		}
	}
}
