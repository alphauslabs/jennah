package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ListPrices returns the enterprise's prices ordered by pattern.
func (s *Store) ListPrices(ctx context.Context, enterpriseID string) ([]gatewaystore.Price, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT pattern, input_micros, output_micros, cached_input_micros, cache_write_input_micros,
		        long_above_input_tokens, long_input_micros, long_output_micros, long_cached_input_micros, long_cache_write_input_micros,
		        updated_by, created_at, updated_at
		 FROM gateway_prices
		 WHERE enterprise_id = $1
		 ORDER BY pattern COLLATE "C" ASC`,
		enterpriseID,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list prices: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.Price
	for rows.Next() {
		p := gatewaystore.Price{EnterpriseID: enterpriseID}
		t := &p.Terms
		if err := rows.Scan(
			&p.Pattern, &t.InputMicrosPer1M, &t.OutputMicrosPer1M, &t.CachedInputMicrosPer1M, &t.CacheWriteInputMicrosPer1M,
			&t.LongAboveInputTokens, &t.LongInputMicrosPer1M, &t.LongOutputMicrosPer1M, &t.LongCachedInputMicrosPer1M, &t.LongCacheWriteInputMicrosPer1M,
			&p.UpdatedBy, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan price: %w", err)
		}
		p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list prices rows: %w", err)
	}
	return out, nil
}

// SetPrice creates or replaces one price and records the change. Setting the
// rates a price already has changes and records nothing.
func (s *Store) SetPrice(ctx context.Context, p gatewaystore.Price) (gatewaystore.Price, error) {
	p.Pattern = gatewaystore.NormalizePricePattern(p.Pattern)
	if err := gatewaystore.ValidatePrice(p); err != nil {
		return gatewaystore.Price{}, err
	}
	tx, err := s.beginPriceWrite(ctx, p.EnterpriseID)
	if err != nil {
		return gatewaystore.Price{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Read the clock after taking the lock, so that history times follow the
	// order in which changes took effect.
	now := s.now()
	saved := p
	saved.CreatedAt, saved.UpdatedAt = now, now

	var before *gatewaystore.PriceTerms
	existing, found, err := readPrice(ctx, tx, p.EnterpriseID, p.Pattern)
	switch {
	case err != nil:
		return gatewaystore.Price{}, err
	case found && existing.Terms == p.Terms:
		return existing, nil
	case found:
		before = &existing.Terms
		saved.CreatedAt = existing.CreatedAt
	default:
		var n int
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM gateway_prices WHERE enterprise_id = $1`, p.EnterpriseID,
		).Scan(&n); err != nil {
			return gatewaystore.Price{}, fmt.Errorf("gatewaystore/postgres: count prices: %w", err)
		}
		if n >= gatewaystore.MaxPricesPerEnterprise {
			return gatewaystore.Price{}, gatewaystore.ErrPriceLimit
		}
	}

	t := p.Terms
	if _, err := tx.Exec(ctx,
		`INSERT INTO gateway_prices (
			enterprise_id, pattern, input_micros, output_micros, cached_input_micros, cache_write_input_micros,
			long_above_input_tokens, long_input_micros, long_output_micros, long_cached_input_micros, long_cache_write_input_micros,
			updated_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		ON CONFLICT (enterprise_id, pattern) DO UPDATE SET
			input_micros                  = EXCLUDED.input_micros,
			output_micros                 = EXCLUDED.output_micros,
			cached_input_micros           = EXCLUDED.cached_input_micros,
			cache_write_input_micros      = EXCLUDED.cache_write_input_micros,
			long_above_input_tokens       = EXCLUDED.long_above_input_tokens,
			long_input_micros             = EXCLUDED.long_input_micros,
			long_output_micros            = EXCLUDED.long_output_micros,
			long_cached_input_micros      = EXCLUDED.long_cached_input_micros,
			long_cache_write_input_micros = EXCLUDED.long_cache_write_input_micros,
			updated_by                    = EXCLUDED.updated_by,
			updated_at                    = EXCLUDED.updated_at`,
		p.EnterpriseID, p.Pattern, t.InputMicrosPer1M, t.OutputMicrosPer1M, t.CachedInputMicrosPer1M, t.CacheWriteInputMicrosPer1M,
		t.LongAboveInputTokens, t.LongInputMicrosPer1M, t.LongOutputMicrosPer1M, t.LongCachedInputMicrosPer1M, t.LongCacheWriteInputMicrosPer1M,
		p.UpdatedBy, saved.CreatedAt, saved.UpdatedAt,
	); err != nil {
		return gatewaystore.Price{}, fmt.Errorf("gatewaystore/postgres: set price: %w", err)
	}
	if err := insertPriceChange(ctx, tx, p.EnterpriseID, p.Pattern, before, &t, p.UpdatedBy, now); err != nil {
		return gatewaystore.Price{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return gatewaystore.Price{}, fmt.Errorf("gatewaystore/postgres: commit price: %w", err)
	}
	return saved, nil
}

// DeletePrice deletes one price and records the change. It returns false when
// the enterprise has no price for pattern.
func (s *Store) DeletePrice(ctx context.Context, enterpriseID, pattern, deletedBy string) (bool, error) {
	pattern = gatewaystore.NormalizePricePattern(pattern)
	tx, err := s.beginPriceWrite(ctx, enterpriseID)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	existing, found, err := readPrice(ctx, tx, enterpriseID, pattern)
	if err != nil || !found {
		return false, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM gateway_prices WHERE enterprise_id = $1 AND pattern = $2`,
		enterpriseID, pattern,
	); err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: delete price: %w", err)
	}
	if err := insertPriceChange(ctx, tx, enterpriseID, pattern, &existing.Terms, nil, deletedBy, s.now()); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: commit price delete: %w", err)
	}
	return true, nil
}

// ListPriceChanges returns the enterprise's newest price changes first.
func (s *Store) ListPriceChanges(ctx context.Context, enterpriseID string, limit int) ([]gatewaystore.PriceChange, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT change_id, pattern, before_terms, after_terms, changed_by, changed_at
		 FROM gateway_price_changes
		 WHERE enterprise_id = $1
		 ORDER BY changed_at DESC, change_id DESC
		 LIMIT $2`,
		enterpriseID, gatewaystore.NormalizePriceChangesLimit(limit),
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list price changes: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.PriceChange
	for rows.Next() {
		c := gatewaystore.PriceChange{EnterpriseID: enterpriseID}
		var before, after sql.NullString
		if err := rows.Scan(&c.ChangeID, &c.Pattern, &before, &after, &c.ChangedBy, &c.ChangedAt); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan price change: %w", err)
		}
		if c.Before, err = gatewaystore.DecodePriceTerms(before.String, before.Valid); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: %w", err)
		}
		if c.After, err = gatewaystore.DecodePriceTerms(after.String, after.Valid); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: %w", err)
		}
		c.ChangedAt = c.ChangedAt.UTC()
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list price changes rows: %w", err)
	}
	return out, nil
}

// beginPriceWrite starts a transaction that runs alone among the enterprise's
// price writes. Row locks are not enough: a price being created has no row to
// lock, and the price limit spans rows.
func (s *Store) beginPriceWrite(ctx context.Context, enterpriseID string) (pgx.Tx, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: begin price write: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended('gateway_prices:' || $1::text, 0))`, enterpriseID,
	); err != nil {
		_ = tx.Rollback(ctx)
		return nil, fmt.Errorf("gatewaystore/postgres: lock prices: %w", err)
	}
	return tx, nil
}

func readPrice(ctx context.Context, tx pgx.Tx, enterpriseID, pattern string) (gatewaystore.Price, bool, error) {
	p := gatewaystore.Price{EnterpriseID: enterpriseID, Pattern: pattern}
	t := &p.Terms
	err := tx.QueryRow(ctx,
		`SELECT input_micros, output_micros, cached_input_micros, cache_write_input_micros,
		        long_above_input_tokens, long_input_micros, long_output_micros, long_cached_input_micros, long_cache_write_input_micros,
		        updated_by, created_at, updated_at
		 FROM gateway_prices
		 WHERE enterprise_id = $1 AND pattern = $2`,
		enterpriseID, pattern,
	).Scan(
		&t.InputMicrosPer1M, &t.OutputMicrosPer1M, &t.CachedInputMicrosPer1M, &t.CacheWriteInputMicrosPer1M,
		&t.LongAboveInputTokens, &t.LongInputMicrosPer1M, &t.LongOutputMicrosPer1M, &t.LongCachedInputMicrosPer1M, &t.LongCacheWriteInputMicrosPer1M,
		&p.UpdatedBy, &p.CreatedAt, &p.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return gatewaystore.Price{}, false, nil
	}
	if err != nil {
		return gatewaystore.Price{}, false, fmt.Errorf("gatewaystore/postgres: read price: %w", err)
	}
	p.CreatedAt, p.UpdatedAt = p.CreatedAt.UTC(), p.UpdatedAt.UTC()
	return p, true, nil
}

func insertPriceChange(ctx context.Context, tx pgx.Tx, enterpriseID, pattern string, before, after *gatewaystore.PriceTerms, by string, at time.Time) error {
	b, bok := gatewaystore.EncodePriceTerms(before)
	a, aok := gatewaystore.EncodePriceTerms(after)
	if _, err := tx.Exec(ctx,
		`INSERT INTO gateway_price_changes (
			enterprise_id, changed_at, change_id, pattern, before_terms, after_terms, changed_by
		) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		enterpriseID, at, uuid.NewString(), pattern,
		sql.NullString{String: b, Valid: bok}, sql.NullString{String: a, Valid: aok}, by,
	); err != nil {
		return fmt.Errorf("gatewaystore/postgres: record price change: %w", err)
	}
	return nil
}
