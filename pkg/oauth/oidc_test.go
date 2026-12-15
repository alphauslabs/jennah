package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type mockOIDCServer struct {
	server *httptest.Server

	mu            sync.Mutex
	jwks          jwksDocument
	nextIDToken   string
	nextAccessTok string
	userinfo      map[string]any
	wantCode      string
	wantVerifier  string
	jwksFetches   int
}

func newMockOIDCServer(t *testing.T) *mockOIDCServer {
	t.Helper()
	m := &mockOIDCServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(oidcDiscoveryDoc{
			Issuer:                m.server.URL,
			AuthorizationEndpoint: m.server.URL + "/authorize",
			TokenEndpoint:         m.server.URL + "/token",
			JWKSURI:               m.server.URL + "/jwks",
			UserinfoEndpoint:      m.server.URL + "/userinfo",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.jwksFetches++
		doc := m.jwks
		m.mu.Unlock()
		_ = json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		m.mu.Lock()
		wantCode, wantVerifier := m.wantCode, m.wantVerifier
		idTok, accessTok := m.nextIDToken, m.nextAccessTok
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
			"access_token": accessTok,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		ui := m.userinfo
		m.mu.Unlock()
		if ui == nil {
			http.Error(w, "no userinfo", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(ui)
	})
	m.server = httptest.NewServer(mux)
	t.Cleanup(m.server.Close)
	return m
}

func rsaJWK(kid string, pub *rsa.PublicKey) jwkEntry {
	return jwkEntry{
		Kty: "RSA",
		Use: "sig",
		Kid: kid,
		Alg: "RS256",
		N:   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func ecJWK(kid string, pub *ecdsa.PublicKey) jwkEntry {
	byteLen := (pub.Curve.Params().BitSize + 7) / 8
	return jwkEntry{
		Kty: "EC",
		Use: "sig",
		Kid: kid,
		Alg: "ES256",
		Crv: "P-256",
		X:   base64.RawURLEncoding.EncodeToString(pub.X.FillBytes(make([]byte, byteLen))),
		Y:   base64.RawURLEncoding.EncodeToString(pub.Y.FillBytes(make([]byte, byteLen))),
	}
}

func edJWK(kid string, pub ed25519.PublicKey) jwkEntry {
	return jwkEntry{
		Kty: "OKP",
		Use: "sig",
		Kid: kid,
		Alg: "EdDSA",
		Crv: "Ed25519",
		X:   base64.RawURLEncoding.EncodeToString(pub),
	}
}

func signToken(t *testing.T, method jwt.SigningMethod, kid string, key any, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(method, claims)
	if kid != "" {
		tok.Header["kid"] = kid
	}
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed
}

func TestOIDCProviderVerifyRSAECAndEdDSA(t *testing.T) {
	ctx := context.Background()
	srv := newMockOIDCServer(t)

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edPub, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	srv.jwks = jwksDocument{Keys: []jwkEntry{
		rsaJWK("rsa-1", &rsaKey.PublicKey),
		ecJWK("ec-1", &ecKey.PublicKey),
		edJWK("ed-1", edPub),
	}}

	prov, err := NewOIDC(ctx, OIDCConfig{
		IssuerURL:    srv.server.URL,
		ClientID:     "client-123",
		ClientSecret: "secret-xyz",
		RedirectURL:  "https://jennah.example.com/auth/oidc/callback",
		HTTPClient:   srv.server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}

	authURL := prov.AuthCodeURL("state-1", "verifier-1", "nonce-1")
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse auth url: %v", err)
	}
	q := u.Query()
	if q.Get("state") != "state-1" || q.Get("nonce") != "nonce-1" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("unexpected auth URL query: %v", q)
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("scope missing openid: %q", q.Get("scope"))
	}

	cases := []struct {
		name   string
		method jwt.SigningMethod
		kid    string
		key    any
		sub    string
	}{
		{"RS256", jwt.SigningMethodRS256, "rsa-1", rsaKey, "sub-rsa"},
		{"ES256", jwt.SigningMethodES256, "ec-1", ecKey, "sub-ec"},
		{"EdDSA", jwt.SigningMethodEdDSA, "ed-1", edPriv, "sub-ed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.mu.Lock()
			srv.wantCode = "code-" + tc.name
			srv.wantVerifier = "verifier-1"
			srv.nextAccessTok = "at-" + tc.name
			srv.nextIDToken = signToken(t, tc.method, tc.kid, tc.key, jwt.MapClaims{
				"iss":            srv.server.URL,
				"aud":            "client-123",
				"sub":            tc.sub,
				"nonce":          "nonce-1",
				"email":          tc.sub + "@example.com",
				"email_verified": true,
				"name":           "Alice",
				"picture":        "https://example.com/a.png",
				"exp":            time.Now().Add(5 * time.Minute).Unix(),
			})
			srv.mu.Unlock()

			id, err := prov.VerifyCode(ctx, "code-"+tc.name, "verifier-1", "nonce-1")
			if err != nil {
				t.Fatalf("VerifyCode: %v", err)
			}
			if id.ProviderUID != tc.sub || id.Email != tc.sub+"@example.com" || !id.EmailVerified || id.Name != "Alice" || id.Picture != "https://example.com/a.png" {
				t.Fatalf("unexpected identity: %+v", id)
			}
		})
	}
}

func TestOIDCProviderKeyRotationAndUserinfoFallback(t *testing.T) {
	ctx := context.Background()
	srv := newMockOIDCServer(t)

	key1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	key2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srv.jwks = jwksDocument{Keys: []jwkEntry{ecJWK("k1", &key1.PublicKey)}}

	prov, err := NewOIDC(ctx, OIDCConfig{
		IssuerURL:          srv.server.URL,
		ClientID:           "client-123",
		RedirectURL:        "https://jennah.example.com/auth/oidc/callback",
		TrustEmailVerified: true,
		HTTPClient:         srv.server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}
	// Reset backoff so immediate rotation test triggers a JWKS refetch.
	op := prov.(*oidcProvider)
	op.mu.Lock()
	op.lastRefresh = time.Time{}
	op.mu.Unlock()

	// Rotate JWKS to k2 and omit email from ID token so userinfo is used.
	srv.mu.Lock()
	srv.jwks = jwksDocument{Keys: []jwkEntry{ecJWK("k2", &key2.PublicKey)}}
	srv.nextAccessTok = "access-tok"
	srv.userinfo = map[string]any{
		"sub":   "u-rot",
		"email": "rot@corp.example.com",
		"name":  "Corp User",
	}
	srv.nextIDToken = signToken(t, jwt.SigningMethodES256, "k2", key2, jwt.MapClaims{
		"iss":   srv.server.URL,
		"aud":   "client-123",
		"sub":   "u-rot",
		"nonce": "nonce-rot",
		"exp":   time.Now().Add(5 * time.Minute).Unix(),
	})
	srv.mu.Unlock()

	id, err := prov.VerifyCode(ctx, "code-rot", "ver-rot", "nonce-rot")
	if err != nil {
		t.Fatalf("VerifyCode after key rotation: %v", err)
	}
	if id.ProviderUID != "u-rot" || id.Email != "rot@corp.example.com" || !id.EmailVerified || id.Name != "Corp User" {
		t.Fatalf("unexpected identity: %+v", id)
	}
}

func TestOIDCProviderRejections(t *testing.T) {
	ctx := context.Background()
	srv := newMockOIDCServer(t)

	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	srv.jwks = jwksDocument{Keys: []jwkEntry{ecJWK("k1", &key.PublicKey)}}

	prov, err := NewOIDC(ctx, OIDCConfig{
		IssuerURL:   srv.server.URL,
		ClientID:    "client-123",
		RedirectURL: "https://jennah.example.com/auth/oidc/callback",
		HTTPClient:  srv.server.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}

	cases := []struct {
		name  string
		token string
	}{
		{
			name: "bad nonce",
			token: signToken(t, jwt.SigningMethodES256, "k1", key, jwt.MapClaims{
				"iss": srv.server.URL, "aud": "client-123", "sub": "u1", "nonce": "wrong",
				"exp": time.Now().Add(5 * time.Minute).Unix(),
			}),
		},
		{
			name: "wrong audience",
			token: signToken(t, jwt.SigningMethodES256, "k1", key, jwt.MapClaims{
				"iss": srv.server.URL, "aud": "other-client", "sub": "u1", "nonce": "n1",
				"exp": time.Now().Add(5 * time.Minute).Unix(),
			}),
		},
		{
			name: "wrong issuer",
			token: signToken(t, jwt.SigningMethodES256, "k1", key, jwt.MapClaims{
				"iss": "https://evil.example.com", "aud": "client-123", "sub": "u1", "nonce": "n1",
				"exp": time.Now().Add(5 * time.Minute).Unix(),
			}),
		},
		{
			name: "expired",
			token: signToken(t, jwt.SigningMethodES256, "k1", key, jwt.MapClaims{
				"iss": srv.server.URL, "aud": "client-123", "sub": "u1", "nonce": "n1",
				"exp": time.Now().Add(-2 * time.Minute).Unix(),
			}),
		},
		{
			name: "symmetric HS256 rejected",
			token: signToken(t, jwt.SigningMethodHS256, "k1", []byte("shared-secret"), jwt.MapClaims{
				"iss": srv.server.URL, "aud": "client-123", "sub": "u1", "nonce": "n1",
				"exp": time.Now().Add(5 * time.Minute).Unix(),
			}),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv.mu.Lock()
			srv.nextIDToken = tc.token
			srv.mu.Unlock()
			if _, err := prov.VerifyCode(ctx, "c1", "v1", "n1"); err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

func TestOIDCInternalBaseURLSplitHorizon(t *testing.T) {
	ctx := context.Background()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	const publicIssuer = "http://localhost:5556/dex"
	var idTok string

	mux := http.NewServeMux()
	mux.HandleFunc("/dex/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(oidcDiscoveryDoc{
			Issuer:                publicIssuer,
			AuthorizationEndpoint: publicIssuer + "/auth",
			TokenEndpoint:         publicIssuer + "/token",
			JWKSURI:               publicIssuer + "/keys",
			UserinfoEndpoint:      publicIssuer + "/userinfo",
		})
	})
	mux.HandleFunc("/dex/keys", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwksDocument{Keys: []jwkEntry{edJWK("k-ed", pub)}})
	})
	mux.HandleFunc("/dex/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-1",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	})
	internalSrv := httptest.NewServer(mux)
	t.Cleanup(internalSrv.Close)

	idTok = signToken(t, jwt.SigningMethodEdDSA, "k-ed", priv, jwt.MapClaims{
		"iss":            publicIssuer,
		"aud":            "jennah-local",
		"sub":            "local-dev-user",
		"email":          "dev@localhost",
		"email_verified": true,
		"name":           "Local Dev",
		"nonce":          "nonce-1",
		"exp":            time.Now().Add(5 * time.Minute).Unix(),
	})

	prov, err := NewOIDC(ctx, OIDCConfig{
		IssuerURL:       publicIssuer,
		InternalBaseURL: internalSrv.URL + "/dex",
		ClientID:        "jennah-local",
		ClientSecret:    "secret",
		RedirectURL:     "http://localhost:8090/auth/oidc/callback",
		HTTPClient:      internalSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewOIDC: %v", err)
	}

	// Browser authorization redirect must still target the public issuer URL.
	authURL := prov.AuthCodeURL("state-1", "verifier-1", "nonce-1")
	if !strings.HasPrefix(authURL, publicIssuer+"/auth?") {
		t.Fatalf("AuthCodeURL = %q, want prefix %q", authURL, publicIssuer+"/auth?")
	}

	// Back-channel token exchange and JWKS verification must use InternalBaseURL
	// while still validating iss against publicIssuer.
	id, err := prov.VerifyCode(ctx, "code-1", "verifier-1", "nonce-1")
	if err != nil {
		t.Fatalf("VerifyCode: %v", err)
	}
	if id.Email != "dev@localhost" || id.ProviderUID != "local-dev-user" {
		t.Fatalf("unexpected identity: %+v", id)
	}
}
