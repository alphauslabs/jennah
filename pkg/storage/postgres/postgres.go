// Package postgres implements and registers the PostgreSQL 16+ storage.Driver
// for Jennah, wiring all six PostgreSQL store backends, idempotent schema
// migration, and periodic TTL sweeps (replacing Spanner ROW DELETION POLICY).
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	agentpg "github.com/alphauslabs/jennah/pkg/agentstore/postgres"
	approvalspg "github.com/alphauslabs/jennah/pkg/approvals/postgres"
	authpg "github.com/alphauslabs/jennah/pkg/authstore/postgres"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	dspg "github.com/alphauslabs/jennah/pkg/dsstore/postgres"
	gatewaypg "github.com/alphauslabs/jennah/pkg/gatewaystore/postgres"
	lifecyclepg "github.com/alphauslabs/jennah/pkg/lifecycle/postgres"
	"github.com/alphauslabs/jennah/pkg/querygate"
	querygatepg "github.com/alphauslabs/jennah/pkg/querygate/postgres"
	"github.com/alphauslabs/jennah/pkg/storage"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// Default TTL retention windows matching Spanner ROW DELETION POLICY intervals.
const (
	QueryGateRetention      = 7 * 24 * time.Hour
	ApprovalSendRetention   = 45 * 24 * time.Hour
	FormationRetention      = 7 * 24 * time.Hour
	FormationUsageRetention = 400 * 24 * time.Hour
)

func init() {
	storage.Register(storage.DriverPostgres, Open)
}

// Options configures OpenWithPool for callers (such as tests) that manage the
// underlying pgxpool.Pool directly.
type Options struct {
	// CommitKeyRetentionDays sets how long dataset commit idempotency keys are
	// retained before SweepTTL deletes them. Zero uses dsstore.DefaultCommitKeyRetentionDays.
	CommitKeyRetentionDays int
	// CloseHook is invoked by Bundle.Close when set.
	CloseHook func() error
}

// Open connects to PostgreSQL using cfg.Postgres, verifies connectivity, and
// returns a fully wired storage.Bundle for storage.DriverPostgres.
func Open(ctx context.Context, cfg storage.Config) (*storage.Bundle, error) {
	pg := cfg.Postgres
	if pg.DSN == "" {
		return nil, fmt.Errorf("storage/postgres: dsn is required")
	}
	primary, err := dialPool(ctx, pg.DSN, pg)
	if err != nil {
		return nil, fmt.Errorf("storage/postgres: connect primary: %w", err)
	}

	var replica *pgxpool.Pool
	if pg.ReadReplicaDSN != "" && pg.ReadReplicaDSN != pg.DSN {
		replica, err = dialPool(ctx, pg.ReadReplicaDSN, pg)
		if err != nil {
			primary.Close()
			return nil, fmt.Errorf("storage/postgres: connect read replica: %w", err)
		}
	}

	return OpenWithPool(primary, Options{
		CloseHook: func() error {
			if replica != nil {
				replica.Close()
			}
			primary.Close()
			return nil
		},
	})
}

func dialPool(ctx context.Context, dsn string, pg storage.PostgresConfig) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	if pg.MaxConns > 0 {
		pcfg.MaxConns = pg.MaxConns
	}
	if pg.MinConns > 0 {
		pcfg.MinConns = pg.MinConns
	}
	if pg.MaxConnLifetime > 0 {
		pcfg.MaxConnLifetime = pg.MaxConnLifetime
	}
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return pool, nil
}

// OpenWithPool wires all six PostgreSQL store backends, idempotent schema
// migration, and TTL sweeps onto an existing pgxpool.Pool.
func OpenWithPool(pool *pgxpool.Pool, opts Options) (*storage.Bundle, error) {
	if pool == nil {
		return nil, fmt.Errorf("storage/postgres: nil pool")
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	closeHook := opts.CloseHook
	b, err := storage.NewBundle(storage.DriverPostgres, func() error {
		_ = sqlDB.Close()
		if closeHook != nil {
			return closeHook()
		}
		return nil
	})
	if err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	b.SQLDB = sqlDB

	poolFn := func(context.Context, string) (*pgxpool.Pool, error) { return pool, nil }
	authSt := authpg.New(pool)
	agentSt := agentpg.New(pool, poolFn)
	dsSt := dspg.New(pool, poolFn)
	apprSt := approvalspg.New(pool)
	gwSt := gatewaypg.New(pool)
	lcSt := lifecyclepg.New(pool)
	qgSt := querygatepg.New(pool, "")
	wgSt := querygatepg.New(pool, querygate.WriteCountsTable)

	commitKeyDays := opts.CommitKeyRetentionDays
	if commitKeyDays <= 0 {
		commitKeyDays = dsstore.DefaultCommitKeyRetentionDays
	}
	commitKeyRetention := time.Duration(commitKeyDays) * 24 * time.Hour

	b.Auth = authSt
	b.Agent = agentSt
	b.Datasets = dsSt
	b.Approvals = apprSt
	b.Gateway = gwSt
	b.Lifecycle = lcSt
	b.QueryGate = qgSt
	b.WriteGate = wgSt
	b.Migrate = func(ctx context.Context, mopts storage.MigrateOptions) error {
		return MigratePool(ctx, pool, mopts)
	}
	b.SweepTTL = func(ctx context.Context, now time.Time) (storage.TTLSweepStats, error) {
		var stats storage.TTLSweepStats
		var errs []error

		if n, err := qgSt.SweepExpired(ctx, now.Add(-QueryGateRetention)); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("querygate: %w", err))
		} else {
			stats.QueryGateRows = n
		}
		if n, err := wgSt.SweepExpired(ctx, now.Add(-QueryGateRetention)); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("writegate: %w", err))
		} else {
			stats.WriteGateRows = n
		}
		if n, err := apprSt.SweepExpiredSends(ctx, now.Add(-ApprovalSendRetention)); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("approval_sends: %w", err))
		} else {
			stats.ApprovalSends = n
		}
		if n, err := agentSt.SweepExpiredFormations(ctx, "postgres", FormationRetention); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("agent_formations: %w", err))
		} else {
			stats.AgentFormations = n
		}
		if n, err := agentSt.SweepExpiredFormationUsage(ctx, FormationUsageRetention); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("agent_formation_usage: %w", err))
		} else {
			stats.FormationUsage = n
		}
		if n, err := dsSt.SweepExpiredCommitKeys(ctx, "postgres", commitKeyRetention); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("dataset_commit_keys: %w", err))
		} else {
			stats.DatasetCommitKeys = n
		}
		if n, err := dsSt.SweepExpiredTableRows(ctx, "postgres"); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("dataset_table_retentions: %w", err))
		} else {
			stats.DatasetTableRows = n
		}
		if n, err := gwSt.SweepExpiredEvents(ctx, now); err != nil && !isUndefinedTable(err) {
			errs = append(errs, fmt.Errorf("gateway_events: %w", err))
		} else {
			stats.GatewayEvents = n
		}

		return stats, errors.Join(errs...)
	}

	return b, nil
}

// ControlPlaneDDL returns every idempotent PostgreSQL control-plane DDL
// statement across all six stores in dependency order.
func ControlPlaneDDL() []string {
	var ddl []string
	ddl = append(ddl, authpg.ControlPlaneDDL...)
	ddl = append(ddl, agentpg.ControlPlaneDDL...)
	ddl = append(ddl, dspg.ControlPlaneDDL...)
	ddl = append(ddl, lifecyclepg.ControlPlaneDDL...)
	ddl = append(ddl, approvalspg.ControlPlaneDDL...)
	ddl = append(ddl, gatewaypg.ControlPlaneDDL...)
	ddl = append(ddl, querygatepg.ControlPlaneDDL...)
	return ddl
}

// DataPlaneDDL returns every idempotent PostgreSQL data-plane DDL statement for
// agent memory (using embeddingDimensions) and application datasets.
func DataPlaneDDL(embeddingDimensions int) []string {
	if embeddingDimensions <= 0 {
		embeddingDimensions = agentstore.DefaultEmbeddingDimensions
	}
	var ddl []string
	ddl = append(ddl, agentpg.DataPlaneDDL(embeddingDimensions)...)
	ddl = append(ddl, dspg.DataPlaneDDL...)
	return ddl
}

// MigratePool applies all idempotent PostgreSQL control-plane DDL statements
// (and, unless opts.ControlPlaneOnly is set, the data-plane DDL statements).
func MigratePool(ctx context.Context, pool *pgxpool.Pool, opts storage.MigrateOptions) error {
	stmts := ControlPlaneDDL()
	if !opts.ControlPlaneOnly {
		stmts = append(stmts, DataPlaneDDL(opts.EmbeddingDimensions)...)
	}
	for i, stmt := range stmts {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("postgres migrate statement %d: %w\n%s", i, err, stmt)
		}
	}
	return nil
}

func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}
