package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/internal/pgtest"
	"github.com/alphauslabs/jennah/pkg/storage"
)

func TestDriverRegistration(t *testing.T) {
	found := false
	for _, d := range storage.RegisteredDrivers() {
		if d == storage.DriverPostgres {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("storage.DriverPostgres not registered; got %v", storage.RegisteredDrivers())
	}
}

func TestMigrateAndSweepTTL(t *testing.T) {
	pool := pgtest.Open(t)
	ctx := context.Background()

	b, err := OpenWithPool(pool, Options{CommitKeyRetentionDays: 7})
	if err != nil {
		t.Fatalf("OpenWithPool: %v", err)
	}
	if b.Driver != storage.DriverPostgres {
		t.Fatalf("Driver = %q, want %q", b.Driver, storage.DriverPostgres)
	}
	if b.Capabilities.NativeRowTTL || b.Capabilities.PhysicalTimeTravel || b.Capabilities.MultiRegionRouting {
		t.Fatalf("unexpected capabilities: %+v", b.Capabilities)
	}
	if b.Auth == nil || b.Agent == nil || b.Datasets == nil || b.Approvals == nil ||
		b.Lifecycle == nil || b.QueryGate == nil || b.WriteGate == nil {
		t.Fatal("expected all six store handles to be populated on Bundle")
	}

	// Control-plane-only migration succeeds and SweepTTL tolerates absent data-plane tables.
	if err := b.Migrate(ctx, storage.MigrateOptions{ControlPlaneOnly: true}); err != nil {
		t.Fatalf("Migrate(controlPlaneOnly): %v", err)
	}
	if _, err := b.SweepTTL(ctx, time.Now().UTC()); err != nil {
		t.Fatalf("SweepTTL(controlPlaneOnly): %v", err)
	}

	// Full migration (with custom embedding width) is idempotent on re-run.
	for i := range 2 {
		if err := b.Migrate(ctx, storage.MigrateOptions{EmbeddingDimensions: 4}); err != nil {
			t.Fatalf("Migrate(full) pass %d: %v", i+1, err)
		}
	}

	stats, err := b.SweepTTL(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("SweepTTL(full): %v", err)
	}
	if stats.Total() != 0 {
		t.Fatalf("empty database SweepTTL = %+v, want 0", stats)
	}
}
