package app

import (
	"fmt"
	"strings"
	"time"

	jstorage "github.com/alphauslabs/jennah/pkg/storage"
)

// StorageConfig selects and configures the active storage backend.
// When omitted, existing Spanner deployments using controlPlane.mainDB continue
// to resolve to the Spanner driver without any config changes.
type StorageConfig struct {
	// Driver selects the storage backend ("postgres" or "spanner").
	Driver string `yaml:"driver"`
	// Postgres configures the PostgreSQL 16+ backend (pgvector and tsvector).
	Postgres *PostgresStorageConfig `yaml:"postgres"`
	// Spanner configures the Google Cloud Spanner backend.
	Spanner *SpannerStorageConfig `yaml:"spanner"`
}

// PostgresStorageConfig holds YAML settings for the PostgreSQL storage driver.
type PostgresStorageConfig struct {
	// DSN is the primary PostgreSQL connection URI.
	DSN string `yaml:"dsn"`
	// ReadReplicaDSN is an optional read-replica URI for read-heavy query paths.
	ReadReplicaDSN string `yaml:"readReplicaDSN"`
	// MaxConns bounds the connection pool size (default 50).
	MaxConns int32 `yaml:"maxConns"`
	// MinConns sets the minimum idle connections kept warm (default 5, capped at MaxConns).
	MinConns int32 `yaml:"minConns"`
	// MaxConnLifetime bounds how long a pooled connection is reused (default "30m").
	MaxConnLifetime string `yaml:"maxConnLifetime"`
	// TTLSweepInterval sets the cadence of the background TTL sweeper (default "15m").
	TTLSweepInterval string `yaml:"ttlSweepInterval"`
	// VectorIndexMode selects "exact" (default, matching Spanner KNN) or "hnsw".
	VectorIndexMode string `yaml:"vectorIndexMode"`
}

// SpannerStorageConfig holds YAML settings for the Cloud Spanner storage driver.
type SpannerStorageConfig struct {
	// ControlPlaneDB is the full Spanner database path for the control plane.
	// Equivalent to controlPlane.mainDB; setting both to different values is an error.
	ControlPlaneDB string `yaml:"controlPlaneDB"`
}

// ResolveStorageConfig validates and resolves the top-level storage block into
// a backend-neutral storage.Config.
//
// Backward compatibility: when storage.driver is omitted, a config that sets
// storage.postgres.dsn without any Spanner control-plane database selects
// postgres; otherwise it defaults to spanner so live Spanner configs work
// unchanged during the dual-storage rollout.
func (c *Config) ResolveStorageConfig() (jstorage.Config, error) {
	if c == nil {
		return jstorage.Config{Driver: jstorage.DriverSpanner}, nil
	}

	var legacyMainDB, storageSpannerDB string
	if c.ControlPlane != nil {
		legacyMainDB = strings.TrimSpace(c.ControlPlane.MainDB)
	}
	if c.Storage != nil && c.Storage.Spanner != nil {
		storageSpannerDB = strings.TrimSpace(c.Storage.Spanner.ControlPlaneDB)
	}
	if legacyMainDB != "" && storageSpannerDB != "" && legacyMainDB != storageSpannerDB {
		return jstorage.Config{}, fmt.Errorf("storage: controlPlane.mainDB (%q) and storage.spanner.controlPlaneDB (%q) disagree",
			legacyMainDB, storageSpannerDB)
	}
	spannerDB := legacyMainDB
	if spannerDB == "" {
		spannerDB = storageSpannerDB
	}

	var driver jstorage.Driver
	switch {
	case c.Storage != nil && strings.TrimSpace(c.Storage.Driver) != "":
		var err error
		driver, err = jstorage.ParseDriver(c.Storage.Driver)
		if err != nil {
			return jstorage.Config{}, fmt.Errorf("storage.driver: %w", err)
		}
	case c.Storage != nil && c.Storage.Postgres != nil && strings.TrimSpace(c.Storage.Postgres.DSN) != "" && spannerDB == "":
		driver = jstorage.DriverPostgres
	default:
		driver = jstorage.DriverSpanner
	}

	out := jstorage.Config{
		Driver: driver,
	}

	switch driver {
	case jstorage.DriverSpanner:
		out.Spanner = jstorage.SpannerConfig{
			ControlPlaneDB: spannerDB,
		}
		return out, nil

	case jstorage.DriverPostgres:
		if c.Storage == nil || c.Storage.Postgres == nil {
			return jstorage.Config{}, fmt.Errorf("storage.postgres block is required when storage.driver is %q", driver)
		}
		pg := c.Storage.Postgres
		dsn := strings.TrimSpace(pg.DSN)
		if dsn == "" {
			return jstorage.Config{}, fmt.Errorf("storage.postgres.dsn is required when storage.driver is %q", driver)
		}
		maxConns := pg.MaxConns
		if maxConns < 0 {
			return jstorage.Config{}, fmt.Errorf("storage.postgres.maxConns must not be negative (got %d)", maxConns)
		}
		if maxConns == 0 {
			maxConns = jstorage.DefaultPostgresMaxConns
		}
		minConns := pg.MinConns
		if minConns < 0 {
			return jstorage.Config{}, fmt.Errorf("storage.postgres.minConns must not be negative (got %d)", minConns)
		}
		if minConns == 0 {
			minConns = min(jstorage.DefaultPostgresMinConns, maxConns)
		}
		if minConns > maxConns {
			return jstorage.Config{}, fmt.Errorf("storage.postgres.minConns (%d) exceeds maxConns (%d)", minConns, maxConns)
		}

		maxConnLifetime := jstorage.DefaultPostgresMaxConnLifetime
		if s := strings.TrimSpace(pg.MaxConnLifetime); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				return jstorage.Config{}, fmt.Errorf("storage.postgres.maxConnLifetime %q must be a positive duration", pg.MaxConnLifetime)
			}
			maxConnLifetime = d
		}

		ttlSweepInterval := jstorage.DefaultPostgresTTLSweepInterval
		if s := strings.TrimSpace(pg.TTLSweepInterval); s != "" {
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				return jstorage.Config{}, fmt.Errorf("storage.postgres.ttlSweepInterval %q must be a positive duration", pg.TTLSweepInterval)
			}
			ttlSweepInterval = d
		}

		vectorMode, err := jstorage.ParseVectorIndexMode(pg.VectorIndexMode)
		if err != nil {
			return jstorage.Config{}, fmt.Errorf("storage.postgres.vectorIndexMode: %w", err)
		}

		out.Postgres = jstorage.PostgresConfig{
			DSN:              dsn,
			ReadReplicaDSN:   strings.TrimSpace(pg.ReadReplicaDSN),
			MaxConns:         maxConns,
			MinConns:         minConns,
			MaxConnLifetime:  maxConnLifetime,
			TTLSweepInterval: ttlSweepInterval,
			VectorIndexMode:  vectorMode,
		}
		return out, nil
	}

	return jstorage.Config{}, fmt.Errorf("unsupported storage driver %q", driver)
}
