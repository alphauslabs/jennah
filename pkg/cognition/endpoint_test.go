package cognition

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseEndpoint(t *testing.T) {
	ep, err := ParseEndpoint("//aiplatform.googleapis.com/projects/test-project/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ep.Project != "test-project" || ep.Location != "asia-northeast1" || ep.Model != "gemini-2.5-flash" {
		t.Fatalf("parsed %+v", ep)
	}
	if got, want := ep.Host(), "asia-northeast1-aiplatform.googleapis.com"; got != want {
		t.Errorf("Host() = %q, want %q", got, want)
	}
	if got, want := ep.GenerateURL(),
		"https://asia-northeast1-aiplatform.googleapis.com/v1/projects/test-project/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash:generateContent"; got != want {
		t.Errorf("GenerateURL() = %q, want %q", got, want)
	}

	// The host is optional; everything else is not.
	if _, err := ParseEndpoint("projects/p/locations/l/publishers/google/models/m"); err != nil {
		t.Errorf("hostless path rejected: %v", err)
	}
	for _, bad := range []string{
		"",
		"gemini-2.5-flash",
		"projects/p/publishers/google/models/m", // no location
		"projects/p/locations/l/models/m",       // no publisher
		"//aiplatform.googleapis.com/projects/p/locations/l/publishers/google/models/m/extra",
	} {
		if _, err := ParseEndpoint(bad); err == nil {
			t.Errorf("ParseEndpoint(%q) accepted", bad)
		}
	}
}

const (
	tokyoEndpoint = "//aiplatform.googleapis.com/projects/p/locations/asia-northeast1/publishers/google/models/gemini-2.5-flash"
	iowaEndpoint  = "//aiplatform.googleapis.com/projects/p/locations/us-central1/publishers/google/models/gemini-2.5-flash"
)

// TestRegistryNeverBorrowsAnotherRegionsEndpoint is the resolution guard, and the
// reason resolution is a registry rather than a lookup with a sensible default.
//
// The property is that a region resolves to EXACTLY what it declared, or to
// nothing: never to some other region's endpoint. That holds whether the
// declaration is regional or global, and it is the half that must never break.
// Whether a deployment pins inference to a region at all is a config choice
// (see GlobalLocation); silently answering with a DIFFERENT region's endpoint
// would not be a choice, and it is what this forbids.
//
// Every failure it covers is SILENT in production: a formation that inferred
// somewhere unintended stores memory indistinguishable from one that did not, so
// no downstream assertion can catch what this one catches.
func TestRegistryNeverBorrowsAnotherRegionsEndpoint(t *testing.T) {
	r, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: tokyoEndpoint},
		"us-central-1":   {Endpoint: iowaEndpoint},
		"eu-west-1":      {}, // configured region, no model: formation unavailable
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	// Each configured region resolves to its OWN region's model.
	for region, wantLocation := range map[string]string{
		"ap-northeast-1": "asia-northeast1",
		"us-central-1":   "us-central1",
	} {
		ep, err := r.For(region)
		if err != nil {
			t.Fatalf("For(%q): %v", region, err)
		}
		if ep.Location != wantLocation {
			t.Errorf("For(%q).Location = %q, want %q", region, ep.Location, wantLocation)
		}
		if !strings.HasPrefix(ep.Host(), wantLocation+"-") {
			t.Errorf("For(%q).Host() = %q, which is not the %s regional host", region, ep.Host(), wantLocation)
		}
	}

	// A region with no model configured refuses, EVEN THOUGH other regions have
	// one. This is the fallback that must not exist.
	if _, err := r.For("eu-west-1"); !errors.Is(err, ErrNoModelInRegion) {
		t.Errorf("For(unconfigured region) = %v, want ErrNoModelInRegion", err)
	}
	// A region nobody configured at all resolves the same way, rather than
	// resolving to the default region's model.
	if _, err := r.For("sa-east-1"); !errors.Is(err, ErrNoModelInRegion) {
		t.Errorf("For(unknown region) = %v, want ErrNoModelInRegion", err)
	}
	// An empty region id must not resolve to anything either: an unset region is
	// how a "default region" fallback would express itself.
	if _, err := r.For(""); !errors.Is(err, ErrNoModelInRegion) {
		t.Errorf(`For("") = %v, want ErrNoModelInRegion`, err)
	}

	if got := len(r.Regions()); got != 2 {
		t.Errorf("Regions() reports %d regions, want the 2 with a model", got)
	}
}

// A global endpoint resolves to the UNPREFIXED host, and says so.
//
// The two hosts must not be derivable from one another by accident: a regional
// endpoint that reached the global host would give up region pinning invisibly,
// and a global one that reached a "global-aiplatform" host would simply not
// resolve.
func TestGlobalEndpoint(t *testing.T) {
	ep, err := ParseEndpoint("//aiplatform.googleapis.com/projects/p/locations/global/publishers/google/models/gemini-3.7-flash")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !ep.Global() {
		t.Error("a global endpoint does not report itself as one")
	}
	if got, want := ep.Host(), "aiplatform.googleapis.com"; got != want {
		t.Errorf("Host() = %q, want %q", got, want)
	}
	if got, want := ep.GenerateURL(),
		"https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google/models/gemini-3.7-flash:generateContent"; got != want {
		t.Errorf("GenerateURL() = %q, want %q", got, want)
	}

	// A regional endpoint is unaffected and still reports itself as pinned.
	reg, err := ParseEndpoint(tokyoEndpoint)
	if err != nil {
		t.Fatalf("parse regional: %v", err)
	}
	if reg.Global() {
		t.Error("a regional endpoint reports itself as global")
	}
	if reg.Host() == "aiplatform.googleapis.com" {
		t.Error("a regional endpoint resolved to the global host")
	}
}

// A nil registry refuses everywhere rather than panicking, so a deployment that
// never wired one loses formation and nothing else.
func TestNilRegistryRefuses(t *testing.T) {
	var r *Registry
	if _, err := r.For("ap-northeast-1"); !errors.Is(err, ErrNoModelInRegion) {
		t.Errorf("nil registry For() = %v, want ErrNoModelInRegion", err)
	}
	if r.Regions() != nil {
		t.Error("nil registry reports regions")
	}
}

// A malformed endpoint fails construction rather than being treated as an
// unconfigured region: a typo that quietly disabled formation in one region would
// be discovered by a customer, not by the deploy.
func TestRegistryRejectsMalformedEndpoint(t *testing.T) {
	if _, err := NewRegistry(map[string]GenerativeSpec{"ap-northeast-1": {Endpoint: "gemini-2.5-flash"}}); err == nil {
		t.Fatal("malformed endpoint accepted")
	}
}

// The bound is per region, carried on the endpoint, and a region that states
// none says "the platform default" rather than "no bound".
func TestRegistryCarriesTheRegionsBound(t *testing.T) {
	r, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: tokyoEndpoint, Timeout: 90 * time.Second},
		"us-central-1":   {Endpoint: iowaEndpoint},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	tokyo, err := r.For("ap-northeast-1")
	if err != nil {
		t.Fatalf("For(ap-northeast-1): %v", err)
	}
	if tokyo.Timeout != 90*time.Second {
		t.Errorf("configured region's Timeout = %v, want 90s", tokyo.Timeout)
	}
	iowa, err := r.For("us-central-1")
	if err != nil {
		t.Fatalf("For(us-central-1): %v", err)
	}
	// Zero, NOT the other region's 90s: one region's bound is not another's, on
	// the same terms one region's endpoint is not another's.
	if iowa.Timeout != 0 {
		t.Errorf("unbounded region's Timeout = %v, want 0 (the platform default applies)", iowa.Timeout)
	}
}

// A bound the deployment could not honour is refused where it is supplied, not
// discovered when a formation outlives its request.
func TestRegistryRefusesABoundAboveTheCeiling(t *testing.T) {
	if _, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: tokyoEndpoint, Timeout: MaxGenerativeTimeout},
	}); err != nil {
		t.Errorf("a bound AT the ceiling was refused: %v", err)
	}

	_, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: tokyoEndpoint, Timeout: MaxGenerativeTimeout + time.Second},
	})
	if err == nil {
		t.Fatal("a bound above the ceiling was accepted")
	}
	// The region, the value and the ceiling: an operator fixes a config with all
	// three and hunts for the block with only the first.
	for _, want := range []string{"ap-northeast-1", (MaxGenerativeTimeout + time.Second).String(), MaxGenerativeTimeout.String()} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}

	if _, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: tokyoEndpoint, Timeout: -time.Second},
	}); err == nil {
		t.Error("a negative bound was accepted")
	}
}

// TestGenerativeCeilingArithmetic pins the derivation MaxGenerativeTimeout's
// comment states, so raising one term without the others is a test failure
// rather than a deployment that can be told a formation failed while it commits.
func TestGenerativeCeilingArithmetic(t *testing.T) {
	worst := callsPerFormation*MaxGenerativeTimeout + formationOverheadAllowance
	if worst > requestCeiling {
		t.Errorf("worst-case formation is %v, which exceeds the %v request ceiling; "+
			"MaxGenerativeTimeout (%v) is too high for %d calls plus the %v allowance",
			worst, requestCeiling, MaxGenerativeTimeout, callsPerFormation, formationOverheadAllowance)
	}
	// And the default has to be a value a region could configure.
	if DefaultModelTimeout > MaxGenerativeTimeout {
		t.Errorf("DefaultModelTimeout (%v) exceeds the ceiling (%v) it is supposed to sit under",
			DefaultModelTimeout, MaxGenerativeTimeout)
	}
}

// TestThinkingLevelReachesTheRequest pins the two halves that make the knob real:
// an unset level must send NO thinkingConfig at all (so an unconfigured region keeps
// the behaviour the platform had before the field existed), and a configured one must
// reach the wire. A field that validates but is never marshalled would be the silent
// failure here, and it would look exactly like "high made no difference".
func TestThinkingLevelReachesTheRequest(t *testing.T) {
	req := GenerateRequest{Prompt: "p", Temperature: 0.5}

	b, err := marshalGenerateBody(Endpoint{Model: "m"}, req)
	if err != nil {
		t.Fatalf("marshal without a level: %v", err)
	}
	if strings.Contains(string(b), "thinkingConfig") {
		t.Errorf("an unset level still sent a thinkingConfig, which changes what every\n"+
			"unconfigured region asks for: %s", b)
	}

	b, err = marshalGenerateBody(Endpoint{Model: "m", ThinkingLevel: ThinkingHigh}, req)
	if err != nil {
		t.Fatalf("marshal with a level: %v", err)
	}
	if !strings.Contains(string(b), `"thinkingConfig":{"thinkingLevel":"high"}`) {
		t.Errorf("a configured level did not reach the request body: %s", b)
	}
}

// TestRegistryRefusesAnUnknownThinkingLevel keeps the refusal at startup. The API
// rejects an unknown level per call, so accepting it here would turn a typo into a
// region that starts clean and fails every formation.
func TestRegistryRefusesAnUnknownThinkingLevel(t *testing.T) {
	const ep = "projects/p/locations/global/publishers/google/models/gemini-3.8-flash"
	if _, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: ep, ThinkingLevel: "highest"},
	}); err == nil {
		t.Error("an unknown thinking level was accepted")
	}
	for _, ok := range []string{"", ThinkingLow, ThinkingMedium, ThinkingHigh} {
		if _, err := NewRegistry(map[string]GenerativeSpec{
			"ap-northeast-1": {Endpoint: ep, ThinkingLevel: ok},
		}); err != nil {
			t.Errorf("level %q was refused: %v", ok, err)
		}
	}
}

// TestRegistryBoundsOutput pins the output bound's defaulting and refusals
// (add-formation-output-bound). The default is applied BY THE REGISTRY, so an
// unconfigured region is bounded and an endpoint built from ParseEndpoint alone is
// not; a refusal names the region so an operator knows which block to fix.
func TestRegistryBoundsOutput(t *testing.T) {
	const ep = "projects/p/locations/global/publishers/google/models/gemini-3.8-flash"

	r, err := NewRegistry(map[string]GenerativeSpec{
		"ap-northeast-1": {Endpoint: ep},
		"us-central-1":   {Endpoint: ep, MaxOutputTokens: 4096},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	for region, want := range map[string]int{"ap-northeast-1": DefaultMaxOutputTokens, "us-central-1": 4096} {
		got, err := r.For(region)
		if err != nil {
			t.Fatalf("For(%s): %v", region, err)
		}
		if got.MaxOutputTokens != want {
			t.Errorf("region %s: MaxOutputTokens = %d, want %d", region, got.MaxOutputTokens, want)
		}
	}

	for _, bad := range []int{-1, MaxGenerativeOutputTokens + 1} {
		_, err := NewRegistry(map[string]GenerativeSpec{"ap-northeast-1": {Endpoint: ep, MaxOutputTokens: bad}})
		if err == nil {
			t.Errorf("output bound %d was accepted", bad)
			continue
		}
		if !strings.Contains(err.Error(), "ap-northeast-1") {
			t.Errorf("refusal of %d does not name the region: %v", bad, err)
		}
	}
	if _, err := NewRegistry(map[string]GenerativeSpec{"ap-northeast-1": {Endpoint: ep, MaxOutputTokens: MaxGenerativeOutputTokens}}); err != nil {
		t.Errorf("the ceiling itself was refused: %v", err)
	}

	parsed, err := ParseEndpoint(ep)
	if err != nil {
		t.Fatalf("ParseEndpoint: %v", err)
	}
	if parsed.MaxOutputTokens != 0 {
		t.Errorf("ParseEndpoint set MaxOutputTokens = %d; only the registry may bound an endpoint", parsed.MaxOutputTokens)
	}

	if DefaultMaxOutputTokens <= 0 || DefaultMaxOutputTokens > MaxGenerativeOutputTokens {
		t.Errorf("DefaultMaxOutputTokens (%d) is not a value a region could configure (1..%d)",
			DefaultMaxOutputTokens, MaxGenerativeOutputTokens)
	}
}

// TestMaxOutputTokensReachesTheRequest is TestThinkingLevelReachesTheRequest's twin:
// a bounded endpoint must put the bound on the wire, and an unbounded one (only an
// endpoint outside the registry) must send nothing, so the benchmark's answer and
// judge calls ask for exactly what they did before.
func TestMaxOutputTokensReachesTheRequest(t *testing.T) {
	req := GenerateRequest{Prompt: "p"}

	b, err := marshalGenerateBody(Endpoint{Model: "m"}, req)
	if err != nil {
		t.Fatalf("marshal unbounded: %v", err)
	}
	if strings.Contains(string(b), "maxOutputTokens") {
		t.Errorf("an unbounded endpoint still sent maxOutputTokens: %s", b)
	}

	b, err = marshalGenerateBody(Endpoint{Model: "m", MaxOutputTokens: 8192}, req)
	if err != nil {
		t.Fatalf("marshal bounded: %v", err)
	}
	if !strings.Contains(string(b), `"maxOutputTokens":8192`) {
		t.Errorf("a configured bound did not reach the request body: %s", b)
	}
}

// TestRegistryEndpointsStayVertex pins that adding providers changed nothing about
// the endpoints the region registry builds: Provider is left empty, which has
// always meant Vertex.
func TestRegistryEndpointsStayVertex(t *testing.T) {
	ep, err := ParseEndpoint(tokyoEndpoint)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ep.Provider != "" || ep.IsBedrock() {
		t.Errorf("ParseEndpoint set Provider %q; registry endpoints must stay unchanged", ep.Provider)
	}
	r, err := NewRegistry(map[string]GenerativeSpec{"ap-northeast-1": {Endpoint: tokyoEndpoint}})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	got, _ := r.For("ap-northeast-1")
	if got.Provider != "" || got.AWSRegion != "" {
		t.Errorf("registry endpoint %+v carries provider fields", got)
	}
}

func TestQualifiedModel(t *testing.T) {
	for _, tc := range []struct {
		ep   Endpoint
		want string
	}{
		{Endpoint{Provider: ProviderBedrock, AWSRegion: "ap-southeast-5", Model: "global.anthropic.claude-sonnet-5-5"},
			"bedrock:ap-southeast-5/global.anthropic.claude-sonnet-5-5"},
		{Endpoint{Provider: ProviderVertex, Project: "acme-ml", Location: "us-central1", Model: "gemini-3.8-flash"},
			"vertex:acme-ml/us-central1/gemini-3.8-flash"},
		// The empty provider is Vertex, so a registry endpoint renders the same way.
		{Endpoint{Project: "p", Location: "global", Model: "m"}, "vertex:p/global/m"},
		{Endpoint{Provider: ProviderAnthropic, Model: "claude-sonnet-5-5"}, "anthropic:claude-sonnet-5-5"},
		{Endpoint{Provider: ProviderAnthropic, InferenceGeo: "us", Model: "claude-sonnet-5-5"}, "anthropic:us/claude-sonnet-5-5"},
	} {
		if got := tc.ep.QualifiedModel(); got != tc.want {
			t.Errorf("QualifiedModel(%+v) = %q, want %q", tc.ep, got, tc.want)
		}
	}
}

func TestBYOEndpointDefaultsTheBoundPerProvider(t *testing.T) {
	br, err := BYOEndpoint(BYOSpec{Provider: ProviderBedrock, AWSRegion: "ap-southeast-5", Model: "global.anthropic.claude-sonnet-5-5"}, time.Minute)
	if err != nil {
		t.Fatalf("bedrock: %v", err)
	}
	if br.MaxOutputTokens != DefaultClaudeMaxOutputTokens || br.Timeout != time.Minute || !br.IsBedrock() {
		t.Errorf("bedrock endpoint %+v", br)
	}
	vx, err := BYOEndpoint(BYOSpec{Provider: ProviderVertex, VertexProject: "acme", VertexLocation: "us-central1", Model: "gemini-3.8-flash"}, 0)
	if err != nil {
		t.Fatalf("vertex: %v", err)
	}
	if vx.MaxOutputTokens != DefaultMaxOutputTokens || vx.Host() != "us-central1-aiplatform.googleapis.com" {
		t.Errorf("vertex endpoint %+v", vx)
	}
	an, err := BYOEndpoint(BYOSpec{Provider: ProviderAnthropic, Model: " claude-sonnet-5-5 ", InferenceGeo: " us "}, time.Minute)
	if err != nil {
		t.Fatalf("anthropic: %v", err)
	}
	if an.MaxOutputTokens != DefaultClaudeMaxOutputTokens || an.Model != "claude-sonnet-5-5" || an.InferenceGeo != "us" ||
		an.AWSRegion != "" || an.Project != "" || !an.IsAnthropic() {
		t.Errorf("anthropic endpoint %+v", an)
	}
	// The geography is optional.
	if ng, err := BYOEndpoint(BYOSpec{Provider: ProviderAnthropic, Model: "claude-sonnet-5-5"}, 0); err != nil || ng.InferenceGeo != "" {
		t.Errorf("anthropic without a geography: %+v, %v", ng, err)
	}
	set, _ := BYOEndpoint(BYOSpec{Provider: ProviderBedrock, AWSRegion: "r", Model: "m", MaxOutputTokens: 8000, ThinkingLevel: ThinkingLow}, 0)
	if set.MaxOutputTokens != 8000 || set.ThinkingLevel != ThinkingLow {
		t.Errorf("configured values not kept: %+v", set)
	}
}

func TestBYOEndpointRefusesWhatCannotBeCalled(t *testing.T) {
	for name, s := range map[string]BYOSpec{
		"no model":            {Provider: ProviderBedrock, AWSRegion: "r"},
		"bedrock no region":   {Provider: ProviderBedrock, Model: "m"},
		"vertex no project":   {Provider: ProviderVertex, VertexLocation: "l", Model: "m"},
		"unknown provider":    {Provider: "openai", Model: "m"},
		"bad level":           {Provider: ProviderBedrock, AWSRegion: "r", Model: "m", ThinkingLevel: "max"},
		"negative bound":      {Provider: ProviderBedrock, AWSRegion: "r", Model: "m", MaxOutputTokens: -1},
		"bound too high":      {Provider: ProviderBedrock, AWSRegion: "r", Model: "m", MaxOutputTokens: MaxGenerativeOutputTokens + 1},
		"anthropic no model":  {Provider: ProviderAnthropic, InferenceGeo: "us"},
		"anthropic bad level": {Provider: ProviderAnthropic, Model: "m", ThinkingLevel: "xhigh"},
	} {
		if _, err := BYOEndpoint(s, 0); !errors.Is(err, ErrInvalidBYOSpec) {
			t.Errorf("%s: err = %v, want ErrInvalidBYOSpec", name, err)
		}
	}
}
