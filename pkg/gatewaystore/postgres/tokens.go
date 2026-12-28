package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/jackc/pgx/v5"
)

// CreateToken inserts a new enterprise-scoped remote gateway token.
func (s *Store) CreateToken(ctx context.Context, tok gatewaystore.GatewayToken) (gatewaystore.GatewayToken, error) {
	if err := gatewaystore.ValidateToken(tok); err != nil {
		return gatewaystore.GatewayToken{}, err
	}
	now := s.now()
	if tok.CreatedAt.IsZero() {
		tok.CreatedAt = now
	} else {
		tok.CreatedAt = tok.CreatedAt.UTC().Truncate(time.Microsecond)
	}
	tok.Name = strings.TrimSpace(tok.Name)
	tok.TokenID = strings.TrimSpace(tok.TokenID)
	tok.TokenHash = strings.TrimSpace(tok.TokenHash)
	tok.Last4 = strings.TrimSpace(tok.Last4)
	tok.Kind = gatewaystore.NormalizeTokenKind(tok.Kind)
	tok.CreatedBy = strings.TrimSpace(tok.CreatedBy)

	if _, err := s.pool.Exec(ctx,
		`INSERT INTO gateway_tokens (
			enterprise_id, token_id, name, token_hash, last4, kind, created_by, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		tok.EnterpriseID, tok.TokenID, tok.Name, tok.TokenHash, tok.Last4, tok.Kind, tok.CreatedBy, tok.CreatedAt,
	); err != nil {
		return gatewaystore.GatewayToken{}, fmt.Errorf("gatewaystore/postgres: create token: %w", err)
	}
	return tok, nil
}

// ListTokens lists gateway tokens for enterpriseID newest first.
func (s *Store) ListTokens(ctx context.Context, enterpriseID string, includeRevoked bool) ([]gatewaystore.GatewayToken, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT token_id, name, token_hash, last4, kind, created_by, created_at, last_used_at, revoked_at, last_seen_version
		 FROM gateway_tokens
		 WHERE enterprise_id = $1
		   AND ($2::boolean OR revoked_at IS NULL)
		 ORDER BY created_at DESC, token_id ASC`,
		enterpriseID, includeRevoked,
	)
	if err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list tokens: %w", err)
	}
	defer rows.Close()

	var out []gatewaystore.GatewayToken
	for rows.Next() {
		var (
			tok               gatewaystore.GatewayToken
			lastUsed, revoked sql.NullTime
		)
		if err := rows.Scan(
			&tok.TokenID, &tok.Name, &tok.TokenHash, &tok.Last4, &tok.Kind, &tok.CreatedBy,
			&tok.CreatedAt, &lastUsed, &revoked, &tok.LastSeenVersion,
		); err != nil {
			return nil, fmt.Errorf("gatewaystore/postgres: scan token: %w", err)
		}
		tok.EnterpriseID = enterpriseID
		tok.Kind = gatewaystore.NormalizeTokenKind(tok.Kind)
		tok.CreatedAt = tok.CreatedAt.UTC()
		if lastUsed.Valid {
			tok.LastUsedAt = lastUsed.Time.UTC()
		}
		if revoked.Valid {
			tok.RevokedAt = revoked.Time.UTC()
		}
		out = append(out, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gatewaystore/postgres: list tokens rows: %w", err)
	}
	return out, nil
}

// RevokeToken marks an active gateway token revoked. Returns false if missing
// or already revoked.
func (s *Store) RevokeToken(ctx context.Context, enterpriseID, tokenID string) (bool, error) {
	now := s.now()
	tag, err := s.pool.Exec(ctx,
		`UPDATE gateway_tokens
		 SET revoked_at = $3
		 WHERE enterprise_id = $1 AND token_id = $2 AND revoked_at IS NULL`,
		enterpriseID, tokenID, now,
	)
	if err != nil {
		return false, fmt.Errorf("gatewaystore/postgres: revoke token: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetTokenByHash resolves a gateway token by its globally unique SHA-256 hash.
func (s *Store) GetTokenByHash(ctx context.Context, tokenHash string) (gatewaystore.GatewayToken, error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
	}
	var (
		tok               gatewaystore.GatewayToken
		lastUsed, revoked sql.NullTime
	)
	err := s.pool.QueryRow(ctx,
		`SELECT enterprise_id, token_id, name, token_hash, last4, kind, created_by, created_at, last_used_at, revoked_at
		 FROM gateway_tokens
		 WHERE token_hash = $1`,
		tokenHash,
	).Scan(
		&tok.EnterpriseID, &tok.TokenID, &tok.Name, &tok.TokenHash, &tok.Last4,
		&tok.Kind, &tok.CreatedBy, &tok.CreatedAt, &lastUsed, &revoked,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return gatewaystore.GatewayToken{}, gatewaystore.ErrTokenNotFound
	}
	if err != nil {
		return gatewaystore.GatewayToken{}, fmt.Errorf("gatewaystore/postgres: get token by hash: %w", err)
	}
	tok.Kind = gatewaystore.NormalizeTokenKind(tok.Kind)
	tok.CreatedAt = tok.CreatedAt.UTC()
	if lastUsed.Valid {
		tok.LastUsedAt = lastUsed.Time.UTC()
	}
	if revoked.Valid {
		tok.RevokedAt = revoked.Time.UTC()
	}
	return tok, nil
}

// TouchToken advances last_used_at for an enterprise's gateway token.
func (s *Store) TouchToken(ctx context.Context, enterpriseID, tokenID string, usedAt time.Time) error {
	if usedAt.IsZero() {
		usedAt = s.now()
	} else {
		usedAt = usedAt.UTC().Truncate(time.Microsecond)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE gateway_tokens
		 SET last_used_at = $3
		 WHERE enterprise_id = $1 AND token_id = $2`,
		enterpriseID, tokenID, usedAt,
	); err != nil {
		return fmt.Errorf("gatewaystore/postgres: touch token: %w", err)
	}
	return nil
}

// SetTokenVersion updates last_seen_version for an enterprise's gateway token
// when version is non-empty and differs from the stored value.
func (s *Store) SetTokenVersion(ctx context.Context, enterpriseID, tokenID, version string) error {
	version = gatewaystore.NormalizeGatewayVersion(version)
	if version == "" {
		return nil
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE gateway_tokens
		 SET last_seen_version = $3
		 WHERE enterprise_id = $1 AND token_id = $2 AND last_seen_version IS DISTINCT FROM $3`,
		enterpriseID, tokenID, version,
	); err != nil {
		return fmt.Errorf("gatewaystore/postgres: set token version: %w", err)
	}
	return nil
}
