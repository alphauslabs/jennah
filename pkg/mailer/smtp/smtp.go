// Package smtp implements mailer.Sender over standard SMTP (RFC 5321/5322).
//
// It uses only the Go standard library (net/smtp and crypto/tls) and supports
// STARTTLS (default, e.g. port 587), implicit TLS (e.g. port 465), and
// unencrypted connections for local development relays such as Mailpit. It works
// with Amazon SES SMTP endpoints, corporate Postfix/Exchange relays, Google
// Workspace, Microsoft 365, Resend, Postmark, Mailgun, and SendGrid.
package smtp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer"
)

// Supported TLS modes for SMTP connections.
const (
	// TLSModeStartTLS connects over plain TCP and upgrades via STARTTLS before
	// sending credentials or message data. Fails if the server does not
	// advertise STARTTLS.
	TLSModeStartTLS = "starttls"
	// TLSModeImplicit establishes a TLS connection immediately (e.g. port 465).
	TLSModeImplicit = "tls"
	// TLSModeNone connects over plain TCP without TLS (for local relays such as
	// Mailpit or localhost-only submission relays).
	TLSModeNone = "none"
)

const defaultTimeout = 15 * time.Second

// Config holds the resolved parameters for an SMTP mail sender. Secret values
// (such as Password) must already be resolved by the caller.
type Config struct {
	// Host is the SMTP server hostname or IP address (required).
	Host string
	// Port is the SMTP server TCP port. When zero, defaults to 587 for
	// starttls, 465 for tls, and 25 for none.
	Port int
	// Username and Password are optional SMTP AUTH credentials (PLAIN). Setting
	// exactly one is a configuration error.
	Username string
	Password string
	// From is the envelope and header sender address, e.g.
	// "Jennah <notifications@mail.example.com>" (required).
	From string
	// ReplyTo is an optional Reply-To header address.
	ReplyTo string
	// TLSMode selects the transport security mode: "starttls" (default), "tls",
	// or "none".
	TLSMode string
	// InsecureSkipVerify disables TLS certificate verification. Use only for
	// self-signed internal relays or tests.
	InsecureSkipVerify bool
	// Timeout bounds dialing and the full SMTP transaction. Defaults to 15s.
	Timeout time.Duration
	// LocalName is the hostname sent in EHLO/HELO. Defaults to "localhost".
	LocalName string
}

// ValidateTLSMode reports whether mode is empty or one of the supported TLS
// modes. Exported so the app config layer shares the exact same rules.
func ValidateTLSMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return TLSModeStartTLS, nil
	}
	switch mode {
	case TLSModeStartTLS, TLSModeImplicit, TLSModeNone:
		return mode, nil
	default:
		return "", fmt.Errorf("smtp: unknown tlsMode %q (want %q, %q, or %q)",
			raw, TLSModeStartTLS, TLSModeImplicit, TLSModeNone)
	}
}

// DefaultPort returns the standard port for a normalized TLS mode.
func DefaultPort(tlsMode string) int {
	switch tlsMode {
	case TLSModeImplicit:
		return 465
	case TLSModeNone:
		return 25
	default:
		return 587
	}
}

// Sender sends messages over SMTP.
type Sender struct {
	cfg      Config
	fromAddr string // bare envelope address parsed from cfg.From
	fromHdr  string // formatted RFC 5322 From header
	replyHdr string // formatted RFC 5322 Reply-To header (empty when unset)
	tlsMode  string
	port     int
	timeout  time.Duration
}

var _ mailer.Sender = (*Sender)(nil)

// New validates cfg and constructs an SMTP sender. It performs local config
// validation only and does not dial the server at startup so transient mail
// relay outages do not block server boot.
func New(cfg Config) (*Sender, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	if cfg.Host == "" {
		return nil, fmt.Errorf("smtp: host is required")
	}
	tlsMode, err := ValidateTLSMode(cfg.TLSMode)
	if err != nil {
		return nil, err
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultPort(tlsMode)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("smtp: port %d must be between 1 and 65535", port)
	}
	if (cfg.Username == "") != (cfg.Password == "") {
		return nil, fmt.Errorf("smtp: username and password must be set together")
	}
	if strings.TrimSpace(cfg.From) == "" {
		return nil, fmt.Errorf("smtp: from address is required")
	}
	if hasCRLF(cfg.From) {
		return nil, fmt.Errorf("smtp: from address must not contain CR or LF")
	}
	parsedFrom, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("smtp: invalid from address %q: %w", cfg.From, err)
	}
	var replyHdr string
	if strings.TrimSpace(cfg.ReplyTo) != "" {
		if hasCRLF(cfg.ReplyTo) {
			return nil, fmt.Errorf("smtp: replyTo address must not contain CR or LF")
		}
		parsedReply, err := mail.ParseAddress(cfg.ReplyTo)
		if err != nil {
			return nil, fmt.Errorf("smtp: invalid replyTo address %q: %w", cfg.ReplyTo, err)
		}
		replyHdr = parsedReply.String()
	}
	timeout := cfg.Timeout
	if timeout < 0 {
		return nil, fmt.Errorf("smtp: timeout must be positive, got %v", timeout)
	}
	if timeout == 0 {
		timeout = defaultTimeout
	}
	return &Sender{
		cfg:      cfg,
		fromAddr: parsedFrom.Address,
		fromHdr:  parsedFrom.String(),
		replyHdr: replyHdr,
		tlsMode:  tlsMode,
		port:     port,
		timeout:  timeout,
	}, nil
}

func (s *Sender) Name() string { return "smtp" }

// Send delivers one email over SMTP and classifies provider errors into
// mailer.Error.
func (s *Sender) Send(ctx context.Context, m mailer.Message) error {
	if err := m.Validate(); err != nil {
		return mailer.Permanentf("smtp.Send", err)
	}
	if hasCRLF(m.To) || hasCRLF(m.Subject) {
		return mailer.Permanentf("smtp.Send", fmt.Errorf("message headers must not contain CR or LF"))
	}
	parsedTo, err := mail.ParseAddress(m.To)
	if err != nil {
		return mailer.RecipientRejectedf("smtp.Send", fmt.Errorf("invalid recipient %q: %w", m.To, err))
	}

	raw, err := s.buildMIME(parsedTo, m)
	if err != nil {
		return mailer.Permanentf("smtp.BuildMIME", err)
	}

	sendCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.port))
	tlsCfg := &tls.Config{
		ServerName:         s.cfg.Host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: s.cfg.InsecureSkipVerify,
	}

	var conn net.Conn
	dialer := &net.Dialer{Timeout: s.timeout}
	if s.tlsMode == TLSModeImplicit {
		td := &tls.Dialer{NetDialer: dialer, Config: tlsCfg}
		conn, err = td.DialContext(sendCtx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(sendCtx, "tcp", addr)
	}
	if err != nil {
		return mailer.Transientf("smtp.Dial", err)
	}
	defer conn.Close()

	if deadline, ok := sendCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopClose := context.AfterFunc(sendCtx, func() {
		_ = conn.Close()
	})
	defer stopClose()

	client, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return classify("smtp.NewClient", err, false)
	}
	defer client.Close()

	if localName := strings.TrimSpace(s.cfg.LocalName); localName != "" {
		if err := client.Hello(localName); err != nil {
			return classify("smtp.Hello", err, false)
		}
	}

	if s.tlsMode == TLSModeStartTLS {
		ok, _ := client.Extension("STARTTLS")
		if !ok {
			return mailer.Permanentf("smtp.StartTLS", fmt.Errorf("server %s does not advertise STARTTLS", addr))
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			return classify("smtp.StartTLS", err, false)
		}
	}

	if s.cfg.Username != "" {
		auth := smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)
		if err := client.Auth(auth); err != nil {
			return classify("smtp.Auth", err, false)
		}
	}

	if err := client.Mail(s.fromAddr); err != nil {
		return classify("smtp.Mail", err, false)
	}
	if err := client.Rcpt(parsedTo.Address); err != nil {
		return classify("smtp.Rcpt", err, true)
	}

	wc, err := client.Data()
	if err != nil {
		return classify("smtp.Data", err, false)
	}
	if _, err := wc.Write(raw); err != nil {
		_ = wc.Close()
		return classify("smtp.Write", err, false)
	}
	if err := wc.Close(); err != nil {
		return classify("smtp.DataClose", err, false)
	}

	// QUIT failure after DATA has been accepted does not undo delivery.
	_ = client.Quit()
	return nil
}

func (s *Sender) buildMIME(to *mail.Address, m mailer.Message) ([]byte, error) {
	var buf bytes.Buffer

	msgID := newMessageID(s.fromAddr)
	writeHeader(&buf, "From", s.fromHdr)
	writeHeader(&buf, "To", to.String())
	if s.replyHdr != "" {
		writeHeader(&buf, "Reply-To", s.replyHdr)
	}
	writeHeader(&buf, "Subject", mime.QEncoding.Encode("utf-8", m.Subject))
	writeHeader(&buf, "Date", time.Now().UTC().Format(time.RFC1123Z))
	writeHeader(&buf, "Message-ID", msgID)
	writeHeader(&buf, "MIME-Version", "1.0")

	if m.HTML == "" {
		writeHeader(&buf, "Content-Type", "text/plain; charset=UTF-8")
		writeHeader(&buf, "Content-Transfer-Encoding", "quoted-printable")
		buf.WriteString("\r\n")
		if err := writeQP(&buf, m.Text); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	mw := multipart.NewWriter(&buf)
	writeHeader(&buf, "Content-Type", fmt.Sprintf("multipart/alternative; boundary=%q", mw.Boundary()))
	buf.WriteString("\r\n")

	if err := writePart(mw, "text/plain; charset=UTF-8", m.Text); err != nil {
		return nil, err
	}
	if err := writePart(mw, "text/html; charset=UTF-8", m.HTML); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeHeader(buf *bytes.Buffer, k, v string) {
	buf.WriteString(k)
	buf.WriteString(": ")
	buf.WriteString(v)
	buf.WriteString("\r\n")
}

func writePart(mw *multipart.Writer, contentType, body string) error {
	h := textproto.MIMEHeader{}
	h.Set("Content-Type", contentType)
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	pw, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	return writeQP(pw, body)
}

func writeQP(w interface{ Write([]byte) (int, error) }, body string) error {
	qp := quotedprintable.NewWriter(w)
	if _, err := qp.Write([]byte(body)); err != nil {
		return err
	}
	return qp.Close()
}

func newMessageID(fromAddr string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	domain := "localhost"
	if _, d, ok := strings.Cut(fromAddr, "@"); ok && d != "" {
		domain = d
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(b[:]), domain)
}

func hasCRLF(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}

// classify maps SMTP protocol and transport errors into mailer.Error.
//
// SMTP reply code ranges (RFC 5321):
//   - 4xx: transient negative completion (greylisting, throttling, server busy).
//   - 5xx: permanent negative completion. At the RCPT TO stage, 550/551/553
//     indicate a rejected destination address (RecipientRejectedf); other 5xx
//     errors (auth failure, unverified sender, syntax error) are Permanentf.
//   - Non-SMTP errors (network timeouts, EOF, TLS errors) are Transientf per
//     the pkg/mailer fail-retryable invariant.
func classify(op string, err error, rcptStage bool) error {
	var tp *textproto.Error
	if errors.As(err, &tp) {
		switch {
		case tp.Code >= 400 && tp.Code < 500:
			return mailer.Transientf(op, err)
		case tp.Code >= 500 && tp.Code < 600:
			if rcptStage && (tp.Code == 550 || tp.Code == 551 || tp.Code == 553) {
				return mailer.RecipientRejectedf(op, err)
			}
			return mailer.Permanentf(op, err)
		}
	}
	return mailer.Transientf(op, err)
}
