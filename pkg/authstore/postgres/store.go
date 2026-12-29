package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/golang/glog"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultTouchCoalesceWindow = 5 * time.Minute
	activityCoalesceWindow     = 6 * time.Hour
	rotationColumnRecheck      = 5 * time.Minute
)

// Store implements authstore.Backend over PostgreSQL 16+.
type Store struct {
	pool                *pgxpool.Pool
	touchCoalesceWindow time.Duration
	touchSeen           sync.Map // keyID -> time.Time
	activitySeen        sync.Map // enterpriseID -> time.Time
	invalidBefore       sync.Map // enterpriseID -> time.Time

	rotColMu      sync.Mutex
	rotColKnown   bool
	rotColPresent bool
	rotColChecked time.Time
	clock         func() time.Time
}

var _ authstore.Backend = (*Store)(nil)

// New returns a PostgreSQL authstore.Backend backed by pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{
		pool:                pool,
		touchCoalesceWindow: defaultTouchCoalesceWindow,
	}
}

// SetTouchCoalesceWindow overrides the per-key LastUsedAt write-back window.
func (s *Store) SetTouchCoalesceWindow(d time.Duration) {
	if d > 0 {
		s.touchCoalesceWindow = d
	}
}

// SetClock overrides the clock used for schema-cache re-check intervals (nil
// restores time.Now). Intended for tests.
func (s *Store) SetClock(fn func() time.Time) {
	s.rotColMu.Lock()
	s.clock = fn
	s.rotColMu.Unlock()
}

func (s *Store) nowClock() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

// hasRotatedAtColumn reports whether sessions.rotated_at exists in the current
// schema. A positive result is cached for the process lifetime; a negative
// result is re-checked after rotationColumnRecheck. Query errors are never
// cached.
func (s *Store) hasRotatedAtColumn(ctx context.Context) (bool, error) {
	s.rotColMu.Lock()
	if s.rotColKnown && s.rotColPresent {
		s.rotColMu.Unlock()
		return true, nil
	}
	if s.rotColKnown && !s.rotColPresent && s.nowClock().Sub(s.rotColChecked) < rotationColumnRecheck {
		s.rotColMu.Unlock()
		return false, nil
	}
	s.rotColMu.Unlock()

	var found bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.columns
			WHERE table_schema = current_schema()
			  AND table_name = 'sessions'
			  AND column_name = 'rotated_at'
		)`,
	).Scan(&found)
	if err != nil {
		return false, err
	}

	s.rotColMu.Lock()
	s.rotColKnown = true
	s.rotColPresent = found
	s.rotColChecked = s.nowClock()
	s.rotColMu.Unlock()
	return found, nil
}

func newID() string { return uuid.NewString() }

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func strVal(ns sql.NullString) string {
	if !ns.Valid {
		return ""
	}
	return ns.String
}

func timeVal(nt sql.NullTime) time.Time {
	if !nt.Valid {
		return time.Time{}
	}
	return nt.Time
}

func mapSingleRootViolation(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" &&
		(pgErr.ConstraintName == "idx_memberships_single_root" ||
			strings.Contains(pgErr.Message, "idx_memberships_single_root")) {
		return authstore.ErrSingleRootViolation
	}
	return err
}

// UpsertAccount finds or creates the user for (Provider, ProviderUID) and, on
// first signup, creates a new enterprise and root membership in one transaction.
func (s *Store) UpsertAccount(ctx context.Context, in authstore.UpsertInput) (*authstore.Account, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	acc := authstore.Account{
		Email:         in.Email,
		EmailVerified: in.EmailVerified,
	}

	var userID string
	err = tx.QueryRow(ctx,
		`SELECT user_id FROM user_identities WHERE provider = $1 AND provider_uid = $2 FOR UPDATE`,
		in.Provider, in.ProviderUID,
	).Scan(&userID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	now := time.Now().UTC()
	if userID == "" {
		userID = newID()
		entID := newID()
		trialEndsAt := now.Add(authstore.TrialDuration)

		if _, err := tx.Exec(ctx,
			`INSERT INTO users (user_id, primary_email, email_verified, display_name, created_at)
			 VALUES ($1, $2, $3, $4, now())`,
			userID, in.Email, in.EmailVerified, in.DisplayName,
		); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_identities (provider, provider_uid, user_id, email, email_verified, verified_domain, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, now())`,
			in.Provider, in.ProviderUID, userID, in.Email, in.EmailVerified,
			nullableText(authstore.ComputeVerifiedDomain(in.Provider, in.EmailVerified, in.Email, in.HostedDomain)),
		); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO enterprises (enterprise_id, name, root_user_id, created_at, trial_ends_at, tier, updated_at, last_active_at)
			 VALUES ($1, $2, $3, now(), $4, $5, now(), $6)`,
			entID, in.EnterpriseName, userID, trialEndsAt, string(entitlements.TierTrial), now,
		); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO memberships (user_id, enterprise_id, role, created_at, updated_at)
			 VALUES ($1, $2, $3, now(), now())`,
			userID, entID, authstore.RoleRoot,
		); err != nil {
			return nil, mapSingleRootViolation(err)
		}
		acc.IsNewUser = true
		acc.ActiveEnterpriseID = entID
	} else {
		if _, err := tx.Exec(ctx,
			`UPDATE user_identities SET email = $3, email_verified = $4, verified_domain = $5
			 WHERE provider = $1 AND provider_uid = $2`,
			in.Provider, in.ProviderUID, in.Email, in.EmailVerified,
			nullableText(authstore.ComputeVerifiedDomain(in.Provider, in.EmailVerified, in.Email, in.HostedDomain)),
		); err != nil {
			return nil, err
		}
		active, err := activeEnterpriseInTx(ctx, tx, userID)
		if err != nil {
			return nil, err
		}
		acc.ActiveEnterpriseID = active
		if _, err := tx.Exec(ctx,
			`UPDATE enterprises SET last_active_at = $2 WHERE enterprise_id = $1`,
			active, now,
		); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, mapSingleRootViolation(err)
	}
	acc.UserID = userID
	return &acc, nil
}

func activeEnterpriseInTx(ctx context.Context, tx pgx.Tx, userID string) (string, error) {
	rows, err := tx.Query(ctx,
		`SELECT enterprise_id, role FROM memberships
		 WHERE user_id = $1 AND deleted_at IS NULL
		 ORDER BY enterprise_id`,
		userID,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	var first, root string
	for rows.Next() {
		var ent, role string
		if err := rows.Scan(&ent, &role); err != nil {
			return "", err
		}
		if first == "" {
			first = ent
		}
		if role == authstore.RoleRoot && root == "" {
			root = ent
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if root != "" {
		return root, nil
	}
	if first != "" {
		return first, nil
	}
	return "", authstore.ErrNoMembership
}

// RoleFor returns the user's live role in enterpriseID, or ErrNotMember.
func (s *Store) RoleFor(ctx context.Context, userID, enterpriseID string) (string, error) {
	var role string
	err := s.pool.QueryRow(ctx,
		`SELECT role FROM memberships
		 WHERE user_id = $1 AND enterprise_id = $2 AND deleted_at IS NULL`,
		userID, enterpriseID,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", authstore.ErrNotMember
	}
	return role, err
}

// RoleForCached delegates to RoleFor on PostgreSQL, which has no cpcache layer.
func (s *Store) RoleForCached(ctx context.Context, userID, enterpriseID string) (string, error) {
	return s.RoleFor(ctx, userID, enterpriseID)
}

// TrialEndsAtFor returns the enterprise's trial deadline (zero when NULL).
func (s *Store) TrialEndsAtFor(ctx context.Context, enterpriseID string) (time.Time, error) {
	var nt sql.NullTime
	err := s.pool.QueryRow(ctx,
		`SELECT trial_ends_at FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&nt)
	if err != nil {
		return time.Time{}, err
	}
	return timeVal(nt), nil
}

// EntitlementFor returns the enterprise's persisted tier and trial deadline.
func (s *Store) EntitlementFor(ctx context.Context, enterpriseID string) (authstore.EnterpriseEntitlement, error) {
	var (
		nt   sql.NullTime
		tier sql.NullString
	)
	err := s.pool.QueryRow(ctx,
		`SELECT trial_ends_at, tier FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&nt, &tier)
	if err != nil {
		return authstore.EnterpriseEntitlement{}, err
	}
	return authstore.EnterpriseEntitlement{
		Tier:        authstore.TierOrTrial(strVal(tier)),
		TrialEndsAt: timeVal(nt),
	}, nil
}

// SetTrialEndsAt overwrites an enterprise's trial deadline and returns the previous value.
func (s *Store) SetTrialEndsAt(ctx context.Context, enterpriseID string, deadline time.Time) (time.Time, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var prev sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT trial_ends_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE enterprises SET trial_ends_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, deadline.UTC(),
	); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return time.Time{}, err
	}
	return timeVal(prev), nil
}

// DeleteEnterprise soft-deletes the enterprise, its memberships, API keys, and
// roles, hard-deletes invitations, and cleans up orphaned users/identities/sessions.
func (s *Store) DeleteEnterprise(ctx context.Context, enterpriseID string) (authstore.EnterpriseDeletion, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var out authstore.EnterpriseDeletion
	now := time.Now().UTC()

	var deletedAt sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return authstore.EnterpriseDeletion{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}

	rows, err := tx.Query(ctx,
		`SELECT user_id FROM memberships WHERE enterprise_id = $1`,
		enterpriseID,
	)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	var memberIDs []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			rows.Close()
			return authstore.EnterpriseDeletion{}, err
		}
		memberIDs = append(memberIDs, uid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return authstore.EnterpriseDeletion{}, err
	}

	tag, err := tx.Exec(ctx,
		`UPDATE memberships SET deleted_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, now,
	)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	out.Memberships = int(tag.RowsAffected())

	for _, uid := range memberIDs {
		var other int
		err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM memberships
			 WHERE user_id = $1 AND enterprise_id <> $2 AND deleted_at IS NULL`,
			uid, enterpriseID,
		).Scan(&other)
		if err != nil {
			return authstore.EnterpriseDeletion{}, err
		}
		if other > 0 {
			continue
		}
		idTag, err := tx.Exec(ctx, `DELETE FROM user_identities WHERE user_id = $1`, uid)
		if err != nil {
			return authstore.EnterpriseDeletion{}, err
		}
		out.Identities += int(idTag.RowsAffected())

		sTag, err := tx.Exec(ctx, `DELETE FROM sessions WHERE user_id = $1`, uid)
		if err != nil {
			return authstore.EnterpriseDeletion{}, err
		}
		out.Sessions += int(sTag.RowsAffected())

		uTag, err := tx.Exec(ctx, `DELETE FROM users WHERE user_id = $1`, uid)
		if err != nil {
			return authstore.EnterpriseDeletion{}, err
		}
		out.Users += int(uTag.RowsAffected())
	}

	kTag, err := tx.Exec(ctx,
		`UPDATE api_keys SET deleted_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, now,
	)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	out.APIKeys = int(kTag.RowsAffected())

	invTag, err := tx.Exec(ctx, `DELETE FROM invitations WHERE enterprise_id = $1`, enterpriseID)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	out.Invitations = int(invTag.RowsAffected())

	domTag, err := tx.Exec(ctx, `DELETE FROM enterprise_domains WHERE enterprise_id = $1`, enterpriseID)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	out.Domains = int(domTag.RowsAffected())

	rTag, err := tx.Exec(ctx,
		`UPDATE roles SET name = role_id, deleted_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, now,
	)
	if err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	out.Roles = int(rTag.RowsAffected())

	if _, err := tx.Exec(ctx,
		`UPDATE enterprises SET deleted_at = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, now,
	); err != nil {
		return authstore.EnterpriseDeletion{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return authstore.EnterpriseDeletion{}, err
	}
	return out, nil
}

// UserInfo returns the user's primary email, verified flag, and first provider.
func (s *Store) UserInfo(ctx context.Context, userID string) (*authstore.UserInfo, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT u.primary_email, u.email_verified, i.provider
		 FROM users u
		 LEFT JOIN user_identities i ON i.user_id = u.user_id
		 WHERE u.user_id = $1`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var info *authstore.UserInfo
	for rows.Next() {
		var (
			email    sql.NullString
			verified bool
			provider sql.NullString
		)
		if err := rows.Scan(&email, &verified, &provider); err != nil {
			return nil, err
		}
		if info == nil {
			info = &authstore.UserInfo{
				Email:         strVal(email),
				EmailVerified: verified,
				Provider:      strVal(provider),
			}
		} else if info.Provider == "" && provider.Valid {
			info.Provider = provider.String
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if info == nil {
		return nil, authstore.ErrUserNotFound
	}
	return info, nil
}

// MembershipsFor returns every live membership for userID with enterprise names.
func (s *Store) MembershipsFor(ctx context.Context, userID string) ([]authstore.Membership, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.enterprise_id, m.role, e.name
		 FROM memberships m
		 LEFT JOIN enterprises e ON e.enterprise_id = m.enterprise_id
		 WHERE m.user_id = $1 AND m.deleted_at IS NULL`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []authstore.Membership
	for rows.Next() {
		var m authstore.Membership
		var name sql.NullString
		if err := rows.Scan(&m.EnterpriseID, &m.Role, &name); err != nil {
			return nil, err
		}
		m.EnterpriseName = strVal(name)
		out = append(out, m)
	}
	return out, rows.Err()
}

// UpdateEnterpriseName updates an enterprise's display name.
func (s *Store) UpdateEnterpriseName(ctx context.Context, enterpriseID, name string) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE enterprises SET name = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, name,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return authstore.ErrEnterpriseNotFound
	}
	return nil
}

// EnterpriseName returns an enterprise's display name or "" when absent.
func (s *Store) EnterpriseName(ctx context.Context, enterpriseID string) string {
	var name sql.NullString
	if err := s.pool.QueryRow(ctx,
		`SELECT name FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&name); err != nil {
		return ""
	}
	return strVal(name)
}

// RootUserID returns the enterprise's owner user id or ErrEnterpriseNotFound.
func (s *Store) RootUserID(ctx context.Context, enterpriseID string) (string, error) {
	var uid string
	err := s.pool.QueryRow(ctx,
		`SELECT root_user_id FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", authstore.ErrEnterpriseNotFound
	}
	return uid, err
}

// UserByEmail resolves a user id by case-insensitive primary email.
func (s *Store) UserByEmail(ctx context.Context, email string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(email))
	var uid string
	err := s.pool.QueryRow(ctx,
		`SELECT user_id FROM users WHERE LOWER(primary_email) = $1 LIMIT 1`,
		norm,
	).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", authstore.ErrUserNotFound
	}
	return uid, err
}

// TouchEnterprise updates last_active_at at a coalesced rate, best-effort.
func (s *Store) TouchEnterprise(ctx context.Context, enterpriseID string) {
	if enterpriseID == "" {
		return
	}
	now := time.Now().UTC()
	if v, ok := s.activitySeen.Load(enterpriseID); ok && now.Sub(v.(time.Time)) < activityCoalesceWindow {
		return
	}
	s.activitySeen.Store(enterpriseID, now)
	if _, err := s.pool.Exec(ctx,
		`UPDATE enterprises SET last_active_at = $2 WHERE enterprise_id = $1`,
		enterpriseID, now,
	); err != nil {
		glog.Warningf("TouchEnterprise (postgres) enterprise=%s: %v", enterpriseID, err)
	}
}

// LastActiveFor reads an enterprise's last_active_at (zero when NULL).
func (s *Store) LastActiveFor(ctx context.Context, enterpriseID string) (time.Time, error) {
	var nt sql.NullTime
	err := s.pool.QueryRow(ctx,
		`SELECT last_active_at FROM enterprises WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&nt)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return time.Time{}, err
	}
	return timeVal(nt), nil
}
