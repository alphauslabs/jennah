package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/alphauslabs/jennah/pkg/approvals"
	"github.com/jackc/pgx/v5"
)

// LatestByGatewayAction implements approvals.Backend.
func (s *Store) LatestByGatewayAction(ctx context.Context, enterpriseID, digest string) (*approvals.GatewayApproval, error) {
	var usedAt sql.NullTime
	a, err := scanApproval(s.pool.QueryRow(ctx,
		`SELECT `+approvalSelectColumns+`, gateway_used_at
		 FROM approvals
		 WHERE enterprise_id = $1 AND gateway_action_digest = $2
		 ORDER BY created_at DESC, approval_id DESC LIMIT 1`,
		enterpriseID, digest,
	), &usedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &approvals.GatewayApproval{Approval: a, UsedAt: timeVal(usedAt)}, nil
}

// UseGatewayApproval implements approvals.Backend. The row lock is what lets one
// of several concurrent uses through.
func (s *Store) UseGatewayApproval(ctx context.Context, enterpriseID, approvalID, digest string) error {
	now := s.clock().UTC()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		status    string
		expiresAt time.Time
		usedAt    sql.NullTime
	)
	err = tx.QueryRow(ctx,
		`SELECT status, expires_at, gateway_used_at FROM approvals
		 WHERE enterprise_id = $1 AND approval_id = $2 AND gateway_action_digest = $3
		 FOR UPDATE`,
		enterpriseID, approvalID, digest,
	).Scan(&status, &expiresAt, &usedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return approvals.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := approvals.CheckGatewayUse(status, expiresAt, timeVal(usedAt), now); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE approvals SET gateway_used_at = $3 WHERE enterprise_id = $1 AND approval_id = $2`,
		enterpriseID, approvalID, now,
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
