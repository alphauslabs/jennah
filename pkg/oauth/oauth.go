package oauth

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/idtoken"
)

// Registry holds the configured providers. A nil provider means "not
// configured"; callers check before use.
type Registry struct {
	google    Provider
	github    Provider
	microsoft Provider
	oidc      Provider
}

// SetGoogle registers the Google provider.
func (r *Registry) SetGoogle(p Provider) { r.google = p }

// Google returns the Google provider, or nil if unconfigured.
func (r *Registry) Google() Provider { return r.google }

// SetGitHub registers the GitHub provider.
func (r *Registry) SetGitHub(p Provider) { r.github = p }

// GitHub returns the GitHub provider, or nil if unconfigured.
func (r *Registry) GitHub() Provider { return r.github }

// SetMicrosoft registers the Microsoft Entra ID provider.
func (r *Registry) SetMicrosoft(p Provider) { r.microsoft = p }

// Microsoft returns the Microsoft Entra ID provider, or nil if unconfigured.
func (r *Registry) Microsoft() Provider { return r.microsoft }

// SetOIDC registers the generic OIDC provider.
func (r *Registry) SetOIDC(p Provider) { r.oidc = p }

// OIDC returns the generic OIDC provider, or nil if unconfigured.
func (r *Registry) OIDC() Provider { return r.oidc }

// ExternalIdentity is a provider-verified identity: the fields jennah persists
// and mints into a token. ProviderUID is the provider's stable id (Google
// `sub`, GitHub numeric id), never the email.
type ExternalIdentity struct {
	ProviderUID   string
	Email         string
	EmailVerified bool
	Name          string
	Picture       string
	// HostedDomain is the Google Workspace `hd` claim from a verified id_token.
	// Empty for consumer Google accounts and non-Google providers.
	HostedDomain string
}

// Provider is one OAuth2 provider's client config plus the logic to turn an
// authorization code into a verified identity. Each provider (Google OIDC,
// GitHub user API) implements the flow its own way behind this interface; the
// verifier/nonce args are OIDC-specific and ignored by providers that don't use
// them (GitHub relies on the CSRF `state` alone).
type Provider interface {
	// AuthCodeURL builds the provider authorize URL. state is the opaque CSRF
	// token (echoed back as the `state` query param); verifier is the PKCE
	// code_verifier; nonce is bound into an OIDC id_token when the provider
	// issues one.
	AuthCodeURL(state, verifier, nonce string) string
	// VerifyCode exchanges the authorization code for tokens and returns the
	// provider-verified identity. The email may be unverified; the caller
	// enforces the email_verified policy.
	VerifyCode(ctx context.Context, code, verifier, nonce string) (*ExternalIdentity, error)
}

// googleProvider verifies identity via Google's OIDC id_token.
type googleProvider struct {
	cfg *oauth2.Config
}

// NewGoogle builds the Google provider. redirectURL must exactly match a URI
// registered on the Google OAuth client (the proxy's /auth/google/callback).
func NewGoogle(clientID, clientSecret, redirectURL string) Provider {
	return &googleProvider{cfg: &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     google.Endpoint,
		RedirectURL:  redirectURL,
		Scopes:       []string{"openid", "email", "profile"},
	}}
}

// AuthCodeURL builds Google's authorize URL: the PKCE S256 challenge, the OIDC
// nonce, and a select-account prompt.
func (p *googleProvider) AuthCodeURL(state, verifier, nonce string) string {
	return p.cfg.AuthCodeURL(state,
		oauth2.S256ChallengeOption(verifier),
		oauth2.SetAuthURLParam("nonce", nonce),
		oauth2.SetAuthURLParam("prompt", "select_account"),
		oauth2.AccessTypeOnline,
	)
}

// VerifyCode exchanges the authorization code (with the PKCE verifier) for
// tokens, fully verifies the returned Google id_token (signature via Google's
// JWKS, iss, aud, exp — done by idtoken.Validate), checks the nonce, and returns
// the verified identity. The email may be unverified; the caller enforces the
// email_verified policy.
func (p *googleProvider) VerifyCode(ctx context.Context, code, verifier, nonce string) (*ExternalIdentity, error) {
	tok, err := p.cfg.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, fmt.Errorf("oauth: code exchange: %w", err)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		return nil, errors.New("oauth: no id_token in token response")
	}
	payload, err := idtoken.Validate(ctx, rawID, p.cfg.ClientID)
	if err != nil {
		return nil, fmt.Errorf("oauth: id_token invalid: %w", err)
	}
	return extractGoogleIdentity(payload, nonce)
}

func extractGoogleIdentity(payload *idtoken.Payload, nonce string) (*ExternalIdentity, error) {
	if n, _ := payload.Claims["nonce"].(string); n != nonce {
		return nil, errors.New("oauth: id_token nonce mismatch")
	}
	email, _ := payload.Claims["email"].(string)
	name, _ := payload.Claims["name"].(string)
	picture, _ := payload.Claims["picture"].(string)
	hd, _ := payload.Claims["hd"].(string)
	return &ExternalIdentity{
		ProviderUID:   payload.Subject,
		Email:         email,
		EmailVerified: claimBool(payload.Claims["email_verified"]),
		Name:          name,
		Picture:       picture,
		HostedDomain:  hd,
	}, nil
}

// claimBool coerces an id_token claim that may be a JSON bool or the strings
// "true"/"false" (some providers emit email_verified as a string).
func claimBool(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "true"
	default:
		return false
	}
}
