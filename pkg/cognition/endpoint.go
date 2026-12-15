package cognition

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ErrNoModelInRegion is returned when the workspace's region has no generative
// model configured. Formation is UNAVAILABLE there, and that is the designed
// outcome rather than a fault: a workspace is region-pinned, that pin is a
// residency commitment for many customers, and inferring its conversation content
// in another region would break the commitment in the one direction nothing
// downstream can detect, since the stored memory looks identical either way.
//
// Callers map it to FAILED_PRECONDITION. It is deliberately NOT an Unimplemented:
// formation is implemented, and the same request against a workspace in another
// region succeeds.
var ErrNoModelInRegion = errors.New("no generative model configured for this region")

// Provider names the service a generative endpoint is served by.
type Provider string

// The providers a formation model can live on. ProviderVertex is the zero value's
// meaning as well as a spelled value: every endpoint the region registry builds
// leaves Provider empty, and it has always meant Vertex.
const (
	ProviderVertex           Provider = "vertex"
	ProviderBedrock          Provider = "bedrock"
	ProviderAnthropic        Provider = "anthropic"
	ProviderOpenAICompatible Provider = "openai_compat"
)

// NormalizeProvider parses a configured provider name into its canonical
// Provider value. An empty string defaults to ProviderVertex for backwards
// compatibility with existing Vertex generativeEndpoint configs.
func NormalizeProvider(raw string) (Provider, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ProviderVertex):
		return ProviderVertex, nil
	case string(ProviderBedrock):
		return ProviderBedrock, nil
	case string(ProviderAnthropic):
		return ProviderAnthropic, nil
	case string(ProviderOpenAICompatible), "openai_compatible", "openai-compatible":
		return ProviderOpenAICompatible, nil
	}
	return "", fmt.Errorf("cognition: generativeProvider %q is not %q, %q, %q, or \"openai_compatible\"",
		raw, ProviderVertex, ProviderBedrock, ProviderAnthropic)
}

// Endpoint is one generative model: a region's configured model, parsed out of the
// configured endpoint path, or an enterprise's own (BYO) model. Location is
// load-bearing rather than decorative: it selects the regional API host the call is
// made against, so an Endpoint carries its own residency.
type Endpoint struct {
	// Provider is empty or ProviderVertex for Vertex AI, ProviderBedrock for Amazon
	// Bedrock, ProviderAnthropic for the Claude API. Empty rather than always set, so the endpoints the registry has built
	// since before Bedrock existed are unchanged, field for field.
	Provider Provider
	// Project and Location place a Vertex endpoint. Unused on Bedrock.
	Project  string
	Location string
	// Model is the provider's model identifier: a Vertex publisher model, a
	// Bedrock model id or inference-profile id, or a Claude model id.
	Model string
	// AWSRegion is the Bedrock region the call is SENT to. On a `global.` inference
	// profile inference may run elsewhere (design D2c), so unlike Location it is not
	// a residency statement. Unused on Vertex.
	AWSRegion string
	// InferenceGeo is where the Claude API runs inference (`us`, `global`), sent on
	// every call when set. Empty sends none and takes the API's default. Unused
	// outside ProviderAnthropic.
	InferenceGeo string
	// BaseURL is the OpenAI-compatible API base URL (for example,
	// "http://agentgateway:3000/v1" or "https://api.openai.com/v1"). Unused
	// outside ProviderOpenAICompatible.
	BaseURL string
	// Timeout bounds ONE call to this endpoint, retry included. Zero means the
	// calling model's own bound, which is DefaultModelTimeout in production.
	//
	// It rides here rather than on the client because the bound is a property of
	// the MODEL, and the model is a per-region choice: a region running a thinking
	// model needs a different bound from one running a plain model, and the
	// endpoint is already the per-region object every call resolves. ParseEndpoint
	// never sets it; it comes from the region's configuration through NewRegistry.
	Timeout time.Duration
	// ThinkingLevel selects how much reasoning the model spends before answering
	// ("low", "medium", "high"). Empty means the MODEL'S OWN DEFAULT, which is what
	// this platform sent for its whole life before the field existed, so an
	// unconfigured region's behaviour does not change.
	//
	// It rides on the endpoint for the same reason Timeout does: how hard to think
	// is a property of the model a region runs, not of the process. Extraction and
	// reconciliation both use it, being the same kind of task.
	ThinkingLevel string
	// MaxOutputTokens bounds one call's output, reasoning included. Zero means
	// UNBOUNDED, and that is deliberate rather than a default waiting to be filled:
	// NewRegistry, the only way a formation obtains an endpoint, always sets it, so
	// every formation call is bounded, while an endpoint built from ParseEndpoint
	// alone (the LongMemEval answer and judge models) is left exactly as it was.
	MaxOutputTokens int
}

// endpointRe matches the configured endpoint form,
// `//aiplatform.googleapis.com/projects/P/locations/L/publishers/google/models/M`,
// with the leading host optional. It is the same string shape the embedding
// endpoint uses, which is deliberate: one endpoint vocabulary in config.yaml, and
// the `locations/` segment is the single place residency is written down.
var endpointRe = regexp.MustCompile(`^(?://[^/]+/)?projects/([^/]+)/locations/([^/]+)/publishers/([^/]+)/models/([^/]+)$`)

// ParseEndpoint parses a configured generative endpoint path.
//
// It is strict about the whole path rather than pulling out the pieces it needs.
// A path that nearly matches is a typo, and the failure modes of guessing at one
// are bad in different ways: a wrong location sends content to another region, a
// wrong project bills and audits somewhere unexpected, and a wrong model silently
// changes what gets remembered.
func ParseEndpoint(s string) (Endpoint, error) {
	m := endpointRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return Endpoint{}, fmt.Errorf("cognition: %q is not a generative endpoint path "+
			"(want //aiplatform.googleapis.com/projects/P/locations/L/publishers/google/models/M)", s)
	}
	return Endpoint{Project: m[1], Location: m[2], Model: m[4]}, nil
}

// IsBedrock reports whether the endpoint is served by Amazon Bedrock.
func (e Endpoint) IsBedrock() bool { return e.Provider == ProviderBedrock }

// IsAnthropic reports whether the endpoint is served by the Claude API.
func (e Endpoint) IsAnthropic() bool { return e.Provider == ProviderAnthropic }

// IsOpenAICompatible reports whether the endpoint is served by an
// OpenAI-compatible chat completions API.
func (e Endpoint) IsOpenAICompatible() bool { return e.Provider == ProviderOpenAICompatible }

// QualifiedModel names the model together with its provider and where it is
// called: `bedrock:<awsRegion>/<model>`, `vertex:<project>/<location>/<model>`,
// `anthropic:<model>` (`anthropic:<inferenceGeo>/<model>` with a geography), or
// `openai_compat:<host>/<model>`.
//
// It is what a BYO formation's token record carries in its model column, so usage
// grouped by model keeps an enterprise's own model apart from the platform's
// (which records the bare Model, as it always has) and names the account-side
// coordinates the customer reconciles against their provider bill.
func (e Endpoint) QualifiedModel() string {
	if e.IsBedrock() {
		return fmt.Sprintf("%s:%s/%s", ProviderBedrock, e.AWSRegion, e.Model)
	}
	if e.IsAnthropic() {
		if e.InferenceGeo != "" {
			return fmt.Sprintf("%s:%s/%s", ProviderAnthropic, e.InferenceGeo, e.Model)
		}
		return fmt.Sprintf("%s:%s", ProviderAnthropic, e.Model)
	}
	if e.IsOpenAICompatible() {
		return fmt.Sprintf("%s:%s/%s", ProviderOpenAICompatible, endpointHost(e.BaseURL), e.Model)
	}
	return fmt.Sprintf("%s:%s/%s/%s", ProviderVertex, e.Project, e.Location, e.Model)
}

func endpointHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

// ValidateOpenAIBaseURL validates and normalizes an OpenAI-compatible base URL.
// Both https and http are accepted so in-VPC endpoints (such as agentgateway,
// vLLM, SGLang, or Ollama) work without requiring public TLS termination.
// Embedded URL credentials are refused so secrets never enter URL logs or audit
// rows.
func ValidateOpenAIBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("an openai_compatible model needs a base_url")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("base_url %q must be an http or https URL with a host", raw)
	}
	if u.User != nil {
		return "", errors.New("base_url must not contain embedded credentials; use api_key instead")
	}
	return trimmed, nil
}

// Path renders the endpoint back to the resource path the API takes.
func (e Endpoint) Path() string {
	return fmt.Sprintf("projects/%s/locations/%s/publishers/google/models/%s", e.Project, e.Location, e.Model)
}

// GlobalLocation is the location value that means "let Vertex route this
// request", rather than naming a cloud region.
//
// IT IS A DELIBERATE RESIDENCY CHOICE AND MUST BE WRITTEN DOWN TO BE MADE. A
// global endpoint sends a region-pinned workspace's conversation to whichever
// region Vertex has capacity in, which varies per request and is not recorded
// anywhere afterwards. That is worse than a wrong FIXED region, where at least the
// destination is knowable. What makes it acceptable is that an operator declared
// it: the config must spell `global` in generativeLocation, and a copy-pasted
// regional endpoint still cannot masquerade as one.
//
// Its practical justification is that model availability is not uniform across
// regions. Measured on Vertex AI: gemini-2.5-flash-lite serves us-central1 and not
// asia-northeast1, and gemini-3.7-flash serves neither, only global.
const GlobalLocation = "global"

// Host is the API host for this endpoint: the regional host for a region, and the
// unprefixed one for GlobalLocation.
//
// The regional host is what keeps a regional call in its region; the global host is
// what gives up that property, which is why nothing derives one from the other by
// accident.
func (e Endpoint) Host() string {
	if e.Location == GlobalLocation {
		return "aiplatform.googleapis.com"
	}
	return e.Location + "-aiplatform.googleapis.com"
}

// Global reports whether this endpoint gives up region pinning.
func (e Endpoint) Global() bool { return e.Location == GlobalLocation }

// locationWord describes where an endpoint points, for an error a human reads.
// "global" on its own reads as a typo in a sentence about regions, so it is spelled
// out.
func (e Endpoint) locationWord() string {
	if e.Global() {
		return "the global endpoint"
	}
	return "region " + e.Location
}

// Bound is how long one call to this endpoint may take: the region's configured
// bound, or the platform default when it configured none.
//
// It is what a caller should be TOLD when a call runs out of time, and what an
// operator tool should print, so the number in a message and the deadline that
// produced it come from one place. VertexModel.boundFor answers a narrower
// question (what THIS client will hold the call to, which a test can set
// differently); in production the two agree.
func (e Endpoint) Bound() time.Duration {
	if e.Timeout > 0 {
		return e.Timeout
	}
	return DefaultModelTimeout
}

// GenerateURL is the generateContent URL for this endpoint.
func (e Endpoint) GenerateURL() string {
	return fmt.Sprintf("https://%s/v1/%s:generateContent", e.Host(), e.Path())
}

// Registry maps a Jennah region id to the generative model formation runs in that
// region, and is the ONLY way a formation obtains an endpoint.
//
// It has no default and no fallback, and that absence is the whole design. A
// resolver that answered an unconfigured region with some other region's endpoint
// would be indistinguishable from a working one in every test that did not check
// which region answered, and the damage (a region-pinned workspace's conversation
// inferred elsewhere) leaves no trace in the stored result. So an unconfigured
// region is an error, permanently, and there is no code path from a region id to
// an endpoint that is not this one.
type Registry struct {
	byRegion map[string]Endpoint
}

// GenerativeSpec is one region's generative configuration as the registry takes
// it: the endpoint path, and the bound calls to it are held to.
//
// A struct rather than two parallel maps, so a region's endpoint and its bound
// cannot be supplied for different sets of regions.
type GenerativeSpec struct {
	// Provider selects the generative backend for this region: "" / "vertex"
	// (default when Endpoint is set), "openai_compatible" / "openai_compat",
	// "bedrock", or "anthropic".
	Provider Provider
	// Endpoint is the configured Vertex endpoint path (used when Provider is ""
	// or ProviderVertex). Empty means the region has no Vertex model.
	Endpoint string
	// BaseURL is the OpenAI-compatible chat completions base URL (used for
	// ProviderOpenAICompatible).
	BaseURL string
	// Location is the AWS region (for ProviderBedrock) or optional inference
	// geography (for ProviderAnthropic).
	Location string
	// Model is the provider model ID (for ProviderOpenAICompatible,
	// ProviderBedrock, and ProviderAnthropic).
	Model string
	// Timeout bounds one call in this region. Zero means DefaultModelTimeout;
	// above MaxGenerativeTimeout is refused.
	Timeout time.Duration
	// ThinkingLevel is the region's reasoning setting. Empty means the model's own
	// default; an unrecognised value is refused rather than passed through, because
	// the API rejects it per call and the region would then fail every formation at
	// run time instead of refusing at startup.
	ThinkingLevel string
	// MaxOutputTokens bounds one call's output in this region. Zero means the
	// provider default (DefaultMaxOutputTokens for Vertex and OpenAI-compatible,
	// DefaultClaudeMaxOutputTokens for Bedrock and Anthropic), never unbounded;
	// above MaxGenerativeOutputTokens is refused.
	MaxOutputTokens int
}

// Configured reports whether this region declares a generative model.
func (s GenerativeSpec) Configured() bool {
	return strings.TrimSpace(string(s.Provider)) != "" ||
		strings.TrimSpace(s.Endpoint) != "" ||
		strings.TrimSpace(s.BaseURL) != "" ||
		strings.TrimSpace(s.Model) != ""
}

// NewRegistry builds the registry from a region id -> generative spec map. A
// region with no generative configuration is OMITTED rather than rejected: not
// configuring a model is how an operator says formation is unavailable there. A
// region whose path or provider spec is malformed IS rejected, because that is a
// typo, and treating it as "unavailable" would turn a broken config into a quiet
// feature outage.
//
// A bound above MaxGenerativeTimeout is rejected here as well as at startup
// (app.Config.ValidateGenerativeEndpoints), so no caller that builds a registry
// directly, the harness and dp-smoke included, can run under a bound the served
// deployment would refuse.
func NewRegistry(specs map[string]GenerativeSpec) (*Registry, error) {
	r := &Registry{byRegion: map[string]Endpoint{}}
	regions := make([]string, 0, len(specs))
	for id := range specs {
		regions = append(regions, id)
	}
	sort.Strings(regions) // deterministic error on a config with several bad entries
	for _, id := range regions {
		spec := specs[id]
		if !spec.Configured() {
			continue
		}
		prov, err := NormalizeProvider(string(spec.Provider))
		if err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		var ep Endpoint
		switch prov {
		case ProviderVertex:
			if strings.TrimSpace(spec.Endpoint) == "" {
				return nil, fmt.Errorf("region %s: generativeProvider %q requires generativeEndpoint", id, ProviderVertex)
			}
			ep, err = ParseEndpoint(spec.Endpoint)
			if err != nil {
				return nil, fmt.Errorf("region %s: %w", id, err)
			}
		case ProviderOpenAICompatible:
			baseURL, err := ValidateOpenAIBaseURL(spec.BaseURL)
			if err != nil {
				return nil, fmt.Errorf("region %s: %w", id, err)
			}
			model := strings.TrimSpace(spec.Model)
			if model == "" {
				return nil, fmt.Errorf("region %s: generativeProvider \"openai_compatible\" requires generativeModel", id)
			}
			ep = Endpoint{Provider: ProviderOpenAICompatible, BaseURL: baseURL, Model: model}
		case ProviderBedrock:
			awsRegion := strings.TrimSpace(spec.Location)
			model := strings.TrimSpace(spec.Model)
			if awsRegion == "" || model == "" {
				return nil, fmt.Errorf("region %s: generativeProvider %q requires generativeLocation (AWS region) and generativeModel", id, ProviderBedrock)
			}
			ep = Endpoint{Provider: ProviderBedrock, AWSRegion: awsRegion, Model: model}
		case ProviderAnthropic:
			model := strings.TrimSpace(spec.Model)
			if model == "" {
				return nil, fmt.Errorf("region %s: generativeProvider %q requires generativeModel", id, ProviderAnthropic)
			}
			ep = Endpoint{Provider: ProviderAnthropic, InferenceGeo: strings.TrimSpace(spec.Location), Model: model}
		}
		if err := ValidateTimeout(spec.Timeout); err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		if err := ValidateThinkingLevel(spec.ThinkingLevel); err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		if err := ValidateMaxOutputTokens(spec.MaxOutputTokens); err != nil {
			return nil, fmt.Errorf("region %s: %w", id, err)
		}
		ep.Timeout = spec.Timeout
		ep.ThinkingLevel = spec.ThinkingLevel
		// The default is applied HERE rather than when the request is marshalled, so
		// it reaches every formation call and nothing else (see Endpoint).
		ep.MaxOutputTokens = spec.MaxOutputTokens
		if ep.MaxOutputTokens == 0 {
			ep.MaxOutputTokens = DefaultBYOMaxOutput(ep.Provider)
		}
		r.byRegion[id] = ep
	}
	return r, nil
}

// ValidateTimeout reports whether a region may be configured with this bound.
//
// Exported so the startup check refuses the same values for the same reasons
// rather than restating them: one rule, named once, applied wherever a bound is
// accepted. The caller names WHERE the value came from, since that is spelled
// differently in a config path and in a registry.
// The reasoning levels the generative API accepts.
const (
	ThinkingLow    = "low"
	ThinkingMedium = "medium"
	ThinkingHigh   = "high"
)

// ValidateThinkingLevel accepts those levels, plus empty for "say nothing and take
// the model's default".
//
// Refused at startup rather than at the call, because the alternative is a region
// that starts clean and then fails every formation with a 400 the caller cannot act
// on, which is the same reasoning ValidateTimeout is applied under.
func ValidateThinkingLevel(level string) error {
	return validateThinkingLevelAs("generativeThinking", level)
}

// validateThinkingLevelAs is ValidateThinkingLevel naming the field the way its
// reader wrote it (fix-approvals-cognition-error-text): the config key for a
// region, the request field for a caller's own formation model.
func validateThinkingLevelAs(field, level string) error {
	switch level {
	case "", ThinkingLow, ThinkingMedium, ThinkingHigh:
		return nil
	}
	return fmt.Errorf("%s %q is not a level; use %q, %q or %q, or leave it unset for the model's default",
		field, level, ThinkingLow, ThinkingMedium, ThinkingHigh)
}

// ValidateMaxOutputTokens accepts zero (take DefaultMaxOutputTokens) and any
// positive bound up to MaxGenerativeOutputTokens.
//
// Refused at startup for the same reason as a bad thinking level: the model rejects
// an out-of-range value on every call, so a region that started with one would fail
// every formation instead of refusing once, naming itself.
func ValidateMaxOutputTokens(n int) error {
	return validateMaxOutputTokensAs("generativeMaxOutputTokens", n)
}

// validateMaxOutputTokensAs is ValidateMaxOutputTokens naming the field the way its
// reader wrote it, as validateThinkingLevelAs does.
func validateMaxOutputTokensAs(field string, n int) error {
	switch {
	case n < 0:
		return fmt.Errorf("%s %d is negative; use a bound from 1 to %d, or leave it unset for the platform default of %d",
			field, n, MaxGenerativeOutputTokens, DefaultMaxOutputTokens)
	case n > MaxGenerativeOutputTokens:
		return fmt.Errorf("%s %d exceeds the %d the model accepts; use a bound from 1 to %d, or leave it unset for the platform default of %d",
			field, n, MaxGenerativeOutputTokens, MaxGenerativeOutputTokens, DefaultMaxOutputTokens)
	}
	return nil
}

func ValidateTimeout(d time.Duration) error {
	switch {
	case d < 0:
		return fmt.Errorf("generativeTimeout %v is negative; a bound is how long to wait, and there is no such thing as waiting backwards", d)
	case d > MaxGenerativeTimeout:
		return fmt.Errorf("generativeTimeout %v exceeds the %v ceiling; "+
			"%d calls at that bound plus the %v retrieval-and-commit allowance would outlive the %v a formation request is given, "+
			"so a client could be told a formation failed while the server completed and committed it",
			d, MaxGenerativeTimeout, callsPerFormation, formationOverheadAllowance, requestCeiling)
	}
	return nil
}

// For returns the generative endpoint for region, or ErrNoModelInRegion.
//
// A nil Registry resolves nothing, so a deployment that never built one refuses
// formation everywhere instead of panicking on the first request.
func (r *Registry) For(region string) (Endpoint, error) {
	if r == nil {
		return Endpoint{}, ErrNoModelInRegion
	}
	ep, ok := r.byRegion[region]
	if !ok {
		return Endpoint{}, ErrNoModelInRegion
	}
	return ep, nil
}

// Regions lists the regions formation is available in, sorted. For operator
// output and for documenting which regions support formation.
func (r *Registry) Regions() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.byRegion))
	for id := range r.byRegion {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// BYOSpec is an enterprise's own formation model as it is stored: the provider, the
// model's coordinates, and the settings the enterprise chose.
type BYOSpec struct {
	Provider Provider
	// Bedrock.
	AWSRegion string
	// Vertex.
	VertexProject  string
	VertexLocation string
	// Anthropic: where the Claude API runs inference, or empty for its default.
	InferenceGeo string
	// OpenAI-compatible: base URL of the chat completions API.
	OpenAIBaseURL string
	// Model is the provider's model id (Bedrock: a model or inference-profile id).
	Model string
	// ThinkingLevel is empty for the provider's default, or one of the platform's
	// levels.
	ThinkingLevel string
	// MaxOutputTokens is zero for the provider's default (see DefaultBYOMaxOutput).
	MaxOutputTokens int
}

// DefaultBYOMaxOutput is the output bound a BYO model's calls are held to when the
// enterprise configured none: DefaultClaudeMaxOutputTokens on Bedrock and on the
// Claude API (sized from the Claude measurements), and the platform's own default
// on Vertex, whose models are the ones that default was measured on.
func DefaultBYOMaxOutput(p Provider) int {
	if p == ProviderBedrock || p == ProviderAnthropic {
		return DefaultClaudeMaxOutputTokens
	}
	return DefaultMaxOutputTokens
}

// ErrInvalidBYOSpec reports a BYO model description that cannot be called as
// written. Callers map it to InvalidArgument: it is the request that is wrong, not
// the model.
var ErrInvalidBYOSpec = errors.New("invalid formation model")

// BYOEndpoint builds the endpoint every call to an enterprise's own model is made
// against, from its stored spec, with timeout as the time bound (the workspace
// region's, design D7).
//
// The ONLY constructor for a BYO endpoint, so the per-provider default bound and
// the static validation are applied in one place for the formation path and for the
// probe at set time alike: a model that passed its probe is called on exactly the
// terms it was probed on.
func BYOEndpoint(s BYOSpec, timeout time.Duration) (Endpoint, error) {
	ep := Endpoint{
		Provider:        s.Provider,
		Model:           strings.TrimSpace(s.Model),
		ThinkingLevel:   s.ThinkingLevel,
		MaxOutputTokens: s.MaxOutputTokens,
		Timeout:         timeout,
	}
	if ep.Model == "" {
		return Endpoint{}, fmt.Errorf("%w: a model is required", ErrInvalidBYOSpec)
	}
	switch s.Provider {
	case ProviderBedrock:
		ep.AWSRegion = strings.TrimSpace(s.AWSRegion)
		if ep.AWSRegion == "" {
			return Endpoint{}, fmt.Errorf("%w: a bedrock model needs an AWS region", ErrInvalidBYOSpec)
		}
	case ProviderVertex:
		ep.Project, ep.Location = strings.TrimSpace(s.VertexProject), strings.TrimSpace(s.VertexLocation)
		if ep.Project == "" || ep.Location == "" {
			return Endpoint{}, fmt.Errorf("%w: a vertex model needs a project and a location", ErrInvalidBYOSpec)
		}
	case ProviderAnthropic:
		// The geography is optional and not checked against a list here: the API
		// refuses an unknown one with its allowed values, which the probe reports
		// at set time as the model step, and the list is the API's to grow.
		ep.InferenceGeo = strings.TrimSpace(s.InferenceGeo)
	case ProviderOpenAICompatible:
		baseURL, err := ValidateOpenAIBaseURL(s.OpenAIBaseURL)
		if err != nil {
			return Endpoint{}, fmt.Errorf("%w: %v", ErrInvalidBYOSpec, err)
		}
		ep.BaseURL = baseURL
	default:
		return Endpoint{}, fmt.Errorf("%w: provider %q is not %q, %q, %q, or %q", ErrInvalidBYOSpec, s.Provider, ProviderBedrock, ProviderVertex, ProviderAnthropic, ProviderOpenAICompatible)
	}
	// Named as the caller's request spells them: this spec came from the API, not
	// from a region's config.
	if err := validateThinkingLevelAs("thinking_level", s.ThinkingLevel); err != nil {
		return Endpoint{}, fmt.Errorf("%w: %v", ErrInvalidBYOSpec, err)
	}
	if err := validateMaxOutputTokensAs("max_output_tokens", s.MaxOutputTokens); err != nil {
		return Endpoint{}, fmt.Errorf("%w: %v", ErrInvalidBYOSpec, err)
	}
	if ep.MaxOutputTokens == 0 {
		ep.MaxOutputTokens = DefaultBYOMaxOutput(s.Provider)
	}
	return ep, nil
}
