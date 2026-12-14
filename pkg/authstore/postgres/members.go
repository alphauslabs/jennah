package postgres

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/entitlements"
	"github.com/jackc/pgx/v5"
)

// InviteMember creates a pending invitation inside a transaction checking
// role validity, existing membership, and duplicate pending invites.
func (s *Store) InviteMember(ctx context.Context, in authstore.InviteInput) (*authstore.Invitation, error) {
	if !authstore.IsGrantableRole(in.Role) {
		return nil, authstore.ErrInvalidRole
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	invID := newID()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the enterprise row so concurrent invites for the same email serialize cleanly.
	var entExists string
	_ = tx.QueryRow(ctx, `SELECT enterprise_id FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`, in.EnterpriseID).Scan(&entExists)

	var existingUID string
	err = tx.QueryRow(ctx,
		`SELECT m.user_id FROM memberships m
		 JOIN users u ON u.user_id = m.user_id
		 WHERE m.enterprise_id = $1 AND m.deleted_at IS NULL AND LOWER(u.primary_email) = $2
		 LIMIT 1`,
		in.EnterpriseID, email,
	).Scan(&existingUID)
	if err == nil {
		return nil, authstore.ErrAlreadyMember
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	var existingInv string
	err = tx.QueryRow(ctx,
		`SELECT invitation_id FROM invitations
		 WHERE enterprise_id = $1 AND email = $2 AND status = $3
		 LIMIT 1`,
		in.EnterpriseID, email, authstore.InviteStatusPending,
	).Scan(&existingInv)
	if err == nil {
		return nil, authstore.ErrInvitePending
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	var inv authstore.Invitation
	err = tx.QueryRow(ctx,
		`INSERT INTO invitations (
			invitation_id, enterprise_id, email, role, token_hash,
			invited_by_user_id, status, created_at, expires_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, now(), $8)
		RETURNING invitation_id, enterprise_id, email, role, invited_by_user_id, status, created_at, expires_at`,
		invID, in.EnterpriseID, email, in.Role, in.TokenHash,
		in.InvitedByUserID, authstore.InviteStatusPending, in.ExpiresAt.UTC(),
	).Scan(
		&inv.InvitationID, &inv.EnterpriseID, &inv.Email, &inv.Role,
		&inv.InvitedByUserID, &inv.Status, &inv.CreatedAt, &inv.ExpiresAt,
	)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &inv, nil
}

// ListInvitations returns an enterprise's pending invitations, newest first.
func (s *Store) ListInvitations(ctx context.Context, enterpriseID string) ([]*authstore.Invitation, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT invitation_id, enterprise_id, email, role, invited_by_user_id, status, created_at, expires_at
		 FROM invitations
		 WHERE enterprise_id = $1 AND status = $2
		 ORDER BY created_at DESC`,
		enterpriseID, authstore.InviteStatusPending,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.Invitation
	for rows.Next() {
		var inv authstore.Invitation
		if err := rows.Scan(
			&inv.InvitationID, &inv.EnterpriseID, &inv.Email, &inv.Role,
			&inv.InvitedByUserID, &inv.Status, &inv.CreatedAt, &inv.ExpiresAt,
		); err != nil {
			return nil, err
		}
		out = append(out, &inv)
	}
	return out, rows.Err()
}

// RevokeInvitation marks a pending invitation revoked, scoped to enterpriseID.
func (s *Store) RevokeInvitation(ctx context.Context, enterpriseID, invitationID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ent, st string
	err = tx.QueryRow(ctx,
		`SELECT enterprise_id, status FROM invitations WHERE invitation_id = $1 FOR UPDATE`,
		invitationID,
	).Scan(&ent, &st)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && ent != enterpriseID) {
		return authstore.ErrInvitationNotFound
	}
	if err != nil {
		return err
	}
	switch st {
	case authstore.InviteStatusRevoked:
		return nil
	case authstore.InviteStatusAccepted:
		return authstore.ErrInvitationInvalid
	}
	if _, err := tx.Exec(ctx,
		`UPDATE invitations SET status = $2 WHERE invitation_id = $1`,
		invitationID, authstore.InviteStatusRevoked,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AcceptInvitation consumes an invitation token and grants membership inside
// one transaction enforcing the enterprise's effective seat ceiling.
func (s *Store) AcceptInvitation(ctx context.Context, tokenHash, callerUserID string, now time.Time) (*authstore.Invitation, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var inv authstore.Invitation
	err = tx.QueryRow(ctx,
		`SELECT invitation_id, enterprise_id, email, role, invited_by_user_id, status, created_at, expires_at
		 FROM invitations
		 WHERE token_hash = $1
		 FOR UPDATE`,
		tokenHash,
	).Scan(
		&inv.InvitationID, &inv.EnterpriseID, &inv.Email, &inv.Role,
		&inv.InvitedByUserID, &inv.Status, &inv.CreatedAt, &inv.ExpiresAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, authstore.ErrInvitationInvalid
	}
	if err != nil {
		return nil, false, err
	}
	if inv.Status != authstore.InviteStatusPending || !now.Before(inv.ExpiresAt) {
		return nil, false, authstore.ErrInvitationInvalid
	}

	// Lock the enterprise row so concurrent accepts racing for the last seat serialize cleanly.
	var (
		entDeleted  sql.NullTime
		entTier     sql.NullString
		entTrialEnd sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT deleted_at, tier, trial_ends_at FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		inv.EnterpriseID,
	).Scan(&entDeleted, &entTier, &entTrialEnd)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && entDeleted.Valid) {
		return nil, false, authstore.ErrInvitationInvalid
	}
	if err != nil {
		return nil, false, err
	}

	var (
		mDeleted      sql.NullTime
		alreadyMember bool
		addsSeat      bool
	)
	err = tx.QueryRow(ctx,
		`SELECT deleted_at FROM memberships WHERE user_id = $1 AND enterprise_id = $2 FOR UPDATE`,
		callerUserID, inv.EnterpriseID,
	).Scan(&mDeleted)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		addsSeat = true
	case err != nil:
		return nil, false, err
	case mDeleted.Valid:
		addsSeat = true
	default:
		alreadyMember = true
	}

	if addsSeat {
		est, _ := entitlements.NewState(authstore.TierOrTrial(strVal(entTier)), timeVal(entTrialEnd))
		ent := est.Ent()
		var seats int64
		if err := tx.QueryRow(ctx,
			`SELECT COUNT(*) FROM memberships WHERE enterprise_id = $1 AND deleted_at IS NULL`,
			inv.EnterpriseID,
		).Scan(&seats); err != nil {
			return nil, false, err
		}
		if entitlements.CeilingExceeded(entitlements.LimitSeats, est.Tier, seats, ent.MaxSeats) {
			return nil, false, authstore.ErrSeatCeilingReached
		}

		if errors.Is(err, pgx.ErrNoRows) {
			if _, err := tx.Exec(ctx,
				`INSERT INTO memberships (user_id, enterprise_id, role, created_at, updated_at)
				 VALUES ($1, $2, $3, now(), now())`,
				callerUserID, inv.EnterpriseID, inv.Role,
			); err != nil {
				return nil, false, mapSingleRootViolation(err)
			}
		} else {
			if _, err := tx.Exec(ctx,
				`UPDATE memberships SET role = $3, deleted_at = NULL, updated_at = now()
				 WHERE user_id = $1 AND enterprise_id = $2`,
				callerUserID, inv.EnterpriseID, inv.Role,
			); err != nil {
				return nil, false, mapSingleRootViolation(err)
			}
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE invitations SET status = $2, accepted_by_user_id = $3, accepted_at = $4
		 WHERE invitation_id = $1`,
		inv.InvitationID, authstore.InviteStatusAccepted, callerUserID, now.UTC(),
	); err != nil {
		return nil, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, false, mapSingleRootViolation(err)
	}
	return &inv, alreadyMember, nil
}

// CountPendingInvitations counts unexpired pending invitations for enterpriseID.
func (s *Store) CountPendingInvitations(ctx context.Context, enterpriseID string, now time.Time) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM invitations
		 WHERE enterprise_id = $1 AND status = $2 AND expires_at > $3`,
		enterpriseID, authstore.InviteStatusPending, now.UTC(),
	).Scan(&n)
	return n, err
}

// ListMembers returns live members of enterpriseID ordered oldest first.
func (s *Store) ListMembers(ctx context.Context, enterpriseID string) ([]*authstore.Member, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT m.user_id, u.primary_email, m.role, m.created_at
		 FROM memberships m
		 JOIN users u ON u.user_id = m.user_id
		 WHERE m.enterprise_id = $1 AND m.deleted_at IS NULL
		 ORDER BY m.created_at`,
		enterpriseID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*authstore.Member
	for rows.Next() {
		var m authstore.Member
		var email sql.NullString
		if err := rows.Scan(&m.UserID, &email, &m.Role, &m.JoinedAt); err != nil {
			return nil, err
		}
		m.Email = strVal(email)
		out = append(out, &m)
	}
	return out, rows.Err()
}

// CountMembers returns the number of live memberships in enterpriseID.
func (s *Store) CountMembers(ctx context.Context, enterpriseID string) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM memberships WHERE enterprise_id = $1 AND deleted_at IS NULL`,
		enterpriseID,
	).Scan(&n)
	return n, err
}

func liveMembershipRoleTx(ctx context.Context, tx pgx.Tx, userID, enterpriseID string) (string, error) {
	var (
		role      string
		deletedAt sql.NullTime
	)
	err := tx.QueryRow(ctx,
		`SELECT role, deleted_at FROM memberships WHERE user_id = $1 AND enterprise_id = $2 FOR UPDATE`,
		userID, enterpriseID,
	).Scan(&role, &deletedAt)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && deletedAt.Valid) {
		return "", authstore.ErrNotMember
	}
	return role, err
}

// ChangeMemberRole updates a non-root member's role to a grantable built-in or
// existing custom role.
func (s *Store) ChangeMemberRole(ctx context.Context, enterpriseID, targetUserID, role string) error {
	if authz.IsBuiltinRole(role) && role == authstore.RoleRoot {
		return authstore.ErrInvalidRole
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cur, err := liveMembershipRoleTx(ctx, tx, targetUserID, enterpriseID)
	if err != nil {
		return err
	}
	if cur == authstore.RoleRoot {
		return authstore.ErrRootImmutable
	}
	if !authz.IsBuiltinRole(role) {
		var rid string
		err := tx.QueryRow(ctx,
			`SELECT role_id FROM roles WHERE enterprise_id = $1 AND role_id = $2 AND deleted_at IS NULL`,
			enterpriseID, role,
		).Scan(&rid)
		if errors.Is(err, pgx.ErrNoRows) {
			return authstore.ErrRoleNotFound
		}
		if err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE memberships SET role = $3, updated_at = now()
		 WHERE user_id = $1 AND enterprise_id = $2`,
		targetUserID, enterpriseID, role,
	); err != nil {
		return mapSingleRootViolation(err)
	}
	return tx.Commit(ctx)
}

// RemoveMember tombstones a non-root membership and revokes that member's
// refresh sessions scoped to enterpriseID.
func (s *Store) RemoveMember(ctx context.Context, enterpriseID, targetUserID string, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	cur, err := liveMembershipRoleTx(ctx, tx, targetUserID, enterpriseID)
	if err != nil {
		return err
	}
	if cur == authstore.RoleRoot {
		return authstore.ErrRootImmutable
	}
	if _, err := tx.Exec(ctx,
		`UPDATE memberships SET deleted_at = $3, updated_at = now()
		 WHERE user_id = $1 AND enterprise_id = $2`,
		targetUserID, enterpriseID, now.UTC(),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE sessions SET revoked_at = $3
		 WHERE user_id = $1 AND enterprise_id = $2 AND revoked_at IS NULL`,
		targetUserID, enterpriseID, now.UTC(),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// TransferRoot atomically hands root ownership from callerUserID to newRootUserID.
func (s *Store) TransferRoot(ctx context.Context, enterpriseID, callerUserID, newRootUserID string) error {
	if callerUserID == "" {
		return authstore.ErrNotRoot
	}
	if callerUserID == newRootUserID {
		return authstore.ErrSameUser
	}
	return s.transferRoot(ctx, enterpriseID, callerUserID, newRootUserID, false)
}

// ForceTransferRoot atomically hands root ownership to newRootUserID without a caller check.
func (s *Store) ForceTransferRoot(ctx context.Context, enterpriseID, newRootUserID string, allowNonMember bool) error {
	return s.transferRoot(ctx, enterpriseID, "", newRootUserID, allowNonMember)
}

func (s *Store) transferRoot(ctx context.Context, enterpriseID, callerUserID, newRootUserID string, allowNonMember bool) error {
	if newRootUserID == "" {
		return authstore.ErrNotMember
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock the enterprise row first to serialize concurrent transfers.
	var oldRootUserID string
	err = tx.QueryRow(ctx,
		`SELECT root_user_id FROM enterprises WHERE enterprise_id = $1 FOR UPDATE`,
		enterpriseID,
	).Scan(&oldRootUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return authstore.ErrEnterpriseNotFound
	}
	if err != nil {
		return err
	}

	if callerUserID != "" {
		role, err := liveMembershipRoleTx(ctx, tx, callerUserID, enterpriseID)
		if err != nil {
			if errors.Is(err, authstore.ErrNotMember) {
				return authstore.ErrNotRoot
			}
			return err
		}
		if role != authstore.RoleRoot {
			return authstore.ErrNotRoot
		}
	}

	if oldRootUserID == newRootUserID {
		return authstore.ErrSameUser
	}

	targetIsMember := true
	if _, err := liveMembershipRoleTx(ctx, tx, newRootUserID, enterpriseID); err != nil {
		if !errors.Is(err, authstore.ErrNotMember) {
			return err
		}
		if !allowNonMember {
			return authstore.ErrNotMember
		}
		targetIsMember = false
	}

	// Demote the outgoing root FIRST so PostgreSQL's per-statement unique index
	// idx_memberships_single_root never observes two live roots mid-transaction.
	if _, err := liveMembershipRoleTx(ctx, tx, oldRootUserID, enterpriseID); err == nil {
		if _, err := tx.Exec(ctx,
			`UPDATE memberships SET role = $3, updated_at = now()
			 WHERE user_id = $1 AND enterprise_id = $2`,
			oldRootUserID, enterpriseID, authstore.RoleAdmin,
		); err != nil {
			return mapSingleRootViolation(err)
		}
	} else if !errors.Is(err, authstore.ErrNotMember) {
		return err
	}

	if targetIsMember {
		if _, err := tx.Exec(ctx,
			`UPDATE memberships SET role = $3, updated_at = now()
			 WHERE user_id = $1 AND enterprise_id = $2`,
			newRootUserID, enterpriseID, authstore.RoleRoot,
		); err != nil {
			return mapSingleRootViolation(err)
		}
	} else {
		if _, err := tx.Exec(ctx,
			`INSERT INTO memberships (user_id, enterprise_id, role, created_at, updated_at, deleted_at)
			 VALUES ($1, $2, $3, now(), now(), NULL)
			 ON CONFLICT (user_id, enterprise_id)
			 DO UPDATE SET role = EXCLUDED.role, deleted_at = NULL, updated_at = now()`,
			newRootUserID, enterpriseID, authstore.RoleRoot,
		); err != nil {
			return mapSingleRootViolation(err)
		}
	}

	if _, err := tx.Exec(ctx,
		`UPDATE enterprises SET root_user_id = $2, updated_at = now() WHERE enterprise_id = $1`,
		enterpriseID, newRootUserID,
	); err != nil {
		return err
	}

	return mapSingleRootViolation(tx.Commit(ctx))
}
