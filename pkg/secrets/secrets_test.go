package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestResolverLiteralsAndNonSecretURIs(t *testing.T) {
	r := NewResolver()
	ctx := context.Background()

	literals := []string{
		"",
		"plain-secret-value",
		"postgres://jennah:pass@127.0.0.1:5432/jennah?sslmode=disable",
		"https://console.example.com/callback",
		"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n",
	}
	for _, lit := range literals {
		if r.IsRef(lit) {
			t.Errorf("IsRef(%q) = true, want false", lit)
		}
		got, err := r.Resolve(ctx, lit)
		if err != nil {
			t.Errorf("Resolve(%q) unexpected error: %v", lit, err)
		}
		if string(got) != lit {
			t.Errorf("Resolve(%q) = %q, want unchanged literal", lit, string(got))
		}
	}
}

func TestResolverEnvProvider(t *testing.T) {
	r := NewResolver()
	ctx := context.Background()

	t.Setenv("JENNAH_TEST_SECRET", "s3cr3t-value")
	got, err := r.Resolve(ctx, "env://JENNAH_TEST_SECRET")
	if err != nil {
		t.Fatalf("Resolve(env): %v", err)
	}
	if string(got) != "s3cr3t-value" {
		t.Fatalf("Resolve(env) = %q, want %q", string(got), "s3cr3t-value")
	}

	if _, err := r.Resolve(ctx, "env://JENNAH_TEST_UNSET_VAR_XYZ"); err == nil {
		t.Fatal("Resolve(unset env) = nil error, want error")
	}
	if _, err := r.Resolve(ctx, "env://"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Resolve(empty env) err = %v, want ErrInvalidRef", err)
	}
	if _, err := r.Resolve(ctx, "env://BAD/NAME"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Resolve(bad env name) err = %v, want ErrInvalidRef", err)
	}
}

func TestResolverFileProvider(t *testing.T) {
	r := NewResolver()
	ctx := context.Background()

	p := filepath.Join(t.TempDir(), "signing.pem")
	want := "-----BEGIN PRIVATE KEY-----\nline1\n-----END PRIVATE KEY-----\n"
	if err := os.WriteFile(p, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := r.Resolve(ctx, "file://"+p)
	if err != nil {
		t.Fatalf("Resolve(file): %v", err)
	}
	if string(got) != want {
		t.Fatalf("Resolve(file) = %q, want %q", string(got), want)
	}

	if _, err := r.Resolve(ctx, "file://"); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Resolve(empty file) err = %v, want ErrInvalidRef", err)
	}
	if _, err := r.Resolve(ctx, "file:///nonexistent/jennah/secret"); err == nil {
		t.Fatal("Resolve(missing file) = nil error, want error")
	}
}

func TestResolverCloudSchemeDispatchAndRegistration(t *testing.T) {
	r := NewResolver()
	ctx := context.Background()

	if got := r.RegisteredSchemes(); !slices.Equal(got, []string{SchemeEnv, SchemeFile}) {
		t.Fatalf("default RegisteredSchemes = %v, want [env file]", got)
	}

	// Known cloud schemes fail closed with ErrProviderNotRegistered when unregistered
	// rather than passing the reference URI through as a literal password.
	unregisteredRefs := []string{
		"projects/p1/secrets/s1/versions/latest",
		"gcp-sm://projects/p1/secrets/s1/versions/1",
		"aws-sm://jennah/prod/db-dsn",
		"aws-secretsmanager://jennah/prod/db-dsn#dsn",
		"aws-ssm:///jennah/prod/jwt",
	}
	for _, ref := range unregisteredRefs {
		if !r.IsRef(ref) {
			t.Errorf("IsRef(%q) = false, want true", ref)
		}
		if _, err := r.Resolve(ctx, ref); !errors.Is(err, ErrProviderNotRegistered) {
			t.Errorf("Resolve(%q) err = %v, want ErrProviderNotRegistered", ref, err)
		}
	}

	// Register providers and verify dispatch including alias normalization.
	r.Register(ProviderFunc(SchemeAWSSM, func(_ context.Context, body string) ([]byte, error) {
		return []byte("awssm:" + body), nil
	}))
	r.Register(ProviderFunc(SchemeGCPSM, func(_ context.Context, body string) ([]byte, error) {
		return []byte("gcpsm:" + body), nil
	}))
	r.Register(ProviderFunc("vault", func(_ context.Context, body string) ([]byte, error) {
		return []byte("vault:" + body), nil
	}))

	cases := map[string]string{
		"aws-sm://prod/key":                          "awssm:prod/key",
		"aws-secretsmanager://prod/key#field":        "awssm:prod/key#field",
		"projects/p1/secrets/s1/versions/latest":     "gcpsm:projects/p1/secrets/s1/versions/latest",
		"gcp-sm://projects/p1/secrets/s1/versions/2": "gcpsm:projects/p1/secrets/s1/versions/2",
		"vault://secret/data/jennah":                 "vault:secret/data/jennah",
	}
	for ref, want := range cases {
		got, err := r.Resolve(ctx, ref)
		if err != nil {
			t.Errorf("Resolve(%q) error: %v", ref, err)
			continue
		}
		if string(got) != want {
			t.Errorf("Resolve(%q) = %q, want %q", ref, string(got), want)
		}
	}
}
