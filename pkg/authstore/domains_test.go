package authstore

import (
	"errors"
	"strings"
	"testing"
)

func TestNormalizeDomain(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr error
	}{
		{"normalizes case and trailing dot", "  Acme.COM. ", "acme.com", nil},
		{"subdomain allowed", "corp.acme.co.uk", "corp.acme.co.uk", nil},
		{"empty rejected", "   ", "", ErrDomainInvalid},
		{"single label rejected", "localhost", "", ErrDomainInvalid},
		{"email rejected", "alice@acme.com", "", ErrDomainInvalid},
		{"url rejected", "https://acme.com", "", ErrDomainInvalid},
		{"leading hyphen rejected", "-acme.com", "", ErrDomainInvalid},
		{"numeric tld rejected", "acme.123", "", ErrDomainInvalid},
		{"gmail rejected", "gmail.com", "", ErrDomainConsumer},
		{"googlemail uppercase rejected", "GOOGLEMAIL.COM.", "", ErrDomainConsumer},
		{"outlook rejected", "outlook.com", "", ErrDomainConsumer},
		{"hotmail rejected", "hotmail.com", "", ErrDomainConsumer},
		{"live rejected", "live.com", "", ErrDomainConsumer},
		{"yahoo rejected", "yahoo.com", "", ErrDomainConsumer},
		{"icloud rejected", "icloud.com", "", ErrDomainConsumer},
		{"proton.me rejected", "proton.me", "", ErrDomainConsumer},
		{"protonmail rejected", "protonmail.com", "", ErrDomainConsumer},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeDomain(tc.in)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("NormalizeDomain(%q) err = %v, want %v", tc.in, err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("NormalizeDomain(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestComputeVerifiedDomain(t *testing.T) {
	cases := []struct {
		name     string
		provider string
		verified bool
		email    string
		hd       string
		want     string
	}{
		{"google workspace matching hd", "google", true, "Alice@Acme.COM", "ACME.COM.", "acme.com"},
		{"consumer google no hd", "google", true, "alice@acme.com", "", ""},
		{"unverified email", "google", false, "alice@acme.com", "acme.com", ""},
		{"mismatched hd", "google", true, "alice@other.example", "acme.com", ""},
		{"github ignored even with hd", "github", true, "alice@acme.com", "acme.com", ""},
		{"ripple ignored even with hd", "ripple", true, "alice@acme.com", "acme.com", ""},
		{"malformed email", "google", true, "not-an-email", "acme.com", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ComputeVerifiedDomain(tc.provider, tc.verified, tc.email, tc.hd)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDomainTXTHelpers(t *testing.T) {
	tok, err := NewDomainVerificationToken()
	if err != nil {
		t.Fatalf("NewDomainVerificationToken: %v", err)
	}
	if len(tok) != 64 {
		t.Fatalf("token length = %d, want 64", len(tok))
	}
	if got := DomainTXTHost("acme.com"); got != "_jennah-verify.acme.com" {
		t.Fatalf("DomainTXTHost = %q", got)
	}
	if got := DomainTXTValue(tok); !strings.HasPrefix(got, "jennah-site-verification=") {
		t.Fatalf("DomainTXTValue = %q", got)
	}
}
