package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/alphauslabs/jennah/pkg/aesgcm"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
)

// --- Sessions ----------------------------------------------------------------

// CreateSession stores a refresh session by token hash.
func (s *Store) CreateSession(ctx context.Context, tokenHash, userID, enterpriseID string, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, enterprise_id, created_at, expires_at)
		 VALUES ($1, $2, $3, now(), $4)`,
		tokenHash, userID, enterpriseID, expiresAt.UTC(),
	)
	return err
}

func sessionValid(now, expiresAt time.Time, revoked, rotated bool, rotatedAt time.Time) bool {
	if revoked || !now.Before(expiresAt) {
		return false
	}
	if rotated && !now.Before(rotatedAt.Add(authstore.RotationGrace)) {
		return false
	}
	return true
}

// VerifySession validates a refresh-token hash against expiry, revocation, and
// (when rotated_at exists) authstore.RotationGrace.
func (s *Store) VerifySession(ctx context.Context, tokenHash string, now time.Time) (*authstore.Session, error) {
	hasRot, err := s.hasRotatedAtColumn(ctx)
	if err != nil {
		return nil, err
	}
	var (
		sess      authstore.Session
		expiresAt time.Time
		revokedAt sql.NullTime
		rotatedAt sql.NullTime
	)
	if hasRot {
		err = s.pool.QueryRow(ctx,
			`SELECT user_id, enterprise_id, expires_at, revoked_at, rotated_at FROM sessions WHERE token_hash = $1`,
			tokenHash,
		).Scan(&sess.UserID, &sess.EnterpriseID, &expiresAt, &revokedAt, &rotatedAt)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT user_id, enterprise_id, expires_at, revoked_at FROM sessions WHERE token_hash = $1`,
			tokenHash,
		).Scan(&sess.UserID, &sess.EnterpriseID, &expiresAt, &revokedAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrSessionInvalid
	}
	if err != nil {
		return nil, err
	}
	if !sessionValid(now, expiresAt, revokedAt.Valid, hasRot && rotatedAt.Valid, rotatedAt.Time) {
		return nil, authstore.ErrSessionInvalid
	}
	return &sess, nil
}

// RevokeSession marks a refresh session revoked (idempotent if missing).
func (s *Store) RevokeSession(ctx context.Context, tokenHash string, now time.Time) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions SET revoked_at = $2 WHERE token_hash = $1`,
		tokenHash, now.UTC(),
	)
	return err
}

// RotateSession atomically inserts newHash preserving ExpiresAt. When
// sessions.rotated_at exists, oldHash is kept and marked with rotated_at on its
// first rotation so parallel refreshes work for authstore.RotationGrace, and
// spent rows for the user are deleted in a deadlock-safe order on that first
// rotation. When rotated_at does not yet exist, oldHash is deleted immediately.
func (s *Store) RotateSession(ctx context.Context, oldHash, newHash, enterpriseID string, now time.Time) error {
	hasRot, err := s.hasRotatedAtColumn(ctx)
	if err != nil {
		return err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		userID    string
		expiresAt time.Time
		revokedAt sql.NullTime
		rotatedAt sql.NullTime
	)
	if hasRot {
		err = tx.QueryRow(ctx,
			`SELECT user_id, expires_at, revoked_at, rotated_at FROM sessions WHERE token_hash = $1 FOR UPDATE`,
			oldHash,
		).Scan(&userID, &expiresAt, &revokedAt, &rotatedAt)
	} else {
		err = tx.QueryRow(ctx,
			`SELECT user_id, expires_at, revoked_at FROM sessions WHERE token_hash = $1 FOR UPDATE`,
			oldHash,
		).Scan(&userID, &expiresAt, &revokedAt)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrSessionInvalid
	}
	if err != nil {
		return err
	}
	if !sessionValid(now, expiresAt, revokedAt.Valid, hasRot && rotatedAt.Valid, rotatedAt.Time) {
		return authstore.ErrSessionInvalid
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO sessions (token_hash, user_id, enterprise_id, created_at, expires_at)
		 VALUES ($1, $2, $3, now(), $4)`,
		newHash, userID, enterpriseID, expiresAt.UTC(),
	); err != nil {
		return err
	}
	if !hasRot {
		if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, oldHash); err != nil {
			return err
		}
	} else if !rotatedAt.Valid {
		nowUTC := now.UTC()
		if _, err := tx.Exec(ctx,
			`UPDATE sessions SET rotated_at = $2 WHERE token_hash = $1`,
			oldHash, nowUTC,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM sessions
			 WHERE token_hash IN (
				SELECT token_hash
				FROM sessions
				WHERE user_id = $1
				  AND token_hash <> $2
				  AND (expires_at <= $3 OR (rotated_at IS NOT NULL AND rotated_at <= $4))
				ORDER BY token_hash
				FOR UPDATE SKIP LOCKED
			 )`,
			userID, oldHash, nowUTC, nowUTC.Add(-authstore.RotationGrace),
		); err != nil {
			return err
		}
	}
	if enterpriseID != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE enterprises SET last_active_at = $2 WHERE enterprise_id = $1`,
			enterpriseID, now.UTC(),
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// CountUserSessions returns the number of stored session rows for userID.
func (s *Store) CountUserSessions(ctx context.Context, userID string) (int, error) {
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = $1`, userID).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// --- OAuth state -------------------------------------------------------------

// CreateOAuthState seals payload with AES-256-GCM (AAD-bound to stateID) and stores it.
func (s *Store) CreateOAuthState(ctx context.Context, key, payload []byte, ttl time.Duration, now time.Time) (string, error) {
	stateID := newID()
	sealed, err := aesgcm.Encrypt(key, payload, []byte(stateID))
	if err != nil {
		return "", err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO oauth_state (state_id, payload, created_at, expires_at)
		 VALUES ($1, $2, now(), $3)`,
		stateID, sealed, now.Add(ttl).UTC(),
	)
	if err != nil {
		return "", err
	}
	return stateID, nil
}

// ConsumeOAuthState atomically deletes and decrypts a single-use OAuth state row.
func (s *Store) ConsumeOAuthState(ctx context.Context, key []byte, stateID string, now time.Time) ([]byte, error) {
	var (
		sealed    []byte
		expiresAt time.Time
	)
	err := s.pool.QueryRow(ctx,
		`DELETE FROM oauth_state WHERE state_id = $1 RETURNING payload, expires_at`,
		stateID,
	).Scan(&sealed, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrStateExpired
	}
	if err != nil {
		return nil, err
	}
	if !now.Before(expiresAt) {
		return nil, authstore.ErrStateExpired
	}
	return aesgcm.Decrypt(key, sealed, []byte(stateID))
}

// --- Device grants -----------------------------------------------------------

// CreateDeviceGrant mints a device_code and user_code for the CLI device login flow.
func (s *Store) CreateDeviceGrant(ctx context.Context, provider string, ttl time.Duration, now time.Time) (deviceCode, userCode string, err error) {
	deviceCode = newID()
	userCode, err = authstore.NewUserCode()
	if err != nil {
		return "", "", err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO device_grants (device_code, user_code, provider, status, created_at, expires_at)
		 VALUES ($1, $2, $3, $4, now(), $5)`,
		deviceCode, userCode, provider, authstore.DeviceStatusPending, now.Add(ttl).UTC(),
	)
	if err != nil {
		return "", "", err
	}
	return deviceCode, userCode, nil
}

// ApproveDeviceGrant binds a sealed token payload to a pending device grant by userCode.
func (s *Store) ApproveDeviceGrant(ctx context.Context, key []byte, userCode string, payload []byte, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		deviceCode string
		st         string
		expiresAt  time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT device_code, status, expires_at
		 FROM device_grants
		 WHERE user_code = $1
		 LIMIT 1
		 FOR UPDATE`,
		userCode,
	).Scan(&deviceCode, &st, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrDeviceGrantNotFound
	}
	if err != nil {
		return err
	}
	if !now.Before(expiresAt) || st != authstore.DeviceStatusPending {
		return authstore.ErrDeviceGrantNotFound
	}
	sealed, err := aesgcm.Encrypt(key, payload, []byte(deviceCode))
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE device_grants SET status = $2, tokens = $3 WHERE device_code = $1`,
		deviceCode, authstore.DeviceStatusApproved, sealed,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// PollDeviceGrant checks a device grant, consuming and decrypting it on approval
// or deleting it on expiry.
func (s *Store) PollDeviceGrant(ctx context.Context, key []byte, deviceCode string, now time.Time) (string, []byte, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		st        string
		sealed    []byte
		expiresAt time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT status, tokens, expires_at FROM device_grants WHERE device_code = $1 FOR UPDATE`,
		deviceCode,
	).Scan(&st, &sealed, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, authstore.ErrDeviceGrantNotFound
	}
	if err != nil {
		return "", nil, err
	}
	if !now.Before(expiresAt) {
		if _, err := tx.Exec(ctx, `DELETE FROM device_grants WHERE device_code = $1`, deviceCode); err != nil {
			return "", nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", nil, err
		}
		return authstore.DeviceStatusExpired, nil, nil
	}
	if st == authstore.DeviceStatusApproved {
		pt, err := aesgcm.Decrypt(key, sealed, []byte(deviceCode))
		if err != nil {
			return "", nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM device_grants WHERE device_code = $1`, deviceCode); err != nil {
			return "", nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return "", nil, err
		}
		return authstore.DeviceStatusApproved, pt, nil
	}
	return st, nil, nil
}

// --- API keys ----------------------------------------------------------------

// CreateAPIKey inserts a hash-only API key row and returns its non-secret metadata.
func (s *Store) CreateAPIKey(ctx context.Context, in authstore.CreateAPIKeyInput) (*authstore.APIKey, error) {
	keyID := newID()
	var expiresAt any
	if in.ExpiresAt != nil {
		expiresAt = in.ExpiresAt.UTC()
	}
	var scopes, agentSels, datasetSels, subjectSels []string
	if len(in.Scopes) > 0 {
		scopes = in.Scopes
	}
	if len(in.AgentSelectors) > 0 {
		agentSels = in.AgentSelectors
	}
	if len(in.DatasetSelectors) > 0 {
		datasetSels = in.DatasetSelectors
	}
	if len(in.SubjectSelectors) > 0 {
		subjectSels = in.SubjectSelectors
	}

	row := s.pool.QueryRow(ctx,
		`INSERT INTO api_keys (
			key_id, key_hash, enterprise_id, created_by_user_id, label, last4,
			scopes, agent_selectors, dataset_selectors, subject_selectors,
			created_at, expires_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, now(), $11, now())
		RETURNING key_id, enterprise_id, label, last4, created_by_user_id,
		          scopes, agent_selectors, dataset_selectors, subject_selectors,
		          created_at, last_used_at, expires_at, revoked_at`,
		keyID, in.KeyHash, in.EnterpriseID, in.CreatedByUserID, in.Label, in.Last4,
		scopes, agentSels, datasetSels, subjectSels, expiresAt,
	)
	return scanAPIKey(row)
}

// GetAPIKey returns non-secret metadata for one key by id.
func (s *Store) GetAPIKey(ctx context.Context, keyID string) (*authstore.APIKey, error) {
	row := s.pool.QueryRow(ctx,
		`SELECT key_id, enterprise_id, label, last4, created_by_user_id,
		        scopes, agent_selectors, dataset_selectors, subject_selectors,
		        created_at, last_used_at, expires_at, revoked_at
		 FROM api_keys
		 WHERE key_id = $1`,
		keyID,
	)
	k, err := scanAPIKey(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrAPIKeyNotFound
	}
	return k, err
}

// ListAPIKeys returns an enterprise's keys newest first.
func (s *Store) ListAPIKeys(ctx context.Context, enterpriseID string) ([]*authstore.APIKey, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT key_id, enterprise_id, label, last4, created_by_user_id,
		        scopes, agent_selectors, dataset_selectors, subject_selectors,
		        created_at, last_used_at, expires_at, revoked_at
		 FROM api_keys
		 WHERE enterprise_id = $1
		 ORDER BY created_at DESC`,
		enterpriseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.APIKey
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey marks an enterprise's API key revoked at now.
func (s *Store) RevokeAPIKey(ctx context.Context, enterpriseID, keyID string, now time.Time) (time.Time, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE api_keys SET revoked_at = $3, updated_at = now()
		 WHERE key_id = $1 AND enterprise_id = $2`,
		keyID, enterpriseID, now.UTC(),
	)
	if err != nil {
		return now, err
	}
	if tag.RowsAffected() == 0 {
		return now, authstore.ErrAPIKeyNotFound
	}
	return now, nil
}

// ResolveAPIKey validates a key hash and returns its tenancy, entitlement state,
// scopes, and per-namespace selectors in a single joined query.
func (s *Store) ResolveAPIKey(ctx context.Context, keyHash string, now time.Time) (*authstore.ResolvedAPIKey, error) {
	return s.resolveAPIKeyByClause(ctx,
		`SELECT k.key_id, k.enterprise_id, k.created_by_user_id, k.expires_at, k.revoked_at, k.deleted_at,
		        k.scopes, k.agent_selectors, k.dataset_selectors, k.subject_selectors,
		        e.trial_ends_at, e.tier, e.deleted_at
		 FROM api_keys k
		 JOIN enterprises e ON e.enterprise_id = k.enterprise_id
		 WHERE k.key_hash = $1`,
		keyHash, now,
	)
}

// ResolveAPIKeyByID resolves an API key by id with the same checks as ResolveAPIKey.
func (s *Store) ResolveAPIKeyByID(ctx context.Context, keyID string, now time.Time) (*authstore.ResolvedAPIKey, error) {
	return s.resolveAPIKeyByClause(ctx,
		`SELECT k.key_id, k.enterprise_id, k.created_by_user_id, k.expires_at, k.revoked_at, k.deleted_at,
		        k.scopes, k.agent_selectors, k.dataset_selectors, k.subject_selectors,
		        e.trial_ends_at, e.tier, e.deleted_at
		 FROM api_keys k
		 JOIN enterprises e ON e.enterprise_id = k.enterprise_id
		 WHERE k.key_id = $1`,
		keyID, now,
	)
}

func (s *Store) resolveAPIKeyByClause(ctx context.Context, query, arg string, now time.Time) (*authstore.ResolvedAPIKey, error) {
	var (
		rk                             authstore.ResolvedAPIKey
		expiresAt, revokedAt, kDeleted sql.NullTime
		trialEndsAt, eDeleted          sql.NullTime
		tier                           sql.NullString
	)
	err := s.pool.QueryRow(ctx, query, arg).Scan(
		&rk.KeyID, &rk.EnterpriseID, &rk.CreatedByUserID, &expiresAt, &revokedAt, &kDeleted,
		&rk.Scopes, &rk.AgentSelectors, &rk.DatasetSelectors, &rk.SubjectSelectors,
		&trialEndsAt, &tier, &eDeleted,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrAPIKeyInvalid
	}
	if err != nil {
		return nil, err
	}
	if kDeleted.Valid || eDeleted.Valid || revokedAt.Valid || (expiresAt.Valid && !now.Before(expiresAt.Time)) {
		return nil, authstore.ErrAPIKeyInvalid
	}
	rk.Tier = authstore.TierOrTrial(strVal(tier))
	rk.TrialEndsAt = timeVal(trialEndsAt)
	return &rk, nil
}

// CountActiveAPIKeys counts usable (unrevoked, unexpired, undeleted) keys for enterpriseID.
func (s *Store) CountActiveAPIKeys(ctx context.Context, enterpriseID string, now time.Time) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM api_keys
		 WHERE enterprise_id = $1 AND deleted_at IS NULL AND revoked_at IS NULL
		   AND (expires_at IS NULL OR expires_at > $2)`,
		enterpriseID, now.UTC(),
	).Scan(&n)
	return n, err
}

// TouchAPIKey records last_used_at at a coalesced rate, best-effort.
func (s *Store) TouchAPIKey(ctx context.Context, keyID string) {
	now := time.Now().UTC()
	if v, ok := s.touchSeen.Load(keyID); ok && now.Sub(v.(time.Time)) < s.touchCoalesceWindow {
		return
	}
	s.touchSeen.Store(keyID, now)
	if _, err := s.pool.Exec(ctx,
		`UPDATE api_keys SET last_used_at = $2 WHERE key_id = $1`,
		keyID, now,
	); err != nil {
		glog.Warningf("TouchAPIKey (postgres) key=%s: %v", keyID, err)
	}
}

func scanAPIKey(row pgx.Row) (*authstore.APIKey, error) {
	var (
		k                          authstore.APIKey
		label, last4               sql.NullString
		lastUsed, expires, revoked sql.NullTime
	)
	if err := row.Scan(
		&k.KeyID, &k.EnterpriseID, &label, &last4, &k.CreatedByUserID,
		&k.Scopes, &k.AgentSelectors, &k.DatasetSelectors, &k.SubjectSelectors,
		&k.CreatedAt, &lastUsed, &expires, &revoked,
	); err != nil {
		return nil, err
	}
	k.Label = strVal(label)
	k.Last4 = strVal(last4)
	k.LastUsedAt = timeVal(lastUsed)
	k.ExpiresAt = timeVal(expires)
	k.RevokedAt = timeVal(revoked)
	return &k, nil
}
