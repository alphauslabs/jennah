package app

import "testing"

// The sweep owner designation exists because leadership is PER-REGION (the hedge
// lock name is suffixed with the deployment region), so "leader" alone would mean N
// sweepers on an N-region fleet. These tests pin the three things that would each
// silently disable or duplicate the sweep.

func TestShouldRunReconcileSweep(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		running    string
		want       bool
	}{
		{name: "owner matches", configured: "us-central1", running: "us-central1", want: true},
		{name: "another region skips", configured: "us-central1", running: "asia-northeast1", want: false},

		// Empty configured value means the sweep does not run ANYWHERE. The
		// alternative — treating empty as "every leader sweeps" — is the fan-out this
		// designation exists to prevent, and it would appear only once a second region
		// was deployed.
		{name: "unset owner runs nowhere", configured: "", running: "us-central1", want: false},

		// A node that cannot determine its own region must not assume it is the owner.
		// GetRegion fails off-GCE, so this is the local/dev case, and a dev box
		// deciding it owns a production sweep is not a hypothetical worth allowing.
		{name: "unknown running region never owns", configured: "us-central1", running: "", want: false},
		{name: "both empty", configured: "", running: "", want: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := &Config{ControlPlane: &ControlPlaneConfig{ReconcileDeploymentRegion: c.configured}}
			if got := cfg.ShouldRunReconcileSweep(c.running); got != c.want {
				t.Errorf("ShouldRunReconcileSweep(%q) with owner %q = %v, want %v",
					c.running, c.configured, got, c.want)
			}
		})
	}
}

// Nil-safe like MainDB: a config with no controlPlane block must answer "not
// configured" rather than panic, because that is the shape every other accessor on
// this block already has.
func TestShouldRunReconcileSweepNilControlPlane(t *testing.T) {
	cfg := &Config{}
	if cfg.ReconcileDeploymentRegion() != "" {
		t.Error("ReconcileDeploymentRegion on a nil controlPlane block is not empty")
	}
	if cfg.ShouldRunReconcileSweep("us-central1") {
		t.Error("a config with no controlPlane block claimed sweep ownership")
	}
	if err := cfg.ValidateReconcileDeploymentRegion(); err != nil {
		t.Errorf("validating an absent value errored: %v", err)
	}
}

// The likely misconfiguration, and the reason it is worth catching by shape: the two
// region vocabularies look alike, and putting a Jennah region id here would match no
// deployment, so the sweep would never run and nothing would appear wrong.
func TestValidateReconcileDeploymentRegionRejectsJennahIDs(t *testing.T) {
	jennahIDs := []string{"us-east-1", "eu-west-1", "ap-northeast-1"}
	for _, id := range jennahIDs {
		cfg := &Config{ControlPlane: &ControlPlaneConfig{ReconcileDeploymentRegion: id}}
		if err := cfg.ValidateReconcileDeploymentRegion(); err == nil {
			t.Errorf("%q is a Jennah region id and was accepted as a deployment region", id)
		}
	}

	// Real GCE regions must pass. These are the values instance metadata actually
	// yields, and note that us-central1 does NOT satisfy the Jennah id shape — that
	// non-overlap is what makes the check possible.
	gceRegions := []string{"us-central1", "asia-northeast1", "europe-west4", "us-east5"}
	for _, r := range gceRegions {
		cfg := &Config{ControlPlane: &ControlPlaneConfig{ReconcileDeploymentRegion: r}}
		if err := cfg.ValidateReconcileDeploymentRegion(); err != nil {
			t.Errorf("GCE region %q was rejected: %v", r, err)
		}
	}
}
