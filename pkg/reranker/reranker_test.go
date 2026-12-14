package reranker

import (
	"context"
	"errors"
	"testing"

	"github.com/alphauslabs/jennah/pkg/agentstore"
)

const (
	tokyoDB  = "projects/p/instances/dp-asia-northeast1-00000001/databases/db0001"
	iowaDB   = "projects/p/instances/dp-us-central1-00000001/databases/db0001"
	globalRC = "//discoveryengine.googleapis.com/projects/p/locations/global/rankingConfigs/default_ranking_config"
)

// TestRegionResolutionRefusesRatherThanFallingBack is task 4.3, and it is the
// check that keeps a workspace's chunk content inside the region that configured
// where it may go.
//
// A resolver that answered an unconfigured region with some other region's
// endpoint would pass every test that did not ask WHICH region answered, and the
// damage leaves no trace in the returned ranking. So the assertion is specifically
// that an unconfigured database resolves to an error and not to a neighbour.
func TestRegionResolutionRefusesRatherThanFallingBack(t *testing.T) {
	r := &Reranker{byDB: map[string]endpoint{
		tokyoDB: {project: "p", location: "global", config: "default_ranking_config", model: "m"},
	}}
	// The configured region resolves.
	if _, ok := r.byDB[tokyoDB]; !ok {
		t.Fatal("the configured region should resolve")
	}
	// A region with no endpoint refuses, and refuses BEFORE any request is built,
	// so nothing is sent anywhere.
	_, err := r.Rerank(context.Background(), iowaDB, "q", []agentstore.RerankRecord{{ID: "a", Content: "x"}})
	if !errors.Is(err, ErrNoEndpointInRegion) {
		t.Errorf("err = %v, want ErrNoEndpointInRegion for an unconfigured region", err)
	}
	// And an unknown database likewise, rather than resolving to the only
	// configured entry just because there happens to be one.
	if _, err := r.Rerank(context.Background(), "projects/p/instances/nope/databases/db", "q",
		[]agentstore.RerankRecord{{ID: "a", Content: "x"}}); !errors.Is(err, ErrNoEndpointInRegion) {
		t.Errorf("err = %v, want ErrNoEndpointInRegion for an unknown database", err)
	}
}

// TestNewOmitsUnconfiguredAndRejectsMalformed: not configuring an endpoint is how
// an operator says reranking is unavailable in a region; a malformed one is a typo,
// and treating it as "unavailable" would turn a broken config into a quiet outage.
func TestNewOmitsUnconfiguredAndRejectsMalformed(t *testing.T) {
	r, err := New(context.Background(), []Config{{DBPath: iowaDB, Endpoint: "  "}})
	if err != nil {
		t.Fatalf("an empty endpoint should be omitted, not rejected: %v", err)
	}
	if r.Configured() {
		t.Error("a reranker with no endpoints must not report itself configured")
	}
	if r.Regions() != 0 {
		t.Errorf("Regions() = %d, want 0", r.Regions())
	}

	if _, err := New(context.Background(), []Config{{DBPath: tokyoDB, Endpoint: "projects/p/locations/global/models/m"}}); err == nil {
		t.Error("a malformed ranking config path must be rejected, not silently disabled")
	}
}

// TestEndpointURL: the global location uses the unprefixed host, a regional one is
// prefixed. Nothing derives one from the other by accident, because that is the
// difference between keeping a call in its region and not.
func TestEndpointURL(t *testing.T) {
	global := endpoint{project: "test-project", location: "global", config: "default_ranking_config"}
	if got, want := global.url(), "https://discoveryengine.googleapis.com/v1/projects/test-project/locations/global/rankingConfigs/default_ranking_config:rank"; got != want {
		t.Errorf("global url = %q, want %q", got, want)
	}
	regional := endpoint{project: "test-project", location: "asia-northeast1", config: "default_ranking_config"}
	if got, want := regional.url(), "https://asia-northeast1-discoveryengine.googleapis.com/v1/projects/test-project/locations/asia-northeast1/rankingConfigs/default_ranking_config:rank"; got != want {
		t.Errorf("regional url = %q, want %q", got, want)
	}
}

// TestTruncateForRanking: the API truncates over-long records itself, so this
// exists to make the truncation OBSERVABLE rather than to change what is ranked.
func TestTruncateForRanking(t *testing.T) {
	short := "a short chunk"
	if got, cut := truncateForRanking(short); cut || got != short {
		t.Errorf("a short chunk was altered: %q cut=%v", got, cut)
	}
	long := make([]byte, rankingTokenBudget*charsPerToken+500)
	for i := range long {
		long[i] = 'x'
	}
	got, cut := truncateForRanking(string(long))
	if !cut {
		t.Error("an over-long chunk must report truncation; a score on a prefix is invisible otherwise")
	}
	if len(got) > rankingTokenBudget*charsPerToken {
		t.Errorf("truncated length %d exceeds the budget", len(got))
	}
	// Multi-byte content must not be cut mid-rune, or the API is sent invalid UTF-8.
	runes := ""
	for len(runes) < rankingTokenBudget*charsPerToken+100 {
		runes += "日本語テキスト"
	}
	got, cut = truncateForRanking(runes)
	if !cut {
		t.Fatal("the multi-byte fixture should have been truncated")
	}
	for i, r := range got {
		if r == '�' {
			t.Fatalf("truncation split a rune at byte %d", i)
		}
	}
}
