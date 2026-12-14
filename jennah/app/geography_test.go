package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goccy/go-yaml"
)

// TestGeographyValid covers the three legal values, the tolerated empty, and a typo.
func TestGeographyValid(t *testing.T) {
	for _, g := range Geographies() {
		if !g.Valid() {
			t.Errorf("%q should be valid", g)
		}
	}
	if !Geography("").Valid() {
		t.Error(`"" should be valid (undeclared)`)
	}
	for _, bad := range []Geography{"multiregion", "single_region", "SINGLE-REGION", "regional"} {
		if bad.Valid() {
			t.Errorf("%q should NOT be valid", bad)
		}
	}
}

// TestValidateGeographies is the regression guard for the conflict case: the same
// place declaring different geographies in the two blocks has no value the merged
// public listing could correctly publish, so it must fail at startup.
func TestValidateGeographies(t *testing.T) {
	cfg := func(region, location Geography) *Config {
		return &Config{
			DataPlane: &DataPlaneConfig{Regions: map[string]*RegionConfig{
				"us-central-1": {Geography: region},
			}},
			Datastore: &DatastoreConfig{Locations: map[string]*LocationEntry{
				"us-central-1": {Geography: location},
			}},
		}
	}

	// Agreement is fine.
	if err := cfg(GeographySingleRegion, GeographySingleRegion).ValidateGeographies(); err != nil {
		t.Fatalf("agreeing config rejected: %v", err)
	}
	// One side undeclared is incomplete, not contradictory.
	if err := cfg(GeographyMultiRegion, "").ValidateGeographies(); err != nil {
		t.Fatalf("half-declared config rejected: %v", err)
	}
	if err := cfg("", GeographyMultiRegion).ValidateGeographies(); err != nil {
		t.Fatalf("half-declared config (other side) rejected: %v", err)
	}
	// A genuine disagreement must fail.
	if err := cfg(GeographySingleRegion, GeographyMultiRegion).ValidateGeographies(); err == nil {
		t.Fatal("conflicting geographies accepted; want an error")
	}
	// An invalid value must fail from either block.
	if err := cfg("regional", GeographySingleRegion).ValidateGeographies(); err == nil {
		t.Fatal("invalid dataPlane geography accepted")
	}
	if err := cfg(GeographySingleRegion, "regional").ValidateGeographies(); err == nil {
		t.Fatal("invalid datastore geography accepted")
	}
	// Nil blocks must not panic.
	if err := (&Config{}).ValidateGeographies(); err != nil {
		t.Fatalf("empty config rejected: %v", err)
	}
	if err := (&Config{DataPlane: &DataPlaneConfig{Regions: map[string]*RegionConfig{"x": nil}}}).ValidateGeographies(); err != nil {
		t.Fatalf("nil region entry rejected: %v", err)
	}
}

// TestLiveConfigGeographies is a self-check on the shipped config.yaml: it must
// pass its own validation, so a bad edit fails the suite rather than the server.
func TestLiveConfigGeographies(t *testing.T) {
	c := liveConfigForTest(t)
	if err := c.ValidateGeographies(); err != nil {
		t.Fatalf("config.yaml fails geography validation: %v", err)
	}
	// Every declared place should say what it is; an undeclared one publishes as
	// unspecified and loses the trade statement the create form needs.
	if c.Datastore != nil {
		for id, le := range c.Datastore.Locations {
			if le != nil && le.Geography == "" {
				t.Errorf("datastore.locations[%s] declares no geography", id)
			}
		}
	}
}

// liveConfigForTest loads the repo's shipped config.yaml.
func liveConfigForTest(t *testing.T) *Config {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "config.yaml"))
	if err != nil {
		t.Skipf("config.yaml not readable: %v", err)
	}
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		t.Fatalf("config.yaml does not parse: %v", err)
	}
	return &c
}
