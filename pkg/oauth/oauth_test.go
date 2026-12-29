package oauth

import (
	"testing"

	"google.golang.org/api/idtoken"
)

func TestExtractGoogleIdentityHostedDomain(t *testing.T) {
	t.Run("workspace hd extracted", func(t *testing.T) {
		p := &idtoken.Payload{
			Subject: "sub-1",
			Claims: map[string]any{
				"nonce":          "n1",
				"email":          "alice@acme.com",
				"email_verified": true,
				"name":           "Alice",
				"picture":        "https://example.com/a.png",
				"hd":             "acme.com",
			},
		}
		got, err := extractGoogleIdentity(p, "n1")
		if err != nil {
			t.Fatalf("extractGoogleIdentity: %v", err)
		}
		if got.HostedDomain != "acme.com" {
			t.Fatalf("HostedDomain = %q, want %q", got.HostedDomain, "acme.com")
		}
		if got.Email != "alice@acme.com" || !got.EmailVerified {
			t.Fatalf("unexpected identity: %+v", got)
		}
	})

	t.Run("consumer account omits hd", func(t *testing.T) {
		p := &idtoken.Payload{
			Subject: "sub-2",
			Claims: map[string]any{
				"nonce":          "n2",
				"email":          "alice@acme.com",
				"email_verified": true,
			},
		}
		got, err := extractGoogleIdentity(p, "n2")
		if err != nil {
			t.Fatalf("extractGoogleIdentity: %v", err)
		}
		if got.HostedDomain != "" {
			t.Fatalf("HostedDomain = %q, want empty", got.HostedDomain)
		}
	})

	t.Run("non-matching hd passed through for store check", func(t *testing.T) {
		p := &idtoken.Payload{
			Subject: "sub-3",
			Claims: map[string]any{
				"nonce":          "n3",
				"email":          "alice@other.example",
				"email_verified": true,
				"hd":             "acme.com",
			},
		}
		got, err := extractGoogleIdentity(p, "n3")
		if err != nil {
			t.Fatalf("extractGoogleIdentity: %v", err)
		}
		if got.HostedDomain != "acme.com" || got.Email != "alice@other.example" {
			t.Fatalf("unexpected identity: %+v", got)
		}
	})

	t.Run("nonce mismatch fails", func(t *testing.T) {
		p := &idtoken.Payload{
			Subject: "sub-4",
			Claims: map[string]any{
				"nonce": "wrong",
			},
		}
		if _, err := extractGoogleIdentity(p, "expected"); err == nil {
			t.Fatal("expected nonce mismatch error")
		}
	})
}
