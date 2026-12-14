// Package gcp registers the Google Cloud Secret Manager provider ("gcp-sm",
// plus the legacy bare projects/PROJECT/secrets/NAME/versions/VER reference
// format) with pkg/secrets.
package gcp

import (
	"context"
	"fmt"
	"strings"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/alphauslabs/jennah/pkg/secrets"
)

func init() {
	secrets.Register(NewProvider())
}

// AccessFunc fetches a GCP Secret Manager version payload by its full resource
// name (projects/PROJECT/secrets/NAME/versions/VER).
type AccessFunc func(ctx context.Context, name string) ([]byte, error)

// Provider resolves GCP Secret Manager references.
type Provider struct {
	access AccessFunc
}

// NewProvider returns a Provider backed by the default GCP Secret Manager API
// client (created lazily per resolution so deployments without GCP refs never
// require GCP credentials).
func NewProvider() *Provider {
	return &Provider{access: accessSecretVersion}
}

// NewProviderWithAccess returns a Provider using a custom AccessFunc (for tests).
func NewProviderWithAccess(fn AccessFunc) *Provider {
	return &Provider{access: fn}
}

// Scheme returns secrets.SchemeGCPSM ("gcp-sm").
func (p *Provider) Scheme() string { return secrets.SchemeGCPSM }

// Resolve validates that body is a GCP Secret Manager version resource name
// and returns its payload bytes.
func (p *Provider) Resolve(ctx context.Context, body string) ([]byte, error) {
	name := strings.TrimSpace(body)
	if !secrets.IsGCPLegacyRef(name) {
		return nil, fmt.Errorf("secrets/gcp: %q (expected projects/PROJECT/secrets/NAME/versions/VER): %w", body, secrets.ErrInvalidRef)
	}
	data, err := p.access(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("secrets/gcp: access %q: %w", name, err)
	}
	return data, nil
}

func accessSecretVersion(ctx context.Context, name string) ([]byte, error) {
	c, err := secretmanager.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("new client: %w", err)
	}
	defer c.Close()
	resp, err := c.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{Name: name})
	if err != nil {
		return nil, err
	}
	return resp.GetPayload().GetData(), nil
}
