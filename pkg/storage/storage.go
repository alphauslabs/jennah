// Package storage defines the backend-neutral storage driver selection,
// capability advertisement, and lifecycle bundle used to wire Jennah's control
// plane and data plane stores.
//
// It intentionally has zero database client dependencies (no Spanner or pgx
// imports) so services, configuration parsers, and tests can inspect active
// storage capabilities without coupling to any concrete driver.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/querygate"
)

// Driver names a supported storage backend.
type Driver string

const (
	// DriverSpanner selects Google Cloud Spanner (default for jennah-enterprise
	// and legacy Spanner deployments).
	DriverSpanner Driver = "spanner"
	// DriverPostgres selects PostgreSQL 16+ with pgvector and tsvector (default
	// for open-source and customer AWS VPC deployments).
	DriverPostgres Driver = "postgres"
)

// VectorIndexMode selects how the PostgreSQL backend executes vector KNN
// queries.
type VectorIndexMode string

const (
	// VectorIndexExact performs exact scoped KNN over cosine distance, matching
	// Spanner's exact KNN semantics.
	VectorIndexExact VectorIndexMode = "exact"
	// VectorIndexHNSW uses a pgvector HNSW index for approximate nearest
	// neighbor search on large scopes.
	VectorIndexHNSW VectorIndexMode = "hnsw"
)

// Default PostgreSQL pool and background maintenance tunables.
const (
	DefaultPostgresMaxConns         int32         = 50
	DefaultPostgresMinConns         int32         = 5
	DefaultPostgresMaxConnLifetime  time.Duration = 30 * time.Minute
	DefaultPostgresTTLSweepInterval time.Duration = 15 * time.Minute
)

// ErrDriverNotRegistered is returned by Open when a recognized driver has no
// registered opener in the current binary.
var ErrDriverNotRegistered = errors.New("storage driver is not registered")

// ParseDriver validates and normalizes a storage driver name.
func ParseDriver(raw string) (Driver, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(DriverSpanner):
		return DriverSpanner, nil
	case string(DriverPostgres), "postgresql":
		return DriverPostgres, nil
	default:
		return "", fmt.Errorf("unknown storage driver %q (supported: %q, %q)", raw, DriverSpanner, DriverPostgres)
	}
}

// ParseVectorIndexMode validates and normalizes a PostgreSQL vector index mode.
// Empty input defaults to VectorIndexExact.
func ParseVectorIndexMode(raw string) (VectorIndexMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(VectorIndexExact):
		return VectorIndexExact, nil
	case string(VectorIndexHNSW):
		return VectorIndexHNSW, nil
	default:
		return "", fmt.Errorf("unknown postgres vectorIndexMode %q (supported: %q, %q)", raw, VectorIndexExact, VectorIndexHNSW)
	}
}

// Capabilities describes backend features that vary across storage drivers so
// services, background workers, and clients adapt cleanly without switching on
// driver names.
type Capabilities struct {
	// PhysicalTimeTravel reports whether the backend supports physical MVCC
	// snapshot reads (MemoryQuery.as_of, InspectMemory.as_of, and
	// QueryData.staleness). True for Spanner; false for PostgreSQL, which still
	// supports bi-temporal graph queries via as_of_valid and as_of_tx.
	PhysicalTimeTravel bool
	// MultiRegionRouting reports whether the deployment routes tenants across
	// multiple regional databases.
	MultiRegionRouting bool
	// NativeRowTTL reports whether the database natively expires TTL rows
	// (for example, Spanner ROW DELETION POLICY). When false, Jennah runs its
	// own periodic TTL sweeper.
	NativeRowTTL bool
	// LexicalSearch reports whether native full-text lexical search is
	// supported (Spanner TOKENLIST or PostgreSQL tsvector).
	LexicalSearch bool
	// VectorSearch reports whether native vector similarity search is supported
	// (Spanner COSINE_DISTANCE or PostgreSQL pgvector).
	VectorSearch bool
}

// CapabilitiesFor returns the static feature set supported by driver d.
func CapabilitiesFor(d Driver) (Capabilities, error) {
	switch d {
	case DriverSpanner:
		return Capabilities{
			PhysicalTimeTravel: true,
			MultiRegionRouting: true,
			NativeRowTTL:       true,
			LexicalSearch:      true,
			VectorSearch:       true,
		}, nil
	case DriverPostgres:
		return Capabilities{
			PhysicalTimeTravel: false,
			MultiRegionRouting: false,
			NativeRowTTL:       false,
			LexicalSearch:      true,
			VectorSearch:       true,
		}, nil
	default:
		return Capabilities{}, fmt.Errorf("unknown storage driver %q", d)
	}
}

// Config is the validated, resolved storage configuration passed to a driver
// opener.
type Config struct {
	Driver   Driver
	Postgres PostgresConfig
	Spanner  SpannerConfig
}

// PostgresConfig holds resolved PostgreSQL connection and maintenance settings.
type PostgresConfig struct {
	DSN              string
	ReadReplicaDSN   string
	MaxConns         int32
	MinConns         int32
	MaxConnLifetime  time.Duration
	TTLSweepInterval time.Duration
	VectorIndexMode  VectorIndexMode
}

// SpannerConfig holds resolved Spanner connection settings.
type SpannerConfig struct {
	ControlPlaneDB string
}

// MigrateOptions controls backend schema migration behavior.
type MigrateOptions struct {
	// ControlPlaneOnly applies only control-plane tables and skips data-plane
	// schema provisioning.
	ControlPlaneOnly bool
	// EmbeddingDimensions sets the vector column width for agent memory tables.
	// Zero defaults to agentstore.DefaultEmbeddingDimensions.
	EmbeddingDimensions int
}

// TTLSweepStats summarizes rows removed by one background TTL sweep pass on
// backends where Capabilities.NativeRowTTL is false.
type TTLSweepStats struct {
	QueryGateRows     int64
	WriteGateRows     int64
	ApprovalSends     int64
	AgentFormations   int64
	FormationUsage    int64
	FormationTokens   int64
	DatasetCommitKeys int64
	DatasetTableRows  int64
	GatewayEvents     int64
}

// Total returns the sum of all expired rows collected in one sweep pass.
func (s TTLSweepStats) Total() int64 {
	return s.QueryGateRows + s.WriteGateRows + s.ApprovalSends +
		s.AgentFormations + s.FormationUsage + s.FormationTokens +
		s.DatasetCommitKeys + s.DatasetTableRows + s.GatewayEvents
}

// Bundle holds the active storage driver identity, declared capabilities,
// backend store handles, and lifecycle hooks for a running process.
type Bundle struct {
	Driver       Driver
	Capabilities Capabilities
	Auth         authstore.Backend
	Agent        agentstore.Backend
	Datasets     dsstore.Backend
	Approvals    approvals.Backend
	Gateway      gatewaystore.Backend
	Lifecycle    lifecycle.Backend
	QueryGate    querygate.Store
	WriteGate    querygate.Store
	// SQLDB is an optional stdlib *sql.DB handle backed by the primary SQL pool
	// (populated for PostgreSQL so components such as hedge-cb share the pool).
	SQLDB    *sql.DB
	Migrate  func(ctx context.Context, opts MigrateOptions) error
	SweepTTL func(ctx context.Context, now time.Time) (TTLSweepStats, error)
	Close    func() error
}

// NewBundle builds a Bundle for driver d with its standard capabilities and an
// optional close hook.
func NewBundle(d Driver, closeFn func() error) (*Bundle, error) {
	caps, err := CapabilitiesFor(d)
	if err != nil {
		return nil, err
	}
	return &Bundle{
		Driver:       d,
		Capabilities: caps,
		Close:        closeFn,
	}, nil
}

// CloseBundle invokes b.Close when present. Safe on a nil Bundle or nil hook.
func (b *Bundle) CloseBundle() error {
	if b == nil || b.Close == nil {
		return nil
	}
	return b.Close()
}

// Opener constructs a storage Bundle for a specific Driver.
type Opener func(ctx context.Context, cfg Config) (*Bundle, error)

var (
	registryMu sync.RWMutex
	registry   = map[Driver]Opener{}
)

// Register associates an Opener with driver d. Calling Register twice for the
// same driver replaces the previous opener.
func Register(d Driver, opener Opener) {
	if opener == nil {
		panic("storage.Register: nil opener")
	}
	if _, err := CapabilitiesFor(d); err != nil {
		panic(fmt.Sprintf("storage.Register: %v", err))
	}
	registryMu.Lock()
	defer registryMu.Unlock()
	registry[d] = opener
}

// Open invokes the registered Opener for cfg.Driver and ensures Driver and
// Capabilities are populated on the returned Bundle.
func Open(ctx context.Context, cfg Config) (*Bundle, error) {
	caps, err := CapabilitiesFor(cfg.Driver)
	if err != nil {
		return nil, err
	}
	registryMu.RLock()
	opener, ok := registry[cfg.Driver]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("storage driver %q: %w", cfg.Driver, ErrDriverNotRegistered)
	}
	b, err := opener(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("storage driver %q returned nil bundle", cfg.Driver)
	}
	if b.Driver == "" {
		b.Driver = cfg.Driver
	}
	if b.Capabilities == (Capabilities{}) {
		b.Capabilities = caps
	}
	return b, nil
}

// RegisteredDrivers returns the sorted list of drivers registered with Register.
func RegisteredDrivers() []Driver {
	registryMu.RLock()
	defer registryMu.RUnlock()
	out := make([]Driver, 0, len(registry))
	for d := range registry {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
