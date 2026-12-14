// Package secrets resolves configuration values from pluggable secret
// providers while keeping the core package free of cloud SDK dependencies.
//
// Supported reference forms:
//   - env://VAR_NAME (built-in)
//   - file:///path/to/secret or file://relative/path (built-in)
//   - aws-sm://<secret-id>[?region=...&versionStage=...&versionId=...][#jsonKey]
//     (and alias aws-secretsmanager://..., registered by pkg/secrets/aws)
//   - aws-ssm://<parameter-name>[?region=...&decrypt=true|false]
//     (registered by pkg/secrets/aws)
//   - gcp-sm://projects/PROJECT/secrets/NAME/versions/VER and the legacy bare
//     projects/PROJECT/secrets/NAME/versions/VER form
//     (registered by pkg/secrets/gcp)
//
// Any value that does not match a recognized secret reference (for example,
// literal values, inline PEM keys, or postgres:// DSNs) is returned unchanged.
package secrets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// Built-in and standard cloud secret provider schemes.
const (
	SchemeEnv    = "env"
	SchemeFile   = "file"
	SchemeAWSSM  = "aws-sm"
	SchemeAWSSSM = "aws-ssm"
	SchemeGCPSM  = "gcp-sm"
)

var (
	// ErrProviderNotRegistered is returned when a recognized secret reference
	// targets a provider that was not registered in the current binary.
	ErrProviderNotRegistered = errors.New("secret provider is not registered")
	// ErrInvalidRef is returned when a secret reference is syntactically invalid.
	ErrInvalidRef = errors.New("invalid secret reference")
)

var gcpLegacyRefRE = regexp.MustCompile(`^projects/[^/]+/secrets/[^/]+/versions/[^/]+$`)

var knownSchemeAliases = map[string]string{
	SchemeEnv:            SchemeEnv,
	SchemeFile:           SchemeFile,
	SchemeAWSSM:          SchemeAWSSM,
	"aws-secretsmanager": SchemeAWSSM,
	SchemeAWSSSM:         SchemeAWSSSM,
	SchemeGCPSM:          SchemeGCPSM,
}

// Provider resolves secret references for a single scheme.
type Provider interface {
	// Scheme returns the lowercase URI scheme handled by this provider (for
	// example, "env", "file", "aws-sm", "aws-ssm", or "gcp-sm").
	Scheme() string
	// Resolve fetches the secret bytes for body (the portion after "<scheme>://",
	// or the full resource name for legacy GCP references).
	Resolve(ctx context.Context, body string) ([]byte, error)
}

type providerFunc struct {
	scheme string
	fn     func(ctx context.Context, body string) ([]byte, error)
}

func (p providerFunc) Scheme() string { return p.scheme }
func (p providerFunc) Resolve(ctx context.Context, body string) ([]byte, error) {
	return p.fn(ctx, body)
}

// ProviderFunc wraps a function as a Provider for scheme.
func ProviderFunc(scheme string, fn func(ctx context.Context, body string) ([]byte, error)) Provider {
	return providerFunc{scheme: normalizeScheme(scheme), fn: fn}
}

// Resolver holds a registry of secret providers and resolves secret references.
type Resolver struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewResolver returns a Resolver preloaded with the built-in stdlib providers
// ("env" and "file").
func NewResolver() *Resolver {
	r := &Resolver{
		providers: map[string]Provider{},
	}
	r.Register(ProviderFunc(SchemeEnv, resolveEnv))
	r.Register(ProviderFunc(SchemeFile, resolveFile))
	return r
}

// Register installs or replaces p on r under its normalized Scheme().
func (r *Resolver) Register(p Provider) {
	if p == nil {
		panic("secrets.Register: nil provider")
	}
	scheme := normalizeScheme(p.Scheme())
	if scheme == "" {
		panic("secrets.Register: empty scheme")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[scheme] = p
}

// RegisteredSchemes returns the sorted list of schemes registered on r.
func (r *Resolver) RegisteredSchemes() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.providers))
	for s := range r.providers {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// ParseRef checks whether v is a recognized secret reference. If so, it returns
// the canonical provider scheme, the provider-specific reference body, and true.
// Non-secret URIs (such as postgres:// or https://) and literal values return
// ("", "", false).
func (r *Resolver) ParseRef(v string) (scheme, body string, ok bool) {
	if gcpLegacyRefRE.MatchString(v) {
		return SchemeGCPSM, v, true
	}
	idx := strings.Index(v, "://")
	if idx <= 0 {
		return "", "", false
	}
	rawScheme := strings.ToLower(v[:idx])
	if canonical, known := knownSchemeAliases[rawScheme]; known {
		return canonical, v[idx+3:], true
	}
	r.mu.RLock()
	_, registered := r.providers[rawScheme]
	r.mu.RUnlock()
	if registered {
		return rawScheme, v[idx+3:], true
	}
	return "", "", false
}

// IsRef reports whether v is a recognized secret reference.
func (r *Resolver) IsRef(v string) bool {
	_, _, ok := r.ParseRef(v)
	return ok
}

// Resolve returns the secret payload when v is a recognized secret reference,
// or v's bytes unchanged when v is a literal value.
func (r *Resolver) Resolve(ctx context.Context, v string) ([]byte, error) {
	scheme, body, ok := r.ParseRef(v)
	if !ok {
		return []byte(v), nil
	}
	r.mu.RLock()
	p, exists := r.providers[scheme]
	r.mu.RUnlock()
	if !exists {
		return nil, fmt.Errorf("secrets: scheme %q: %w", scheme, ErrProviderNotRegistered)
	}
	return p.Resolve(ctx, body)
}

func normalizeScheme(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if canonical, ok := knownSchemeAliases[s]; ok {
		return canonical
	}
	return s
}

func resolveEnv(_ context.Context, body string) ([]byte, error) {
	name := strings.TrimSpace(body)
	if name == "" || strings.ContainsAny(name, " \t\r\n=/") {
		return nil, fmt.Errorf("secrets: env reference %q: %w", body, ErrInvalidRef)
	}
	val, ok := os.LookupEnv(name)
	if !ok || val == "" {
		return nil, fmt.Errorf("secrets: environment variable %q is not set", name)
	}
	return []byte(val), nil
}

func resolveFile(_ context.Context, body string) ([]byte, error) {
	if strings.TrimSpace(body) == "" {
		return nil, fmt.Errorf("secrets: file reference %q: %w", body, ErrInvalidRef)
	}
	b, err := os.ReadFile(body)
	if err != nil {
		return nil, fmt.Errorf("secrets: read file %q: %w", body, err)
	}
	return b, nil
}

// IsGCPLegacyRef reports whether v is a bare GCP Secret Manager version
// resource name (projects/PROJECT/secrets/NAME/versions/VER).
func IsGCPLegacyRef(v string) bool { return gcpLegacyRefRE.MatchString(v) }

var defaultResolver = NewResolver()

// Register installs p on the process-wide default Resolver.
func Register(p Provider) { defaultResolver.Register(p) }

// RegisteredSchemes returns the sorted list of schemes registered on the
// process-wide default Resolver.
func RegisteredSchemes() []string { return defaultResolver.RegisteredSchemes() }

// ParseRef parses v using the process-wide default Resolver.
func ParseRef(v string) (scheme, body string, ok bool) { return defaultResolver.ParseRef(v) }

// IsRef reports whether v is a recognized secret reference on the default Resolver.
func IsRef(v string) bool { return defaultResolver.IsRef(v) }

// Resolve resolves v using the process-wide default Resolver.
func Resolve(ctx context.Context, v string) ([]byte, error) {
	return defaultResolver.Resolve(ctx, v)
}
