package approvals

import (
	"context"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// CountPending returns how many of the enterprise's approvals are still awaiting an
// answer, for the outstanding-approvals ceiling.
//
// IT COUNTS EFFECTIVE PENDING, not the stored column. An approval past its deadline
// is terminal from that instant, so counting stored PENDING would hold a slot
// against the ceiling until a sweep happened to run — which would turn a background
// pass into a thing the create path's correctness depends on, exactly what the
// expiry design avoids everywhere else.
func (s *Store) CountPending(ctx context.Context, enterpriseID string) (int64, error) {
	txn := s.snapshot()
	defer txn.Close()

	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM Approvals
		      WHERE EnterpriseId = @ent AND Status = @pending AND ExpiresAt > @now`,
		Params: map[string]any{"ent": enterpriseID, "pending": StatusPending, "now": s.clock()},
	})
	defer iter.Stop()

	row, err := iter.Next()
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// DeleteEnterprise removes every approval row the enterprise owns, for the
// dormancy erasure (add-free-tier). Idempotent: deleting nothing is not an error.
// ApprovalTokens is keyed by token hash, so it is reached through its enterprise
// index; the other tables lead with EnterpriseId. ApprovalSends is left to its own
// 45-day retention, like the other usage records.
func (s *Store) DeleteEnterprise(ctx context.Context, enterpriseID string) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		for _, stmt := range []string{
			`DELETE FROM ApprovalTokens WHERE EnterpriseId = @ent`,
			`DELETE FROM ApprovalDecisions WHERE EnterpriseId = @ent`,
			`DELETE FROM ApprovalApprovers WHERE EnterpriseId = @ent`,
			`DELETE FROM Approvals WHERE EnterpriseId = @ent`,
			`DELETE FROM ApproverAllowlist WHERE EnterpriseId = @ent`,
		} {
			if _, err := txn.Update(ctx, spanner.Statement{SQL: stmt, Params: map[string]any{"ent": enterpriseID}}); err != nil {
				return err
			}
		}
		return nil
	})
	return err
}

// CountNotificationsThisMonth returns how many approval messages the enterprise
// has had sent since the start of the current UTC month, with or without a
// decision link.
//
// ONE SEND ROW IS ONE MESSAGE (add-free-tier, design D6e). A row is written in the
// transaction that claims each send: the creation for the first message, the
// delivery claim for every retry and resend. An earlier version counted
// ApprovalTokens, which missed every message of an approval requiring an
// authenticated decider, since those mint no token; that made the ceiling evadable
// by one request flag, which mattered once Free enforced it.
//
// The month boundary is UTC, matching every other timestamp the platform reasons
// about, and it is a calendar month rather than a rolling window because that is
// what a customer reading a plan limit expects.
func (s *Store) CountNotificationsThisMonth(ctx context.Context, enterpriseID string) (int64, error) {
	now := s.clock().UTC()
	monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	txn := s.snapshot()
	defer txn.Close()

	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT COUNT(*) FROM ApprovalSends
		      WHERE EnterpriseId = @ent AND SentAt >= @since`,
		Params: map[string]any{"ent": enterpriseID, "since": monthStart},
	})
	defer iter.Stop()

	row, err := iter.Next()
	if err != nil {
		if err == iterator.Done {
			return 0, nil
		}
		return 0, err
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		return 0, err
	}
	return n, nil
}
