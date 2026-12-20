package oauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type mockMicrosoftServer struct {
	server *httptest.Server

	mu           sync.Mutex
	jwks         jwksDocument
	nextIDToken  string
	wantCode     string
	wantVerifier string
}

func newMockMicrosoftServer(t *testing.T, priv *rsa.PrivateKey, kid string) *mockMicrosoftServer {
	t.Helper()
	m := &mockMicrosoftServer{
		jwks: jwksDocument{
			Keys: []jwkEntry{{
				Kty: "RSA",
				Use: "sig",
				Kid: kid,
				Alg: "RS256",
				N:   base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
				E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes()),
			}},
		},
	}
	mux := http.NewServeMux()
	jwksHandler := func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		doc := m.jwks
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(doc)
	}
	tokenHandler := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.mu.Lock()
		wantCode, wantVerifier := m.wantCode, m.wantVerifier
		idTok := m.nextIDToken
		m.mu.Unlock()
		if wantCode != "" && r.FormValue("code") != wantCode {
			http.Error(w, "bad code", http.StatusBadRequest)
			return
		}
		if wantVerifier != "" && r.FormValue("code_verifier") != wantVerifier {
			http.Error(w, "bad verifier", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "ms-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	}
	for _, tenant := range []string{"common", "organizations", "consumers"} {
		mux.HandleFunc("/"+tenant+"/discovery/v2.0/keys", jwksHandler)
		mux.HandleFunc("/"+tenant+"/oauth2/v2.0/token", tokenHandler)
	}
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func signMSToken(t *testing.T, priv *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign rs256 token: %v", err)
	}
	return signed
}

func TestNewMicrosoftValidation(t *testing.T) {
	if _, err := NewMicrosoft(MicrosoftConfig{RedirectURL: "https://example.com/cb"}); err == nil {
		t.Fatal("expected error for empty clientID")
	}
	if _, err := NewMicrosoft(MicrosoftConfig{ClientID: "cid"}); err == nil {
		t.Fatal("expected error for empty redirectURL")
	}
	for _, bad := range []string{"invalid-tenant", "common/extra", "https://evil.test", "12345"} {
		if _, err := NewMicrosoft(MicrosoftConfig{
			ClientID:    "cid",
			RedirectURL: "https://example.com/cb",
			Tenant:      bad,
		}); err == nil {
			t.Fatalf("expected error for invalid tenant %q", bad)
		}
	}
	for _, good := range []string{"", "common", "ORGANIZATIONS", "consumers", "11111111-2222-3333-4444-555555555555"} {
		if _, err := NewMicrosoft(MicrosoftConfig{
			ClientID:    "cid",
			RedirectURL: "https://example.com/cb",
			Tenant:      good,
		}); err != nil {
			t.Fatalf("unexpected error for tenant %q: %v", good, err)
		}
	}
}

func TestMicrosoftAuthCodeURLAndCommonLogin(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "ms-key-1"
	const workTenant = "11111111-2222-3333-4444-555555555555"
	srv := newMockMicrosoftServer(t, priv, kid)
	prov, err := NewMicrosoft(MicrosoftConfig{
		ClientID:         "ms-client-id",
		ClientSecret:     "ms-client-secret",
		RedirectURL:      "https://jennah.example.com/auth/microsoft/callback",
		Tenant:           "common",
		AuthorityBaseURL: srv.server.URL,
		HTTPClient:       srv.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	rawURL := prov.AuthCodeURL("state-1", "verifier-1", "nonce-1")
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Path != "/common/oauth2/v2.0/authorize" {
		t.Fatalf("auth path = %q, want /common/oauth2/v2.0/authorize", u.Path)
	}
	if q.Get("nonce") != "nonce-1" || q.Get("prompt") != "select_account" || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected authorize query: %v", q)
	}

	srv.mu.Lock()
	srv.wantCode = "auth-code"
	srv.wantVerifier = "verifier-1"
	srv.nextIDToken = signMSToken(t, priv, kid, jwt.MapClaims{
		"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
		"tid":   workTenant,
		"aud":   "ms-client-id",
		"sub":   "ms-sub-123",
		"nonce": "nonce-1",
		"email": "alice@contoso.com",
		"name":  "Alice",
		"exp":   time.Now().Add(time.Hour).Unix(),
	})
	srv.mu.Unlock()

	id, err := prov.VerifyCode(context.Background(), "auth-code", "verifier-1", "nonce-1")
	if err != nil {
		t.Fatalf("VerifyCode failed: %v", err)
	}
	if id.ProviderUID != "ms-sub-123" || id.Email != "alice@contoso.com" || !id.EmailVerified || id.Name != "Alice" {
		t.Fatalf("unexpected identity: %+v", id)
	}
}

func TestMicrosoftPersonalTenantPolicy(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "ms-key-msa"
	srv := newMockMicrosoftServer(t, priv, kid)
	srv.nextIDToken = signMSToken(t, priv, kid, jwt.MapClaims{
		"iss":   srv.server.URL + "/" + microsoftConsumerTenantID + "/v2.0",
		"tid":   microsoftConsumerTenantID,
		"aud":   "ms-client-id",
		"sub":   "msa-sub",
		"nonce": "nonce-msa",
		"email": "user@outlook.com",
		"exp":   time.Now().Add(time.Hour).Unix(),
	})

	commonProv, err := NewMicrosoft(MicrosoftConfig{
		ClientID:         "ms-client-id",
		ClientSecret:     "secret",
		RedirectURL:      "https://jennah.example.com/auth/microsoft/callback",
		Tenant:           "common",
		AuthorityBaseURL: srv.server.URL,
		HTTPClient:       srv.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := commonProv.VerifyCode(context.Background(), "code", "v", "nonce-msa"); err != nil {
		t.Fatalf("expected personal MSA to succeed on common tenant, got: %v", err)
	}

	orgProv, err := NewMicrosoft(MicrosoftConfig{
		ClientID:         "ms-client-id",
		ClientSecret:     "secret",
		RedirectURL:      "https://jennah.example.com/auth/microsoft/callback",
		Tenant:           "organizations",
		AuthorityBaseURL: srv.server.URL,
		HTTPClient:       srv.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orgProv.VerifyCode(context.Background(), "code", "v", "nonce-msa"); err == nil {
		t.Fatal("expected personal MSA to be rejected on organizations tenant")
	}
}

func TestMicrosoftEmailFallbackAndExplicitUnverified(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "ms-key-email"
	const workTenant = "11111111-2222-3333-4444-555555555555"
	srv := newMockMicrosoftServer(t, priv, kid)
	prov, err := NewMicrosoft(MicrosoftConfig{
		ClientID:         "ms-client-id",
		ClientSecret:     "secret",
		RedirectURL:      "https://jennah.example.com/auth/microsoft/callback",
		Tenant:           "common",
		AuthorityBaseURL: srv.server.URL,
		HTTPClient:       srv.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	baseClaims := func() jwt.MapClaims {
		return jwt.MapClaims{
			"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
			"tid":   workTenant,
			"aud":   "ms-client-id",
			"sub":   "sub-email",
			"nonce": "n",
			"exp":   time.Now().Add(time.Hour).Unix(),
		}
	}

	// Fallback to preferred_username when it looks like an email.
	c := baseClaims()
	c["preferred_username"] = "bob@contoso.com"
	srv.nextIDToken = signMSToken(t, priv, kid, c)
	id, err := prov.VerifyCode(context.Background(), "code", "v", "n")
	if err != nil || id.Email != "bob@contoso.com" || !id.EmailVerified {
		t.Fatalf("preferred_username email fallback got (%+v, %v)", id, err)
	}

	// Non-email preferred_username leaves email empty and unverified.
	c = baseClaims()
	c["preferred_username"] = "bob"
	srv.nextIDToken = signMSToken(t, priv, kid, c)
	id, err = prov.VerifyCode(context.Background(), "code", "v", "n")
	if err != nil || id.Email != "" || id.EmailVerified {
		t.Fatalf("non-email preferred_username got (%+v, %v)", id, err)
	}

	// Explicit email_verified: false is honored.
	c = baseClaims()
	c["email"] = "bob@contoso.com"
	c["email_verified"] = false
	srv.nextIDToken = signMSToken(t, priv, kid, c)
	id, err = prov.VerifyCode(context.Background(), "code", "v", "n")
	if err != nil || id.Email != "bob@contoso.com" || id.EmailVerified {
		t.Fatalf("explicit email_verified=false got (%+v, %v)", id, err)
	}
}

func TestMicrosoftRejectsInvalidTokens(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "ms-key-bad"
	const workTenant = "11111111-2222-3333-4444-555555555555"
	const otherTenant = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	srv := newMockMicrosoftServer(t, priv, kid)
	prov, err := NewMicrosoft(MicrosoftConfig{
		ClientID:         "ms-client-id",
		ClientSecret:     "secret",
		RedirectURL:      "https://jennah.example.com/auth/microsoft/callback",
		Tenant:           "common",
		AuthorityBaseURL: srv.server.URL,
		HTTPClient:       srv.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	hsTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
		"tid":   workTenant,
		"aud":   "ms-client-id",
		"sub":   "sub",
		"nonce": "nonce",
		"exp":   time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		token string
	}{
		{
			name: "mismatched iss and tid",
			token: signMSToken(t, priv, kid, jwt.MapClaims{
				"iss":   srv.server.URL + "/" + otherTenant + "/v2.0",
				"tid":   workTenant,
				"aud":   "ms-client-id",
				"sub":   "sub",
				"nonce": "nonce",
				"exp":   time.Now().Add(time.Hour).Unix(),
			}),
		},
		{
			name: "malformed tid",
			token: signMSToken(t, priv, kid, jwt.MapClaims{
				"iss":   srv.server.URL + "/not-a-uuid/v2.0",
				"tid":   "not-a-uuid",
				"aud":   "ms-client-id",
				"sub":   "sub",
				"nonce": "nonce",
				"exp":   time.Now().Add(time.Hour).Unix(),
			}),
		},
		{
			name: "wrong nonce",
			token: signMSToken(t, priv, kid, jwt.MapClaims{
				"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
				"tid":   workTenant,
				"aud":   "ms-client-id",
				"sub":   "sub",
				"nonce": "other-nonce",
				"exp":   time.Now().Add(time.Hour).Unix(),
			}),
		},
		{
			name: "wrong aud",
			token: signMSToken(t, priv, kid, jwt.MapClaims{
				"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
				"tid":   workTenant,
				"aud":   "wrong-client-id",
				"sub":   "sub",
				"nonce": "nonce",
				"exp":   time.Now().Add(time.Hour).Unix(),
			}),
		},
		{
			name: "expired",
			token: signMSToken(t, priv, kid, jwt.MapClaims{
				"iss":   srv.server.URL + "/" + workTenant + "/v2.0",
				"tid":   workTenant,
				"aud":   "ms-client-id",
				"sub":   "sub",
				"nonce": "nonce",
				"exp":   time.Now().Add(-time.Hour).Unix(),
			}),
		},
		{
			name:  "symmetric hs256 rejected",
			token: hsTok,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.nextIDToken = tc.token
			if _, err := prov.VerifyCode(context.Background(), "code", "v", "nonce"); err == nil {
				t.Fatalf("expected VerifyCode error for %s", tc.name)
			}
		})
	}
}

func TestRegistryMicrosoft(t *testing.T) {
	reg := &Registry{}
	if reg.Microsoft() != nil {
		t.Fatal("expected nil before SetMicrosoft")
	}
	prov, err := NewMicrosoft(MicrosoftConfig{
		ClientID:    "cid",
		RedirectURL: "https://example.com/auth/microsoft/callback",
	})
	if err != nil {
		t.Fatal(err)
	}
	reg.SetMicrosoft(prov)
	if reg.Microsoft() != prov {
		t.Fatal("expected configured Microsoft provider")
	}
}
