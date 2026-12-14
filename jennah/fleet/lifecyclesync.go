package fleet

import (
	"context"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/byomodel"
	"github.com/alphauslabs/jennah/pkg/cognition"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
	"github.com/alphauslabs/jennah/pkg/reconcile"
	"github.com/golang/glog"
)

// sweepInterval is how often the designated node reconciles every configured scope.
//
// A SMALL MULTIPLE OF THE BUDGET. An intent becomes overdue after
// lifecycle.DefaultBudget, so sweeping much faster than that finds nothing new and
// just re-reads the directory; sweeping much slower leaves stranded work sitting for
// no reason. Twice the budget means a stranded teardown is picked up within roughly
// two to three times the budget of the failure — minutes, not hours — while the sweep
// itself runs a handful of times an hour.
//
// It is a constant because no contract depends on it: the deadline recorded on each
// intent is what defines "overdue", and this only governs how promptly someone looks.
const sweepInterval = 2 * lifecycle.DefaultBudget

// shouldSweep is the per-tick decision: this node must be the leader of its MIG AND the
// node designated to run the sweep for the fleet.
//
// One function rather than an inline conjunction so the loop and its test cannot drift on
// which conditions are required — the whole risk with a two-part gate is that one half
// quietly stops being checked, and that would be silent (the sweep still works, it just
// runs N or N×M times).
// ShouldSweep is the per-tick decision: this node must be the leader of its MIG
// AND the node designated to run the sweep for the fleet.
func ShouldSweep(appdata *app.Data) bool {
	if appdata.IsLeader.Load() != 1 {
		return false
	}
	return appdata.Config.ShouldRunReconcileSweep(appdata.Region)
}

func shouldSweep(appdata *app.Data) bool { return ShouldSweep(appdata) }

// LifecycleSync drives the lifecycle reconciliation sweep on a schedule.
//
// WHY THIS EXISTS RATHER THAN JUST THE SUBCOMMAND. The change this belongs to promises
// that a teardown which stops is finished "whether or not anyone retries it". An
// operator-only sweep would swap *depends on a tenant retry* for *depends on a human
// noticing*, which is the same defect one level up. This loop is the mechanism; the
// subcommand is the audit and the escape hatch.
//
// TWO GATES, AND BOTH ARE NECESSARY.
//
//   - IsLeader stops every instance in a MIG from sweeping at once.
//   - The reconcileDeploymentRegion designation stops every REGION's leader from
//     sweeping at once. This is the non-obvious half: the hedge lock name is suffixed
//     with the deployment region (see subcmds/run.go), so leadership is per-region and
//     an N-region fleet has N simultaneous leaders. Leadership alone would therefore
//     multiply the sweep by the region count, and since the configured scope list is
//     fleet-uniform, all N would sweep the same databases.
//
// Overlap would not corrupt anything — the journal's Claim is a compare-and-set, so two
// sweepers cannot drive one intent — but it would multiply schema-change traffic against
// shared data-plane databases, and schema-change throughput is the real Spanner bound
// those databases are packed against.
//
// BOTH GATES ARE RE-EVALUATED EVERY TICK, never captured. A lost election or a config
// change that moves the designation takes effect on the next tick rather than at the
// next restart.
func LifecycleSync(ctx context.Context, appdata *app.Data, done chan error) {
	defer func() { done <- nil }()

	// The dataset half runs only with the datastore configured; the enterprise-erasure
	// half (add-free-tier) runs regardless, since dormancy erasure spans the agent
	// plane too. One sweep, one journal: an erasure intent is finished here like any
	// other kind's.
	datasets := appdata.DatasetStore != nil && appdata.Config.Datastore != nil
	scopes := appdata.Config.DataPlaneDatabases()
	if !datasets {
		glog.Infof("lifecycle: application datastore not configured; only enterprise erasures will be reconciled")
	} else if len(scopes) == 0 {
		glog.Infof("lifecycle: no data-plane databases configured; only enterprise erasures will be reconciled")
		datasets = false
	}
	reconcileHooks := appdata.Extensions.ReconcileHooks()
	if !datasets && len(reconcileHooks) == 0 {
		glog.Infof("lifecycle: nothing to reconcile; sweep not started")
		return
	}

	// The ownership decision is logged on EVERY node, owner or not. An unset or mistyped
	// designation disables the sweep fleet-wide, and it would do so silently — which is
	// exactly the shape of defect this sweep exists to fix. Saying it out loud on each
	// node means a misconfiguration is visible in any instance's logs rather than
	// inferable only from the absence of sweep lines somewhere else.
	owner := appdata.Config.ReconcileDeploymentRegion()
	switch {
	case owner == "":
		glog.Warningf("lifecycle: controlPlane.reconcileDeploymentRegion is NOT SET, so the " +
			"reconciliation sweep will not run on any node; stranded teardowns will need " +
			"`jennah reconcile --repair` by hand. Set it to the deployment region whose leader should sweep.")
		return
	case appdata.Region == "":
		glog.Warningf("lifecycle: this node cannot determine its own deployment region, so it will "+
			"never claim ownership of the sweep (owner=%s); reconciliation is inactive here", owner)
		return
	default:
		glog.Infof("lifecycle: reconciliation sweep owner=%s; this node runs in %s (owner=%v), scopes=%d, interval=%v",
			owner, appdata.Region, appdata.Config.ShouldRunReconcileSweep(appdata.Region), len(scopes), sweepInterval)
	}

	var sweeper *reconcile.Sweeper
	if datasets && appdata.SpannerClient != nil {
		if spDS, ok := appdata.DatasetStore.(*dsstore.Store); ok {
			sweeper = reconcile.New(appdata.SpannerClient, spDS, appdata.DataPlaneClient)
		}
	}
	tick := time.NewTicker(sweepInterval)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			// Re-checked here, not hoisted: leadership changes underneath a running
			// process, and the designation can move without one.
			if !shouldSweep(appdata) {
				continue
			}
			// Repair mode. The subcommand defaults to report-only because an operator
			// pointing a tool at production should have to ask for destructive work;
			// this loop's entire purpose is to finish what is already stuck, and a
			// scheduled job that only ever reported would leave the promise unkept.
			if sweeper != nil {
				results := sweeper.SweepAll(ctx, scopes, true)
				failed := 0
				for _, r := range results {
					if r.Err != nil {
						failed++
					}
				}
				if failed > 0 {
					glog.Errorf("lifecycle: sweep finished with %d of %d scope(s) unchecked", failed, len(results))
				}
			}
			now := time.Now()
			for _, hook := range appdata.Extensions.ReconcileHooks() {
				if err := hook.Reconcile(ctx, now); err != nil {
					glog.Errorf("lifecycle: reconcile hook %s: %v", hook.Name(), err)
				}
			}
			sweepFormationKeys(ctx, appdata, now)
		}
	}
}

// keySweeper is the part of the BYO model source that sweeps stored Claude API
// keys (add-byo-anthropic-formation-model, design D3).
type keySweeper interface {
	SweepAnthropicKeys(ctx context.Context, named map[string]string, now time.Time) (byomodel.KeySweep, error)
}

// sweepFormationKeys removes stored Claude API keys no live model names: what a
// set, remove or enterprise deletion that stopped before its cleanup left behind.
//
// It runs only on a complete listing of the rows. A failed listing skips the
// sweep, because the sweep destroys a key BECAUSE no row names it, and a partial
// listing would destroy keys in use.
func sweepFormationKeys(ctx context.Context, appdata *app.Data, now time.Time) {
	src := appdata.BYOFormationModels
	if src == nil || appdata.AuthStore == nil || !src.Configured(cognition.ProviderAnthropic) {
		return
	}
	sw, ok := src.(keySweeper)
	if !ok {
		return
	}
	named, err := appdata.AuthStore.AnthropicFormationKeys(ctx)
	if err != nil {
		glog.Errorf("lifecycle: formation key sweep skipped: %v", err)
		return
	}
	res, err := sw.SweepAnthropicKeys(ctx, named, now)
	if err != nil {
		glog.Errorf("lifecycle: formation key sweep: %v", err)
	}
	if res.DestroyedVersions > 0 || res.DeletedSecrets > 0 {
		glog.Infof("lifecycle: formation key sweep destroyed %d unnamed key version(s) and deleted %d unnamed secret(s)",
			res.DestroyedVersions, res.DeletedSecrets)
	}
}
