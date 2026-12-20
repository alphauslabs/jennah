package oauth

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const (
	microsoftDefaultBaseURL   = "https://login.microsoftonline.com"
	microsoftConsumerTenantID = "9188040d-6c67-4c5b-b112-36a304b66dad"
)

// MicrosoftConfig configures the Microsoft Entra ID (v2.0 OIDC) provider.
type MicrosoftConfig struct {
	// ClientID is the Application (client) ID from the Entra app registration.
	ClientID string
	// ClientSecret is the client secret value from the Entra app registration.
	ClientSecret string
	// RedirectURL is the callback URL registered on the Entra app, typically
	// <publicBaseURL>/auth/microsoft/callback.
	RedirectURL string
	// Tenant selects which Microsoft accounts may sign in. Defaults to "common"
	// (any organizational tenant and personal Microsoft accounts). Accepts
	// "common", "organizations", "consumers", or an explicit tenant UUID.
	Tenant string
	// AuthorityBaseURL overrides https://login.microsoftonline.com (used by
	// tests).
	AuthorityBaseURL string
	// HTTPClient overrides the HTTP client used for token exchange and JWKS
	// fetches. Nil uses a 15s default timeout.
	HTTPClient *http.Client
}

type microsoftProvider struct {
	cfg            *oauth2.Config
	tenant         string
	jwksURI        string
	issuerTemplate string
	httpClient     *http.Client

	mu          sync.RWMutex
	keys        map[string]crypto.PublicKey
	allKeys     []crypto.PublicKey
	keysFetched time.Time
	lastRefresh time.Time
}

// NewMicrosoft builds a Microsoft Entra ID v2.0 OIDC provider with
// deterministic endpoints so startup performs no blocking network calls.
func NewMicrosoft(c MicrosoftConfig) (Provider, error) {
	clientID := strings.TrimSpace(c.ClientID)
	if clientID == "" {
		return nil, errors.New("oauth: microsoft clientID is required")
	}
	redirectURL := strings.TrimSpace(c.RedirectURL)
	if redirectURL == "" {
		return nil, errors.New("oauth: microsoft redirectURL is required")
	}
	tenant, err := normalizeMicrosoftTenant(c.Tenant)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(c.AuthorityBaseURL), "/")
	if base == "" {
		base = microsoftDefaultBaseURL
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: oidcDefaultHTTPTimeout}
	}

	var issuerTemplate string
	switch tenant {
	case "common", "organizations":
		issuerTemplate = base + "/{tenantid}/v2.0"
	case "consumers":
		issuerTemplate = base + "/" + microsoftConsumerTenantID + "/v2.0"
	default:
		issuerTemplate = base + "/" + tenant + "/v2.0"
	}

	return &microsoftProvider{
		cfg: &oauth2.Config{
			ClientID:     clientID,
			ClientSecret: c.ClientSecret,
			Endpoint: oauth2.Endpoint{
				AuthURL:  base + "/" + tenant + "/oauth2/v2.0/authorize",
				TokenURL: base + "/" + tenant + "/oauth2/v2.0/token",
			},
			RedirectURL: redirectURL,
			Scopes:      []string{"openid", "email", "profile"},
		},
		tenant:         tenant,
		jwksURI:        base + "/" + tenant + "/discovery/v2.0/keys",
		issuerTemplate: issuerTemplate,
		httpClient:     httpClient,
	}, nil
}

func normalizeMicrosoftTenant(raw string) (string, error) {
	t := strings.TrimSpace(raw)
	if t == "" {
		return "common", nil
	}
	lower := strings.ToLower(t)
	switch lower {
	case "common", "organizations", "consumers":
		return lower, nil
	}
	if !isCanonicalUUID(t) {
		return "", fmt.Errorf("oauth: invalid microsoft tenant %q (want common, organizations, consumers, or a tenant UUID)", raw)
	}
	return lower, nil
}

func isCanonicalUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	parsed, err := uuid.Parse(s)
	if err != nil {
		return false
	}
	return parsed.String() == strings.ToLower(s)
}

// AuthCodeURL builds the Microsoft Entra ID authorize URL with PKCE S256,
// nonce, and select_account prompt.
func (p *microsoftProvider) AuthCodeURL(state, verifier, nonce string) string {
	return p.cfg.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("prompt", "select_account"),
	)
}

// VerifyCode exchanges the authorization code with the PKCE verifier, verifies
// the returned ID token signature and claims (iss, tid, aud, exp, and nonce)
// against Microsoft's JWKS, and returns the verified identity.
func (p *microsoftProvider) VerifyCode(ctx context.Context, code, verifier, nonce string) (*ExternalIdentity, error) {
	exchCtx := context.WithValue(ctx, oauth2.HTTPClient, p.httpClient)
	tok, err := p.cfg.Exchange(exchCtx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("oauth: microsoft code exchange: %w", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return nil, errors.New("oauth: microsoft response missing id_token")
	}

	claims := jwt.MapClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods(oidcValidAlgs),
		jwt.WithAudience(p.cfg.ClientID),
		jwt.WithExpirationRequired(),
		jwt.WithLeeway(30*time.Second),
	)
	parsed, err := parser.ParseWithClaims(rawID, claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return p.keyFor(ctx, kid)
	})
	if err != nil || !parsed.Valid {
		return nil, fmt.Errorf("oauth: microsoft id_token invalid: %w", err)
	}

	iss, _ := claims["iss"].(string)
	if strings.Contains(p.issuerTemplate, "{tenantid}") {
		tid, _ := claims["tid"].(string)
		if !isCanonicalUUID(tid) {
			return nil, errors.New("oauth: microsoft id_token invalid or missing tid claim")
		}
		if p.tenant == "organizations" && strings.EqualFold(tid, microsoftConsumerTenantID) {
			return nil, errors.New("oauth: personal microsoft accounts are not allowed for organizations tenant")
		}
		wantIss := strings.Replace(p.issuerTemplate, "{tenantid}", tid, 1)
		if iss != wantIss {
			return nil, fmt.Errorf("oauth: microsoft id_token issuer %q does not match expected %q", iss, wantIss)
		}
	} else if iss != p.issuerTemplate {
		return nil, fmt.Errorf("oauth: microsoft id_token issuer %q does not match expected %q", iss, p.issuerTemplate)
	}

	gotNonce, _ := claims["nonce"].(string)
	if nonce == "" || gotNonce != nonce {
		return nil, errors.New("oauth: microsoft id_token nonce mismatch")
	}
	sub, _ := claims["sub"].(string)
	if sub == "" {
		return nil, errors.New("oauth: microsoft id_token missing sub claim")
	}

	email, _ := claims["email"].(string)
	email = strings.TrimSpace(email)
	if email == "" {
		pref, _ := claims["preferred_username"].(string)
		pref = strings.TrimSpace(pref)
		if strings.Contains(pref, "@") && !strings.ContainsAny(pref, " \t\r\n") {
			email = pref
		}
	}
	name, _ := claims["name"].(string)
	picture, _ := claims["picture"].(string)

	var emailVerified bool
	if rawVerified, hasVerified := claims["email_verified"]; hasVerified {
		emailVerified = claimBool(rawVerified)
	} else {
		// Entra ID v2.0 omits email_verified for directory-managed accounts.
		emailVerified = email != ""
	}

	return &ExternalIdentity{
		ProviderUID:   sub,
		Email:         email,
		EmailVerified: emailVerified,
		Name:          name,
		Picture:       picture,
	}, nil
}

func (p *microsoftProvider) keyFor(ctx context.Context, kid string) (crypto.PublicKey, error) {
	if key, ok := p.lookupCachedKey(kid); ok {
		return key, nil
	}
	if err := p.refreshJWKS(ctx, false); err != nil {
		return nil, err
	}
	if key, ok := p.lookupCachedKey(kid); ok {
		return key, nil
	}
	return nil, fmt.Errorf("oauth: microsoft jwks key %q not found", kid)
}

func (p *microsoftProvider) lookupCachedKey(kid string) (crypto.PublicKey, bool) {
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

func (p *microsoftProvider) refreshJWKS(ctx context.Context, force bool) error {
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
