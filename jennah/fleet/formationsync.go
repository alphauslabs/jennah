package fleet

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/golang/glog"
)

const (
	// formationSweepInterval is how often a leader looks for submitted formations
	// nobody is running (add-remote-mcp). It bounds how long a formation whose node
	// stopped waits past its lease, and how long a requeued one waits past its
	// delay; neither is a number a caller waiting on a tool call should feel twice.
	formationSweepInterval = 30 * time.Second

	// formationSweepBatch bounds how many owed formations one pass claims from one
	// database. The rest wait for the next pass, so a backlog drains at a bounded
	// rate rather than as a burst of model calls.
	formationSweepBatch = 16

	// formationSweepWorkers bounds how many recovered formations one leader runs at
	// once. Each holds an in-flight slot for its enterprise, so this is also a bound
	// on how much of any one enterprise's concurrency recovery can take.
	formationSweepWorkers = 4
)

// FormationSync resumes submitted formations that nobody is running: those whose
// node stopped before they finished, those requeued after a transient failure, and
// those accepted while their enterprise had no in-flight slot free.
//
// EVERY REGIONAL LEADER SWEEPS EVERY DATA-PLANE DATABASE, on ApprovalSync's terms
// rather than LifecycleSync's, and for its reasons:
//
//   - CORRECTNESS DOES NOT DEPEND ON EXCLUSIVITY. A formation is taken by a
//     compare-and-set claim, so two leaders finding the same owed row run it once;
//     the loser's claim changes nothing.
//   - AVAILABILITY MATTERS MORE. A formation whose node stopped should not wait for
//     one designated region to be healthy, and the configuration names no node
//     region as the owner of a data-plane database anyway: a deployment region and
//     a data-plane region are different vocabularies.
//   - IT IS CHEAP AT STEADY STATE. Each pass is one read per database of a
//     NULL_FILTERED index that is empty when nothing is owed.
//
// The leader gate is re-evaluated every tick, so a lost election stops the sweep
// at once. Formations already running on this node finish on their own; a node
// that stops mid-formation leaves them to the next sweep once their lease lapses.
func FormationSync(ctx context.Context, appdata *app.Data, done chan error) {
	defer func() { done <- nil }()

	if appdata.AgentStore == nil || appdata.Config.DataPlane == nil || len(appdata.Config.DataPlane.Regions) == 0 {
		glog.Infof("formations: no data plane configured; submitted-formation recovery not started")
		return
	}
	glog.Infof("formations: recovery sweep started (interval=%v batch=%d workers=%d)",
		formationSweepInterval, formationSweepBatch, formationSweepWorkers)

	tick := time.NewTicker(formationSweepInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if appdata.IsLeader.Load() != 1 || appdata.SubmittedFormations == nil {
				continue
			}
			if n := SweepFormations(ctx, appdata.AgentStore, appdata.SubmittedFormations, dataPlaneDatabases(appdata)); n > 0 {
				glog.Infof("formations: recovery resumed %d formation(s)", n)
			}
		}
	}
}

// owedLister and the resumer are what one pass needs, so the pass is testable
// against a real store without a leader, a ticker or a memory service.
type owedLister interface {
	ListOwedFormations(ctx context.Context, dbPath string, limit int) ([]agentstore.FormationRef, error)
}

// SweepFormations runs one recovery pass over dbPaths and returns how many owed
// formations it handed to the resumer. It returns once every one of them has run
// to an outcome, so a pass never overlaps the next.
func SweepFormations(ctx context.Context, store owedLister, resumer app.FormationResumer, dbPaths []string) int {
	type job struct {
		db  string
		ref agentstore.FormationRef
	}
	var jobs []job
	for _, db := range dbPaths {
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		refs, err := store.ListOwedFormations(lctx, db, formationSweepBatch)
		cancel()
		if err != nil {
			glog.Errorf("formations: list owed in %s: %v", db, err)
			continue
		}
		for _, r := range refs {
			jobs = append(jobs, job{db, r})
		}
	}
	if len(jobs) == 0 {
		return 0
	}

	work := make(chan job)
	var wg sync.WaitGroup
	for i := 0; i < formationSweepWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range work {
				resumer.ResumeFormation(j.db, j.ref)
			}
		}()
	}
	sent := 0
feed:
	for _, j := range jobs {
		select {
		case <-ctx.Done():
			break feed
		case work <- j:
			sent++
		}
	}
	close(work)
	wg.Wait()
	return sent
}

// dataPlaneDatabases lists every configured data-plane database once, in a stable
// order. Two regions sharing a database are swept once.
func dataPlaneDatabases(appdata *app.Data) []string {
	seen := map[string]bool{}
	var out []string
	for _, rc := range appdata.Config.DataPlane.Regions {
		if rc == nil || rc.Database == "" || seen[rc.Database] {
			continue
		}
		seen[rc.Database] = true
		out = append(out, rc.Database)
	}
	sort.Strings(out)
	return out
}
