package postgres

import (
	"context"
	"time"

	"cloud.google.com/go/civil"
	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// RecordFormation records one committed formation's usage units.
func (s *Store) RecordFormation(ctx context.Context, entID, scopeID, region, formationID string, units int64) error {
	_, err := s.cp.Exec(ctx,
		`INSERT INTO agent_formation_usage (enterprise_id, created_at, formation_id, scope_id, region, units, byo)
		 VALUES ($1, now(), $2, $3, $4, $5, FALSE)`,
		entID, formationID, scopeID, region, units,
	)
	return err
}

// RecordBYOFormation records one BYO-model formation with 0 billed units.
func (s *Store) RecordBYOFormation(ctx context.Context, entID, scopeID, region, formationID string) error {
	_, err := s.cp.Exec(ctx,
		`INSERT INTO agent_formation_usage (enterprise_id, created_at, formation_id, scope_id, region, units, byo)
		 VALUES ($1, now(), $2, $3, $4, 0, TRUE)`,
		entID, formationID, scopeID, region,
	)
	return err
}

// RecordFormationTokens records one formation's model-reported token usage.
func (s *Store) RecordFormationTokens(ctx context.Context, t agentstore.FormationTokens) error {
	var committedAt *time.Time
	if !t.CommittedAt.IsZero() {
		ts := t.CommittedAt
		committedAt = &ts
	}
	_, err := s.cp.Exec(ctx,
		`INSERT INTO agent_formation_tokens
		 (enterprise_id, created_at, formation_id, scope_id, region, model,
		  caller_kind, caller_id, input_tokens, output_tokens, units, committed_at, byo)
		 VALUES ($1, now(), $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		t.EnterpriseID, t.FormationID, t.ScopeID, t.Region, t.Model,
		t.CallerKind, t.CallerID, t.InputTokens, t.OutputTokens, t.Units, committedAt, t.Byo,
	)
	return err
}

// FormationTokenUsage aggregates one enterprise's token usage by calendar day
// in q.TimeZone and by q.GroupBy.
func (s *Store) FormationTokenUsage(ctx context.Context, entID string, q agentstore.TokenUsageQuery) ([]agentstore.TokenUsageRow, error) {
	tz := q.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	rows, err := s.cp.Query(ctx,
		`SELECT (created_at AT TIME ZONE $4)::date AS day,
		        (CASE $5
		          WHEN 'scope'  THEN scope_id
		          WHEN 'caller' THEN caller_kind || ':' || caller_id
		          WHEN 'model'  THEN model
		          WHEN 'region' THEN COALESCE(region, '')
		          ELSE '' END) COLLATE "C" AS k,
		        COUNT(*),
		        SUM(input_tokens),
		        SUM(output_tokens),
		        SUM(COALESCE(units, GREATEST(1::bigint,
		            CEIL(input_tokens::double precision / 16384.0)::bigint,
		            CEIL(output_tokens::double precision / 8192.0)::bigint)))
		 FROM agent_formation_tokens
		 WHERE enterprise_id = $1 AND created_at >= $2 AND created_at < $3
		   AND ($6 = '' OR scope_id = $6)
		   AND ($7 = '' OR (caller_kind = $7 AND caller_id = $8))
		   AND ($9 = '' OR model = $9)
		   AND ($10 = '' OR COALESCE(region, '') = $10)
		 GROUP BY day, k
		 ORDER BY day ASC, k ASC
		 LIMIT $11`,
		entID, q.Start, q.End, tz, q.GroupBy,
		q.Scope, q.CallerKind, q.CallerID, q.Model, q.Region,
		int64(q.RowCap)+1,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.TokenUsageRow
	for rows.Next() {
		var day time.Time
		var r agentstore.TokenUsageRow
		if err := rows.Scan(&day, &r.Key, &r.Formations, &r.InputTokens, &r.OutputTokens, &r.Units); err != nil {
			return nil, err
		}
		r.Day = civil.Date{Year: day.Year(), Month: day.Month(), Day: day.Day()}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > q.RowCap {
		return nil, agentstore.ErrTokenUsageTooLarge
	}
	return out, nil
}

// FormationWindowUsage returns the enterprise's non-BYO formation units and
// optional output tokens since the given instant.
func (s *Store) FormationWindowUsage(ctx context.Context, entID string, since time.Time, withOutput bool, _ []string) (agentstore.FormationWindow, error) {
	var out agentstore.FormationWindow
	var err error
	if withOutput {
		err = s.cp.QueryRow(ctx,
			`SELECT (SELECT COALESCE(SUM(COALESCE(units, 1)), 0)::bigint FROM agent_formation_usage
			         WHERE enterprise_id = $1 AND created_at >= $2 AND NOT byo),
			        (SELECT COALESCE(SUM(output_tokens), 0)::bigint FROM agent_formation_tokens
			         WHERE enterprise_id = $1 AND created_at >= $2 AND NOT byo)`,
			entID, since,
		).Scan(&out.Units, &out.Output)
	} else {
		err = s.cp.QueryRow(ctx,
			`SELECT COALESCE(SUM(COALESCE(units, 1)), 0)::bigint FROM agent_formation_usage
			 WHERE enterprise_id = $1 AND created_at >= $2 AND NOT byo`,
			entID, since,
		).Scan(&out.Units)
	}
	return out, err
}

// BYOFormationsSince counts the enterprise's BYO formations since the given instant.
func (s *Store) BYOFormationsSince(ctx context.Context, entID string, since time.Time) (int64, error) {
	var n int64
	err := s.cp.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_formation_usage
		 WHERE enterprise_id = $1 AND created_at >= $2 AND byo`,
		entID, since,
	).Scan(&n)
	return n, err
}

// FormationUnitsBetween sums non-BYO formation units committed in [from, to).
func (s *Store) FormationUnitsBetween(ctx context.Context, entID string, from, to time.Time) (int64, error) {
	var units int64
	err := s.cp.QueryRow(ctx,
		`SELECT COALESCE(SUM(COALESCE(units, 1)), 0)::bigint FROM agent_formation_usage
		 WHERE enterprise_id = $1 AND created_at >= $2 AND created_at < $3 AND NOT byo`,
		entID, from, to,
	).Scan(&units)
	return units, err
}

// SweepExpiredFormationUsage deletes formation usage and token rows older than
// olderThan (replacing Spanner's 400-day ROW DELETION POLICY).
func (s *Store) SweepExpiredFormationUsage(ctx context.Context, olderThan time.Duration) (int64, error) {
	cutoff := time.Now().UTC().Add(-olderThan)
	t1, err := s.cp.Exec(ctx,
		`DELETE FROM agent_formation_usage WHERE created_at < $1`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	t2, err := s.cp.Exec(ctx,
		`DELETE FROM agent_formation_tokens WHERE created_at < $1`,
		cutoff,
	)
	if err != nil {
		return t1.RowsAffected(), err
	}
	return t1.RowsAffected() + t2.RowsAffected(), nil
}
