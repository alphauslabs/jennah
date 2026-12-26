package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/jackc/pgx/v5/pgconn"
)

// ListBudgets returns all budgets for enterpriseID together with their active
// UTC window consumption as of now.
func (s *Store) ListBudgets(ctx context.Context, enterpriseID string, now time.Time) ([]gatewaystore.BudgetWithUsage, error) {
	if now.IsZero() {
		now = s.now()
	}
	dailyStart := gatewaystore.WindowStart(now, gatewaystore.PeriodDaily)
	monthlyStart := gatewaystore.WindowStart(now, gatewaystore.PeriodMonthly)

	rows, err := s.pool.Query(ctx,
		`SELECT b.budget_id, b.scope_kind, b.scope_id, b.period,
		        b.max_tokens, b.max_usd_micros, b.enabled, b.created_at, b.updated_at,
		        u.window_start, u.input_tokens, u.output_tokens, u.cached_tokens, u.cache_write_tokens,
		        u.total_tokens, u.usd_micros, u.request_count, u.updated_at
		 FROM gateway_budgets b
		 LEFT JOIN gateway_budget_usage u
		   ON u.enterprise_id = b.enterprise_id
		  AND u.scope_kind = b.scope_kind
		  AND u.scope_id = b.scope_id
		  AND u.period = b.period
		  AND u.window_start = CASE WHEN b.period = 'monthly' THEN $3::timestamptz ELSE $2::timestamptz END
		 WHERE b.enterprise_id = $1
		 ORDER BY b.scope_kind ASC, b.scope_id ASC, b.period ASC, b.budget_id ASC`,
		enterpriseID, dailyStart, monthlyStart,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budgets: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.BudgetWithUsage
	for rows.Next() {
		var (
			b                    gatewaystore.Budget
			scopeKind, period    string
			maxTokens, maxMicros sql.NullInt64
			uWin, uUpdated       sql.NullTime
			uIn, uOut, uCached   sql.NullInt64
			uCacheWrite          sql.NullInt64
			uTotal, uMicros      sql.NullInt64
			uReqs                sql.NullInt64
		)
		if err := rows.Scan(
			&b.BudgetID, &scopeKind, &b.ScopeID, &period,
			&maxTokens, &maxMicros, &b.Enabled, &b.CreatedAt, &b.UpdatedAt,
			&uWin, &uIn, &uOut, &uCached, &uCacheWrite, &uTotal, &uMicros, &uReqs, &uUpdated,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan budget: %w", err)
		}
		b.EnterpriseID = enterpriseID
		b.ScopeKind = gatewaystore.BudgetScope(scopeKind)
		b.Period = gatewaystore.BudgetPeriod(period)
		if maxTokens.Valid {
			b.MaxTokens = maxTokens.Int64
		}
		if maxMicros.Valid {
			b.MaxUSDMicros = maxMicros.Int64
		}
		b.CreatedAt = b.CreatedAt.UTC()
		b.UpdatedAt = b.UpdatedAt.UTC()

		u := gatewaystore.BudgetUsage{
			EnterpriseID: enterpriseID,
			ScopeKind:    b.ScopeKind,
			ScopeID:      b.ScopeID,
			Period:       b.Period,
			WindowStart:  gatewaystore.WindowStart(now, b.Period),
		}
		if uWin.Valid {
			u.WindowStart = uWin.Time.UTC()
			u.InputTokens = uIn.Int64
			u.OutputTokens = uOut.Int64
			u.CachedTokens = uCached.Int64
			u.CacheWriteTokens = uCacheWrite.Int64
			u.TotalTokens = uTotal.Int64
			u.USDMicros = uMicros.Int64
			u.RequestCount = uReqs.Int64
			if uUpdated.Valid {
				u.UpdatedAt = uUpdated.Time.UTC()
			}
		}
		out = append(out, gatewaystore.BudgetWithUsage{Budget: b, Usage: u})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budgets rows: %w", err)
	}
	return out, nil
}

// ListBudgetDefs returns all budget definitions for enterpriseID without
// reading usage counters.
func (s *Store) ListBudgetDefs(ctx context.Context, enterpriseID string) ([]gatewaystore.Budget, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT budget_id, scope_kind, scope_id, period,
		        max_tokens, max_usd_micros, enabled, created_at, updated_at
		 FROM gateway_budgets
		 WHERE enterprise_id = $1
		 ORDER BY scope_kind ASC, scope_id ASC, period ASC, budget_id ASC`,
		enterpriseID,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budget defs: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.Budget
	for rows.Next() {
		var (
			b                    gatewaystore.Budget
			scopeKind, period    string
			maxTokens, maxMicros sql.NullInt64
		)
		if err := rows.Scan(
			&b.BudgetID, &scopeKind, &b.ScopeID, &period,
			&maxTokens, &maxMicros, &b.Enabled, &b.CreatedAt, &b.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan budget def: %w", err)
		}
		b.EnterpriseID = enterpriseID
		b.ScopeKind = gatewaystore.BudgetScope(scopeKind)
		b.Period = gatewaystore.BudgetPeriod(period)
		if maxTokens.Valid {
			b.MaxTokens = maxTokens.Int64
		}
		if maxMicros.Valid {
			b.MaxUSDMicros = maxMicros.Int64
		}
		b.CreatedAt = b.CreatedAt.UTC()
		b.UpdatedAt = b.UpdatedAt.UTC()
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budget defs rows: %w", err)
	}
	return out, nil
}

// ListBudgetUsage returns current UTC daily and monthly budget usage rows for
// enterpriseID as of now.
func (s *Store) ListBudgetUsage(ctx context.Context, enterpriseID string, now time.Time) ([]gatewaystore.BudgetUsage, error) {
	if now.IsZero() {
		now = s.now()
	}
	dailyStart := gatewaystore.WindowStart(now, gatewaystore.PeriodDaily)
	monthlyStart := gatewaystore.WindowStart(now, gatewaystore.PeriodMonthly)

	rows, err := s.pool.Query(ctx,
		`SELECT scope_kind, scope_id, period, window_start,
		        input_tokens, output_tokens, cached_tokens, cache_write_tokens, total_tokens,
		        usd_micros, request_count, updated_at
		 FROM gateway_budget_usage
		 WHERE enterprise_id = $1
		   AND ((period = 'daily' AND window_start = $2::timestamptz)
		     OR (period = 'monthly' AND window_start = $3::timestamptz))`,
		enterpriseID, dailyStart, monthlyStart,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budget usage: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.BudgetUsage
	for rows.Next() {
		var (
			u                 gatewaystore.BudgetUsage
			scopeKind, period string
		)
		if err := rows.Scan(
			&scopeKind, &u.ScopeID, &period, &u.WindowStart,
			&u.InputTokens, &u.OutputTokens, &u.CachedTokens, &u.CacheWriteTokens, &u.TotalTokens,
			&u.USDMicros, &u.RequestCount, &u.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan budget usage: %w", err)
		}
		u.EnterpriseID = enterpriseID
		u.ScopeKind = gatewaystore.BudgetScope(scopeKind)
		u.Period = gatewaystore.BudgetPeriod(period)
		u.WindowStart = u.WindowStart.UTC()
		u.UpdatedAt = u.UpdatedAt.UTC()
		out = append(out, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list budget usage rows: %w", err)
	}
	return out, nil
}

// UpsertBudget creates or replaces one budget, returning ErrBudgetConflict if a
// different budget_id already owns (enterprise_id, scope_kind, scope_id, period).
func (s *Store) UpsertBudget(ctx context.Context, b gatewaystore.Budget) (gatewaystore.Budget, error) {
	if err := gatewaystore.ValidateBudget(b); err != nil {
		return gatewaystore.Budget{}, err
	}
	now := s.now()

	var maxTok, maxMicros sql.NullInt64
	if b.MaxTokens > 0 {
		maxTok = sql.NullInt64{Int64: b.MaxTokens, Valid: true}
	}
	if b.MaxUSDMicros > 0 {
		maxMicros = sql.NullInt64{Int64: b.MaxUSDMicros, Valid: true}
	}

	var (
		saved                gatewaystore.Budget
		scopeKind, period    string
		retTokens, retMicros sql.NullInt64
	)
	err := s.pool.QueryRow(ctx,
		`INSERT INTO gateway_budgets (
			enterprise_id, budget_id, scope_kind, scope_id, period,
			max_tokens, max_usd_micros, enabled, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (enterprise_id, budget_id) DO UPDATE SET
			scope_kind     = EXCLUDED.scope_kind,
			scope_id       = EXCLUDED.scope_id,
			period         = EXCLUDED.period,
			max_tokens     = EXCLUDED.max_tokens,
			max_usd_micros = EXCLUDED.max_usd_micros,
			enabled        = EXCLUDED.enabled,
			updated_at     = EXCLUDED.updated_at
		RETURNING budget_id, scope_kind, scope_id, period,
		          max_tokens, max_usd_micros, enabled, created_at, updated_at`,
		b.EnterpriseID, b.BudgetID, string(b.ScopeKind), b.ScopeID, string(b.Period),
		maxTok, maxMicros, b.Enabled, now, now,
	).Scan(
		&saved.BudgetID, &scopeKind, &saved.ScopeID, &period,
		&retTokens, &retMicros, &saved.Enabled, &saved.CreatedAt, &saved.UpdatedAt,
	)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return gatewaystore.Budget{}, gatewaystore.ErrBudgetConflict
		}
		return gatewaystore.Budget{}, fmt.Errorf("gatewaystore/postgres: upsert budget: %w", err)
	}
	saved.EnterpriseID = b.EnterpriseID
	saved.ScopeKind = gatewaystore.BudgetScope(scopeKind)
	saved.Period = gatewaystore.BudgetPeriod(period)
	if retTokens.Valid {
		saved.MaxTokens = retTokens.Int64
	}
	if retMicros.Valid {
		saved.MaxUSDMicros = retMicros.Int64
	}
	saved.CreatedAt = saved.CreatedAt.UTC()
	saved.UpdatedAt = saved.UpdatedAt.UTC()
	return saved, nil
}

// DeleteBudget deletes one budget by budget_id.
func (s *Store) DeleteBudget(ctx context.Context, enterpriseID, budgetID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM gateway_budgets WHERE enterprise_id = $1 AND budget_id = $2`,
		enterpriseID, budgetID,
	)
	if err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: delete budget: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}
