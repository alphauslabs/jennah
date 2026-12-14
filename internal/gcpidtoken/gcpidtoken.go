// Package gcpidtoken fetches the serving VM's Google-signed OIDC identity token
// from the GCE metadata server, for AWS web-identity federation.
//
// It is how this process reaches AWS without a stored key: the token names the
// VM's service account, and an AWS role whose trust policy accepts that subject
// (accounts.google.com, with the configured audience) can be assumed with
// AssumeRoleWithWebIdentity. It satisfies awsmp.WebIdentityTokenFetcher and the
// stscreds.IdentityTokenRetriever that interface mirrors.
package gcpidtoken

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DefaultMetadataURL is the metadata server's identity endpoint for the VM's
// default service account.
const DefaultMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/identity"

// fetchTimeout bounds one token fetch. The metadata server answers in milliseconds
// on a VM; a fetch that takes longer is a VM with no metadata server (a laptop),
// and failing fast says so instead of stalling every credential refresh.
const fetchTimeout = 5 * time.Second

// Fetcher fetches identity tokens for one audience.
type Fetcher struct {
	// Audience is the token's `aud`. It must match the audience the AWS OIDC
	// provider and the role's trust condition name, and it is fixed per deployment:
	// a token minted for one audience is useless against any other.
	Audience string
	// URL overrides DefaultMetadataURL, for tests.
	URL string
	// Client overrides http.DefaultClient, for tests.
	Client *http.Client
}

// New returns a Fetcher for audience against the real metadata server.
func New(audience string) *Fetcher { return &Fetcher{Audience: audience} }

// GetIdentityToken returns a fresh token. format=full is requested so the token
// carries the VM's identity claims, which a trust policy can condition on.
func (f *Fetcher) GetIdentityToken() ([]byte, error) {
	if strings.TrimSpace(f.Audience) == "" {
		return nil, fmt.Errorf("gcpidtoken: no audience configured")
	}
	base := f.URL
	if base == "" {
		base = DefaultMetadataURL
	}
	hc := f.Client
	if hc == nil {
		hc = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	q := url.Values{"audience": {f.Audience}, "format": {"full"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
	if err != nil {
		return nil, fmt.Errorf("gcpidtoken: build request: %w", err)
	}
	// Without it the metadata server refuses the request: the header is what
	// stops a request smuggled through a proxy on the VM from reading the token.
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gcpidtoken: fetch identity token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return nil, fmt.Errorf("gcpidtoken: read identity token: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gcpidtoken: metadata server returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	tok := strings.TrimSpace(string(body))
	if tok == "" {
		return nil, fmt.Errorf("gcpidtoken: metadata server returned an empty token")
	}
	return []byte(tok), nil
}
