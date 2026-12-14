// Package oauth holds the social-login provider logic — OAuth2 configs, the
// authorize-URL/PKCE dance, and provider identity verification (Google OIDC id
// tokens for now). It is deliberately separate from authstore (the Spanner data
// layer): this package talks to providers, authstore persists the result.
package oauth

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/alphauslabs/jennah/pkg/aesgcm"
)

// stateAAD binds the sealed web-state blob to this purpose (AES-GCM additional
// authenticated data), so a blob can't be lifted into a different context.
const stateAAD = "jennah/oauth/web-state/v1"

// State is the per-login secret round-tripped through the browser during a web
// OAuth flow. For WEB clients it is sealed (SealState) into the __Host- cookie;
// nothing sensitive rides in the URL except the opaque CSRF token, which is the
// provider `state` param and must match State.CSRF on callback.
type State struct {
	Provider    string `json:"p"`  // "google" | "github"
	ClientType  string `json:"ct"` // "web" | "cli"
	CSRF        string `json:"c"`  // provider `state` param; matched on callback (CSRF defense)
	Verifier    string `json:"v"`  // PKCE code_verifier
	Nonce       string `json:"n"`  // OIDC nonce, echoed in the id_token
	AppRedirect string `json:"r"`  // validated target the proxy sends the browser to afterward
	IssuedAt    int64  `json:"t"`  // unix seconds, for TTL enforcement on callback
	// ResponseMode selects how tokens reach the app on the final redirect:
	// "fragment" (default; tokens in the URL fragment) or "code" (a single-use
	// one-time code the confidential client redeems via ExchangeCode). Sealed
	// here so the callback resolves it with no per-instance memory.
	ResponseMode string `json:"m,omitempty"`
}

// SealState encrypts st under key (AES-256-GCM) and returns a URL-safe blob
// suitable for a cookie value. key must be 16, 24, or 32 bytes.
func SealState(key []byte, st *State) (string, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return "", fmt.Errorf("oauth: marshal state: %w", err)
	}
	sealed, err := aesgcm.Encrypt(key, raw, []byte(stateAAD))
	if err != nil {
		return "", fmt.Errorf("oauth: seal state: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// OpenState reverses SealState. It fails if the blob is malformed, was sealed
// under a different key, or was tampered with (GCM auth tag / AAD mismatch).
func OpenState(key []byte, blob string) (*State, error) {
	sealed, err := base64.RawURLEncoding.DecodeString(blob)
	if err != nil {
		return nil, fmt.Errorf("oauth: decode state: %w", err)
	}
	raw, err := aesgcm.Decrypt(key, sealed, []byte(stateAAD))
	if err != nil {
		return nil, fmt.Errorf("oauth: open state: %w", err)
	}
	var st State
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("oauth: unmarshal state: %w", err)
	}
	return &st, nil
}

// RandString returns nbytes of crypto-random data, base64url-encoded (no
// padding). Used for CSRF tokens and OIDC nonces.
func RandString(nbytes int) (string, error) {
	b := make([]byte, nbytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
