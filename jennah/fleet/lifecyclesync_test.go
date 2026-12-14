package fleet

import (
	"testing"
	"time"

	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/lifecycle"
)

// The sweep's two gates, tested independently.
//
// Together they are the only thing preventing a fleet-sized herd of DDL against shared
// data-plane databases, and each covers a case the other does not:
//
//   - leadership stops every instance in one MIG from sweeping;
//   - the deployment-region designation stops every REGION's leader from sweeping,
//     because the hedge lock name is suffixed with the region so an N-region fleet has N
//     simultaneous leaders.
//
// Missing either gate is silent — the sweep still works, it just runs N or N×M times —
// so the composition is asserted rather than left to the loop's shape.

func gateFixture(owner, running string, leader bool) *app.Data {
	d := &app.Data{
		Region: running,
		Config: app.Config{ControlPlane: &app.ControlPlaneConfig{ReconcileDeploymentRegion: owner}},
	}
	if leader {
		d.IsLeader.Store(1)
	}
	return d
}

func TestSweepGateRequiresBothLeadershipAndDesignation(t *testing.T) {
	cases := []struct {
		name    string
		owner   string
		running string
		leader  bool
		want    bool
	}{
		{name: "designated leader sweeps", owner: "us-central1", running: "us-central1", leader: true, want: true},

		// A follower in the designated region must not sweep: that is the within-MIG
		// fan-out leadership exists to prevent.
		{name: "non-leader in the owning region", owner: "us-central1", running: "us-central1", leader: false, want: false},

		// THE case the designation adds. This node IS a leader — of its own region — and
		// must still skip, or an N-region fleet sweeps N times over the same scopes.
		{name: "leader in a non-owning region", owner: "us-central1", running: "asia-northeast1", leader: true, want: false},

		{name: "neither", owner: "us-central1", running: "asia-northeast1", leader: false, want: false},

		// Unset designation means nowhere, even for a leader — not "everyone".
		{name: "leader with no designation", owner: "", running: "us-central1", leader: true, want: false},

		// A node that cannot determine its region never owns anything.
		{name: "leader with unknown region", owner: "us-central1", running: "", leader: true, want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := shouldSweep(gateFixture(c.owner, c.running, c.leader)); got != c.want {
				t.Errorf("gate(owner=%q running=%q leader=%v) = %v, want %v",
					c.owner, c.running, c.leader, got, c.want)
			}
		})
	}
}

// Both conditions are re-read on every tick, never captured. A lost election or a moved
// designation has to take effect without a restart, so the gate must be a function of
// current state rather than a value computed once at startup.
func TestSweepGateFollowsStateChanges(t *testing.T) {
	d := gateFixture("us-central1", "us-central1", true)
	if !shouldSweep(d) {
		t.Fatal("fixture should start as the designated leader")
	}

	// Leadership lost mid-flight.
	d.IsLeader.Store(0)
	if shouldSweep(d) {
		t.Error("still sweeping after losing leadership; the gate was captured, not re-read")
	}
	d.IsLeader.Store(1)
	if !shouldSweep(d) {
		t.Error("not sweeping after regaining leadership")
	}

	// Designation moved to another region while this node stayed leader of its own.
	d.Config.ControlPlane.ReconcileDeploymentRegion = "asia-northeast1"
	if shouldSweep(d) {
		t.Error("still sweeping after the designation moved away; the designation was captured, not re-read")
	}
}

// The interval is derived from the budget rather than being an independent magic number,
// so tightening one cannot silently outpace the other. Sweeping faster than the budget
// finds nothing new; much slower leaves stranded work sitting.
func TestSweepIntervalIsAMultipleOfTheBudget(t *testing.T) {
	if sweepInterval <= lifecycle.DefaultBudget {
		t.Errorf("sweepInterval %v is not longer than the budget %v; the sweep would re-scan for work that cannot yet be overdue",
			sweepInterval, lifecycle.DefaultBudget)
	}
	if sweepInterval > 4*lifecycle.DefaultBudget {
		t.Errorf("sweepInterval %v is more than 4x the budget %v; stranded work would sit for too long",
			sweepInterval, lifecycle.DefaultBudget)
	}
	if sweepInterval > time.Hour {
		t.Errorf("sweepInterval %v exceeds an hour; recovery latency should be minutes", sweepInterval)
	}
}
