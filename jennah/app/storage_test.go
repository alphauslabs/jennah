package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	yaml "github.com/goccy/go-yaml"
)

func TestResolveStorageConfig_LegacySpannerDefault(t *testing.T) {
	const doc = `
controlPlane:
  mainDB: "projects/p/instances/i/databases/main"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	sc, err := cfg.ResolveStorageConfig()
	if err != nil {
		t.Fatalf("ResolveStorageConfig: %v", err)
	}
	if sc.Driver != jstorage.DriverSpanner {
		t.Fatalf("Driver = %q, want %q", sc.Driver, jstorage.DriverSpanner)
	}
	if sc.Spanner.ControlPlaneDB != "projects/p/instances/i/databases/main" {
		t.Fatalf("ControlPlaneDB = %q, want legacy mainDB", sc.Spanner.ControlPlaneDB)
	}
}

func TestResolveStorageConfig_StorageSpannerBlock(t *testing.T) {
	const doc = `
storage:
  driver: "spanner"
  spanner:
    controlPlaneDB: "projects/p/instances/i/databases/main"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got, want := cfg.MainDB(), "projects/p/instances/i/databases/main"; got != want {
		t.Fatalf("MainDB() = %q, want %q", got, want)
	}
	sc, err := cfg.ResolveStorageConfig()
	if err != nil {
		t.Fatalf("ResolveStorageConfig: %v", err)
	}
	if sc.Driver != jstorage.DriverSpanner || sc.Spanner.ControlPlaneDB != "projects/p/instances/i/databases/main" {
		t.Fatalf("unexpected resolved spanner config: %+v", sc)
	}
}

func TestResolveStorageConfig_ConflictingSpannerDBsRejected(t *testing.T) {
	cfg := Config{
		ControlPlane: &ControlPlaneConfig{MainDB: "projects/p/instances/a/databases/main"},
		Storage: &StorageConfig{
			Driver:  "spanner",
			Spanner: &SpannerStorageConfig{ControlPlaneDB: "projects/p/instances/b/databases/main"},
		},
	}
	if _, err := cfg.ResolveStorageConfig(); err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("ResolveStorageConfig() err = %v, want disagreement error", err)
	}
}

func TestResolveStorageConfig_PostgresDefaultsAndOverrides(t *testing.T) {
	const doc = `
storage:
  driver: "postgres"
  postgres:
    dsn: "postgres://jennah:secret@localhost:5432/jennah?sslmode=disable"
    readReplicaDSN: "postgres://jennah:secret@replica:5432/jennah?sslmode=disable"
    maxConns: 24
    minConns: 4
    maxConnLifetime: "45m"
    ttlSweepInterval: "10m"
    vectorIndexMode: "hnsw"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	sc, err := cfg.ResolveStorageConfig()
	if err != nil {
		t.Fatalf("ResolveStorageConfig: %v", err)
	}
	if sc.Driver != jstorage.DriverPostgres {
		t.Fatalf("Driver = %q, want postgres", sc.Driver)
	}
	pg := sc.Postgres
	if pg.DSN != "postgres://jennah:secret@localhost:5432/jennah?sslmode=disable" {
		t.Fatalf("DSN = %q", pg.DSN)
	}
	if pg.ReadReplicaDSN != "postgres://jennah:secret@replica:5432/jennah?sslmode=disable" {
		t.Fatalf("ReadReplicaDSN = %q", pg.ReadReplicaDSN)
	}
	if pg.MaxConns != 24 || pg.MinConns != 4 {
		t.Fatalf("pool = (%d, %d), want (24, 4)", pg.MaxConns, pg.MinConns)
	}
	if pg.MaxConnLifetime != 45*time.Minute || pg.TTLSweepInterval != 10*time.Minute {
		t.Fatalf("durations = (%v, %v), want (45m, 10m)", pg.MaxConnLifetime, pg.TTLSweepInterval)
	}
	if pg.VectorIndexMode != jstorage.VectorIndexHNSW {
		t.Fatalf("VectorIndexMode = %q, want hnsw", pg.VectorIndexMode)
	}
}

func TestResolveStorageConfig_PostgresInferredAndDefaults(t *testing.T) {
	cfg := Config{
		Storage: &StorageConfig{
			Postgres: &PostgresStorageConfig{
				DSN:      "postgres://localhost:5432/jennah",
				MaxConns: 2,
			},
		},
	}
	sc, err := cfg.ResolveStorageConfig()
	if err != nil {
		t.Fatalf("ResolveStorageConfig: %v", err)
	}
	if sc.Driver != jstorage.DriverPostgres {
		t.Fatalf("Driver = %q, want inferred postgres", sc.Driver)
	}
	if sc.Postgres.MaxConns != 2 || sc.Postgres.MinConns != 2 {
		t.Fatalf("expected minConns capped to maxConns=2, got (%d, %d)", sc.Postgres.MinConns, sc.Postgres.MaxConns)
	}
	if sc.Postgres.MaxConnLifetime != jstorage.DefaultPostgresMaxConnLifetime {
		t.Fatalf("MaxConnLifetime = %v, want default %v", sc.Postgres.MaxConnLifetime, jstorage.DefaultPostgresMaxConnLifetime)
	}
	if sc.Postgres.TTLSweepInterval != jstorage.DefaultPostgresTTLSweepInterval {
		t.Fatalf("TTLSweepInterval = %v, want default %v", sc.Postgres.TTLSweepInterval, jstorage.DefaultPostgresTTLSweepInterval)
	}
	if sc.Postgres.VectorIndexMode != jstorage.VectorIndexExact {
		t.Fatalf("VectorIndexMode = %q, want exact", sc.Postgres.VectorIndexMode)
	}
}

func TestResolveStorageConfig_InvalidCases(t *testing.T) {
	cases := map[string]Config{
		"unknown driver": {
			Storage: &StorageConfig{Driver: "sqlite"},
		},
		"postgres without block": {
			Storage: &StorageConfig{Driver: "postgres"},
		},
		"postgres without dsn": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{}},
		},
		"negative maxConns": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", MaxConns: -1}},
		},
		"negative minConns": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", MinConns: -1}},
		},
		"minConns exceeds maxConns": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", MaxConns: 4, MinConns: 8}},
		},
		"invalid maxConnLifetime": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", MaxConnLifetime: "forever"}},
		},
		"zero ttlSweepInterval": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", TTLSweepInterval: "0s"}},
		},
		"invalid vectorIndexMode": {
			Storage: &StorageConfig{Driver: "postgres", Postgres: &PostgresStorageConfig{DSN: "postgres://x", VectorIndexMode: "ivf"}},
		},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if sc, err := cfg.ResolveStorageConfig(); err == nil {
				t.Fatalf("ResolveStorageConfig() = %+v, want error", sc)
			}
		})
	}
}

func TestResolveStorageConfig_RepoConfigYAML(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "postgres", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read deploy/postgres/config.example.yaml: %v", err)
	}
	var cfg Config
	if err := yaml.UnmarshalWithOptions(b, &cfg, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("strict unmarshal deploy/postgres/config.example.yaml: %v", err)
	}
	sc, err := cfg.ResolveStorageConfig()
	if err != nil {
		t.Fatalf("ResolveStorageConfig(config.example.yaml): %v", err)
	}
	if sc.Driver != jstorage.DriverPostgres {
		t.Fatalf("Driver = %q, want postgres", sc.Driver)
	}
	if sc.Postgres.DSN == "" {
		t.Fatal("expected non-empty Postgres DSN from deploy/postgres/config.example.yaml")
	}
}

// TestRepoConfigYAML_CommentedBlocksUseKnownFields uncomments every commented
// top-level example block (and commented gateway sub-entries) in
// deploy/postgres/config.example.yaml and decodes each with
// yaml.DisallowUnknownField() so config examples never drift from app.Config.
func TestRepoConfigYAML_CommentedBlocksUseKnownFields(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "postgres", "config.example.yaml"))
	if err != nil {
		t.Fatalf("read deploy/postgres/config.example.yaml: %v", err)
	}
	lines := strings.Split(string(b), "\n")

	// Extract contiguous commented YAML blocks that start with `# <key>:` where
	// <key> is a top-level Config section.
	topKeys := map[string]bool{
		"cluster:":      true,
		"auth:":         true,
		"byoFormation:": true,
		"mail:":         true,
	}
	blocksChecked := 0
	for i := 0; i < len(lines); i++ {
		trimmed := strings.TrimPrefix(lines[i], "# ")
		if !strings.HasPrefix(lines[i], "# ") || !topKeys[strings.TrimSpace(trimmed)] {
			continue
		}
		var block []string
		for ; i < len(lines); i++ {
			if !strings.HasPrefix(lines[i], "# ") {
				break
			}
			uncommented := strings.TrimPrefix(lines[i], "# ")
			// Stop before another prose comment inside the same commented group.
			if strings.HasPrefix(strings.TrimSpace(uncommented), "#") {
				continue
			}
			block = append(block, uncommented)
		}
		doc := strings.Join(block, "\n")
		var cfg Config
		if err := yaml.UnmarshalWithOptions([]byte(doc), &cfg, yaml.DisallowUnknownField()); err != nil {
			t.Fatalf("commented block starting with %q has unknown/invalid fields: %v\n%s", strings.TrimSpace(trimmed), err, doc)
		}
		if cfg.Mail != nil && !strings.HasSuffix(cfg.Mail.ConsoleApprovalURL, "/approvals/decide") {
			t.Fatalf("commented mail block consoleApprovalURL = %q, want suffix /approvals/decide", cfg.Mail.ConsoleApprovalURL)
		}
		blocksChecked++
	}
	if blocksChecked < 5 {
		t.Fatalf("expected at least 5 commented example blocks (cluster, auth, byoFormation, 2x mail), checked %d", blocksChecked)
	}

	// Also validate the gateway block with its commented sharedSecret and policies
	// uncommented.
	var gwLines []string
	inGateway := false
	for _, line := range lines {
		if line == "gateway:" {
			inGateway = true
		} else if inGateway && line == "" {
			break
		}
		if !inGateway {
			continue
		}
		if strings.HasPrefix(line, "  # ") {
			gwLines = append(gwLines, "  "+strings.TrimPrefix(line, "  # "))
		} else {
			gwLines = append(gwLines, line)
		}
	}
	var gwCfg Config
	if err := yaml.UnmarshalWithOptions([]byte(strings.Join(gwLines, "\n")), &gwCfg, yaml.DisallowUnknownField()); err != nil {
		t.Fatalf("uncommented gateway block has unknown/invalid fields: %v", err)
	}
	if gwCfg.Gateway == nil || gwCfg.Gateway.SharedSecret == "" || len(gwCfg.Gateway.Policies) == 0 {
		t.Fatalf("expected gateway sharedSecret and policies to unmarshal, got %+v", gwCfg.Gateway)
	}
}

func TestDataStorageHelpers(t *testing.T) {
	var nilData *Data
	if got := nilData.StorageDriver(); got != jstorage.DriverSpanner {
		t.Fatalf("nil Data.StorageDriver() = %q, want spanner", got)
	}
	if !nilData.StorageCapabilities().PhysicalTimeTravel {
		t.Fatal("nil Data.StorageCapabilities().PhysicalTimeTravel = false, want true")
	}

	empty := &Data{}
	if got := empty.StorageDriver(); got != jstorage.DriverSpanner {
		t.Fatalf("empty Data.StorageDriver() = %q, want spanner", got)
	}
	if !empty.StorageCapabilities().NativeRowTTL {
		t.Fatal("empty Data.StorageCapabilities().NativeRowTTL = false, want true")
	}

	pgBundle, err := jstorage.NewBundle(jstorage.DriverPostgres, nil)
	if err != nil {
		t.Fatalf("NewBundle(postgres): %v", err)
	}
	pgData := &Data{Storage: pgBundle}
	if got := pgData.StorageDriver(); got != jstorage.DriverPostgres {
		t.Fatalf("pgData.StorageDriver() = %q, want postgres", got)
	}
	caps := pgData.StorageCapabilities()
	if caps.PhysicalTimeTravel || caps.MultiRegionRouting || caps.NativeRowTTL {
		t.Fatalf("unexpected postgres capabilities on Data: %+v", caps)
	}
	if !caps.LexicalSearch || !caps.VectorSearch {
		t.Fatalf("expected lexical and vector search enabled on postgres Data: %+v", caps)
	}
}
