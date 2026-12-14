package app

import "testing"

// rerankCfg builds a one-region data-plane config for the reranking residency
// checks, mirroring genCfg so the two suites test the same shape of mistake.
func rerankCfg(embLoc, rerankLoc, rerankEndpoint string) *Config {
	return &Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*RegionConfig{
			"ap-northeast-1": {
				Database:          "projects/p/instances/i/databases/d",
				EmbeddingLocation: embLoc,
				RerankerLocation:  rerankLoc,
				RerankerEndpoint:  rerankEndpoint,
			},
		},
	}}
}

const (
	globalRanker = "//discoveryengine.googleapis.com/projects/p/locations/global/rankingConfigs/default_ranking_config"
	tokyoRanker  = "//discoveryengine.googleapis.com/projects/p/locations/asia-northeast1/rankingConfigs/default_ranking_config"
	iowaRanker   = "//discoveryengine.googleapis.com/projects/p/locations/us-central1/rankingConfigs/default_ranking_config"
)

// TestValidateRerankerEndpoints is the regression guard for a reranking call that
// runs somewhere its region never declared. Reranking sends stored chunk CONTENT to
// the endpoint, and the ranking it returns looks correct whichever region scored
// it, so startup is the only place the mistake is visible.
func TestValidateRerankerEndpoints(t *testing.T) {
	// The expected production shape: a declared global endpoint. Global is what the
	// Ranking API publishes, and declaring it is how an operator gives up region
	// pinning on purpose.
	if err := rerankCfg("asia-northeast1", "global", globalRanker).ValidateRerankerEndpoints(); err != nil {
		t.Errorf("a declared global reranker should be accepted: %v", err)
	}

	// A region that reranks in its own region is equally fine, if one ever exists.
	if err := rerankCfg("asia-northeast1", "asia-northeast1", tokyoRanker).ValidateRerankerEndpoints(); err != nil {
		t.Errorf("a matching regional reranker should be accepted: %v", err)
	}

	// No endpoint at all: valid and silent. Reranking is refused in that region,
	// which is the designed outcome, not a misconfiguration.
	if err := rerankCfg("asia-northeast1", "", "").ValidateRerankerEndpoints(); err != nil {
		t.Errorf("a region with no reranker should be valid: %v", err)
	}

	// An endpoint with no declared location. The declaration is what makes the
	// residency intent auditable; a pasted path must not define its own.
	if err := rerankCfg("asia-northeast1", "", globalRanker).ValidateRerankerEndpoints(); err == nil {
		t.Error("an endpoint with no rerankerLocation should be refused")
	}

	// The copy-paste case, and the one that actually exports data: the path names a
	// different region from the declaration.
	if err := rerankCfg("asia-northeast1", "asia-northeast1", iowaRanker).ValidateRerankerEndpoints(); err == nil {
		t.Error("an endpoint naming another region should be refused")
	}

	// Global declared, regional path: refused. Choosing global has to be said in
	// BOTH places, so a regional endpoint cannot masquerade as a global one.
	if err := rerankCfg("asia-northeast1", "global", tokyoRanker).ValidateRerankerEndpoints(); err == nil {
		t.Error("a regional endpoint declared as global should be refused")
	}

	// The reverse: a global path cannot pass itself off as regional either.
	if err := rerankCfg("asia-northeast1", "asia-northeast1", globalRanker).ValidateRerankerEndpoints(); err == nil {
		t.Error("a global endpoint declared as regional should be refused")
	}

	// Declared reranking region disagreeing with the embedding region. Both name
	// this region's own cloud region, so a disagreement means one was edited against
	// the wrong region.
	if err := rerankCfg("us-central1", "asia-northeast1", tokyoRanker).ValidateRerankerEndpoints(); err == nil {
		t.Error("a reranker region disagreeing with the embedding region should be refused")
	}

	// An undeclared embedding location is an incomplete config, not a contradiction.
	if err := rerankCfg("", "asia-northeast1", tokyoRanker).ValidateRerankerEndpoints(); err != nil {
		t.Errorf("an undeclared embedding location should not fail the cross-check: %v", err)
	}

	// No data plane at all.
	if err := (&Config{}).ValidateRerankerEndpoints(); err != nil {
		t.Errorf("a config with no dataPlane should be valid: %v", err)
	}
}

// TestRerankerConfigured is the "refuse, never borrow" rule at the config layer:
// the only region that can rerank is one that configured a reranker itself.
func TestRerankerConfigured(t *testing.T) {
	c := &Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*RegionConfig{
			"ap-northeast-1": {RerankerLocation: "global", RerankerEndpoint: globalRanker},
			"us-central-1":   {}, // deliberately unconfigured
		},
	}}
	if !c.DataPlane.Regions["ap-northeast-1"].RerankerConfigured() {
		t.Error("the configured region should report reranking available")
	}
	if c.DataPlane.Regions["us-central-1"].RerankerConfigured() {
		t.Error("an unconfigured region must NOT report reranking available; it refuses rather than borrowing")
	}
	// A nil region is not a configured one either, so a lookup miss cannot resolve
	// into some other region's endpoint.
	if c.DataPlane.Regions["nope"].RerankerConfigured() {
		t.Error("an absent region must not report reranking available")
	}
	if err := c.ValidateRerankerEndpoints(); err != nil {
		t.Errorf("one configured and one unconfigured region is a valid config: %v", err)
	}
}

// TestLiveConfigRerankerEndpoints is a self-check on the shipped config.yaml, so a
// bad edit fails the suite rather than the server.
//
// It deliberately does NOT assert that every region has a reranker, which is where
// it differs from the generative sibling. Formation's launch decision was that
// every region can form; reranking's is the opposite by default, because the stage
// is off unless a caller opts in and unconfigured regions are expected to refuse.
// What it asserts is the invariant that holds either way: a region that configures
// an endpoint declares where it runs.
func TestLiveConfigRerankerEndpoints(t *testing.T) {
	c := liveConfigForTest(t)
	if err := c.ValidateRerankerEndpoints(); err != nil {
		t.Fatalf("config.yaml fails reranker validation: %v", err)
	}
	if c.DataPlane == nil {
		t.Skip("no dataPlane block")
	}
	for _, id := range c.DataPlane.RegionIDs() {
		rc := c.DataPlane.Regions[id]
		if !rc.RerankerConfigured() {
			continue
		}
		if rc.RerankerLocation == "" {
			t.Errorf("dataPlane.regions[%s] configures a reranker with no declared location", id)
		}
	}
}

// TestRerankerModelOrDefault: the model is a quality and cost choice, not a
// residency one, so it defaults rather than being required.
func TestRerankerModelOrDefault(t *testing.T) {
	if got := (&RegionConfig{}).RerankerModelOrDefault(); got != DefaultRerankerModel {
		t.Errorf("unset model = %q, want %q", got, DefaultRerankerModel)
	}
	if got := (&RegionConfig{RerankerModel: "  "}).RerankerModelOrDefault(); got != DefaultRerankerModel {
		t.Errorf("blank model = %q, want the default", got)
	}
	if got := (&RegionConfig{RerankerModel: "semantic-ranker-fast-004"}).RerankerModelOrDefault(); got != "semantic-ranker-fast-004" {
		t.Errorf("explicit model = %q, want it honoured", got)
	}
	// The default is a -004 model on purpose: 1,024 tokens per record against the
	// -003 and -002 models' 512, and every token past the limit is dropped from what
	// the ranker scores.
	if DefaultRerankerModel != "semantic-ranker-default-004" {
		t.Errorf("default model = %q; the 1,024-token record limit is why -004 is the default", DefaultRerankerModel)
	}
}
