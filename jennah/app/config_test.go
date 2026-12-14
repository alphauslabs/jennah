package app

import (
	"slices"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/dsstore"
	yaml "github.com/goccy/go-yaml"
)

func TestRegionIDs(t *testing.T) {
	dp := &DataPlaneConfig{
		DefaultRegion: "us-east-1",
		Regions: map[string]*RegionConfig{
			"us-east-1":  {Database: "d1"},
			"eu-west-1":  {Database: "d2"},
			"ap-south-1": {Database: "d3"},
		},
	}
	// Sorted ascending and deterministic despite Go's random map order.
	if got, want := dp.RegionIDs(), []string{"ap-south-1", "eu-west-1", "us-east-1"}; !slices.Equal(got, want) {
		t.Fatalf("RegionIDs() = %v, want %v", got, want)
	}

	var nilDP *DataPlaneConfig
	if got := nilDP.RegionIDs(); got != nil {
		t.Fatalf("nil DataPlaneConfig RegionIDs() = %v, want nil", got)
	}
}

func TestResolveRegion(t *testing.T) {
	dp := &DataPlaneConfig{
		DefaultRegion: "us-east-1",
		Regions: map[string]*RegionConfig{
			"us-east-1": {Database: "projects/p/instances/i/databases/d"},
			"eu-west-1": {Database: "projects/p/instances/j/databases/e"},
		},
	}
	cases := []struct {
		name     string
		req      string
		wantName string
		wantErr  bool
	}{
		{name: "explicit allowed", req: "eu-west-1", wantName: "eu-west-1"},
		{name: "empty falls back to default", req: "", wantName: "us-east-1"},
		{name: "whitespace falls back to default", req: "   ", wantName: "us-east-1"},
		{name: "not in allowlist", req: "ap-northeast-1", wantErr: true},
		{name: "malformed (gcp style)", req: "us-central1", wantErr: true},
		{name: "malformed (no ordinal)", req: "us-east", wantErr: true},
		{name: "injection", req: "us-east-1; DROP", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, rc, err := dp.ResolveRegion(tc.req)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResolveRegion(%q) = %q, want error", tc.req, name)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRegion(%q) unexpected error: %v", tc.req, err)
			}
			if name != tc.wantName {
				t.Fatalf("ResolveRegion(%q) name = %q, want %q", tc.req, name, tc.wantName)
			}
			if rc == nil {
				t.Fatalf("ResolveRegion(%q) returned nil RegionConfig", tc.req)
			}
		})
	}
}

func TestResolveRegionNil(t *testing.T) {
	var dp *DataPlaneConfig
	if _, _, err := dp.ResolveRegion("us-east-1"); err == nil {
		t.Fatal("nil DataPlaneConfig should error")
	}
}

// add-commit-idempotency §3.2 — an unset retention must resolve to the platform
// default, not to zero. A zero reaching the DDL would provision a table whose policy
// expires rows immediately, silently turning every resend back into a new commit.
func TestCommitKeyRetentionDefaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *DatastoreConfig
		want int
	}{
		{"unset", &DatastoreConfig{}, dsstore.DefaultCommitKeyRetentionDays},
		{"zero", &DatastoreConfig{CommitKeyRetentionDays: 0}, dsstore.DefaultCommitKeyRetentionDays},
		{"negative", &DatastoreConfig{CommitKeyRetentionDays: -3}, dsstore.DefaultCommitKeyRetentionDays},
		{"nil config", nil, dsstore.DefaultCommitKeyRetentionDays},
		{"configured", &DatastoreConfig{CommitKeyRetentionDays: 7}, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.CommitKeyRetention(); got != tc.want {
				t.Errorf("CommitKeyRetention() = %d, want %d", got, tc.want)
			}
		})
	}
	if dsstore.DefaultCommitKeyRetentionDays < dsstore.MinCommitKeyRetentionDays {
		t.Errorf("the default (%d) is below the floor (%d), so provisioning would refuse it",
			dsstore.DefaultCommitKeyRetentionDays, dsstore.MinCommitKeyRetentionDays)
	}
}

// --- catalog cache config (add-catalog-cache §8) ---------------------------

func cacheCfg(cc *ControlPlaneCacheConfig) *Config {
	return &Config{ControlPlane: &ControlPlaneConfig{Cache: cc}}
}

// OFF is the default, and it is the duration that switches it on — there is no
// separate enabled flag to fall out of sync with the bound.
func TestResolveCacheParams_CatalogCacheDefaultsOff(t *testing.T) {
	for name, c := range map[string]*Config{
		"no controlPlane block": {},
		"no cache block":        {ControlPlane: &ControlPlaneConfig{}},
		"cache block, no age":   cacheCfg(&ControlPlaneCacheConfig{Enabled: true}),
		"explicit zero":         cacheCfg(&ControlPlaneCacheConfig{CatalogMaxAge: "0s"}),
		"unparseable":           cacheCfg(&ControlPlaneCacheConfig{CatalogMaxAge: "fifteen seconds"}),
		"negative":              cacheCfg(&ControlPlaneCacheConfig{CatalogMaxAge: "-5s"}),
	} {
		t.Run(name, func(t *testing.T) {
			if got := c.ResolveCacheParams().CatalogMaxAge; got != 0 {
				t.Fatalf("CatalogMaxAge = %v, want 0 (off)", got)
			}
		})
	}
}

// The catalog cache does NOT ride on the control-plane cache's master switch. They
// are different mechanisms with different targets, and one must not silently disable
// the other.
func TestResolveCacheParams_CatalogCacheIndependentOfEnabled(t *testing.T) {
	p := cacheCfg(&ControlPlaneCacheConfig{Enabled: false, CatalogMaxAge: "10s"}).ResolveCacheParams()
	if p.Enabled {
		t.Fatal("the control-plane cache should be off in this fixture")
	}
	if p.CatalogMaxAge != 10*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want 10s even with the row cache disabled", p.CatalogMaxAge)
	}
}

// A cached catalog must not outlive the read it replaces, or enabling the cache
// WIDENS the declare-then-use window instead of just relocating it.
func TestResolveCacheParams_CatalogMaxAgeClampedToReadMaxStaleness(t *testing.T) {
	p := cacheCfg(&ControlPlaneCacheConfig{ReadMaxStaleness: "15s", CatalogMaxAge: "5m"}).ResolveCacheParams()
	if p.CatalogMaxAge != 15*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want it clamped to readMaxStaleness (15s)", p.CatalogMaxAge)
	}
	// At or below the bound, the configured value stands.
	p = cacheCfg(&ControlPlaneCacheConfig{ReadMaxStaleness: "15s", CatalogMaxAge: "15s"}).ResolveCacheParams()
	if p.CatalogMaxAge != 15*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want 15s honored unchanged", p.CatalogMaxAge)
	}
	p = cacheCfg(&ControlPlaneCacheConfig{ReadMaxStaleness: "15s", CatalogMaxAge: "5s"}).ResolveCacheParams()
	if p.CatalogMaxAge != 5*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want 5s honored unchanged", p.CatalogMaxAge)
	}
}

// THE CLAMP IS CONDITIONAL. With strong reads there is no window to preserve, and
// clamping to zero would silently disable the cache on exactly the deployment whose
// support motivated the confirmed-flag fix (design D5).
func TestResolveCacheParams_CatalogMaxAgeNotClampedUnderStrongReads(t *testing.T) {
	p := cacheCfg(&ControlPlaneCacheConfig{ReadMaxStaleness: "0s", CatalogMaxAge: "30s"}).ResolveCacheParams()
	if p.ReadMaxStaleness != 0 {
		t.Fatalf("ReadMaxStaleness = %v, want 0 (strong)", p.ReadMaxStaleness)
	}
	if p.CatalogMaxAge != 30*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want 30s — a strong-read deployment has no window to clamp to", p.CatalogMaxAge)
	}
}

func TestResolveCacheParams_CatalogMaxEntries(t *testing.T) {
	if got := (&Config{}).ResolveCacheParams().CatalogMaxEntries; got != defaultCatalogMaxEntries {
		t.Fatalf("CatalogMaxEntries = %d, want the default %d", got, defaultCatalogMaxEntries)
	}
	p := cacheCfg(&ControlPlaneCacheConfig{CatalogMaxAge: "10s", CatalogMaxEntries: 32}).ResolveCacheParams()
	if p.CatalogMaxEntries != 32 {
		t.Fatalf("CatalogMaxEntries = %d, want 32", p.CatalogMaxEntries)
	}
	// A non-positive override keeps the default rather than producing a cache that is
	// enabled by age but can hold nothing.
	p = cacheCfg(&ControlPlaneCacheConfig{CatalogMaxAge: "10s", CatalogMaxEntries: 0}).ResolveCacheParams()
	if p.CatalogMaxEntries != defaultCatalogMaxEntries {
		t.Fatalf("CatalogMaxEntries = %d, want the default %d", p.CatalogMaxEntries, defaultCatalogMaxEntries)
	}
}

// The YAML key spellings documented in config.yaml actually decode.
//
// The knobs ship COMMENTED OUT, so no test would otherwise parse them: a typo in the
// struct tag, or drift between the tag and the commented example an operator copies,
// would be discovered by an operator enabling the feature in production rather than
// here. This parses the exact spelling config.yaml documents.
func TestCatalogCacheYAMLKeysDecode(t *testing.T) {
	const doc = `
controlPlane:
  mainDB: "projects/p/instances/i/databases/main"
  cache:
    enabled: true
    readMaxStaleness: "15s"
    catalogMaxAge: "15s"
    catalogMaxEntries: 256
`
	var cfg Config
	if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
		t.Fatalf("the documented spelling does not parse: %v", err)
	}
	p := cfg.ResolveCacheParams()
	if p.CatalogMaxAge != 15*time.Second {
		t.Fatalf("CatalogMaxAge = %v, want 15s — the yaml tag does not match the documented key", p.CatalogMaxAge)
	}
	if p.CatalogMaxEntries != 256 {
		t.Fatalf("CatalogMaxEntries = %d, want 256 — the yaml tag does not match the documented key", p.CatalogMaxEntries)
	}
}

func TestByoFormationSettings(t *testing.T) {
	none := Config{}
	if b, err := none.ByoFormationSettings(); err != nil || b.BedrockEnabled() || b.VertexEnabled() || b.AnthropicEnabled() {
		t.Errorf("absent block: %+v, %v", b, err)
	}
	ok := Config{ByoFormation: &ByoFormationConfig{
		AWSBrokerRoleARN: "arn:aws:iam::123456789012:role/jennah-byo-broker", IDTokenAudience: "jennah-byo",
		VertexServiceAccountProject: "jennah-byo-sa", AnthropicSecretProject: "jennah-byo",
	}}
	b, err := ok.ByoFormationSettings()
	if err != nil || !b.BedrockEnabled() || !b.VertexEnabled() || !b.AnthropicEnabled() || b.AWSSTSRegion != "us-east-1" {
		t.Errorf("full block: %+v, %v", b, err)
	}
	vertexOnly := Config{ByoFormation: &ByoFormationConfig{VertexServiceAccountProject: "p"}}
	if b, err := vertexOnly.ByoFormationSettings(); err != nil || b.BedrockEnabled() || !b.VertexEnabled() {
		t.Errorf("vertex only: %+v, %v", b, err)
	}
	anthropicOnly := Config{ByoFormation: &ByoFormationConfig{AnthropicSecretProject: "jennah-byo"}}
	if b, err := anthropicOnly.ByoFormationSettings(); err != nil || b.BedrockEnabled() || b.VertexEnabled() || !b.AnthropicEnabled() {
		t.Errorf("anthropic only: %+v, %v", b, err)
	}
	for name, c := range map[string]*ByoFormationConfig{
		"arn without audience":              {AWSBrokerRoleARN: "arn:aws:iam::123456789012:role/x"},
		"audience without arn":              {IDTokenAudience: "a"},
		"not a role arn":                    {AWSBrokerRoleARN: "arn:aws:iam::123456789012:user/x", IDTokenAudience: "a"},
		"template not https":                {VertexServiceAccountProject: "p", AWSRoleTemplateURL: "http://bucket/t.yaml"},
		"secret project is a resource name": {AnthropicSecretProject: "projects/jennah-byo"},
		"secret project uppercase":          {AnthropicSecretProject: "Jennah-Byo"},
	} {
		if _, err := (&Config{ByoFormation: c}).ByoFormationSettings(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestQuestionsEnabledSwitch(t *testing.T) {
	var nilCfg *Config
	for name, cfg := range map[string]*Config{"nil": nilCfg, "absent block": {}, "explicit off": {Approvals: &ApprovalsConfig{}}} {
		if cfg.QuestionsEnabled() {
			t.Errorf("%s: questions enabled, want off by default", name)
		}
	}
	var cfg Config
	if err := yaml.Unmarshal([]byte("approvals:\n  questionsEnabled: true\n"), &cfg); err != nil {
		t.Fatalf("the documented spelling does not parse: %v", err)
	}
	if !cfg.QuestionsEnabled() {
		t.Error("approvals.questionsEnabled: true did not enable questions; the yaml tag does not match the documented key")
	}
}
