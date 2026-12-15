package oauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"
)

const (
	oidcDefaultHTTPTimeout = 15 * time.Second
	oidcJWKSCacheTTL       = 1 * time.Hour
	oidcJWKSRefreshBackoff = 10 * time.Second
)

// oidcValidAlgs restricts ID token signing algorithms to asymmetric JWS
// algorithms supported by standard OIDC identity providers, blocking alg=none
// and symmetric HS* algorithm confusion.
var oidcValidAlgs = []string{
	"RS256", "RS384", "RS512",
	"PS256", "PS384", "PS512",
	"ES256", "ES384", "ES512",
	"EdDSA",
}

// OIDCConfig holds configuration for a generic OpenID Connect identity provider
// such as Okta, Microsoft Entra ID, Keycloak, AWS Cognito, or Auth0.
type OIDCConfig struct {
	// IssuerURL is the OIDC issuer base URL. Discovery fetches
	// <IssuerURL>/.well-known/openid-configuration unless InternalBaseURL is set.
	IssuerURL string
	// InternalBaseURL is an optional server-to-server base URL for back-channel
	// OIDC calls (discovery, token exchange, JWKS, and userinfo) when the IdP's
	// browser-facing IssuerURL differs from its in-network address (for example,
	// Docker Compose or Kubernetes/VPC service discovery). The discovery issuer
	// and ID token iss claim are still strictly checked against IssuerURL, and
	// authorization redirects still use the browser-facing URL.
	InternalBaseURL string
	// ClientID is the OAuth2/OIDC client identifier registered with the IdP.
	ClientID string
	// ClientSecret is the OAuth2/OIDC client secret. May be empty for public
	// PKCE clients.
	ClientSecret string
	// RedirectURL is the callback URL registered on the OIDC client, typically
	// <publicBaseURL>/auth/oidc/callback.
	RedirectURL string
	// Scopes overrides the default ["openid", "email", "profile"] scopes. The
	// "openid" scope is always included.
	Scopes []string
	// TrustEmailVerified treats a non-empty email claim as verified when the
	// IdP omits the email_verified claim altogether (common with enterprise
	// directories such as Entra ID). When email_verified is explicitly false,
	// login is still rejected.
	TrustEmailVerified bool
	// HTTPClient overrides the HTTP client used for discovery, token exchange,
	// JWKS fetches, and userinfo fallback. Nil uses a 15s default client.
	HTTPClient *http.Client
}

type oidcDiscoveryDoc struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
}

type jwksDocument struct {
	Keys []jwkEntry `json:"keys"`
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	// RSA fields.
	N string `json:"n"`
	E string `json:"e"`
	// EC / OKP fields.
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

type oidcProvider struct {
	cfg                *oauth2.Config
	issuer             string
	jwksURI            string
	userinfoEndpoint   string
	trustEmailVerified bool
	httpClient         *http.Client

	mu          sync.RWMutex
	keys        map[string]crypto.PublicKey
	allKeys     []crypto.PublicKey
	keysFetched time.Time
	lastRefresh time.Time
}

// NewOIDC discovers an OIDC provider's endpoints via
// <IssuerURL>/.well-known/openid-configuration and returns a Provider that
// authenticates users with Authorization Code + PKCE (S256), verifies ID token
// signatures against the provider's JWKS, and validates iss, aud, exp, and
// nonce claims.
func NewOIDC(ctx context.Context, c OIDCConfig) (Provider, error) {
	issuerURL := strings.TrimSpace(c.IssuerURL)
	if issuerURL == "" {
		return nil, errors.New("oauth: oidc issuerURL is required")
	}
	if strings.TrimSpace(c.ClientID) == "" {
		return nil, errors.New("oauth: oidc clientID is required")
	}
	if strings.TrimSpace(c.RedirectURL) == "" {
		return nil, errors.New("oauth: oidc redirectURL is required")
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: oidcDefaultHTTPTimeout}
	}

	internalBaseURL := strings.TrimRight(strings.TrimSpace(c.InternalBaseURL), "/")
	discBase := strings.TrimRight(issuerURL, "/")
	if internalBaseURL != "" {
		discBase = internalBaseURL
	}
	discURL := discBase + "/.well-known/openid-configuration"
	var doc oidcDiscoveryDoc
	if err := fetchJSON(ctx, httpClient, discURL, "", &doc); err != nil {
		return nil, fmt.Errorf("oauth: oidc discovery %s: %w", discURL, err)
	}
	if doc.Issuer == "" || doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.JWKSURI == "" {
		return nil, fmt.Errorf("oauth: oidc discovery %s missing required fields (issuer, authorization_endpoint, token_endpoint, jwks_uri)", discURL)
	}
	if strings.TrimRight(doc.Issuer, "/") != strings.TrimRight(issuerURL, "/") {
		return nil, fmt.Errorf("oauth: oidc discovery issuer %q does not match configured issuer %q", doc.Issuer, issuerURL)
	}

	scopes := normalizeOIDCScopes(c.Scopes)
	p := &oidcProvider{
		cfg: &oauth2.Config{
			ClientID:     c.ClientID,
			ClientSecret: c.ClientSecret,
			Endpoint: oauth2.Endpoint{
				AuthURL:  doc.AuthorizationEndpoint,
				TokenURL: rewriteOIDCBackchannelURL(doc.TokenEndpoint, issuerURL, internalBaseURL),
			},
			RedirectURL: c.RedirectURL,
			Scopes:      scopes,
		},
		issuer:             doc.Issuer,
		jwksURI:            rewriteOIDCBackchannelURL(doc.JWKSURI, issuerURL, internalBaseURL),
		userinfoEndpoint:   rewriteOIDCBackchannelURL(doc.UserinfoEndpoint, issuerURL, internalBaseURL),
		trustEmailVerified: c.TrustEmailVerified,
		httpClient:         httpClient,
	}
	// Pre-fetch JWKS during startup so a broken jwks_uri fails fast.
	if err := p.refreshJWKS(ctx, true); err != nil {
		return nil, fmt.Errorf("oauth: oidc initial jwks fetch: %w", err)
	}
	return p, nil
}

func rewriteOIDCBackchannelURL(endpoint, issuerURL, internalBaseURL string) string {
	internal := strings.TrimRight(strings.TrimSpace(internalBaseURL), "/")
	if internal == "" || endpoint == "" {
		return endpoint
	}
	issuer := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if strings.HasPrefix(endpoint, issuer) {
		rest := endpoint[len(issuer):]
		if rest == "" || rest[0] == '/' || rest[0] == '?' {
			return internal + rest
		}
	}
	return endpoint
}

func normalizeOIDCScopes(in []string) []string {
	if len(in) == 0 {
		return []string{"openid", "email", "profile"}
	}
	hasOpenID := false
	out := make([]string, 0, len(in)+1)
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if s == "openid" {
			hasOpenID = true
		}
		out = append(out, s)
	}
	if !hasOpenID {
		out = append([]string{"openid"}, out...)
	}
	return out
}

// AuthCodeURL builds the OIDC authorize URL with PKCE S256 and nonce.
func (p *oidcProvider) AuthCodeURL(state, verifier, nonce string) string {
	return p.cfg.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("nonce", nonce),
	)
}

// VerifyCode exchanges the authorization code with the PKCE verifier, verifies
// the returned ID token signature and claims (iss, aud, exp, nonce) against
// the discovered JWKS, and returns the verified identity.
func (p *oidcProvider) VerifyCode(ctx context.Context, code, verifier, nonce string) (*ExternalIdentity, error) {
	exchCtx := context.WithValue(ctx, oauth2.HTTPClient, p.httpClient)
	tok, err := p.cfg.Exchange(exchCtx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("oauth: oidc code exchange: %w", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return nil, errors.New("oauth: oidc response missing id_token")
	}

	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods(oidcValidAlgs),
		jwt.WithIssuer(p.issuer),
		jwt.WithAudience(p.cfg.ClientID),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	parsed, err := parser.ParseWithClaims(rawID, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return p.keyFor(ctx, kid)
	})
	if err != nil || !parsed.Valid {
		return nil, fmt.Errorf("oauth: oidc id_token invalid: %w", err)
	}

	gotNonce, _ := claims["nonce"].(string)
	if nonce == "" || gotNonce != nonce {
		return nil, errors.New("oauth: oidc id_token nonce mismatch")
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return nil, errors.New("oauth: oidc id_token missing sub claim")
	}

	email, _ := claims["email"].(string)
	name, _ := claims["name"].(string)
	picture, _ := claims["picture"].(string)
	rawVerified, hasVerified := claims["email_verified"]

	// Some OIDC IdPs omit profile/email claims from the ID token and serve
	// them on the userinfo endpoint instead.
	if email == "" && p.userinfoEndpoint != "" && tok.AccessToken != "" {
		var ui map[string]any
		if err := fetchJSON(ctx, p.httpClient, p.userinfoEndpoint, tok.AccessToken, &ui); err == nil {
			if uiSub, _ := ui["sub"].(string); uiSub == sub {
				if e, _ := ui["email"].(string); e != "" {
					email = e
				}
				if name == "" {
					name, _ = ui["name"].(string)
				}
				if picture == "" {
					picture, _ = ui["picture"].(string)
				}
				if !hasVerified {
					if v, ok := ui["email_verified"]; ok {
						rawVerified, hasVerified = v, true
					}
				}
			}
		}
	}

	var emailVerified bool
	if hasVerified {
		emailVerified = claimBool(rawVerified)
	} else if p.trustEmailVerified && email != "" {
		emailVerified = true
	}

	return &ExternalIdentity{
		ProviderUID:   sub,
		Email:         email,
		EmailVerified: emailVerified,
		Name:          name,
		Picture:       picture,
	}, nil
}

func (p *oidcProvider) keyFor(ctx context.Context, kid string) (crypto.PublicKey, error) {
	if key, ok := p.lookupCachedKey(kid); ok {
		return key, nil
	}
	if err := p.refreshJWKS(ctx, false); err != nil {
		return nil, err
	}
	if key, ok := p.lookupCachedKey(kid); ok {
		return key, nil
	}
	return nil, fmt.Errorf("oauth: oidc jwks key %q not found", kid)
}

func (p *oidcProvider) lookupCachedKey(kid string) (crypto.PublicKey, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if time.Since(p.keysFetched) > oidcJWKSCacheTTL {
		return nil, false
	}
	if kid != "" {
		k, ok := p.keys[kid]
		return k, ok
	}
	if len(p.allKeys) == 1 {
		return p.allKeys[0], true
	}
	return nil, false
}

func (p *oidcProvider) refreshJWKS(ctx context.Context, force bool) error {
	p.mu.Lock()
	if !force && time.Since(p.lastRefresh) < oidcJWKSRefreshBackoff && len(p.allKeys) > 0 {
		p.mu.Unlock()
		return nil
	}
	p.lastRefresh = time.Now()
	p.mu.Unlock()

	var doc jwksDocument
	if err := fetchJSON(ctx, p.httpClient, p.jwksURI, "", &doc); err != nil {
		return fmt.Errorf("fetch jwks %s: %w", p.jwksURI, err)
	}

	byKid := make(map[string]crypto.PublicKey, len(doc.Keys))
	all := make([]crypto.PublicKey, 0, len(doc.Keys))
	for _, entry := range doc.Keys {
		if entry.Use != "" && entry.Use != "sig" {
			continue
		}
		pub, err := parseJWK(entry)
		if err != nil {
			continue
		}
		all = append(all, pub)
		if entry.Kid != "" {
			byKid[entry.Kid] = pub
		}
	}
	if len(all) == 0 {
		return fmt.Errorf("jwks %s returned no supported signing keys", p.jwksURI)
	}

	p.mu.Lock()
	p.keys = byKid
	p.allKeys = all
	p.keysFetched = time.Now()
	p.mu.Unlock()
	return nil
}

func parseJWK(k jwkEntry) (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, err
		}
		e := int(new(big.Int).SetBytes(eb).Int64())
		if e <= 0 {
			return nil, errors.New("invalid rsa exponent")
		}
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(nb),
			E: e,
		}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		case "P-521":
			curve = elliptic.P521()
		default:
			return nil, fmt.Errorf("unsupported ec curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		yb, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, err
		}
		x := new(big.Int).SetBytes(xb)
		y := new(big.Int).SetBytes(yb)
		if !curve.IsOnCurve(x, y) {
			return nil, errors.New("ec key point not on curve")
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, fmt.Errorf("unsupported okp curve %q", k.Crv)
		}
		xb, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		if len(xb) != ed25519.PublicKeySize {
			return nil, errors.New("invalid ed25519 key size")
		}
		return ed25519.PublicKey(xb), nil
	default:
		return nil, fmt.Errorf("unsupported jwk kty %q", k.Kty)
	}
}

func fetchJSON(ctx context.Context, client *http.Client, url, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
