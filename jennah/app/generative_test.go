package app

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/cognition"
	yaml "github.com/goccy/go-yaml"
)

// TestEndpointLocation covers what the residency check reads out of an endpoint
// path, including the paths that name no location at all (which must not silently
// read as "matches whatever was declared").
func TestEndpointLocation(t *testing.T) {
	cases := []struct{ endpoint, want string }{
		{"//aiplatform.googleapis.com/projects/p/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash", "asia-northeast1"},
		{"projects/p/locations/us-central1/publishers/google/models/m", "us-central1"},
		{"//aiplatform.googleapis.com/projects/p/publishers/google/models/m", ""},
		{"", ""},
		{"locations/us-central1", "us-central1"},
	}
	for _, c := range cases {
		if got := EndpointLocation(c.endpoint); got != c.want {
			t.Errorf("EndpointLocation(%q) = %q, want %q", c.endpoint, got, c.want)
		}
	}
}

// genCfg builds a one-region data-plane config for the residency checks.
func genCfg(embLoc, genLoc, genEndpoint string) *Config {
	return &Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*RegionConfig{
			"ap-northeast-1": {
				Database:           "projects/p/instances/i/databases/d",
				EmbeddingLocation:  embLoc,
				GenerativeLocation: genLoc,
				GenerativeEndpoint: genEndpoint,
			},
		},
	}}
}

const tokyoModel = "//aiplatform.googleapis.com/projects/p/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash"

// TestValidateGenerativeEndpoints is the regression guard for the failure this
// change is most likely to ship unnoticed: a region whose formation inference runs
// somewhere else. The stored memory looks identical either way, so startup is the
// only place the mistake is visible.
func TestValidateGenerativeEndpoints(t *testing.T) {
	// The correct config: all three agree.
	if err := genCfg("asia-northeast1", "asia-northeast1", tokyoModel).ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("consistent config rejected: %v", err)
	}

	// No endpoint: formation is unavailable in this region, which is the designed
	// outcome and must not fail startup.
	if err := genCfg("asia-northeast1", "", "").ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("unconfigured region rejected: %v", err)
	}

	// An endpoint with no declared location: residency must be declared, not
	// inferred from a path someone pasted.
	if err := genCfg("asia-northeast1", "", tokyoModel).ValidateGenerativeEndpoints(); err == nil {
		t.Error("endpoint with no generativeLocation accepted")
	}

	// The copy-paste case: the endpoint points at another region.
	iowaModel := "//aiplatform.googleapis.com/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-flash"
	if err := genCfg("asia-northeast1", "asia-northeast1", iowaModel).ValidateGenerativeEndpoints(); err == nil {
		t.Error("cross-region endpoint accepted")
	}

	// An endpoint naming no location cannot pass by matching nothing.
	if err := genCfg("asia-northeast1", "asia-northeast1", "//aiplatform.googleapis.com/projects/p/models/m").ValidateGenerativeEndpoints(); err == nil {
		t.Error("endpoint with no location segment accepted")
	}

	// The two location declarations disagreeing means one block was edited against
	// the wrong region, even though the endpoint matches one of them.
	if err := genCfg("us-central1", "asia-northeast1", tokyoModel).ValidateGenerativeEndpoints(); err == nil {
		t.Error("generativeLocation disagreeing with embeddingLocation accepted")
	}

	// An undeclared embedding location is incomplete, not contradictory.
	if err := genCfg("", "asia-northeast1", tokyoModel).ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("undeclared embeddingLocation rejected: %v", err)
	}

	// `global` is a DECLARED choice to give up region pinning, so it is accepted
	// even though it disagrees with the embedding location: it names no region to
	// agree with. It still has to be spelled in BOTH fields, which is what keeps it
	// from being reachable by accident.
	globalModel := "//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.7-flash"
	if err := genCfg("asia-northeast1", "global", globalModel).ValidateGenerativeEndpoints(); err != nil {
		t.Errorf("a declared global endpoint was rejected: %v", err)
	}
	// Declaring global while pointing at a REGIONAL endpoint is still refused: the
	// exemption is for the pair, not for the word.
	if err := genCfg("asia-northeast1", "global", tokyoModel).ValidateGenerativeEndpoints(); err == nil {
		t.Error("generativeLocation global with a regional endpoint was accepted")
	}
	// And a global endpoint path without the matching declaration is refused, so a
	// pasted global URL cannot quietly unpin a region.
	if err := genCfg("asia-northeast1", "asia-northeast1", globalModel).ValidateGenerativeEndpoints(); err == nil {
		t.Error("a global endpoint under a regional declaration was accepted")
	}

	// No data plane at all: nothing to validate.
	if err := (&Config{}).ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("empty config rejected: %v", err)
	}
}

// The bound is per region and optional, and the YAML spelling config.yaml
// documents is the one that decodes. A duration field that silently stayed zero
// would give every region the platform default while the config said otherwise.
func TestGenerativeTimeoutParses(t *testing.T) {
	const doc = `
dataPlane:
  regions:
    ap-northeast-1:
      database: projects/p/instances/i/databases/d
      generativeTimeout: "90s"
    us-central-1:
      database: projects/p/instances/i/databases/d
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := cfg.DataPlane.Regions["ap-northeast-1"].GenerativeTimeout; got != 90*time.Second {
		t.Errorf("generativeTimeout = %v, want 90s; the yaml tag does not match the documented key", got)
	}
	// Absent means the platform default, expressed as zero rather than as a
	// number this file would then have to keep in step with cognition's.
	if got := cfg.DataPlane.Regions["us-central-1"].GenerativeTimeout; got != 0 {
		t.Errorf("a region that states no bound parsed to %v, want 0", got)
	}

	specs := cfg.GenerativeSpecs()
	if got := specs["ap-northeast-1"].Timeout; got != 90*time.Second {
		t.Errorf("GenerativeSpecs()[ap-northeast-1].Timeout = %v, want 90s", got)
	}
	if got := specs["us-central-1"].Timeout; got != 0 {
		t.Errorf("GenerativeSpecs()[us-central-1].Timeout = %v, want 0", got)
	}
	// The specs carry the whole topology, endpoint-less regions included, exactly
	// as GenerativeEndpoints does.
	if len(specs) != 2 {
		t.Errorf("GenerativeSpecs() has %d regions, want both", len(specs))
	}
}

// A bound the deployment could not honour fails STARTUP, in the same position
// the residency checks occupy, because at request time it is indistinguishable
// from a formation that simply failed.
func TestValidateGenerativeTimeout(t *testing.T) {
	withTimeout := func(d time.Duration) *Config {
		c := genCfg("asia-northeast1", "asia-northeast1", tokyoModel)
		c.DataPlane.Regions["ap-northeast-1"].GenerativeTimeout = d
		return c
	}

	// Absent, and at the ceiling: both honourable.
	if err := withTimeout(0).ValidateGenerativeEndpoints(); err != nil {
		t.Errorf("a region stating no bound was rejected: %v", err)
	}
	if err := withTimeout(cognition.MaxGenerativeTimeout).ValidateGenerativeEndpoints(); err != nil {
		t.Errorf("a bound AT the ceiling was rejected: %v", err)
	}

	over := cognition.MaxGenerativeTimeout + time.Second
	err := withTimeout(over).ValidateGenerativeEndpoints()
	if err == nil {
		t.Fatal("a bound above the ceiling started the server")
	}
	// The region, the value and the ceiling. An operator fixes a config with all
	// three and searches the source with only the first.
	for _, want := range []string{"ap-northeast-1", over.String(), cognition.MaxGenerativeTimeout.String()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}

	if err := withTimeout(-time.Second).ValidateGenerativeEndpoints(); err == nil {
		t.Error("a negative bound started the server")
	}
}

// TestLiveConfigGenerativeEndpoints is a self-check on the shipped config.yaml, so
// a bad edit fails the suite rather than the server. It also records the launch
// decision as an assertion: every configured region has a model, so none refuses
// formation.
func TestLiveConfigGenerativeEndpoints(t *testing.T) {
	c := liveConfigForTest(t)
	if err := c.ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("config.yaml fails generative validation: %v", err)
	}
	if c.DataPlane == nil {
		t.Skip("no dataPlane block")
	}
	for _, id := range c.DataPlane.RegionIDs() {
		if !c.DataPlane.Regions[id].GenerativeConfigured() {
			t.Errorf("dataPlane.regions[%s] has no generativeEndpoint, so formation is refused there; "+
				"if that is intended, update this test and docs/docs/forming.md", id)
		}
	}
}

// TestGenerativeMaxOutputTokens covers the output bound's config half
// (add-formation-output-bound): the yaml key parses, reaches GenerativeSpecs, and
// an out-of-range value fails startup naming the region, the value and the ceiling.
func TestGenerativeMaxOutputTokens(t *testing.T) {
	const doc = `
dataPlane:
  regions:
    ap-northeast-1:
      database: projects/p/instances/i/databases/d
      generativeMaxOutputTokens: 4096
    us-central-1:
      database: projects/p/instances/i/databases/d
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	specs := cfg.GenerativeSpecs()
	if got := specs["ap-northeast-1"].MaxOutputTokens; got != 4096 {
		t.Errorf("GenerativeSpecs()[ap-northeast-1].MaxOutputTokens = %d, want 4096; the yaml tag does not match the documented key", got)
	}
	// Absent is zero here; the REGISTRY turns it into the default, so this file
	// never has to keep a number in step with cognition's.
	if got := specs["us-central-1"].MaxOutputTokens; got != 0 {
		t.Errorf("a region that states no output bound parsed to %d, want 0", got)
	}

	withBound := func(n int) *Config {
		c := genCfg("asia-northeast1", "asia-northeast1", tokyoModel)
		c.DataPlane.Regions["ap-northeast-1"].GenerativeMaxOutputTokens = n
		return c
	}
	for _, ok := range []int{0, 1, cognition.MaxGenerativeOutputTokens} {
		if err := withBound(ok).ValidateGenerativeEndpoints(); err != nil {
			t.Errorf("output bound %d was rejected: %v", ok, err)
		}
	}
	over := cognition.MaxGenerativeOutputTokens + 1
	err := withBound(over).ValidateGenerativeEndpoints()
	if err == nil {
		t.Fatal("an output bound above the ceiling started the server")
	}
	for _, want := range []string{"ap-northeast-1", fmt.Sprint(over), fmt.Sprint(cognition.MaxGenerativeOutputTokens)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if err := withBound(-1).ValidateGenerativeEndpoints(); err == nil {
		t.Error("a negative output bound started the server")
	}
}

func TestValidateGenerativeNonVertexProviders(t *testing.T) {
	const doc = `
dataPlane:
  defaultRegion: "us-east-1"
  regions:
    us-east-1:
      database: "postgres"
      generativeProvider: "openai_compatible"
      generativeBaseURL: "http://agentgateway:3000/v1"
      generativeModel: "gpt-4o-mini"
      generativeAPIKey: "env://OPENAI_API_KEY"
    ap-northeast-1:
      database: "postgres"
      generativeProvider: "bedrock"
      generativeLocation: "ap-northeast-1"
      generativeModel: "global.anthropic.claude-sonnet-5-5"
    eu-west-1:
      database: "postgres"
      generativeProvider: "anthropic"
      generativeLocation: "us"
      generativeModel: "claude-sonnet-5-5"
      generativeAPIKey: "env://ANTHROPIC_API_KEY"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := cfg.ValidateGenerativeEndpoints(); err != nil {
		t.Fatalf("valid non-Vertex providers rejected: %v", err)
	}
	reg, err := cognition.NewRegistry(cfg.GenerativeSpecs())
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	ep, err := reg.For("us-east-1")
	if err != nil || ep.Provider != cognition.ProviderOpenAICompatible || ep.BaseURL != "http://agentgateway:3000/v1" || ep.Model != "gpt-4o-mini" {
		t.Fatalf("us-east-1 endpoint = %+v, err=%v", ep, err)
	}
	ep, err = reg.For("ap-northeast-1")
	if err != nil || ep.Provider != cognition.ProviderBedrock || ep.AWSRegion != "ap-northeast-1" || ep.MaxOutputTokens != cognition.DefaultClaudeMaxOutputTokens {
		t.Fatalf("ap-northeast-1 endpoint = %+v, err=%v", ep, err)
	}
	ep, err = reg.For("eu-west-1")
	if err != nil || ep.Provider != cognition.ProviderAnthropic || ep.InferenceGeo != "us" || ep.Model != "claude-sonnet-5-5" {
		t.Fatalf("eu-west-1 endpoint = %+v, err=%v", ep, err)
	}

	badCases := []struct {
		name string
		rc   *RegionConfig
	}{
		{"unknown provider", &RegionConfig{GenerativeProvider: "cohere", GenerativeModel: "m"}},
		{"openai missing baseURL", &RegionConfig{GenerativeProvider: "openai_compatible", GenerativeModel: "m"}},
		{"openai missing model", &RegionConfig{GenerativeProvider: "openai_compatible", GenerativeBaseURL: "http://localhost:11434/v1"}},
		{"openai with vertex endpoint", &RegionConfig{GenerativeProvider: "openai_compatible", GenerativeBaseURL: "http://localhost:11434/v1", GenerativeModel: "m", GenerativeEndpoint: tokyoModel}},
		{"bedrock missing location", &RegionConfig{GenerativeProvider: "bedrock", GenerativeModel: "m"}},
		{"bedrock missing model", &RegionConfig{GenerativeProvider: "bedrock", GenerativeLocation: "us-east-1"}},
		{"bedrock with apiKey", &RegionConfig{GenerativeProvider: "bedrock", GenerativeLocation: "us-east-1", GenerativeModel: "m", GenerativeAPIKey: "env://X"}},
		{"anthropic missing apiKey", &RegionConfig{GenerativeProvider: "anthropic", GenerativeModel: "claude-sonnet-5-5"}},
		{"anthropic missing model", &RegionConfig{GenerativeProvider: "anthropic", GenerativeAPIKey: "env://X"}},
		{"vertex with model field", &RegionConfig{GenerativeEndpoint: tokyoModel, GenerativeLocation: "asia-northeast1", GenerativeModel: "m"}},
	}
	for _, tc := range badCases {
		c := &Config{DataPlane: &DataPlaneConfig{
			DefaultRegion: "us-east-1",
			Regions:       map[string]*RegionConfig{"us-east-1": tc.rc},
		}}
		if err := c.ValidateGenerativeEndpoints(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}

func TestValidateEmbeddingConfigs(t *testing.T) {
	const doc = `
storage:
  driver: "postgres"
dataPlane:
  defaultRegion: "us-east-1"
  regions:
    us-east-1:
      database: "postgres"
      embeddingDimensions: 1024
      embeddingProvider: "openai_compatible"
      embeddingBaseURL: "http://ollama:11434/v1"
      embeddingModel: "bge-m3"
      embeddingAPIKey: "env://EMBED_KEY"
      embeddingSendDimensions: false
    ap-northeast-1:
      database: "postgres"
      embeddingDimensions: 1024
      embeddingProvider: "bedrock"
      embeddingLocation: "ap-northeast-1"
      embeddingModel: "amazon.titan-embed-text-v2:0"
datastore:
  defaultLocation: "us-east-1"
  locations:
    us-east-1:
      databases: ["postgres"]
      embeddingDimensions: 1024
      embeddingProvider: "openai_compatible"
      embeddingBaseURL: "http://ollama:11434/v1"
      embeddingModel: "bge-m3"
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := cfg.ValidateEmbeddingConfigs(); err != nil {
		t.Fatalf("valid embedding config rejected: %v", err)
	}
	if !cfg.DataPlane.Regions["us-east-1"].EmbeddingConfigured() || !cfg.Datastore.Locations["us-east-1"].EmbeddingConfigured() {
		t.Fatal("EmbeddingConfigured() = false, want true")
	}

	bad := []struct {
		name string
		cfg  Config
	}{
		{
			name: "postgres with spanner embeddingEndpoint",
			cfg: Config{
				Storage: &StorageConfig{Driver: "postgres"},
				DataPlane: &DataPlaneConfig{
					Regions: map[string]*RegionConfig{"us-east-1": {EmbeddingEndpoint: "gemini-embedding-001"}},
				},
			},
		},
		{
			name: "both provider and endpoint",
			cfg: Config{
				DataPlane: &DataPlaneConfig{
					Regions: map[string]*RegionConfig{"us-east-1": {
						EmbeddingEndpoint: "//m",
						EmbeddingProvider: "openai_compatible",
						EmbeddingBaseURL:  "http://ollama:11434/v1",
						EmbeddingModel:    "bge-m3",
					}},
				},
			},
		},
		{
			name: "openai missing baseURL",
			cfg: Config{
				DataPlane: &DataPlaneConfig{
					Regions: map[string]*RegionConfig{"us-east-1": {
						EmbeddingProvider: "openai_compatible",
						EmbeddingModel:    "bge-m3",
					}},
				},
			},
		},
		{
			name: "bedrock missing location",
			cfg: Config{
				DataPlane: &DataPlaneConfig{
					Regions: map[string]*RegionConfig{"us-east-1": {
						EmbeddingProvider: "bedrock",
						EmbeddingModel:    "amazon.titan-embed-text-v2:0",
					}},
				},
			},
		},
		{
			name: "bedrock with apiKey",
			cfg: Config{
				DataPlane: &DataPlaneConfig{
					Regions: map[string]*RegionConfig{"us-east-1": {
						EmbeddingProvider: "bedrock",
						EmbeddingLocation: "us-east-1",
						EmbeddingModel:    "amazon.titan-embed-text-v2:0",
						EmbeddingAPIKey:   "env://X",
					}},
				},
			},
		},
	}
	for _, tc := range bad {
		if err := tc.cfg.ValidateEmbeddingConfigs(); err == nil {
			t.Errorf("%s: expected validation error, got nil", tc.name)
		}
	}
}
