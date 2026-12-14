package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/jackc/pgx/v5"
)

func (s *Store) lexicalAdoption(ctx context.Context, entID string) (agentstore.LexicalAdoption, error) {
	var enabledAt, readyAt *time.Time
	err := s.cp.QueryRow(ctx,
		`SELECT lexical_enabled_at, lexical_ready_at FROM enterprises
		 WHERE enterprise_id = $1`,
		entID,
	).Scan(&enabledAt, &readyAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows), isUndefinedTable(err):
		return agentstore.LexicalAdoption{}, nil
	case err != nil:
		return agentstore.LexicalAdoption{}, fmt.Errorf("read lexical adoption for %s: %w", entID, err)
	}
	var out agentstore.LexicalAdoption
	if enabledAt != nil {
		out.Adopted = true
		out.Since = *enabledAt
	}
	if readyAt != nil {
		out.Ready = true
		out.ReadyAt = *readyAt
	}
	return out, nil
}

// PurgeLexicalMarker clears lexical_enabled on all marked chunks of entID.
func (s *Store) PurgeLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_vector_context SET lexical_enabled = NULL
		 WHERE enterprise_id = $1 AND lexical_enabled IS NOT NULL`,
		entID,
	)
	if err != nil {
		return 0, fmt.Errorf("purge lexical marker for %s: %w", entID, err)
	}
	return tag.RowsAffected(), nil
}

// BackfillLexicalMarker marks all unmarked chunks of entID so their generated
// tsvector column populates and joins the partial GIN index.
func (s *Store) BackfillLexicalMarker(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_vector_context SET lexical_enabled = TRUE
		 WHERE enterprise_id = $1 AND lexical_enabled IS NULL`,
		entID,
	)
	if err != nil {
		return 0, fmt.Errorf("backfill lexical marker for %s: %w", entID, err)
	}
	return tag.RowsAffected(), nil
}

// LexicalUnmarkedChunks counts entID's chunks lacking the lexical marker.
func (s *Store) LexicalUnmarkedChunks(ctx context.Context, dbPath, entID string) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	var n int64
	err = dp.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_vector_context
		 WHERE enterprise_id = $1 AND lexical_enabled IS NULL`,
		entID,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count unmarked chunks for %s: %w", entID, err)
	}
	return n, nil
}
