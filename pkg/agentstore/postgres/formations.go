package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// LookupFormationReceipt reads the receipt a previous formation stored under key.
func (s *Store) LookupFormationReceipt(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, key, fingerprint string) ([]byte, time.Time, error) {
	agentID, err := agentstore.ScopeWriteTarget(sc)
	if err != nil {
		return nil, time.Time{}, err
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, time.Time{}, err
	}
	var storedFP string
	var blob []byte
	var ts time.Time
	err = dp.QueryRow(ctx,
		`SELECT fingerprint, receipt, created_at FROM agent_formation_keys
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_key = $3`,
		entID, agentID, key,
	).Scan(&storedFP, &blob, &ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, agentstore.ErrFormationKeyNotFound
	}
	if err != nil {
		return nil, time.Time{}, err
	}
	if storedFP != fingerprint {
		return nil, time.Time{}, fmt.Errorf("%w: %q", agentstore.ErrFormationKeyReused, key)
	}
	if len(blob) == 0 {
		return nil, time.Time{}, fmt.Errorf("formation key %q has no recorded receipt", key)
	}
	return blob, ts, nil
}

const formationColumns = `enterprise_id, agent_instance_id, formation_id, formation_key, fingerprint, state,
	request, principal_kind, principal_id, api_key_id, attempts, lease_until, receipt,
	failure_reason, failure_message, accepted_at, finished_at, committed_at`

func scanFormation(row pgx.Row) (*agentstore.Formation, error) {
	var (
		entID, scopeID, formID      string
		key, keyID, reason, message *string
		state                       string
		lease, finished, committed  *time.Time
		f                           agentstore.Formation
	)
	if err := row.Scan(
		&entID, &scopeID, &formID, &key, &f.Fingerprint, &state,
		&f.Request, &f.Principal.Kind, &f.Principal.ID, &keyID, &f.Attempts,
		&lease, &f.Receipt, &reason, &message, &f.AcceptedAt, &finished, &committed,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, agentstore.ErrFormationNotFound
		}
		return nil, err
	}
	f.Ref = agentstore.NewFormationRef(entID, scopeID, formID)
	f.Key = stringVal(key)
	f.State = agentstore.FormationState(state)
	f.Principal.APIKeyID = stringVal(keyID)
	f.FailureReason = stringVal(reason)
	f.FailureMessage = stringVal(message)
	if lease != nil {
		f.LeaseUntil = *lease
	}
	if finished != nil {
		f.FinishedAt = *finished
	}
	if committed != nil {
		f.CommittedAt = *committed
	}
	return &f, nil
}

// AcceptFormation records a formation submission or returns the existing one
// under the same formation key.
func (s *Store) AcceptFormation(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, sub agentstore.FormationSubmission) (*agentstore.Formation, bool, error) {
	agentID, err := agentstore.ScopeWriteTarget(sc)
	if err != nil {
		return nil, false, err
	}
	if len(sub.Key) > agentstore.MaxFormationKeyLen {
		return nil, false, fmt.Errorf("formation key exceeds %d bytes", agentstore.MaxFormationKeyLen)
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, false, err
	}

	accept := func() (*agentstore.Formation, bool, error) {
		tx, err := dp.Begin(ctx)
		if err != nil {
			return nil, false, err
		}
		defer func() { _ = tx.Rollback(ctx) }()

		id := uuid.NewString()
		if sub.Key != "" {
			existing, err := scanFormation(tx.QueryRow(ctx,
				`SELECT `+formationColumns+` FROM agent_formations
				 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_key = $3
				 FOR UPDATE`,
				entID, agentID, sub.Key,
			))
			switch {
			case err == nil:
				if existing.Fingerprint != sub.Fingerprint {
					return nil, false, fmt.Errorf("%w: %q", agentstore.ErrFormationKeyReused, sub.Key)
				}
				if existing.State != agentstore.FormationFailed {
					if err := tx.Commit(ctx); err != nil {
						return nil, false, err
					}
					return existing, false, nil
				}
				if _, err := tx.Exec(ctx,
					`DELETE FROM agent_formations
					 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
					   AND state = 'FAILED'`,
					entID, agentID, existing.Ref.FormationID(),
				); err != nil {
					return nil, false, err
				}
			case !errors.Is(err, agentstore.ErrFormationNotFound):
				return nil, false, err
			}

			var storedFP string
			var blob []byte
			var committedAt time.Time
			kerr := tx.QueryRow(ctx,
				`SELECT fingerprint, receipt, created_at FROM agent_formation_keys
				 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_key = $3`,
				entID, agentID, sub.Key,
			).Scan(&storedFP, &blob, &committedAt)
			if kerr == nil {
				if storedFP != sub.Fingerprint {
					return nil, false, fmt.Errorf("%w: %q", agentstore.ErrFormationKeyReused, sub.Key)
				}
				if len(blob) == 0 {
					return nil, false, fmt.Errorf("formation key %q has no recorded receipt", sub.Key)
				}
				adopted, err := scanFormation(tx.QueryRow(ctx,
					`INSERT INTO agent_formations
					 (enterprise_id, agent_instance_id, formation_id, formation_key, fingerprint, state,
					  principal_kind, principal_id, api_key_id, attempts, receipt, accepted_at, finished_at, committed_at)
					 VALUES ($1, $2, $3, $4, $5, 'FINISHED', $6, $7, $8, 0, $9, now(), now(), $10)
					 RETURNING `+formationColumns,
					entID, agentID, id, nullString(sub.Key), sub.Fingerprint,
					sub.Principal.Kind, sub.Principal.ID, nullString(sub.Principal.APIKeyID),
					blob, committedAt,
				))
				if err != nil {
					return nil, false, err
				}
				if err := tx.Commit(ctx); err != nil {
					return nil, false, err
				}
				return adopted, false, nil
			} else if !errors.Is(kerr, pgx.ErrNoRows) {
				return nil, false, kerr
			}
		}

		f, err := scanFormation(tx.QueryRow(ctx,
			`INSERT INTO agent_formations
			 (enterprise_id, agent_instance_id, formation_id, formation_key, fingerprint, state,
			  request, principal_kind, principal_id, api_key_id, attempts, lease_until, accepted_at)
			 VALUES ($1, $2, $3, $4, $5, 'ACCEPTED', $6, $7, $8, $9, 0, now(), now())
			 RETURNING `+formationColumns,
			entID, agentID, id, nullString(sub.Key), sub.Fingerprint, sub.Request,
			sub.Principal.Kind, sub.Principal.ID, nullString(sub.Principal.APIKeyID),
		))
		if err != nil {
			return nil, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, err
		}
		return f, true, nil
	}

	f, created, err := accept()
	if isUniqueViolation(err) && sub.Key != "" {
		f, created, err = accept()
	}
	if err != nil {
		return nil, false, err
	}
	return f, created, nil
}

// GetFormation reads one submitted formation in the admitted scope.
func (s *Store) GetFormation(ctx context.Context, dbPath, entID string, sc agentstore.ScopeSet, formationID string) (*agentstore.Formation, error) {
	agentID, err := agentstore.ScopeWriteTarget(sc)
	if err != nil {
		return nil, err
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	return scanFormation(dp.QueryRow(ctx,
		`SELECT `+formationColumns+` FROM agent_formations
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3`,
		entID, agentID, formationID,
	))
}

// ClaimFormation claims a due formation using FOR UPDATE SKIP LOCKED so racing
// workers never block each other.
func (s *Store) ClaimFormation(ctx context.Context, dbPath string, ref agentstore.FormationRef, lease time.Duration) (*agentstore.Formation, error) {
	if lease <= 0 {
		return nil, fmt.Errorf("claim lease must be positive, got %v", lease)
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	tx, err := dp.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var lockedID string
	err = tx.QueryRow(ctx,
		`SELECT formation_id FROM agent_formations
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state IN ('ACCEPTED', 'RUNNING') AND lease_until <= now()
		 FOR UPDATE SKIP LOCKED`,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(),
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, agentstore.ErrFormationNotClaimable
	}
	if err != nil {
		return nil, err
	}

	f, err := scanFormation(tx.QueryRow(ctx,
		`UPDATE agent_formations
		 SET state = 'RUNNING', attempts = attempts + 1,
		     lease_until = now() + make_interval(secs => $4)
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state IN ('ACCEPTED', 'RUNNING') AND lease_until <= now()
		 RETURNING `+formationColumns,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), agentstore.LeaseSeconds(lease),
	))
	if errors.Is(err, agentstore.ErrFormationNotFound) {
		return nil, agentstore.ErrFormationNotClaimable
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return f, nil
}

// FinishFormationWithoutCommit marks a running formation FINISHED without writing memory.
func (s *Store) FinishFormationWithoutCommit(ctx context.Context, dbPath string, ref agentstore.FormationRef, attempt int64, receipt []byte) error {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_formations
		 SET state = 'FINISHED', receipt = $5, request = NULL, lease_until = NULL,
		     finished_at = now()
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state = 'RUNNING' AND attempts = $4`,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), attempt, receipt,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return agentstore.ErrFormationFenced
	}
	return nil
}

// FailFormation marks a running formation FAILED.
func (s *Store) FailFormation(ctx context.Context, dbPath string, ref agentstore.FormationRef, attempt int64, reason, message string) error {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_formations
		 SET state = 'FAILED', failure_reason = $5, failure_message = $6,
		     request = NULL, lease_until = NULL, finished_at = now()
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state = 'RUNNING' AND attempts = $4`,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), attempt, reason, message,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return agentstore.ErrFormationFenced
	}
	return nil
}

// RequeueFormation returns a running formation to ACCEPTED, due after delay.
func (s *Store) RequeueFormation(ctx context.Context, dbPath string, ref agentstore.FormationRef, attempt int64, delay time.Duration) error {
	if delay < 0 {
		delay = 0
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_formations
		 SET state = 'ACCEPTED', lease_until = now() + make_interval(secs => $5)
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state = 'RUNNING' AND attempts = $4`,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), attempt, agentstore.LeaseSeconds(delay),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return agentstore.ErrFormationFenced
	}
	return nil
}

// ExtendFormationLease extends a running formation's lease.
func (s *Store) ExtendFormationLease(ctx context.Context, dbPath string, ref agentstore.FormationRef, attempt int64, lease time.Duration) error {
	if lease <= 0 {
		return fmt.Errorf("lease must be positive, got %v", lease)
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return err
	}
	tag, err := dp.Exec(ctx,
		`UPDATE agent_formations
		 SET lease_until = now() + make_interval(secs => $5)
		 WHERE enterprise_id = $1 AND agent_instance_id = $2 AND formation_id = $3
		   AND state = 'RUNNING' AND attempts = $4`,
		ref.EnterpriseID(), ref.ScopeID(), ref.FormationID(), attempt, agentstore.LeaseSeconds(lease),
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return agentstore.ErrFormationFenced
	}
	return nil
}

// ListOwedFormations returns up to limit due formation refs across all
// enterprises in the database (recovery sweep; identifiers only).
func (s *Store) ListOwedFormations(ctx context.Context, dbPath string, limit int) ([]agentstore.FormationRef, error) {
	if limit <= 0 {
		return nil, nil
	}
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	rows, err := dp.Query(ctx,
		`SELECT enterprise_id, agent_instance_id, formation_id
		 FROM agent_formations
		 WHERE lease_until IS NOT NULL AND lease_until <= now()
		 ORDER BY lease_until ASC
		 LIMIT $1`,
		int64(limit),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []agentstore.FormationRef
	for rows.Next() {
		var entID, scopeID, formID string
		if err := rows.Scan(&entID, &scopeID, &formID); err != nil {
			return nil, err
		}
		out = append(out, agentstore.NewFormationRef(entID, scopeID, formID))
	}
	return out, rows.Err()
}

// SweepExpiredFormations deletes terminal formation records finished more than
// olderThan ago (replacing Spanner's 7-day ROW DELETION POLICY on FinishedAt).
func (s *Store) SweepExpiredFormations(ctx context.Context, dbPath string, olderThan time.Duration) (int64, error) {
	dp, err := s.dataPool(ctx, dbPath)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	tag, err := dp.Exec(ctx,
		`DELETE FROM agent_formations
		 WHERE finished_at IS NOT NULL AND finished_at < $1`,
		cutoff,
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
