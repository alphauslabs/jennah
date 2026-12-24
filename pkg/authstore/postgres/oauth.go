package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/golang/glog"
	"github.com/jackc/pgx/v5"
)

func nullStringSlice(ss []string) any {
	if len(ss) == 0 {
		return nil
	}
	return ss
}

func revokeGrantAndTokensTx(ctx context.Context, tx pgx.Tx, grantID string, now time.Time) error {
	nowUTC := now.UTC()
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_grants SET revoked_at = $2 WHERE grant_id = $1 AND revoked_at IS NULL`,
		grantID, nowUTC,
	); err != nil {
		return err
	}
	_, err := tx.Exec(ctx,
		`UPDATE oauth_tokens SET revoked_at = $2 WHERE grant_id = $1 AND revoked_at IS NULL`,
		grantID, nowUTC,
	)
	return err
}

func scanOAuthGrant(row pgx.Row) (*authstore.OAuthGrant, error) {
	var (
		g          authstore.OAuthGrant
		clientName sql.NullString
		scopes     []string
		agents     []string
		datasets   []string
		subjects   []string
		memScope   sql.NullString
		approvers  []string
		quorum     sql.NullString
		ttlSec     sql.NullInt64
		resource   sql.NullString
		lastUsed   sql.NullTime
		revokedAt  sql.NullTime
	)
	if err := row.Scan(
		&g.GrantID, &g.UserID, &g.EnterpriseID, &g.ClientID, &clientName,
		&scopes, &agents, &datasets, &subjects,
		&memScope, &approvers, &quorum, &ttlSec,
		&resource, &g.CreatedAt, &lastUsed, &revokedAt,
	); err != nil {
		return nil, err
	}
	g.ClientName = clientName.String
	g.Scopes = scopes
	g.AgentSelectors = agents
	g.DatasetSelectors = datasets
	g.SubjectSelectors = subjects
	g.MemoryScope = memScope.String
	g.Approvers = approvers
	g.Quorum = quorum.String
	if ttlSec.Valid {
		g.ApprovalTTLSeconds = ttlSec.Int64
	}
	g.Resource = resource.String
	if lastUsed.Valid {
		g.LastUsedAt = lastUsed.Time
	}
	if revokedAt.Valid {
		g.RevokedAt = revokedAt.Time
	}
	return &g, nil
}

func scanOAuthAuthRequest(row pgx.Row) (*authstore.OAuthAuthRequest, error) {
	var (
		r          authstore.OAuthAuthRequest
		state      sql.NullString
		resource   sql.NullString
		scope      sql.NullString
		codeHash   sql.NullString
		grantID    sql.NullString
		consumedAt sql.NullTime
	)
	if err := row.Scan(
		&r.RequestID, &r.ClientID, &r.RedirectURI, &r.CodeChallenge, &r.CodeChallengeMethod,
		&state, &resource, &scope, &codeHash, &grantID, &r.ExpiresAt, &consumedAt, &r.CreatedAt,
	); err != nil {
		return nil, err
	}
	r.State = state.String
	r.Resource = resource.String
	r.Scope = scope.String
	r.CodeHash = codeHash.String
	r.GrantID = grantID.String
	if consumedAt.Valid {
		r.ConsumedAt = consumedAt.Time
	}
	return &r, nil
}

const pgOAuthGrantColumns = `grant_id, user_id, enterprise_id, client_id, client_name,
	scopes, agent_selectors, dataset_selectors, subject_selectors,
	memory_scope, approvers, quorum, approval_ttl_seconds,
	resource, created_at, last_used_at, revoked_at`

const pgOAuthAuthRequestColumns = `request_id, client_id, redirect_uri, code_challenge, code_challenge_method,
	state, resource, scope, code_hash, grant_id, expires_at, consumed_at, created_at`

// UpsertOAuthClient inserts or updates an OAuth client record.
func (s *Store) UpsertOAuthClient(ctx context.Context, c *authstore.OAuthClient) error {
	lastUsed := c.LastUsedAt
	if lastUsed.IsZero() {
		lastUsed = time.Now().UTC()
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_clients (
			client_id, client_secret_hash, client_name, client_uri,
			redirect_uris, token_auth_method, is_cimd, created_at, last_used_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, now(), $8)
		ON CONFLICT (client_id) DO UPDATE SET
			client_secret_hash = EXCLUDED.client_secret_hash,
			client_name = EXCLUDED.client_name,
			client_uri = EXCLUDED.client_uri,
			redirect_uris = EXCLUDED.redirect_uris,
			token_auth_method = EXCLUDED.token_auth_method,
			is_cimd = EXCLUDED.is_cimd,
			last_used_at = EXCLUDED.last_used_at`,
		c.ClientID, nullStr(c.ClientSecretHash), nullStr(c.ClientName), nullStr(c.ClientURI),
		nullStringSlice(c.RedirectURIs), c.TokenAuthMethod, c.IsCIMD, lastUsed.UTC(),
	)
	return err
}

// GetOAuthClient loads an OAuth client by ID.
func (s *Store) GetOAuthClient(ctx context.Context, clientID string) (*authstore.OAuthClient, error) {
	var (
		c          authstore.OAuthClient
		secretHash sql.NullString
		name       sql.NullString
		uri        sql.NullString
		redirects  []string
		lastUsed   sql.NullTime
	)
	err := s.pool.QueryRow(ctx,
		`SELECT client_id, client_secret_hash, client_name, client_uri,
		        redirect_uris, token_auth_method, is_cimd, created_at, last_used_at
		 FROM oauth_clients WHERE client_id = $1`,
		clientID,
	).Scan(
		&c.ClientID, &secretHash, &name, &uri,
		&redirects, &c.TokenAuthMethod, &c.IsCIMD, &c.CreatedAt, &lastUsed,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthClientNotFound
	}
	if err != nil {
		return nil, err
	}
	c.ClientSecretHash = secretHash.String
	c.ClientName = name.String
	c.ClientURI = uri.String
	c.RedirectURIs = redirects
	if lastUsed.Valid {
		c.LastUsedAt = lastUsed.Time
	}
	return &c, nil
}

// PruneUnusedOAuthClients deletes DCR clients older than olderThan with zero grants.
func (s *Store) PruneUnusedOAuthClients(ctx context.Context, olderThan time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 100
	}
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM oauth_clients
		 WHERE client_id IN (
			SELECT c.client_id
			FROM oauth_clients c
			WHERE c.is_cimd = FALSE
			  AND COALESCE(c.last_used_at, c.created_at) < $1
			  AND NOT EXISTS (
				  SELECT 1 FROM oauth_grants g WHERE g.client_id = c.client_id
			  )
			LIMIT $2
		 )`,
		olderThan.UTC(), limit,
	)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// CreateOAuthAuthRequest persists a pending OAuth authorization request.
func (s *Store) CreateOAuthAuthRequest(ctx context.Context, r *authstore.OAuthAuthRequest) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO oauth_auth_requests (
			request_id, client_id, redirect_uri, code_challenge, code_challenge_method,
			state, resource, scope, expires_at, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())`,
		r.RequestID, r.ClientID, r.RedirectURI, r.CodeChallenge, r.CodeChallengeMethod,
		nullStr(r.State), nullStr(r.Resource), nullStr(r.Scope), r.ExpiresAt.UTC(),
	)
	return err
}

// GetOAuthAuthRequest loads an OAuth authorization request by ID.
func (s *Store) GetOAuthAuthRequest(ctx context.Context, requestID string) (*authstore.OAuthAuthRequest, error) {
	r, err := scanOAuthAuthRequest(s.pool.QueryRow(ctx,
		`SELECT `+pgOAuthAuthRequestColumns+` FROM oauth_auth_requests WHERE request_id = $1`,
		requestID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthRequestNotFound
	}
	return r, err
}

// ApproveOAuthAuthRequest atomically creates the grant and attaches a single-use
// authorization code hash to the pending request.
func (s *Store) ApproveOAuthAuthRequest(ctx context.Context, requestID string, g *authstore.OAuthGrant, codeHash string, codeExpiresAt, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	req, err := scanOAuthAuthRequest(tx.QueryRow(ctx,
		`SELECT `+pgOAuthAuthRequestColumns+` FROM oauth_auth_requests WHERE request_id = $1 FOR UPDATE`,
		requestID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrOAuthRequestNotFound
	}
	if err != nil {
		return err
	}
	if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
		return authstore.ErrOAuthRequestConsumed
	}
	if !now.Before(req.ExpiresAt) {
		return authstore.ErrOAuthRequestExpired
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO oauth_grants (
			grant_id, user_id, enterprise_id, client_id, client_name,
			scopes, agent_selectors, dataset_selectors, subject_selectors,
			memory_scope, approvers, quorum, approval_ttl_seconds,
			resource, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, now())`,
		g.GrantID, g.UserID, g.EnterpriseID, g.ClientID, nullStr(g.ClientName),
		nullStringSlice(g.Scopes), nullStringSlice(g.AgentSelectors), nullStringSlice(g.DatasetSelectors), nullStringSlice(g.SubjectSelectors),
		nullStr(g.MemoryScope), nullStringSlice(g.Approvers), nullStr(g.Quorum), nullInt(g.ApprovalTTLSeconds),
		nullStr(g.Resource),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_auth_requests SET code_hash = $2, grant_id = $3, expires_at = $4 WHERE request_id = $1`,
		requestID, codeHash, g.GrantID, codeExpiresAt.UTC(),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_clients SET last_used_at = $2 WHERE client_id = $1`,
		req.ClientID, now.UTC(),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// DenyOAuthAuthRequest marks a pending authorization request consumed with no grant.
func (s *Store) DenyOAuthAuthRequest(ctx context.Context, requestID string, now time.Time) (*authstore.OAuthAuthRequest, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	req, err := scanOAuthAuthRequest(tx.QueryRow(ctx,
		`SELECT `+pgOAuthAuthRequestColumns+` FROM oauth_auth_requests WHERE request_id = $1 FOR UPDATE`,
		requestID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthRequestNotFound
	}
	if err != nil {
		return nil, err
	}
	if !req.ConsumedAt.IsZero() || req.CodeHash != "" {
		return nil, authstore.ErrOAuthRequestConsumed
	}
	if !now.Before(req.ExpiresAt) {
		return nil, authstore.ErrOAuthRequestExpired
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_auth_requests SET consumed_at = $2 WHERE request_id = $1`,
		requestID, now.UTC(),
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return req, nil
}

// ConsumeOAuthCode atomically consumes a single-use authorization code and
// returns its request and grant. Replaying an already-consumed code revokes the
// grant and all of its tokens, commits that revocation, and returns
// ErrOAuthCodeInvalid.
func (s *Store) ConsumeOAuthCode(ctx context.Context, codeHash, clientID, redirectURI string, now time.Time) (*authstore.OAuthAuthRequest, *authstore.OAuthGrant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	req, err := scanOAuthAuthRequest(tx.QueryRow(ctx,
		`SELECT `+pgOAuthAuthRequestColumns+` FROM oauth_auth_requests WHERE code_hash = $1 FOR UPDATE`,
		codeHash,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if err != nil {
		return nil, nil, err
	}
	if req.GrantID == "" {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if !req.ConsumedAt.IsZero() {
		if err := revokeGrantAndTokensTx(ctx, tx, req.GrantID, now); err != nil {
			return nil, nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, err
		}
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if !now.Before(req.ExpiresAt) || req.ClientID != clientID || req.RedirectURI != redirectURI {
		if _, err := tx.Exec(ctx,
			`UPDATE oauth_auth_requests SET consumed_at = $2 WHERE request_id = $1`,
			req.RequestID, now.UTC(),
		); err != nil {
			return nil, nil, err
		}
		if req.ClientID != clientID || req.RedirectURI != redirectURI {
			if err := revokeGrantAndTokensTx(ctx, tx, req.GrantID, now); err != nil {
				return nil, nil, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, nil, err
		}
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	g, err := scanOAuthGrant(tx.QueryRow(ctx,
		`SELECT `+pgOAuthGrantColumns+` FROM oauth_grants WHERE grant_id = $1 FOR UPDATE`,
		req.GrantID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if err != nil {
		return nil, nil, err
	}
	if !g.RevokedAt.IsZero() {
		return nil, nil, authstore.ErrOAuthCodeInvalid
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_auth_requests SET consumed_at = $2 WHERE request_id = $1`,
		req.RequestID, now.UTC(),
	); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, nil, err
	}
	return req, g, nil
}

// IssueOAuthTokens inserts an access token and optional refresh token atomically.
func (s *Store) IssueOAuthTokens(ctx context.Context, access, refresh *authstore.OAuthToken) error {
	if access == nil && refresh == nil {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, t := range []*authstore.OAuthToken{access, refresh} {
		if t == nil {
			continue
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO oauth_tokens (token_hash, grant_id, kind, family_id, expires_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, now())`,
			t.TokenHash, t.GrantID, t.Kind, t.FamilyID, t.ExpiresAt.UTC(),
		); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// ResolveOAuthAccessToken validates a jennah_oat_ token hash and returns its
// grant together with the enterprise's live tier and trial deadline.
func (s *Store) ResolveOAuthAccessToken(ctx context.Context, tokenHash string, now time.Time) (*authstore.ResolvedOAuthAccessToken, error) {
	var (
		grantID   string
		kind      string
		expiresAt time.Time
		revokedAt sql.NullTime
	)
	err := s.pool.QueryRow(ctx,
		`SELECT grant_id, kind, expires_at, revoked_at FROM oauth_tokens WHERE token_hash = $1`,
		tokenHash,
	).Scan(&grantID, &kind, &expiresAt, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if kind != authstore.OAuthTokenKindAccess || revokedAt.Valid || !now.Before(expiresAt) {
		return nil, authstore.ErrOAuthTokenInvalid
	}

	g, err := scanOAuthGrant(s.pool.QueryRow(ctx,
		`SELECT `+pgOAuthGrantColumns+` FROM oauth_grants WHERE grant_id = $1`,
		grantID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if !g.RevokedAt.IsZero() {
		return nil, authstore.ErrOAuthTokenInvalid
	}

	var (
		trialEndsAt sql.NullTime
		tier        sql.NullString
	)
	err = s.pool.QueryRow(ctx,
		`SELECT trial_ends_at, tier FROM enterprises WHERE enterprise_id = $1`,
		g.EnterpriseID,
	).Scan(&trialEndsAt, &tier)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	out := &authstore.ResolvedOAuthAccessToken{
		Grant: g,
		Tier:  authstore.TierOrTrial(tier.String),
	}
	if trialEndsAt.Valid {
		out.TrialEndsAt = trialEndsAt.Time
	}
	return out, nil
}

// TouchOAuthGrant records last use of an OAuth grant, coalesced per process.
func (s *Store) TouchOAuthGrant(ctx context.Context, grantID string) {
	now := time.Now()
	key := "oauth:" + grantID
	if v, ok := s.touchSeen.Load(key); ok && now.Sub(v.(time.Time)) < s.touchCoalesceWindow {
		return
	}
	s.touchSeen.Store(key, now)
	if _, err := s.pool.Exec(ctx,
		`UPDATE oauth_grants SET last_used_at = $2 WHERE grant_id = $1`,
		grantID, now.UTC(),
	); err != nil {
		glog.Warningf("TouchOAuthGrant (async) grant=%s: %v", grantID, err)
	}
}

// RotateOAuthRefreshToken rotates a refresh token and mints a new token pair.
// If oldHash was already rotated, it revokes the entire grant and all active
// tokens, commits the revocation, and returns ErrOAuthTokenReused.
func (s *Store) RotateOAuthRefreshToken(ctx context.Context, oldHash, clientID string, newAccess, newRefresh *authstore.OAuthToken, now time.Time) (*authstore.OAuthGrant, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		grantID   string
		kind      string
		familyID  string
		expiresAt time.Time
		rotatedAt sql.NullTime
		revokedAt sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT grant_id, kind, family_id, expires_at, rotated_at, revoked_at
		 FROM oauth_tokens WHERE token_hash = $1 FOR UPDATE`,
		oldHash,
	).Scan(&grantID, &kind, &familyID, &expiresAt, &rotatedAt, &revokedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if kind != authstore.OAuthTokenKindRefresh {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	g, err := scanOAuthGrant(tx.QueryRow(ctx,
		`SELECT `+pgOAuthGrantColumns+` FROM oauth_grants WHERE grant_id = $1 FOR UPDATE`,
		grantID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if g.ClientID != clientID {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if rotatedAt.Valid {
		if err := revokeGrantAndTokensTx(ctx, tx, grantID, now); err != nil {
			return nil, err
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, err
		}
		return nil, authstore.ErrOAuthTokenReused
	}
	if revokedAt.Valid || !g.RevokedAt.IsZero() || !now.Before(expiresAt) {
		return nil, authstore.ErrOAuthTokenInvalid
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_tokens SET rotated_at = $2 WHERE token_hash = $1`,
		oldHash, now.UTC(),
	); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE oauth_grants SET last_used_at = $2 WHERE grant_id = $1`,
		grantID, now.UTC(),
	); err != nil {
		return nil, err
	}
	for _, t := range []*authstore.OAuthToken{newAccess, newRefresh} {
		if t == nil {
			continue
		}
		t.GrantID = grantID
		t.FamilyID = familyID
		if _, err := tx.Exec(ctx,
			`INSERT INTO oauth_tokens (token_hash, grant_id, kind, family_id, expires_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, now())`,
			t.TokenHash, t.GrantID, t.Kind, t.FamilyID, t.ExpiresAt.UTC(),
		); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return g, nil
}

// RevokeOAuthToken idempotently revokes the grant and token family associated
// with tokenHash. Unknown tokens return nil.
func (s *Store) RevokeOAuthToken(ctx context.Context, tokenHash string, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var grantID string
	err = tx.QueryRow(ctx,
		`SELECT grant_id FROM oauth_tokens WHERE token_hash = $1 FOR UPDATE`,
		tokenHash,
	).Scan(&grantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := revokeGrantAndTokensTx(ctx, tx, grantID, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// GetOAuthGrant loads a grant by ID.
func (s *Store) GetOAuthGrant(ctx context.Context, grantID string) (*authstore.OAuthGrant, error) {
	g, err := scanOAuthGrant(s.pool.QueryRow(ctx,
		`SELECT `+pgOAuthGrantColumns+` FROM oauth_grants WHERE grant_id = $1`,
		grantID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, authstore.ErrOAuthGrantNotFound
	}
	return g, err
}

// ListOAuthGrants returns OAuth grants for userID within enterpriseID, or all
// grants in enterpriseID when includeEnterprise is true.
func (s *Store) ListOAuthGrants(ctx context.Context, userID, enterpriseID string, includeEnterprise bool) ([]*authstore.OAuthGrant, error) {
	var (
		rows pgx.Rows
		err  error
	)
	if includeEnterprise {
		rows, err = s.pool.Query(ctx,
			`SELECT `+pgOAuthGrantColumns+`
			 FROM oauth_grants
			 WHERE enterprise_id = $1
			 ORDER BY created_at DESC`,
			enterpriseID,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+pgOAuthGrantColumns+`
			 FROM oauth_grants
			 WHERE user_id = $1 AND enterprise_id = $2
			 ORDER BY created_at DESC`,
			userID, enterpriseID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*authstore.OAuthGrant
	for rows.Next() {
		g, err := scanOAuthGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// RevokeOAuthGrant revokes a grant owned by enterpriseID and all of its tokens.
func (s *Store) RevokeOAuthGrant(ctx context.Context, enterpriseID, grantID string, now time.Time) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		entID string
		rev   sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT enterprise_id, revoked_at FROM oauth_grants WHERE grant_id = $1 FOR UPDATE`,
		grantID,
	).Scan(&entID, &rev)
	if errors.Is(err, pgx.ErrNoRows) || entID != enterpriseID {
		return time.Time{}, authstore.ErrOAuthGrantNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	if rev.Valid {
		return rev.Time, nil
	}
	revokedAt := now.UTC()
	if err := revokeGrantAndTokensTx(ctx, tx, grantID, revokedAt); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return revokedAt, nil
}
