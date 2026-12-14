package gcp

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/alphauslabs/jennah/pkg/secrets"
)

func TestInitRegistersGCPSM(t *testing.T) {
	if !slices.Contains(secrets.RegisteredSchemes(), secrets.SchemeGCPSM) {
		t.Fatalf("expected %q in RegisteredSchemes, got %v", secrets.SchemeGCPSM, secrets.RegisteredSchemes())
	}
}

func TestProviderResolve(t *testing.T) {
	var seen string
	p := NewProviderWithAccess(func(_ context.Context, name string) ([]byte, error) {
		seen = name
		return []byte("gcp-payload"), nil
	})

	r := secrets.NewResolver()
	r.Register(p)
	ctx := context.Background()

	// Legacy bare form.
	const wantName = "projects/p1/secrets/jwt/versions/latest"
	got, err := r.Resolve(ctx, wantName)
	if err != nil {
		t.Fatalf("Resolve(legacy): %v", err)
	}
	if string(got) != "gcp-payload" || seen != wantName {
		t.Fatalf("Resolve(legacy) = (%q, seen=%q)", string(got), seen)
	}

	// Explicit gcp-sm:// form.
	seen = ""
	got, err = r.Resolve(ctx, "gcp-sm://"+wantName)
	if err != nil {
		t.Fatalf("Resolve(gcp-sm://): %v", err)
	}
	if string(got) != "gcp-payload" || seen != wantName {
		t.Fatalf("Resolve(gcp-sm://) = (%q, seen=%q)", string(got), seen)
	}

	// Invalid resource shape.
	if _, err := r.Resolve(ctx, "gcp-sm://not-a-valid-resource"); !errors.Is(err, secrets.ErrInvalidRef) {
		t.Fatalf("Resolve(invalid) err = %v, want ErrInvalidRef", err)
	}
}
