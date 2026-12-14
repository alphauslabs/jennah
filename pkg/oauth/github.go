package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/github"
)

// githubUserAgent is sent on every GitHub API call; GitHub rejects requests
// without a User-Agent header.
const githubUserAgent = "jennah-auth"

// githubProvider verifies identity via the GitHub user + user/emails REST APIs.
// GitHub is a plain OAuth2 provider (no OIDC id_token), so identity is fetched
// with the access token rather than decoded from a signed token, and CSRF
// `state` — not PKCE/nonce — is the flow's integrity check (GitHub OAuth apps
// don't support PKCE).
type githubProvider struct {
	cfg *oauth2.Config
}

// NewGitHub builds the GitHub provider. redirectURL must exactly match the
// callback URL registered on the GitHub OAuth app (the proxy's
// /auth/github/callback). Scopes read the profile and the user's email
// addresses (private emails included) so a verified primary email is available.
func NewGitHub(clientID, clientSecret, redirectURL string) Provider {
	return &githubProvider{cfg: &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     github.Endpoint,
		RedirectURL:  redirectURL,
		Scopes:       []string{"read:user", "user:email"},
	}}
}

// AuthCodeURL builds GitHub's authorize URL. GitHub OAuth apps support neither
// PKCE nor an OIDC nonce, so only the CSRF `state` is carried; the verifier and
// nonce args are ignored.
func (p *githubProvider) AuthCodeURL(state, _ /*verifier*/, _ /*nonce*/ string) string {
	return p.cfg.AuthCodeURL(state)
}

// githubUser is the subset of GET /user jennah consumes.
type githubUser struct {
	ID        int64  `json:"id"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatar_url"`
}

// githubEmail is one entry of GET /user/emails.
type githubEmail struct {
	Email    string `json:"email"`
	Primary  bool   `json:"primary"`
	Verified bool   `json:"verified"`
}

// VerifyCode exchanges the authorization code for a GitHub access token, then
// calls the GitHub user + user/emails APIs to resolve a stable identity. The
// stable key is the numeric user id (never the login or email). It selects the
// verified primary email; if none is verified, EmailVerified is false and the
// caller rejects the login (matching Google's email_verified policy).
func (p *githubProvider) VerifyCode(ctx context.Context, code, _ /*verifier*/, _ /*nonce*/ string) (*ExternalIdentity, error) {
	tok, err := p.cfg.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("oauth: github code exchange: %w", err)
	}
	client := p.cfg.Client(ctx, tok)

	var user githubUser
	if err := p.getJSON(ctx, client, "https://api.github.com/user", &user); err != nil {
		return nil, fmt.Errorf("oauth: github user: %w", err)
	}
	if user.ID == 0 {
		return nil, errors.New("oauth: github user has no id")
	}

	var emails []githubEmail
	if err := p.getJSON(ctx, client, "https://api.github.com/user/emails", &emails); err != nil {
		return nil, fmt.Errorf("oauth: github emails: %w", err)
	}
	email, verified := primaryEmail(emails)

	name := user.Name
	if name == "" {
		name = user.Login
	}
	return &ExternalIdentity{
		ProviderUID:   strconv.FormatInt(user.ID, 10),
		Email:         email,
		EmailVerified: verified,
		Name:          name,
		Picture:       user.AvatarURL,
	}, nil
}

// getJSON issues an authenticated GET and decodes a JSON response, setting the
// Accept + User-Agent headers GitHub expects.
func (p *githubProvider) getJSON(ctx context.Context, client *http.Client, url string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", githubUserAgent)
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

// primaryEmail picks the account's primary email and whether it is verified,
// falling back to the first verified email if the primary isn't verified. It
// returns ("", false) when no email is present.
func primaryEmail(emails []githubEmail) (string, bool) {
	var firstVerified string
	for _, e := range emails {
		if e.Primary {
			return e.Email, e.Verified
		}
		if e.Verified && firstVerified == "" {
			firstVerified = e.Email
		}
	}
	if firstVerified != "" {
		return firstVerified, true
	}
	return "", false
}
