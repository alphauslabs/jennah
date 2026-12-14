// Package postgres implements querygate.Store over PostgreSQL 16+.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ControlPlaneDDL defines the daily query and memory-write admission counter
// tables in PostgreSQL. Additive and idempotent.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS enterprise_query_counts (
		enterprise_id TEXT        NOT NULL,
		day           DATE        NOT NULL,
		count         BIGINT      NOT NULL,
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, day)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_enterprise_query_counts_updated_at
		ON enterprise_query_counts (updated_at)`,
	`CREATE TABLE IF NOT EXISTS enterprise_write_counts (
		enterprise_id TEXT        NOT NULL,
		day           DATE        NOT NULL,
		count         BIGINT      NOT NULL,
		updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		PRIMARY KEY (enterprise_id, day)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_enterprise_write_counts_updated_at
		ON enterprise_write_counts (updated_at)`,
}

// PostgreSQL counter table names.
const (
	QueryCountsTable = "enterprise_query_counts"
	WriteCountsTable = "enterprise_write_counts"
)

// Store implements querygate.Store over PostgreSQL. Table selects the counter
// table; empty defaults to QueryCountsTable.
type Store struct {
	Pool  *pgxpool.Pool
	Table string
}

var _ querygate.Store = (*Store)(nil)

// New returns a PostgreSQL querygate.Store targeting table (empty defaults to
// QueryCountsTable).
func New(pool *pgxpool.Pool, table string) *Store {
	return &Store{Pool: pool, Table: table}
}

func (s *Store) resolveTable() (string, error) {
	switch s.Table {
	case "", QueryCountsTable, querygate.QueryCountsTable:
		return QueryCountsTable, nil
	case WriteCountsTable, querygate.WriteCountsTable:
		return WriteCountsTable, nil
	default:
		return "", fmt.Errorf("querygate/postgres: unsupported table %q", s.Table)
	}
}

// Add atomically increments the (enterprise, UTC day) counter by delta and
// returns the new total. When delta is 0, Add reads without writing and returns
// 0 if no row exists.
func (s *Store) Add(ctx context.Context, enterpriseID string, day time.Time, delta int64) (int64, error) {
	tbl, err := s.resolveTable()
	if err != nil {
		return 0, err
	}
	u := day.UTC()
	utcDay := time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)

	if delta == 0 {
		var sql string
		if tbl == QueryCountsTable {
			sql = `SELECT count FROM enterprise_query_counts WHERE enterprise_id = $1 AND day = $2`
		} else {
			sql = `SELECT count FROM enterprise_write_counts WHERE enterprise_id = $1 AND day = $2`
		}
		var total int64
		err := s.Pool.QueryRow(ctx, sql, enterpriseID, utcDay).Scan(&total)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return total, err
	}

	var sql string
	if tbl == QueryCountsTable {
		sql = `INSERT INTO enterprise_query_counts (enterprise_id, day, count, updated_at)
			   VALUES ($1, $2, $3, now())
			   ON CONFLICT (enterprise_id, day)
			   DO UPDATE SET count = enterprise_query_counts.count + EXCLUDED.count,
			                 updated_at = now()
			   RETURNING count`
	} else {
		sql = `INSERT INTO enterprise_write_counts (enterprise_id, day, count, updated_at)
			   VALUES ($1, $2, $3, now())
			   ON CONFLICT (enterprise_id, day)
			   DO UPDATE SET count = enterprise_write_counts.count + EXCLUDED.count,
			                 updated_at = now()
			   RETURNING count`
	}
	var total int64
	err = s.Pool.QueryRow(ctx, sql, enterpriseID, utcDay, delta).Scan(&total)
	return total, err
}

// SweepExpired deletes counter rows whose updated_at is strictly older than
// cutoff, replacing Spanner's 7-day ROW DELETION POLICY.
func (s *Store) SweepExpired(ctx context.Context, cutoff time.Time) (int64, error) {
	tbl, err := s.resolveTable()
	if err != nil {
		return 0, err
	}
	var sql string
	if tbl == QueryCountsTable {
		sql = `DELETE FROM enterprise_query_counts WHERE updated_at < $1`
	} else {
		sql = `DELETE FROM enterprise_write_counts WHERE updated_at < $1`
	}
	tag, err := s.Pool.Exec(ctx, sql, cutoff)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
