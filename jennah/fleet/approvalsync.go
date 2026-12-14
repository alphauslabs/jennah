package fleet

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/jennah/services"
	"github.com/golang/glog"
)

// approvalSweepInterval is how often a leader runs the approval passes.
//
// PACED BY THE DELIVERY PASS, not the expiry one. The inline send on the create
// path is what gets an approver their mail in about a second; this loop exists for
// what that attempt missed — a transient provider failure, or a process that died
// between commit and send. Thirty seconds bounds how long a crashed creation's
// notification waits, which is the number a human would notice, while the first
// retry backoff (30s) means a sweep rarely finds the same row twice in a row.
//
// The expiry pass is cheap and could run far less often: nothing depends on it,
// since expiry is evaluated at read everywhere it matters. It rides the same ticker
// because two tickers for one sweep is more machinery than the saving is worth.
const approvalSweepInterval = 30 * time.Second

// ApprovalSync drives the approval delivery and expiry passes on the leader.
//
// ONE GATE, NOT TWO, and the difference from LifecycleSync is deliberate.
//
// That sweep gates on leadership AND the reconcileDeploymentRegion designation,
// because it issues schema changes against SHARED data-plane databases and N
// regional leaders would multiply that traffic N-fold against the real Spanner
// bound. This sweep does nothing of the kind: it reads two NULL_FILTERED indexes
// that are empty at steady state, and it writes to MainDB.
//
// Leaving it at N leaders is therefore not laziness but the better trade:
//
//   - CORRECTNESS DOES NOT DEPEND ON EXCLUSIVITY. Each unit of work is claimed by
//     the same conditional write that completes or reschedules it, so two sweepers
//     racing produce one send and one materialization, not two.
//   - AVAILABILITY MATTERS MORE HERE. A stranded teardown can wait for the
//     designated region to come back; a human waiting to be asked a question should
//     not. With the designation, one region's outage would stop all approval mail
//     fleet-wide — and fail-closed expiry would then convert that outage into
//     denials of requests nobody ever saw.
//
// The leader gate remains because N is a small number and N × instances is not:
// without it every instance in every MIG would scan the same indexes every tick.
//
// The gate is re-evaluated every tick rather than captured, so a lost election takes
// effect immediately rather than at the next restart.
func ApprovalSync(ctx context.Context, appdata *app.Data, done chan error) {
	defer func() { done <- nil }()

	sweeper := services.NewApprovalSweeper(ctx, appdata)
	if sweeper == nil {
		glog.Infof("approvals: not configured; delivery and expiry sweep not started")
		return
	}
	glog.Infof("approvals: sweep started (interval=%v, sender=%s)",
		approvalSweepInterval, appdata.Mailer.Name())

	tick := time.NewTicker(approvalSweepInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if appdata.IsLeader.Load() != 1 {
				continue
			}
			res := sweeper.Sweep(ctx)
			// Logged only when there was work. At steady state both indexes are
			// empty, so a quiet sweep should be quiet in the logs too — a line every
			// 30 seconds saying "nothing to do" is how a real signal gets buried.
			if res.Delivered > 0 || res.Expired > 0 {
				glog.Infof("approvals: sweep delivered=%d expired=%d", res.Delivered, res.Expired)
			}
		}
	}
}
