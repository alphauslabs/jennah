package postgres

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func nullableText(v string) sql.NullString {
	if v == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// AddEnterpriseDomain registers a pending email domain for enterpriseID.
func (s *Store) AddEnterpriseDomain(ctx context.Context, enterpriseID, rawDomain, createdByUserID string) (*authstore.EnterpriseDomain, error) {
	domain, err := authstore.NormalizeDomain(rawDomain)
	if err != nil {
		return nil, err
	}
	tok, err := authstore.NewDomainVerificationToken()
	if err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the enterprise row so concurrent adds serialize against the domain cap.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`, enterpriseID); err != nil {
		return nil, err
	}

	var exists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM enterprise_domains WHERE enterprise_id = $1 AND domain = $2)`,
		enterpriseID, domain,
	).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, authstore.ErrDomainAlreadyExists
	}

	var cnt int
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM enterprise_domains WHERE enterprise_id = $1`,
		enterpriseID,
	).Scan(&cnt); err != nil {
		return nil, err
	}
	if cnt >= authstore.MaxEnterpriseDomains {
		return nil, authstore.ErrDomainLimitReached
	}

	id := newID()
	var createdAt, updatedAt time.Time
	err = tx.QueryRow(ctx,
		`INSERT INTO enterprise_domains (domain_id, enterprise_id, domain, status, verification_token, created_by_user_id, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, now(), now())
		 RETURNING created_at, updated_at`,
		id, enterpriseID, domain, authstore.DomainStatusPending, tok, createdByUserID,
	).Scan(&createdAt, &updatedAt)
	if isUniqueViolation(err) {
		return nil, authstore.ErrDomainAlreadyExists
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		if isUniqueViolation(err) {
			return nil, authstore.ErrDomainAlreadyExists
		}
		return nil, err
	}
	return &authstore.EnterpriseDomain{
		DomainID:          id,
		EnterpriseID:      enterpriseID,
		Domain:            domain,
		Status:            authstore.DomainStatusPending,
		VerificationToken: tok,
		CreatedByUserID:   createdByUserID,
		CreatedAt:         createdAt,
		UpdatedAt:         updatedAt,
	}, nil
}

// GetEnterpriseDomain returns a single domain belonging to enterpriseID.
func (s *Store) GetEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) (*authstore.EnterpriseDomain, error) {
	var (
		d          authstore.EnterpriseDomain
		verifiedAt sql.NullTime
	)
	err := s.pool.QueryRow(ctx,
		`SELECT domain_id, enterprise_id, domain, status, verification_token, created_by_user_id, verified_at, created_at, updated_at
		 FROM enterprise_domains
		 WHERE domain_id = $1`,
		domainID,
	).Scan(
		&d.DomainID, &d.EnterpriseID, &d.Domain, &d.Status,
		&d.VerificationToken, &d.CreatedByUserID, &verifiedAt,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && d.EnterpriseID != enterpriseID) {
		return nil, authstore.ErrDomainNotFound
	}
	if err != nil {
		return nil, err
	}
	if verifiedAt.Valid {
		d.VerifiedAt = verifiedAt.Time
	}
	return &d, nil
}

// MarkEnterpriseDomainVerified transitions a pending domain to verified.
func (s *Store) MarkEnterpriseDomainVerified(ctx context.Context, enterpriseID, domainID string) (*authstore.EnterpriseDomain, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		d          authstore.EnterpriseDomain
		verifiedAt sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT domain_id, enterprise_id, domain, status, verification_token, created_by_user_id, verified_at, created_at, updated_at
		 FROM enterprise_domains
		 WHERE domain_id = $1
		 FOR UPDATE`,
		domainID,
	).Scan(
		&d.DomainID, &d.EnterpriseID, &d.Domain, &d.Status,
		&d.VerificationToken, &d.CreatedByUserID, &verifiedAt,
		&d.CreatedAt, &d.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && d.EnterpriseID != enterpriseID) {
		return nil, authstore.ErrDomainNotFound
	}
	if err != nil {
		return nil, err
	}
	if d.Status == authstore.DomainStatusVerified {
		if verifiedAt.Valid {
			d.VerifiedAt = verifiedAt.Time
		}
		return &d, nil
	}

	err = tx.QueryRow(ctx,
		`UPDATE enterprise_domains
		 SET status = $2, verified_at = now(), updated_at = now()
		 WHERE domain_id = $1
		 RETURNING verified_at, updated_at`,
		domainID, authstore.DomainStatusVerified,
	).Scan(&d.VerifiedAt, &d.UpdatedAt)
	if err != nil {
		return nil, err
	}
	d.Status = authstore.DomainStatusVerified
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &d, nil
}

// ListEnterpriseDomains returns all domains registered by enterpriseID.
func (s *Store) ListEnterpriseDomains(ctx context.Context, enterpriseID string) ([]*authstore.EnterpriseDomain, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT domain_id, enterprise_id, domain, status, verification_token, created_by_user_id, verified_at, created_at, updated_at
		 FROM enterprise_domains
		 WHERE enterprise_id = $1
		 ORDER BY created_at ASC, domain ASC`,
		enterpriseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.EnterpriseDomain
	for rows.Next() {
		var (
			d          authstore.EnterpriseDomain
			verifiedAt sql.NullTime
		)
		if err := rows.Scan(
			&d.DomainID, &d.EnterpriseID, &d.Domain, &d.Status,
			&d.VerificationToken, &d.CreatedByUserID, &verifiedAt,
			&d.CreatedAt, &d.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if verifiedAt.Valid {
			d.VerifiedAt = verifiedAt.Time
		}
		out = append(out, &d)
	}
	return out, rows.Err()
}

// RemoveEnterpriseDomain deletes a domain row belonging to enterpriseID.
func (s *Store) RemoveEnterpriseDomain(ctx context.Context, enterpriseID, domainID string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM enterprise_domains WHERE domain_id = $1 AND enterprise_id = $2`,
		domainID, enterpriseID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return authstore.ErrDomainNotFound
	}
	return nil
}

// ListJoinableEnterprises returns live, paid-tier enterprises whose verified domain
// matches one of the caller's verified_domain values and where the caller has no
// memberships row (neither live nor tombstoned).
func (s *Store) ListJoinableEnterprises(ctx context.Context, userID string, now time.Time) ([]*authstore.JoinableEnterprise, error) {
	idRows, err := s.pool.Query(ctx,
		`SELECT DISTINCT verified_domain FROM user_identities
		 WHERE user_id = $1 AND verified_domain IS NOT NULL AND verified_domain <> ''`,
		userID,
	)
	if err != nil {
		return nil, err
	}
	var domains []string
	for idRows.Next() {
		var d string
		if err := idRows.Scan(&d); err != nil {
			idRows.Close()
			return nil, err
		}
		domains = append(domains, d)
	}
	idRows.Close()
	if err := idRows.Err(); err != nil {
		return nil, err
	}
	if len(domains) == 0 {
		return nil, nil
	}

	rows, err := s.pool.Query(ctx,
		`SELECT DISTINCT ON (e.enterprise_id) e.enterprise_id, COALESCE(e.name, ''), e.tier, e.trial_ends_at, d.domain
		 FROM enterprise_domains d
		 JOIN enterprises e ON e.enterprise_id = d.enterprise_id
		 WHERE d.domain = ANY($1)
		   AND d.status = $2
		   AND e.deleted_at IS NULL
		   AND NOT EXISTS (
		     SELECT 1 FROM memberships m
		     WHERE m.user_id = $3 AND m.enterprise_id = e.enterprise_id
		   )
		 ORDER BY e.enterprise_id, d.domain ASC`,
		domains, authstore.DomainStatusVerified, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.JoinableEnterprise
	for rows.Next() {
		var (
			entID, name, dom string
			tier             sql.NullString
			trialEnds        sql.NullTime
		)
		if err := rows.Scan(&entID, &name, &tier, &trialEnds, &dom); err != nil {
			return nil, err
		}
		est, _ := entitlements.NewState(authstore.TierOrTrial(strVal(tier)), timeVal(trialEnds))
		if !est.Active(now) || !est.Ent().DomainJoin {
			continue
		}
		out = append(out, &authstore.JoinableEnterprise{
			EnterpriseID: entID,
			Name:         name,
			Domain:       dom,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].EnterpriseID < out[j].EnterpriseID
	})
	return out, nil
}

// JoinEnterpriseByDomain adds userID to enterpriseID as built-in role "member".
func (s *Store) JoinEnterpriseByDomain(ctx context.Context, userID, enterpriseID string, now time.Time) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// 1. Caller's verified domains.
	idRows, err := tx.Query(ctx,
		`SELECT DISTINCT verified_domain FROM user_identities
		 WHERE user_id = $1 AND verified_domain IS NOT NULL AND verified_domain <> ''`,
		userID,
	)
	if err != nil {
		return "", err
	}
	var domains []string
	for idRows.Next() {
		var d string
		if err := idRows.Scan(&d); err != nil {
			idRows.Close()
			return "", err
		}
		domains = append(domains, d)
	}
	idRows.Close()
	if err := idRows.Err(); err != nil {
		return "", err
	}
	if len(domains) == 0 {
		return "", authstore.ErrDomainNotJoinable
	}

	// 2. Lock target enterprise row to serialize concurrent joins against seat ceiling.
	var (
		entDeleted sql.NullTime
		entTier    sql.NullString
		entTrial   sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT deleted_at, tier, trial_ends_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&entDeleted, &entTier, &entTrial)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && entDeleted.Valid) {
		return "", authstore.ErrDomainNotJoinable
	}
	if err != nil {
		return "", err
	}

	// 3. Check existing membership (including tombstoned rows).
	var mDeleted sql.NullTime
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM memberships WHERE user_id = $1 AND enterprise_id = $2 FOR UPDATE`,
		userID, enterpriseID,
	).Scan(&mDeleted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		// eligible
	case err != nil:
		return "", err
	case mDeleted.Valid:
		return "", authstore.ErrPreviouslyRemovedMember
	default:
		return "", authstore.ErrAlreadyMember
	}

	// 4. Verify live target DomainJoin capability.
	est, _ := entitlements.NewState(authstore.TierOrTrial(strVal(entTier)), timeVal(entTrial))
	if !est.Active(now) || !est.Ent().DomainJoin {
		return "", authstore.ErrDomainNotJoinable
	}

	// 5. Verify a matching verified domain row exists on the target enterprise.
	var matched bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(
			SELECT 1 FROM enterprise_domains
			WHERE enterprise_id = $1 AND domain = ANY($2) AND status = $3
		)`,
		enterpriseID, domains, authstore.DomainStatusVerified,
	).Scan(&matched); err != nil {
		return "", err
	}
	if !matched {
		return "", authstore.ErrDomainNotJoinable
	}

	// 6. Enforce seat ceiling inside the same transaction.
	var seats int64
	if err := tx.QueryRow(ctx,
		`SELECT COUNT(*) FROM memberships WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	).Scan(&seats); err != nil {
		return "", err
	}
	if entitlements.CeilingExceeded(entitlements.LimitSeats, est.Tier, seats, est.Ent().MaxSeats) {
		return "", authstore.ErrSeatCeilingReached
	}

	// 7. Insert built-in member membership.
	if _, err := tx.Exec(ctx,
		`INSERT INTO memberships (user_id, enterprise_id, role, created_at, updated_at)
		 VALUES ($1, $2, $3, now(), now())`,
		userID, enterpriseID, authstore.RoleMember,
	); err != nil {
		return "", mapSingleRootViolation(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", mapSingleRootViolation(err)
	}
	return authstore.RoleMember, nil
}
