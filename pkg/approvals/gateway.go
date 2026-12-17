package approvals

import (
	"context"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// GatewayRequestKeyPrefix starts the request key of every approval the gateway
// creates for a held call. No other caller may use it.
const GatewayRequestKeyPrefix = "jennah-gateway/"

// FromGateway reports whether the gateway created a for a held call. Such an
// approval admits only that call.
func (a *Approval) FromGateway() bool {
	return strings.HasPrefix(a.RequestKey, GatewayRequestKeyPrefix)
}

// GatewayApproval is an approval the gateway created, without its approvers and
// decisions.
type GatewayApproval struct {
	*Approval
	// UsedAt is when it admitted its call. Zero when it has not.
	UsedAt time.Time
}

// LatestByGatewayAction implements Backend.
func (s *Store) LatestByGatewayAction(ctx context.Context, enterpriseID, digest string) (*GatewayApproval, error) {
	iter := s.sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT ` + approvalColumns + `, GatewayUsedAt FROM Approvals
		      WHERE EnterpriseId = @ent AND GatewayActionDigest = @digest
		      ORDER BY CreatedAt DESC, ApprovalId DESC LIMIT 1`,
		Params: map[string]any{"ent": enterpriseID, "digest": digest},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err == iterator.Done {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var usedAt spanner.NullTime
	a, err := scanApproval(row, &usedAt)
	if err != nil {
		return nil, err
	}
	return &GatewayApproval{Approval: a, UsedAt: nullTime(usedAt)}, nil
}

// UseGatewayApproval implements Backend.
func (s *Store) UseGatewayApproval(ctx context.Context, enterpriseID, approvalID, digest string) error {
	now := s.clock()
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		iter := txn.Query(ctx, spanner.Statement{
			SQL: `SELECT Status, ExpiresAt, GatewayUsedAt FROM Approvals
			      WHERE EnterpriseId = @ent AND ApprovalId = @id AND GatewayActionDigest = @digest`,
			Params: map[string]any{"ent": enterpriseID, "id": approvalID, "digest": digest},
		})
		defer iter.Stop()
		row, err := iter.Next()
		if err == iterator.Done {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		var (
			status    string
			expiresAt time.Time
			usedAt    spanner.NullTime
		)
		if err := row.Columns(&status, &expiresAt, &usedAt); err != nil {
			return err
		}
		if err := CheckGatewayUse(status, expiresAt, nullTime(usedAt), now); err != nil {
			return err
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.UpdateMap("Approvals", map[string]any{
			"EnterpriseId":  enterpriseID,
			"ApprovalId":    approvalID,
			"GatewayUsedAt": now,
		})})
	})
	return err
}

// CheckGatewayUse reports why an approval cannot admit a call now, or nil.
func CheckGatewayUse(status string, expiresAt, usedAt, now time.Time) error {
	switch {
	case !usedAt.IsZero():
		return ErrAlreadyUsed
	case status != StatusApproved || !now.Before(expiresAt):
		return ErrNotApproved
	}
	return nil
}
