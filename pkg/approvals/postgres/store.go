package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store implements approvals.Backend over PostgreSQL 16+.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
}

var _ approvals.Backend = (*Store)(nil)

// New returns a PostgreSQL approvals.Backend backed by pool.
func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// SetClock installs a custom clock for tests. Passing nil restores time.Now.
func (s *Store) SetClock(fn func() time.Time) { s.now = fn }

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
}

func newID() string { return uuid.NewString() }

func nullStrParam(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullTimeParam(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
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

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func readMemberEmails(ctx context.Context, q querier, enterpriseID string, emails []string) (map[string]string, error) {
	if len(emails) == 0 {
		return map[string]string{}, nil
	}
	rows, err := q.Query(ctx,
		`SELECT LOWER(u.primary_email), u.user_id
		 FROM memberships m
		 JOIN users u ON u.user_id = m.user_id
		 WHERE m.enterprise_id = $1 AND m.deleted_at IS NULL
		   AND LOWER(u.primary_email) = ANY($2::text[])`,
		enterpriseID, emails,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]string, len(emails))
	for rows.Next() {
		var email, userID sql.NullString
		if err := rows.Scan(&email, &userID); err != nil {
			return nil, err
		}
		if email.Valid && userID.Valid {
			out[email.String] = userID.String
		}
	}
	return out, rows.Err()
}

func allowlistAdmits(ctx context.Context, q querier, enterpriseID, email string) (bool, error) {
	domain := approvals.EmailDomainOf(email)
	if domain == "" {
		return false, nil
	}
	var entryID string
	err := q.QueryRow(ctx,
		`SELECT entry_id FROM approver_allowlist
		 WHERE enterprise_id = $1
		   AND ((kind = $2 AND value = $4) OR (kind = $3 AND value = $5))
		 LIMIT 1`,
		enterpriseID, approvals.AllowlistEmail, approvals.AllowlistDomain, email, domain,
	).Scan(&entryID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func resolveApprovers(ctx context.Context, q querier, enterpriseID string, in []approvals.ApproverInput) ([]approvals.ResolvedApprover, error) {
	emails := make([]string, 0, len(in))
	for _, a := range in {
		emails = append(emails, a.Email)
	}
	members, err := readMemberEmails(ctx, q, enterpriseID, emails)
	if err != nil {
		return nil, err
	}
	out := make([]approvals.ResolvedApprover, 0, len(in))
	for _, a := range in {
		if userID, ok := members[a.Email]; ok {
			out = append(out, approvals.ResolvedApprover{
				Email:   a.Email,
				UserID:  userID,
				Channel: a.Channel,
			})
			continue
		}
		allowed, err := allowlistAdmits(ctx, q, enterpriseID, a.Email)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, &approvals.UnaddressableError{Email: a.Email}
		}
		out = append(out, approvals.ResolvedApprover{
			Email:    a.Email,
			External: true,
			Channel:  a.Channel,
		})
	}
	return out, nil
}

// AddAllowlistEntry admits a non-member email address or domain idempotently.
func (s *Store) AddAllowlistEntry(ctx context.Context, enterpriseID, kind, value, addedByUserID string) (*approvals.AllowlistEntry, error) {
	if addedByUserID == "" {
		return nil, fmt.Errorf("approvals: an allowlist entry must record the human who added it")
	}
	norm, err := approvals.NormalizeAllowlist(kind, value)
	if err != nil {
		return nil, err
	}

	entryID := newID()
	var e approvals.AllowlistEntry
	var createdAt sql.NullTime
	err = s.pool.QueryRow(ctx,
		`INSERT INTO approver_allowlist (enterprise_id, entry_id, kind, value, added_by_user_id, created_at)
		 VALUES ($1, $2, $3, $4, $5, now())
		 ON CONFLICT (enterprise_id, kind, value) DO NOTHING
		 RETURNING entry_id, kind, value, added_by_user_id, created_at`,
		enterpriseID, entryID, kind, norm, addedByUserID,
	).Scan(&e.EntryID, &e.Kind, &e.Value, &e.AddedByUserID, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = s.pool.QueryRow(ctx,
			`SELECT entry_id, kind, value, added_by_user_id, created_at
			 FROM approver_allowlist
			 WHERE enterprise_id = $1 AND kind = $2 AND value = $3`,
			enterpriseID, kind, norm,
		).Scan(&e.EntryID, &e.Kind, &e.Value, &e.AddedByUserID, &createdAt)
	}
	if err != nil {
		return nil, err
	}
	e.CreatedAt = timeVal(createdAt)
	return &e, nil
}

// RemoveAllowlistEntry deletes an allowlist entry, returning ErrNotFound when absent.
func (s *Store) RemoveAllowlistEntry(ctx context.Context, enterpriseID, entryID string) error {
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM approver_allowlist WHERE enterprise_id = $1 AND entry_id = $2`,
		enterpriseID, entryID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return approvals.ErrNotFound
	}
	return nil
}

// ListAllowlist returns an enterprise's allowlist entries with keyset pagination on entry_id.
func (s *Store) ListAllowlist(ctx context.Context, enterpriseID string, pageSize int32, pageToken string) ([]*approvals.AllowlistEntry, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = 50
	case limit > 200:
		limit = 200
	}
	after := ""
	if pageToken != "" {
		raw, err := approvals.DecodeAllowlistCursor(pageToken)
		if err != nil {
			return nil, "", err
		}
		after = raw
	}

	rows, err := s.pool.Query(ctx,
		`SELECT entry_id, kind, value, added_by_user_id, created_at
		 FROM approver_allowlist
		 WHERE enterprise_id = $1 AND entry_id > $2
		 ORDER BY entry_id
		 LIMIT $3`,
		enterpriseID, after, limit+1,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var (
		out     []*approvals.AllowlistEntry
		scanned int64
		lastID  string
	)
	for rows.Next() {
		var e approvals.AllowlistEntry
		var createdAt sql.NullTime
		if err := rows.Scan(&e.EntryID, &e.Kind, &e.Value, &e.AddedByUserID, &createdAt); err != nil {
			return nil, "", err
		}
		scanned++
		if scanned > limit {
			break
		}
		e.CreatedAt = timeVal(createdAt)
		lastID = e.EntryID
		out = append(out, &e)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if scanned > limit {
		next = approvals.EncodeAllowlistCursor(lastID)
	}
	return out, next, nil
}

// IsAddressable reports whether email can be addressed as an approver for enterpriseID
// and whether it would be recorded as an external approver.
func (s *Store) IsAddressable(ctx context.Context, enterpriseID, email string) (addressable, external bool, err error) {
	e := strings.ToLower(strings.TrimSpace(email))
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	members, err := readMemberEmails(ctx, tx, enterpriseID, []string{e})
	if err != nil {
		return false, false, err
	}
	if _, ok := members[e]; ok {
		return true, false, nil
	}
	ok, err := allowlistAdmits(ctx, tx, enterpriseID, e)
	if err != nil {
		return false, false, err
	}
	return ok, ok, nil
}

// CountPending returns the number of effective-pending approvals for enterpriseID.
func (s *Store) CountPending(ctx context.Context, enterpriseID string) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM approvals
		 WHERE enterprise_id = $1 AND status = $2 AND expires_at > $3`,
		enterpriseID, approvals.StatusPending, s.clock().UTC(),
	).Scan(&n)
	return n, err
}

// DeleteEnterprise removes all approval rows owned by enterpriseID in one
// transaction (leaving approval_sends to its 45-day retention sweeper).
func (s *Store) DeleteEnterprise(ctx context.Context, enterpriseID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, stmt := range []string{
		`DELETE FROM approval_tokens WHERE enterprise_id = $1`,
		`DELETE FROM approval_decisions WHERE enterprise_id = $1`,
		`DELETE FROM approval_approvers WHERE enterprise_id = $1`,
		`DELETE FROM approvals WHERE enterprise_id = $1`,
		`DELETE FROM approver_allowlist WHERE enterprise_id = $1`,
	} {
		if _, err := tx.Exec(ctx, stmt, enterpriseID); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// CountNotificationsThisMonth returns how many approval messages the enterprise
// claimed since the start of the current UTC calendar month.
func (s *Store) CountNotificationsThisMonth(ctx context.Context, enterpriseID string) (int64, error) {
	now := s.clock().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM approval_sends
		 WHERE enterprise_id = $1 AND sent_at >= $2`,
		enterpriseID, monthStart,
	).Scan(&n)
	return n, err
}

// SweepExpiredSends deletes approval_sends rows strictly older than cutoff,
// replacing Spanner's 45-day ROW DELETION POLICY.
func (s *Store) SweepExpiredSends(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM approval_sends WHERE sent_at < $1`, cutoff.UTC())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
