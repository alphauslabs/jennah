package services

import (
	"context"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/golang/glog"
)

// ApprovalSweeper drives the two periodic approval passes: deliver what is owed,
// and materialize what has expired.
//
// It is a thin wrapper over the store plus the render-and-send path the handlers
// already use, so a message the sweep sends is identical to one the create path
// sends — same template, same scrub seam, same delivery bookkeeping. A second
// rendering path would be a second place for the token to end up somewhere it
// should not.
type ApprovalSweeper struct {
	svc *approvalService
}

// NewApprovalSweeper returns the sweeper, or nil when approvals are not configured
// on this deployment.
func NewApprovalSweeper(ctx context.Context, appdata *app.Data) *ApprovalSweeper {
	if appdata.ApprovalStore == nil {
		return nil
	}
	return &ApprovalSweeper{svc: &approvalService{ctx: ctx, appdata: appdata}}
}

// SweepResult reports one pass, for the caller's logging.
type SweepResult struct {
	Delivered int
	Expired   int
}

// deliveryBatch bounds one pass's claim. A bound rather than "everything owed":
// each claimed message is an outbound API call, so an unbounded pass on a backlog
// would hold one transaction open across hundreds of provider round trips. The
// backlog is not lost — the rows stay owed and the next tick takes the next batch.
const deliveryBatch = 100

// expiryBatch bounds the expiry pass for the same reason, though its work is much
// cheaper: it is a single Spanner write per approval and no external call.
const expiryBatch = 500

// Sweep runs both passes once.
//
// SAFE TO RUN CONCURRENTLY ON EVERY NODE, and that is a property of how work is
// claimed rather than of who is allowed to call this. Each unit of work is taken by
// a write inside the claiming transaction: a claimed delivery has DeliverAfter
// pushed forward by the claim hold, longer than sendClaims's budget, so a second
// sweeper sees it as not yet due while this pass can still be sending it; a
// materialized expiry has its sweep marker cleared in the write that flips the
// status, so a second sweeper finds nothing. There is no lock to leak — a process
// that dies mid-pass simply leaves the work to come due again when the hold ends.
//
// Errors are logged, not returned as fatal: one failing pass must not stop the
// other, and neither is load-bearing for correctness. Expiry is evaluated at read
// everywhere it matters, and an undelivered message stays owed.
func (s *ApprovalSweeper) Sweep(ctx context.Context) SweepResult {
	var out SweepResult

	claims, err := s.svc.appdata.ApprovalStore.ClaimDeliveries(ctx, deliveryBatch)
	if err != nil {
		glog.Errorf("approvals sweep: claim deliveries: %v", err)
	} else if len(claims) > 0 {
		// sendClaims records each outcome — delivered, transiently failed (comes due
		// again after backoff), or terminally failed with the provider's reason
		// retained for an operator to act on — and releases what its send budget
		// did not reach.
		out.Delivered = s.svc.sendClaims(ctx, claims)
	}

	n, err := s.svc.appdata.ApprovalStore.ClaimExpiries(ctx, expiryBatch)
	if err != nil {
		glog.Errorf("approvals sweep: claim expiries: %v", err)
	} else {
		out.Expired = n
	}
	return out
}
