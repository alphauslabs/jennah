package app

import (
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cluster"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
)

func TestResolveClusterDefaultsAndValidation(t *testing.T) {
	// Spanner defaults to hedge/v3 with JennahLock.
	cfg := Config{}
	sp, err := cfg.ResolveCluster(jstorage.DriverSpanner, "JennahLock", "jennah")
	if err != nil {
		t.Fatalf("ResolveCluster(spanner default): %v", err)
	}
	if sp.Backend != cluster.BackendHedge || sp.LockTable != "JennahLock" || sp.LockName != "jennah" {
		t.Fatalf("spanner default = %+v", sp)
	}

	// PostgreSQL defaults to standalone ("none").
	pg, err := cfg.ResolveCluster(jstorage.DriverPostgres, "JennahLock", "jennah")
	if err != nil {
		t.Fatalf("ResolveCluster(postgres default): %v", err)
	}
	if pg.Backend != cluster.BackendNone {
		t.Fatalf("postgres default backend = %q, want none", pg.Backend)
	}

	// AWS hedge-cb on PostgreSQL defaults lockTable to jennah_lock and ensureTable to true.
	awsCfg := Config{Cluster: &ClusterConfig{
		Backend:           "hedge-cb",
		LeaseSeconds:      15,
		GroupSyncInterval: "5s",
	}}
	cb, err := awsCfg.ResolveCluster(jstorage.DriverPostgres, "JennahLock", "jennah")
	if err != nil {
		t.Fatalf("ResolveCluster(postgres hedge-cb): %v", err)
	}
	if cb.Backend != cluster.BackendHedgeCB || cb.LockTable != "jennah_lock" ||
		cb.LeaseSeconds != 15 || cb.GroupSyncInterval != 5*time.Second || !cb.EnsureTable {
		t.Fatalf("postgres hedge-cb = %+v", cb)
	}

	// Incompatible backend/driver pairs must fail startup.
	if _, err := (&Config{Cluster: &ClusterConfig{Backend: "hedge-cb"}}).ResolveCluster(jstorage.DriverSpanner, "", ""); err == nil {
		t.Fatal("expected error for hedge-cb with spanner driver")
	}
	if _, err := (&Config{Cluster: &ClusterConfig{Backend: "hedge"}}).ResolveCluster(jstorage.DriverPostgres, "", ""); err == nil {
		t.Fatal("expected error for hedge with postgres driver")
	}
	if _, err := (&Config{Cluster: &ClusterConfig{Backend: "hedge-cb", LeaseSeconds: 2}}).ResolveCluster(jstorage.DriverPostgres, "", ""); err == nil {
		t.Fatal("expected error for leaseSeconds < 5")
	}
	if _, err := (&Config{Cluster: &ClusterConfig{Backend: "hedge-cb", GroupSyncInterval: "500ms"}}).ResolveCluster(jstorage.DriverPostgres, "", ""); err == nil {
		t.Fatal("expected error for groupSyncInterval < 2s")
	}
}
