package subcmds

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/alphauslabs/jennah/pkg/secrets"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
)

func TestAllSecretProvidersRegisteredInServer(t *testing.T) {
	got := secrets.RegisteredSchemes()
	want := []string{
		secrets.SchemeAWSSM,
		secrets.SchemeAWSSSM,
		secrets.SchemeEnv,
		secrets.SchemeFile,
		secrets.SchemeGCPSM,
	}
	for _, s := range want {
		if !slices.Contains(got, s) {
			t.Errorf("scheme %q not registered; got %v", s, got)
		}
	}
}

func TestResolveStorageSecrets(t *testing.T) {
	ctx := context.Background()

	t.Setenv("JENNAH_PG_PRIMARY_DSN", "  postgres://jennah:pass@primary:5432/jennah?sslmode=verify-full \n")
	replicaFile := filepath.Join(t.TempDir(), "replica.dsn")
	if err := os.WriteFile(replicaFile, []byte("postgres://jennah:pass@replica:5432/jennah\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := jstorage.Config{
		Driver: jstorage.DriverPostgres,
		Postgres: jstorage.PostgresConfig{
			DSN:            "env://JENNAH_PG_PRIMARY_DSN",
			ReadReplicaDSN: "file://" + replicaFile,
		},
	}
	if err := resolveStorageSecrets(ctx, &cfg); err != nil {
		t.Fatalf("resolveStorageSecrets: %v", err)
	}
	if cfg.Postgres.DSN != "postgres://jennah:pass@primary:5432/jennah?sslmode=verify-full" {
		t.Fatalf("DSN = %q", cfg.Postgres.DSN)
	}
	if cfg.Postgres.ReadReplicaDSN != "postgres://jennah:pass@replica:5432/jennah" {
		t.Fatalf("ReadReplicaDSN = %q", cfg.Postgres.ReadReplicaDSN)
	}

	// Literal postgres:// DSN passes through untouched.
	lit := jstorage.Config{
		Driver:   jstorage.DriverPostgres,
		Postgres: jstorage.PostgresConfig{DSN: "postgres://jennah:jennah@localhost:5432/jennah"},
	}
	if err := resolveStorageSecrets(ctx, &lit); err != nil {
		t.Fatalf("resolveStorageSecrets(literal): %v", err)
	}
	if lit.Postgres.DSN != "postgres://jennah:jennah@localhost:5432/jennah" {
		t.Fatalf("literal DSN = %q", lit.Postgres.DSN)
	}
}
