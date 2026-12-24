// Package token mints and verifies jennah's own access-token JWTs and creates
// opaque refresh tokens. Access tokens are signed with EdDSA (Ed25519) so any
// service can verify with only the public key; the verifier pins alg=EdDSA to
// block algorithm-substitution attacks. Refresh tokens are opaque random
// strings; only their sha256 hash is ever stored.
package token

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Claims are jennah's access-token claims: standard registered claims plus
// email, the provider that established the session, and the enterprise the
// token is scoped to. Subject is the jennah user id. The data-plane hot path
// trusts EnterpriseID from the verified token, so it can scope agent queries
// (WHERE EnterpriseId = @entId) with no DB lookup; switching enterprises
// re-mints the token.
type Claims struct {
	Email        string `json:"email"`
	Provider     string `json:"provider"`
	EnterpriseID string `json:"enterprise_id"`
	// Tier and TrialEndsAt carry the caller's entitlement state so the
	// data-plane interceptor can evaluate trial expiry as a local timestamp
	// comparison with no DB lookup. TrialEndsAt is a numeric (unix) date; a nil
	// value (a token minted before this claim existed, or an enterprise with no
	// known deadline) is treated as "no deadline" — fail-open — by consumers.
	Tier        string           `json:"tier,omitempty"`
	TrialEndsAt *jwt.NumericDate `json:"trial_ends_at,omitempty"`
	jwt.RegisteredClaims
}

// Signer mints and verifies access tokens. One object both signs (auth RPCs)
// and verifies (interceptor hot path); verification uses the public key derived
// from the private key, so no separate key is needed.
type Signer struct {
	priv      ed25519.PrivateKey
	pub       ed25519.PublicKey
	issuer    string
	audience  string
	accessTTL time.Duration
	parser    *jwt.Parser
}

// NewSigner builds a Signer from a PEM-encoded PKCS#8 Ed25519 private key (what
// `openssl genpkey -algorithm ed25519` produces). issuer/audience are stamped
// into minted tokens and required on verify; accessTTL defaults to 1h if <= 0.
func NewSigner(pemKey []byte, issuer, audience string, accessTTL time.Duration) (*Signer, error) {
	block, _ := pem.Decode(pemKey)
	if block == nil {
		return nil, errors.New("token: no PEM block in signing key")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("token: parse PKCS#8 private key: %w", err)
	}
	priv, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("token: signing key is %T, want ed25519.PrivateKey", parsed)
	}
	if accessTTL <= 0 {
		accessTTL = time.Hour
	}
	return &Signer{
		priv:      priv,
		pub:       priv.Public().(ed25519.PublicKey),
		issuer:    issuer,
		audience:  audience,
		accessTTL: accessTTL,
		parser: jwt.NewParser(
			jwt.WithValidMethods([]string{"EdDSA"}), // pin alg; reject HS256/none/etc.
			jwt.WithIssuer(issuer),
			jwt.WithAudience(audience),
			jwt.WithExpirationRequired(),
		),
	}, nil
}

// Mint issues a signed access token for the caller (sub = jennah user id),
// scoped to enterpriseID (the caller's active enterprise). tier is the caller's
// entitlement tier and trialEndsAt its trial deadline; a zero trialEndsAt is
// minted as no claim (fail-open for consumers).
func (s *Signer) Mint(sub, email, provider, enterpriseID, tier string, trialEndsAt time.Time) (string, error) {
	return s.mint(sub, email, provider, enterpriseID, tier, trialEndsAt, time.Now())
}

// mint is the time-injectable core of Mint, used by tests.
func (s *Signer) mint(sub, email, provider, enterpriseID, tier string, trialEndsAt, now time.Time) (string, error) {
	jti, err := randString(16)
	if err != nil {
		return "", err
	}
	var trial *jwt.NumericDate
	if !trialEndsAt.IsZero() {
		trial = jwt.NewNumericDate(trialEndsAt)
	}
	claims := Claims{
		Email:        email,
		Provider:     provider,
		EnterpriseID: enterpriseID,
		Tier:         tier,
		TrialEndsAt:  trial,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   sub,
			Issuer:    s.issuer,
			Audience:  jwt.ClaimStrings{s.audience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(s.accessTTL)),
			ID:        jti,
		},
	}
	return jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims).SignedString(s.priv)
}

// Verify checks the token's signature (EdDSA only), issuer, audience, and
// expiry, returning the claims on success.
func (s *Signer) Verify(tokenStr string) (*Claims, error) {
	var claims Claims
	if _, err := s.parser.ParseWithClaims(tokenStr, &claims, func(*jwt.Token) (any, error) {
		return s.pub, nil
	}); err != nil {
		return nil, err
	}
	return &claims, nil
}

// NewRefreshToken returns a new opaque refresh token and its sha256 hex hash.
// The raw value is returned to the client once; only the hash is stored.
func NewRefreshToken() (raw, hash string, err error) {
	raw, err = randString(32)
	if err != nil {
		return "", "", err
	}
	return raw, HashRefreshToken(raw), nil
}

// HashRefreshToken returns the sha256 hex hash of a refresh token, for
// comparison against the stored hash.
func HashRefreshToken(raw string) string { return sha256Hex(raw) }

// APIKeyPrefix is the reserved sentinel that marks an opaque jennah API key on
// the "authorization: Bearer <credential>" header, distinguishing it from an
// EdDSA access JWT (which is base64url JSON and never starts with this literal).
// The auth interceptor branches on this prefix to pick the validation path.
const APIKeyPrefix = "jennah_sk_"

// NewAPIKey returns a new opaque API key, its sha256 hex hash (the only thing
// stored), and a short non-secret display fragment (the last 4 chars of the
// random part) for listings. The key is APIKeyPrefix followed by 256 bits of
// cryptographically random data. The raw value is shown to the caller exactly
// once; only the hash is persisted.
func NewAPIKey() (raw, hash, last4 string, err error) {
	r, err := randString(32) // 32 bytes = 256 bits of entropy
	if err != nil {
		return "", "", "", err
	}
	raw = APIKeyPrefix + r
	last4 = r
	if len(r) > 4 {
		last4 = r[len(r)-4:]
	}
	return raw, HashAPIKey(raw), last4, nil
}

// HashAPIKey returns the sha256 hex hash of an API key (the full prefixed
// secret), for lookup against the stored KeyHash.
func HashAPIKey(raw string) string { return sha256Hex(raw) }

// GatewayTokenPrefix marks an opaque enterprise-scoped remote gateway token
// presented by customer-hosted agentgateway instances on ext_authz and OTLP
// calls. It is distinct from APIKeyPrefix so a gateway token is never accepted
// as a caller API key on public RPCs.
const GatewayTokenPrefix = "jennah_gw_"

// GenerateGatewayToken returns a new opaque remote gateway token, its sha256
// hex hash (the only thing stored), and a short non-secret display fragment
// (the last 4 chars of the random part) for listings.
func GenerateGatewayToken() (raw, hash, last4 string, err error) {
	r, err := randString(32) // 32 bytes = 256 bits of entropy
	if err != nil {
		return "", "", "", err
	}
	raw = GatewayTokenPrefix + r
	last4 = r
	if len(r) > 4 {
		last4 = r[len(r)-4:]
	}
	return raw, HashGatewayToken(raw), last4, nil
}

// HashGatewayToken returns the sha256 hex hash of a remote gateway token (the
// full prefixed secret), for lookup against the stored TokenHash.
func HashGatewayToken(raw string) string { return sha256Hex(raw) }

// InviteTokenPrefix marks an opaque enterprise-invite token. It is not a bearer
// credential (invites are accepted via a dedicated RPC, not the auth header);
// the prefix just makes an invite link recognizable and distinct from an API key.
const InviteTokenPrefix = "jennah_inv_"

// NewInviteToken returns a new opaque enterprise-invite token and its sha256 hex
// hash (the only thing stored). The raw value is returned to the inviter to
// share exactly once; only the hash is persisted, so a leaked Invitations row
// cannot be used to accept the invite.
func NewInviteToken() (raw, hash string, err error) {
	r, err := randString(32) // 32 bytes = 256 bits of entropy
	if err != nil {
		return "", "", err
	}
	raw = InviteTokenPrefix + r
	return raw, HashInviteToken(raw), nil
}

// HashInviteToken returns the sha256 hex hash of an invite token, for lookup
// against the stored TokenHash.
func HashInviteToken(raw string) string { return sha256Hex(raw) }

// BillingHandlePrefix marks the single-use handle that carries a resolved
// marketplace registration across the buyer's sign-in.
const BillingHandlePrefix = "jennah_mpr_"

// NewBillingHandle returns a new opaque marketplace-registration handle and its
// sha256 hex hash (the only thing stored).
//
// The handle is a bearer capability by construction: a payment provider gives us
// no proof of the buyer's jennah identity, so the only thing connecting the
// purchase to a person is that the redirect landed in their browser. That is why
// it is minutes-lived, single-use, and hashed at rest — the blast radius is
// bounded rather than the class eliminated.
func NewBillingHandle() (raw, hash string, err error) {
	r, err := randString(32) // 32 bytes = 256 bits of entropy
	if err != nil {
		return "", "", err
	}
	raw = BillingHandlePrefix + r
	return raw, HashBillingHandle(raw), nil
}

// HashBillingHandle returns the sha256 hex hash of a registration handle, for
// lookup against the stored HandleHash.
func HashBillingHandle(raw string) string { return sha256Hex(raw) }

// ApprovalTokenPrefix marks a per-approver approval capability token. Like the
// invite token it is not a bearer credential on the auth header — the decision
// RPCs take it in their request BODY, because the emailed link carries it in a URL
// fragment and a fragment never reaches a server on its own.
const ApprovalTokenPrefix = "jennah_apr_"

// NewApprovalToken returns a new opaque approval capability token and its sha256
// hex hash (the only thing stored).
//
// This is the narrowest credential the platform mints. It authorizes reading and
// deciding exactly ONE approval as exactly ONE approver, confers no session and no
// membership, is spendable at most once, and expires no later than the approval's
// own deadline. It is also the only one whose holder may have no jennah account at
// all, which is precisely why it must be hashed at rest: the person it authorizes
// has nothing else we could fall back on if the row leaked.
//
// The raw value reaches exactly one place — the message sent to that approver —
// and appears in no API response and no log line.
func NewApprovalToken() (raw, hash string, err error) {
	r, err := randString(32) // 32 bytes = 256 bits of entropy
	if err != nil {
		return "", "", err
	}
	raw = ApprovalTokenPrefix + r
	return raw, HashApprovalToken(raw), nil
}

// HashApprovalToken returns the sha256 hex hash of an approval token, for lookup
// against the stored TokenHash.
func HashApprovalToken(raw string) string { return sha256Hex(raw) }

// OAuth credential prefixes distinguish opaque OAuth 2.1 tokens from API keys
// (jennah_sk_), gateway tokens (jennah_gw_), and EdDSA JWTs.
const (
	OAuthAccessPrefix       = "jennah_oat_"
	OAuthRefreshPrefix      = "jennah_ort_"
	OAuthClientSecretPrefix = "jennah_ocs_"
)

// NewOAuthAccessToken returns a new opaque OAuth 2.1 access token and its
// sha256 hex hash. Only the hash is stored.
func NewOAuthAccessToken() (raw, hash string, err error) {
	r, err := randString(32)
	if err != nil {
		return "", "", err
	}
	raw = OAuthAccessPrefix + r
	return raw, HashOAuthAccessToken(raw), nil
}

// HashOAuthAccessToken returns the sha256 hex hash of an OAuth access token.
func HashOAuthAccessToken(raw string) string { return sha256Hex(raw) }

// NewOAuthRefreshToken returns a new opaque OAuth 2.1 refresh token and its
// sha256 hex hash. Only the hash is stored.
func NewOAuthRefreshToken() (raw, hash string, err error) {
	r, err := randString(32)
	if err != nil {
		return "", "", err
	}
	raw = OAuthRefreshPrefix + r
	return raw, HashOAuthRefreshToken(raw), nil
}

// HashOAuthRefreshToken returns the sha256 hex hash of an OAuth refresh token.
func HashOAuthRefreshToken(raw string) string { return sha256Hex(raw) }

// NewOAuthCode returns a new single-use OAuth 2.1 authorization code and its
// sha256 hex hash. Only the hash is stored.
func NewOAuthCode() (raw, hash string, err error) {
	raw, err = randString(32)
	if err != nil {
		return "", "", err
	}
	return raw, HashOAuthCode(raw), nil
}

// HashOAuthCode returns the sha256 hex hash of an OAuth authorization code.
func HashOAuthCode(raw string) string { return sha256Hex(raw) }

// NewOAuthClientSecret returns a new opaque secret for confidential OAuth
// clients and its sha256 hex hash. Only the hash is stored.
func NewOAuthClientSecret() (raw, hash string, err error) {
	r, err := randString(32)
	if err != nil {
		return "", "", err
	}
	raw = OAuthClientSecretPrefix + r
	return raw, HashOAuthClientSecret(raw), nil
}

// HashOAuthClientSecret returns the sha256 hex hash of an OAuth client secret.
func HashOAuthClientSecret(raw string) string { return sha256Hex(raw) }

// VerifyPKCES256 validates verifier against challenge using RFC 7636 S256.
// Verifier length must be between 43 and 128 characters from the unreserved
// URI character set [A-Za-z0-9-._~].
func VerifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 || challenge == "" {
		return false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		isUnreserved := c == '-' || c == '.' || c == '_' || c == '~'
		if !isAlphaNum && !isUnreserved {
			return false
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// sha256Hex is the shared hash used for opaque credentials (refresh tokens and
// API keys): sha256 of the raw secret, hex-encoded.
func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
