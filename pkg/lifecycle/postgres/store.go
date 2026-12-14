// Package postgres implements lifecycle.Backend over PostgreSQL 16+.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ControlPlaneDDL defines the lifecycle_intents table and its (scope, deadline)
// sweep index in PostgreSQL. Additive and idempotent.
var ControlPlaneDDL = []string{
	`CREATE TABLE IF NOT EXISTS lifecycle_intents (
		enterprise_id TEXT        NOT NULL,
		subject_kind  TEXT        NOT NULL,
		subject_key   TEXT        NOT NULL,
		operation     TEXT        NOT NULL,
		scope         TEXT        NOT NULL,
		state         TEXT        NOT NULL,
		deadline      TIMESTAMPTZ NOT NULL,
		attempts      BIGINT      NOT NULL DEFAULT 0,
		last_error    TEXT,
		created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
		updated_at    TIMESTAMPTZ,
		PRIMARY KEY (enterprise_id, subject_kind, subject_key)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_lifecycle_intents_by_deadline
		ON lifecycle_intents (scope, deadline)`,
}

// Execer is the minimal subset of *pgxpool.Pool and pgx.Tx needed to record or
// resolve a lifecycle intent inside a caller's transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

// Store implements lifecycle.Backend over PostgreSQL.
type Store struct {
	pool *pgxpool.Pool
}

var _ lifecycle.Backend = (*Store)(nil)

// New returns a PostgreSQL lifecycle.Backend.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// RecordExec writes or resets an intent using exec (either a pool or a pgx.Tx
// so the intent commits atomically with a directory write).
func RecordExec(ctx context.Context, exec Execer, rec lifecycle.IntentRecord) error {
	_, err := exec.Exec(ctx,
		`INSERT INTO lifecycle_intents (
			enterprise_id, subject_kind, subject_key, operation, scope,
			state, deadline, attempts, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, 0, now(), now())
		ON CONFLICT (enterprise_id, subject_kind, subject_key)
		DO UPDATE SET
			operation  = EXCLUDED.operation,
			scope      = EXCLUDED.scope,
			state      = EXCLUDED.state,
			deadline   = EXCLUDED.deadline,
			attempts   = 0,
			created_at = now(),
			updated_at = now()`,
		rec.EnterpriseID, rec.Kind, rec.Key, rec.Operation, rec.Scope,
		lifecycle.StatePending, rec.Deadline.UTC(),
	)
	return err
}

// ResolveExec deletes an intent using exec (either a pool or a pgx.Tx).
// Deleting an absent row is a no-op.
func ResolveExec(ctx context.Context, exec Execer, res lifecycle.IntentResolve) error {
	_, err := exec.Exec(ctx,
		`DELETE FROM lifecycle_intents
		 WHERE enterprise_id = $1 AND subject_kind = $2 AND subject_key = $3`,
		res.EnterpriseID, res.Kind, res.Key,
	)
	return err
}

// Record writes or resets an intent.
func (s *Store) Record(ctx context.Context, rec lifecycle.IntentRecord) error {
	return RecordExec(ctx, s.pool, rec)
}

// Resolve deletes an intent.
func (s *Store) Resolve(ctx context.Context, res lifecycle.IntentResolve) error {
	return ResolveExec(ctx, s.pool, res)
}

// Get reads one subject's intent. Returns lifecycle.ErrNoIntent when absent.
func (s *Store) Get(ctx context.Context, enterpriseID, kind, key string) (*lifecycle.Intent, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, subject_kind, subject_key, operation, scope, state,
		        deadline, attempts, last_error, created_at, updated_at
		 FROM lifecycle_intents
		 WHERE enterprise_id = $1 AND subject_kind = $2 AND subject_key = $3`,
		enterpriseID, kind, key,
	)
	in, err := scanIntent(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, lifecycle.ErrNoIntent
	}
	return in, err
}

// OverdueInScope lists intents in scope whose deadline has passed as of now,
// ordered oldest deadline first and bounded by limit.
func (s *Store) OverdueInScope(ctx context.Context, scope string, now time.Time, limit int64) ([]*lifecycle.Intent, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT enterprise_id, subject_kind, subject_key, operation, scope, state,
		        deadline, attempts, last_error, created_at, updated_at
		 FROM lifecycle_intents
		 WHERE scope = $1 AND deadline <= $2
		 ORDER BY deadline
		 LIMIT $3`,
		scope, now.UTC(), limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*lifecycle.Intent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}

// Claim atomically moves an intent from StatePending into a driving state
// (StateCompleting or StateRollingBack) and increments Attempts.
func (s *Store) Claim(ctx context.Context, enterpriseID, kind, key, driving string) (bool, error) {
	if driving != lifecycle.StateCompleting && driving != lifecycle.StateRollingBack {
		return false, fmt.Errorf("lifecycle: %q is not a driving state", driving)
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE lifecycle_intents
		 SET state = $4, attempts = attempts + 1, updated_at = now()
		 WHERE enterprise_id = $1 AND subject_kind = $2 AND subject_key = $3 AND state = $5`,
		enterpriseID, kind, key, driving, lifecycle.StatePending,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// Release returns a claimed intent to StatePending and records detail without
// moving Deadline. Releasing an absent intent is a no-op.
func (s *Store) Release(ctx context.Context, enterpriseID, kind, key, detail string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE lifecycle_intents
		 SET state = $4, last_error = $5, updated_at = now()
		 WHERE enterprise_id = $1 AND subject_kind = $2 AND subject_key = $3`,
		enterpriseID, kind, key, lifecycle.StatePending, detail,
	)
	return err
}

func scanIntent(row pgx.Row) (*lifecycle.Intent, error) {
	var (
		in        lifecycle.Intent
		lastErr   sql.NullString
		updatedAt sql.NullTime
	)
	if err := row.Scan(
		&in.Enterprise, &in.Kind, &in.Key, &in.Operation, &in.Scope, &in.State,
		&in.Deadline, &in.Attempts, &lastErr, &in.CreatedAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	if lastErr.Valid {
		in.LastError = lastErr.String
	}
	if updatedAt.Valid {
		in.UpdatedAt = updatedAt.Time
	}
	return &in, nil
}
