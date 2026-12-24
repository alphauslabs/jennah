package token

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	testIssuer   = "https://jennah.example.com"
	testAudience = "jennah"
)

func newTestSigner(t *testing.T, ttl time.Duration) (*Signer, ed25519.PrivateKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	s, err := NewSigner(pemKey, testIssuer, testAudience, ttl)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return s, priv
}

func TestMintVerifyRoundTrip(t *testing.T) {
	s, _ := newTestSigner(t, time.Hour)
	trialEnd := time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	tok, err := s.Mint("user-123", "a@b.com", "google", "ent-1", "trial", trialEnd)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.Verify(tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.Subject != "user-123" || claims.Email != "a@b.com" || claims.Provider != "google" || claims.EnterpriseID != "ent-1" {
		t.Fatalf("claims mismatch: %+v", claims)
	}
	if claims.Tier != "trial" {
		t.Fatalf("tier claim = %q, want trial", claims.Tier)
	}
	if claims.TrialEndsAt == nil || !claims.TrialEndsAt.Time.Equal(trialEnd) {
		t.Fatalf("trial_ends_at claim = %v, want %v", claims.TrialEndsAt, trialEnd)
	}
	if claims.ID == "" {
		t.Fatal("jti (ID) not set")
	}
}

func TestMintOmitsTrialWhenZero(t *testing.T) {
	s, _ := newTestSigner(t, time.Hour)
	tok, err := s.Mint("u", "e", "google", "ent-1", "trial", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	claims, err := s.Verify(tok)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if claims.TrialEndsAt != nil {
		t.Fatalf("trial_ends_at should be nil for zero deadline, got %v", claims.TrialEndsAt)
	}
}

func TestVerifyRejectsExpired(t *testing.T) {
	s, _ := newTestSigner(t, time.Hour)
	// Mint a token that expired an hour ago.
	tok, err := s.mint("u", "e", "google", "ent-1", "trial", time.Time{}, time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(tok); err == nil {
		t.Fatal("expected expired token to be rejected")
	}
}

func TestVerifyRejectsTampered(t *testing.T) {
	s, _ := newTestSigner(t, time.Hour)
	tok, _ := s.Mint("u", "e", "google", "ent-1", "trial", time.Time{})
	if _, err := s.Verify(tok + "x"); err == nil {
		t.Fatal("expected tampered token to be rejected")
	}
}

func TestVerifyRejectsWrongKey(t *testing.T) {
	s1, _ := newTestSigner(t, time.Hour)
	s2, _ := newTestSigner(t, time.Hour)
	tok, _ := s1.Mint("u", "e", "google", "ent-1", "trial", time.Time{})
	if _, err := s2.Verify(tok); err == nil {
		t.Fatal("expected token signed by a different key to be rejected")
	}
}

// TestVerifyRejectsAlgSubstitution is the security-critical case: a token that
// carries valid-looking claims but a non-EdDSA alg must be refused, even the
// "none" alg. This defends against alg-confusion attacks.
func TestVerifyRejectsAlgSubstitution(t *testing.T) {
	s, _ := newTestSigner(t, time.Hour)
	claims := Claims{
		Email:    "e",
		Provider: "google",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   "u",
			Issuer:    testIssuer,
			Audience:  jwt.ClaimStrings{testAudience},
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}

	// HS256 forgery.
	hs, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("attacker-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(hs); err == nil {
		t.Fatal("expected HS256 token to be rejected by EdDSA-pinned verifier")
	}

	// "none" alg forgery.
	none, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(none); err == nil {
		t.Fatal("expected alg=none token to be rejected")
	}
}

func TestVerifyRejectsWrongAudience(t *testing.T) {
	s, priv := newTestSigner(t, time.Hour)
	// Hand-mint with a wrong audience using the same key.
	claims := Claims{RegisteredClaims: jwt.RegisteredClaims{
		Subject:   "u",
		Issuer:    testIssuer,
		Audience:  jwt.ClaimStrings{"someone-else"},
		ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
	}}
	tok, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(tok); err == nil {
		t.Fatal("expected wrong-audience token to be rejected")
	}
}

func TestRefreshTokenHash(t *testing.T) {
	raw, hash, err := NewRefreshToken()
	if err != nil {
		t.Fatal(err)
	}
	if raw == "" || hash == "" || raw == hash {
		t.Fatalf("bad refresh token: raw=%q hash=%q", raw, hash)
	}
	if HashRefreshToken(raw) != hash {
		t.Fatal("HashRefreshToken not stable")
	}
}

func TestGenerateGatewayToken(t *testing.T) {
	raw1, hash1, last4_1, err := GenerateGatewayToken()
	if err != nil {
		t.Fatal(err)
	}
	raw2, hash2, _, err := GenerateGatewayToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(raw1) <= len(GatewayTokenPrefix)+16 {
		t.Fatalf("gateway token too short: %q", raw1)
	}
	if raw1[:len(GatewayTokenPrefix)] != GatewayTokenPrefix {
		t.Fatalf("prefix mismatch: got %q, want prefix %q", raw1, GatewayTokenPrefix)
	}
	if raw1[:len(APIKeyPrefix)] == APIKeyPrefix {
		t.Fatalf("gateway token must not share API key prefix")
	}
	if last4_1 != raw1[len(raw1)-4:] {
		t.Fatalf("last4 = %q, want %q", last4_1, raw1[len(raw1)-4:])
	}
	if HashGatewayToken(raw1) != hash1 || len(hash1) != 64 {
		t.Fatalf("unexpected hash: %q", hash1)
	}
	if raw1 == raw2 || hash1 == hash2 {
		t.Fatal("expected distinct random gateway tokens")
	}
}

func TestOAuthTokensAndHashes(t *testing.T) {
	accessRaw, accessHash, err := NewOAuthAccessToken()
	if err != nil {
		t.Fatalf("NewOAuthAccessToken: %v", err)
	}
	if len(accessRaw) <= len(OAuthAccessPrefix)+16 || accessRaw[:len(OAuthAccessPrefix)] != OAuthAccessPrefix {
		t.Fatalf("unexpected access token: %q", accessRaw)
	}
	if HashOAuthAccessToken(accessRaw) != accessHash || len(accessHash) != 64 {
		t.Fatalf("unexpected access token hash: %q", accessHash)
	}

	refreshRaw, refreshHash, err := NewOAuthRefreshToken()
	if err != nil {
		t.Fatalf("NewOAuthRefreshToken: %v", err)
	}
	if len(refreshRaw) <= len(OAuthRefreshPrefix)+16 || refreshRaw[:len(OAuthRefreshPrefix)] != OAuthRefreshPrefix {
		t.Fatalf("unexpected refresh token: %q", refreshRaw)
	}
	if HashOAuthRefreshToken(refreshRaw) != refreshHash || len(refreshHash) != 64 {
		t.Fatalf("unexpected refresh token hash: %q", refreshHash)
	}

	codeRaw, codeHash, err := NewOAuthCode()
	if err != nil {
		t.Fatalf("NewOAuthCode: %v", err)
	}
	if HashOAuthCode(codeRaw) != codeHash || len(codeHash) != 64 {
		t.Fatalf("unexpected code hash: %q", codeHash)
	}

	secretRaw, secretHash, err := NewOAuthClientSecret()
	if err != nil {
		t.Fatalf("NewOAuthClientSecret: %v", err)
	}
	if len(secretRaw) <= len(OAuthClientSecretPrefix)+16 || secretRaw[:len(OAuthClientSecretPrefix)] != OAuthClientSecretPrefix {
		t.Fatalf("unexpected client secret: %q", secretRaw)
	}
	if HashOAuthClientSecret(secretRaw) != secretHash || len(secretHash) != 64 {
		t.Fatalf("unexpected client secret hash: %q", secretHash)
	}
}

func TestVerifyPKCES256(t *testing.T) {
	// RFC 7636 Appendix B test vector.
	const (
		verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
		challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	)
	if !VerifyPKCES256(verifier, challenge) {
		t.Fatal("RFC 7636 Appendix B vector failed verification")
	}
	if VerifyPKCES256(verifier+"a", challenge) {
		t.Fatal("expected modified verifier to fail")
	}
	if VerifyPKCES256("short", challenge) {
		t.Fatal("expected short verifier to fail")
	}
	tooLong := ""
	for range 129 {
		tooLong += "a"
	}
	if VerifyPKCES256(tooLong, challenge) {
		t.Fatal("expected >128 char verifier to fail")
	}
	if VerifyPKCES256("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOE!Xk", challenge) {
		t.Fatal("expected invalid charset verifier to fail")
	}
	if VerifyPKCES256(verifier, "") {
		t.Fatal("expected empty challenge to fail")
	}
}
