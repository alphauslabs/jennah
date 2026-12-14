package smtp

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/mailer"
)

type fakeSMTP struct {
	mu             sync.Mutex
	allowStartTLS  bool
	implicitTLS    bool
	tlsCfg         *tls.Config
	expectAuthUser string
	expectAuthPass string
	rcptReply      string // e.g. "550 5.1.1 User unknown" or "451 Try again"
	mailReply      string
	authReply      string
	dataReply      string

	gotFrom    string
	gotTo      string
	gotData    string
	gotStartTL bool
	gotAuth    bool
}

func (f *fakeSMTP) start(t *testing.T) (host string, port int, stop func()) {
	t.Helper()
	var (
		ln  net.Listener
		err error
	)
	if f.implicitTLS {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", f.tlsCfg)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				f.serve(conn)
			}(c)
		}
	}()

	h, pStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	p, _ := strconv.Atoi(pStr)
	return h, p, func() {
		_ = ln.Close()
		wg.Wait()
	}
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	writeLine := func(s string) {
		_, _ = fmt.Fprintf(conn, "%s\r\n", s)
	}
	writeLine("220 fake.local ESMTP")
	inTLS := f.implicitTLS

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(line)

		switch {
		case strings.HasPrefix(upper, "EHLO "):
			writeLine("250-fake.local")
			if f.allowStartTLS && !inTLS {
				writeLine("250-STARTTLS")
			}
			writeLine("250 AUTH PLAIN")
		case upper == "STARTTLS":
			if !f.allowStartTLS || f.tlsCfg == nil {
				writeLine("502 Command not implemented")
				continue
			}
			writeLine("220 Ready to start TLS")
			tc := tls.Server(conn, f.tlsCfg)
			if err := tc.Handshake(); err != nil {
				return
			}
			conn = tc
			r = bufio.NewReader(conn)
			inTLS = true
			f.mu.Lock()
			f.gotStartTL = true
			f.mu.Unlock()
		case strings.HasPrefix(upper, "AUTH PLAIN "):
			f.mu.Lock()
			f.gotAuth = true
			reply := f.authReply
			f.mu.Unlock()
			if reply != "" {
				writeLine(reply)
			} else {
				writeLine("235 2.7.0 Authentication succeeded")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			f.mu.Lock()
			f.gotFrom = strings.TrimSpace(line[len("MAIL FROM:"):])
			reply := f.mailReply
			f.mu.Unlock()
			if reply != "" {
				writeLine(reply)
			} else {
				writeLine("250 OK")
			}
		case strings.HasPrefix(upper, "RCPT TO:"):
			f.mu.Lock()
			f.gotTo = strings.TrimSpace(line[len("RCPT TO:"):])
			reply := f.rcptReply
			f.mu.Unlock()
			if reply != "" {
				writeLine(reply)
			} else {
				writeLine("250 OK")
			}
		case upper == "DATA":
			writeLine("354 Start mail input")
			var body strings.Builder
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if dl == ".\r\n" || dl == ".\n" {
					break
				}
				body.WriteString(dl)
			}
			f.mu.Lock()
			f.gotData = body.String()
			reply := f.dataReply
			f.mu.Unlock()
			if reply != "" {
				writeLine(reply)
			} else {
				writeLine("250 OK queued")
			}
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("500 Unrecognized command")
		}
	}
}

func selfSignedTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}}
}

func TestNewValidation(t *testing.T) {
	valid := Config{
		Host: "smtp.example.com",
		From: "Jennah <notifications@example.com>",
	}
	if _, err := New(valid); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	for _, tc := range []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"missing host", func(c *Config) { c.Host = "" }, "host is required"},
		{"bad tls mode", func(c *Config) { c.TLSMode = "ssl" }, "unknown tlsMode"},
		{"port too high", func(c *Config) { c.Port = 70000 }, "port"},
		{"half credentials user", func(c *Config) { c.Username = "u" }, "username and password"},
		{"half credentials pass", func(c *Config) { c.Password = "p" }, "username and password"},
		{"missing from", func(c *Config) { c.From = "" }, "from address is required"},
		{"invalid from", func(c *Config) { c.From = "not-an-address" }, "invalid from"},
		{"crlf in from", func(c *Config) { c.From = "a@b.com\r\nBcc: evil@x.com" }, "CR or LF"},
		{"invalid replyTo", func(c *Config) { c.ReplyTo = "@@" }, "invalid replyTo"},
		{"negative timeout", func(c *Config) { c.Timeout = -time.Second }, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid
			tc.mutate(&c)
			_, err := New(c)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New() err = %v, want substring %q", err, tc.want)
			}
		})
	}
}

func TestSendPlaintextMultipart(t *testing.T) {
	srv := &fakeSMTP{}
	host, port, stop := srv.start(t)
	defer stop()

	s, err := New(Config{
		Host:    host,
		Port:    port,
		From:    "Jennah <notifications@example.com>",
		ReplyTo: "support@example.com",
		TLSMode: TLSModeNone,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = s.Send(context.Background(), mailer.Message{
		To:      "approver@example.com",
		Subject: "Approval requested",
		Text:    "Please review the request.",
		HTML:    "<p>Please review the request.</p>",
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.gotFrom != "<notifications@example.com>" {
		t.Errorf("MAIL FROM = %q, want <notifications@example.com>", srv.gotFrom)
	}
	if srv.gotTo != "<approver@example.com>" {
		t.Errorf("RCPT TO = %q, want <approver@example.com>", srv.gotTo)
	}
	for _, want := range []string{
		`From: "Jennah" <notifications@example.com>`,
		"Reply-To: <support@example.com>",
		"Subject: Approval requested",
		"multipart/alternative",
		"Please review the request.",
		"<p>Please review the request.</p>",
	} {
		if !strings.Contains(srv.gotData, want) {
			t.Errorf("DATA missing %q\n---\n%s", want, srv.gotData)
		}
	}
}

func TestSendStartTLSAndAuth(t *testing.T) {
	srv := &fakeSMTP{
		allowStartTLS: true,
		tlsCfg:        selfSignedTLS(t),
	}
	host, port, stop := srv.start(t)
	defer stop()

	s, err := New(Config{
		Host:               host,
		Port:               port,
		Username:           "ses-user",
		Password:           "ses-pass",
		From:               "notifications@example.com",
		TLSMode:            TLSModeStartTLS,
		InsecureSkipVerify: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := s.Send(context.Background(), mailer.Message{
		To:      "alice@example.com",
		Subject: "Test STARTTLS",
		Text:    "Hello",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !srv.gotStartTL {
		t.Error("expected STARTTLS handshake")
	}
	if !srv.gotAuth {
		t.Error("expected AUTH PLAIN")
	}
}

func TestSendStartTLSRefusesDowngrade(t *testing.T) {
	srv := &fakeSMTP{allowStartTLS: false}
	host, port, stop := srv.start(t)
	defer stop()

	s, err := New(Config{
		Host:    host,
		Port:    port,
		From:    "notifications@example.com",
		TLSMode: TLSModeStartTLS,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = s.Send(context.Background(), mailer.Message{
		To:      "alice@example.com",
		Subject: "No downgrade",
		Text:    "Hello",
	})
	if err == nil {
		t.Fatal("expected error when server does not advertise STARTTLS")
	}
	if mailer.Transient(err) {
		t.Errorf("missing STARTTLS should be permanent, got transient: %v", err)
	}
}

func TestSendImplicitTLS(t *testing.T) {
	srv := &fakeSMTP{
		implicitTLS: true,
		tlsCfg:      selfSignedTLS(t),
	}
	host, port, stop := srv.start(t)
	defer stop()

	s, err := New(Config{
		Host:               host,
		Port:               port,
		From:               "notifications@example.com",
		TLSMode:            TLSModeImplicit,
		InsecureSkipVerify: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := s.Send(context.Background(), mailer.Message{
		To:      "bob@example.com",
		Subject: "Implicit TLS",
		Text:    "Hello",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		name          string
		setup         func(*fakeSMTP)
		wantTransient bool
		wantRecipient bool
	}{
		{
			name:          "rcpt 550 user unknown is permanent recipient rejection",
			setup:         func(f *fakeSMTP) { f.rcptReply = "550 5.1.1 User unknown" },
			wantTransient: false,
			wantRecipient: true,
		},
		{
			name:          "rcpt 451 greylisted is transient",
			setup:         func(f *fakeSMTP) { f.rcptReply = "451 4.7.1 Try again later" },
			wantTransient: true,
			wantRecipient: false,
		},
		{
			name:          "mail from 550 unverified sender is permanent non-recipient",
			setup:         func(f *fakeSMTP) { f.mailReply = "550 Message rejected: Email address is not verified" },
			wantTransient: false,
			wantRecipient: false,
		},
		{
			name:          "data 421 throttling is transient",
			setup:         func(f *fakeSMTP) { f.dataReply = "421 4.4.2 Rate limit exceeded" },
			wantTransient: true,
			wantRecipient: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &fakeSMTP{}
			tc.setup(srv)
			host, port, stop := srv.start(t)
			defer stop()

			s, err := New(Config{
				Host:    host,
				Port:    port,
				From:    "notifications@example.com",
				TLSMode: TLSModeNone,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			err = s.Send(context.Background(), mailer.Message{
				To:      "alice@example.com",
				Subject: "Test",
				Text:    "Body",
			})
			if err == nil {
				t.Fatal("expected Send error, got nil")
			}
			var me *mailer.Error
			if !errors.As(err, &me) {
				t.Fatalf("expected *mailer.Error, got %T: %v", err, err)
			}
			if mailer.Transient(err) != tc.wantTransient {
				t.Errorf("Transient(%v) = %v, want %v", err, mailer.Transient(err), tc.wantTransient)
			}
			if mailer.Recipient(err) != tc.wantRecipient {
				t.Errorf("Recipient(%v) = %v, want %v", err, mailer.Recipient(err), tc.wantRecipient)
			}
		})
	}
}

func TestClassifyUnit(t *testing.T) {
	if err := classify("smtp.Rcpt", &textproto.Error{Code: 553, Msg: "invalid"}, true); !mailer.Recipient(err) {
		t.Errorf("553 at rcpt should be recipient rejection: %v", err)
	}
	if err := classify("smtp.Auth", &textproto.Error{Code: 535, Msg: "bad creds"}, false); mailer.Transient(err) || mailer.Recipient(err) {
		t.Errorf("535 at auth should be permanent non-recipient: %v", err)
	}
	if err := classify("smtp.Dial", errors.New("connection refused"), false); !mailer.Transient(err) {
		t.Errorf("dial error should be transient: %v", err)
	}
}

func TestHeaderInjectionRejected(t *testing.T) {
	s, err := New(Config{
		Host:    "127.0.0.1",
		Port:    2525,
		From:    "notifications@example.com",
		TLSMode: TLSModeNone,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Send(context.Background(), mailer.Message{
		To:      "alice@example.com",
		Subject: "Hello\r\nBcc: evil@example.com",
		Text:    "Body",
	})
	if err == nil || mailer.Transient(err) {
		t.Fatalf("expected permanent error for CRLF in subject, got %v", err)
	}
}
