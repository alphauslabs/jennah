package postgres

import (
	"context"
	"errors"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/jackc/pgx/v5"
)

// EstablishScopeVolume initializes an uncounted scope's chunk volume from a
// real COUNT(*) inside one transaction. Returns established=false when already
// counted and ErrAgentNotFound when the scope does not exist.
func (s *Store) EstablishScopeVolume(ctx context.Context, dbPath, entID, agentID string) (established bool, count int64, err error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return false, 0, err
	}
	tx, err := dp.Begin(ctx)
	if err != nil {
		return false, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var exists string
	err = tx.QueryRow(ctx,
		`SELECT agent_instance_id FROM agent_instances
		 WHERE enterprise_id = $1 AND agent_instance_id = $2
		 FOR UPDATE`,
		entID, agentID,
	).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, 0, agentstore.ErrAgentNotFound
	}
	if err != nil {
		return false, 0, err
	}

	err = tx.QueryRow(ctx,
		`SELECT chunk_count FROM agent_vector_volume
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		entID, agentID,
	).Scan(&count)
	if err == nil {
		return false, count, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, 0, err
	}

	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_vector_context
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		entID, agentID,
	).Scan(&count); err != nil {
		return false, 0, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO agent_vector_volume (enterprise_id, agent_instance_id, chunk_count, updated_at)
		 VALUES ($1, $2, $3, now())
		 ON CONFLICT (enterprise_id, agent_instance_id) DO UPDATE
		 SET chunk_count = EXCLUDED.chunk_count, updated_at = EXCLUDED.updated_at`,
		entID, agentID, count,
	); err != nil {
		return false, 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, 0, err
	}
	return true, count, nil
}

// ScopeVolumes returns every scope in enterpriseID with its stored chunk volume.
func (s *Store) ScopeVolumes(ctx context.Context, dbPath, entID string) ([]agentstore.ScopeVolume, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return scopeVolumesInTx(ctx, tx, entID)
}

func scopeVolumesInTx(ctx context.Context, tx pgx.Tx, entID string) ([]agentstore.ScopeVolume, error) {
	rows, err := tx.Query(ctx,
		`SELECT i.agent_instance_id, v.chunk_count
		 FROM agent_instances AS i
		 LEFT JOIN agent_vector_volume AS v
		   ON v.enterprise_id = i.enterprise_id AND v.agent_instance_id = i.agent_instance_id
		 WHERE i.enterprise_id = $1
		 ORDER BY i.agent_instance_id COLLATE "C" ASC`,
		entID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.ScopeVolume
	for rows.Next() {
		var id string
		var cnt *int64
		if err := rows.Scan(&id, &cnt); err != nil {
			return nil, err
		}
		sv := agentstore.ScopeVolume{AgentInstanceID: id}
		if cnt != nil {
			sv.Counted = true
			sv.Count = *cnt
		}
		out = append(out, sv)
	}
	return out, rows.Err()
}

// VerifyScopeVolumes compares every scope's stored count against a real COUNT(*)
// at one REPEATABLE READ snapshot.
func (s *Store) VerifyScopeVolumes(ctx context.Context, dbPath, entID string) ([]agentstore.VolumeCheck, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	vols, err := scopeVolumesInTx(ctx, tx, entID)
	if err != nil {
		return nil, err
	}
	out := make([]agentstore.VolumeCheck, 0, len(vols))
	for _, v := range vols {
		var actual int64
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM agent_vector_context
			 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
			entID, v.AgentInstanceID,
		).Scan(&actual); err != nil {
			return nil, err
		}
		out = append(out, agentstore.VolumeCheck{ScopeVolume: v, Actual: actual})
	}
	return out, nil
}

// VerifyScopeVolume compares one scope's stored count against a real COUNT(*)
// at one REPEATABLE READ snapshot.
func (s *Store) VerifyScopeVolume(ctx context.Context, dbPath, entID, scopeID string) (agentstore.VolumeCheck, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return agentstore.VolumeCheck{}, err
	}
	tx, err := dp.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return agentstore.VolumeCheck{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	vc := agentstore.VolumeCheck{ScopeVolume: agentstore.ScopeVolume{AgentInstanceID: scopeID}}
	var cnt int64
	err = tx.QueryRow(ctx,
		`SELECT chunk_count FROM agent_vector_volume
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		entID, scopeID,
	).Scan(&cnt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return agentstore.VolumeCheck{}, err
	default:
		vc.Counted = true
		vc.Count = cnt
	}
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM agent_vector_context
		 WHERE enterprise_id = $1 AND agent_instance_id = $2`,
		entID, scopeID,
	).Scan(&vc.Actual); err != nil {
		return agentstore.VolumeCheck{}, err
	}
	return vc, nil
}

// ReadScopeVolumes returns the stored volumes for the named scopes.
func (s *Store) ReadScopeVolumes(ctx context.Context, dbPath, entID string, scopeIDs []string) (map[string]agentstore.ScopeVolume, error) {
	if len(scopeIDs) == 0 {
		return map[string]agentstore.ScopeVolume{}, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	rows, err := dp.Query(ctx,
		`SELECT agent_instance_id, chunk_count FROM agent_vector_volume
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[])`,
		entID, scopeIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	counts := make(map[string]int64, len(scopeIDs))
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		counts[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]agentstore.ScopeVolume, len(scopeIDs))
	for _, id := range scopeIDs {
		n, counted := counts[id]
		out[id] = agentstore.ScopeVolume{AgentInstanceID: id, Counted: counted, Count: n}
	}
	return out, nil
}

func readScopeVolumesInTx(ctx context.Context, tx pgx.Tx, entID string, scopeIDs []string) (map[string]int64, error) {
	rows, err := tx.Query(ctx,
		`SELECT agent_instance_id, chunk_count FROM agent_vector_volume
		 WHERE enterprise_id = $1 AND agent_instance_id = ANY($2::text[])`,
		entID, scopeIDs,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]int64, len(scopeIDs))
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}
