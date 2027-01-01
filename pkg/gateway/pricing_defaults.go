package gateway

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
)

//go:embed pricing_defaults.json
var embeddedDefaultPricingJSON []byte

type defaultPriceCatalog struct {
	SchemaVersion int                  `json:"schema_version"`
	GeneratedAt   string               `json:"generated_at"`
	Source        defaultPriceSource   `json:"source"`
	Prices        []defaultPriceRecord `json:"prices"`
}

type defaultPriceSource struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Ref       string   `json:"ref,omitempty"`
	Providers []string `json:"providers"`
	AsOfDate  string   `json:"as_of_date"`
}

type defaultPriceRecord struct {
	Pattern                    string                    `json:"pattern"`
	Provider                   string                    `json:"provider"`
	InputMicrosPer1M           int64                     `json:"input_micros_per_1m"`
	OutputMicrosPer1M          int64                     `json:"output_micros_per_1m"`
	CachedInputMicrosPer1M     int64                     `json:"cached_input_micros_per_1m,omitempty"`
	CacheWriteInputMicrosPer1M int64                     `json:"cache_write_input_micros_per_1m,omitempty"`
	Long                       *defaultLongContextRecord `json:"long,omitempty"`
	Retained                   bool                      `json:"retained,omitempty"`
}

type defaultLongContextRecord struct {
	AboveInputTokens           int64 `json:"above_input_tokens"`
	InputMicrosPer1M           int64 `json:"input_micros_per_1m"`
	OutputMicrosPer1M          int64 `json:"output_micros_per_1m"`
	CachedInputMicrosPer1M     int64 `json:"cached_input_micros_per_1m,omitempty"`
	CacheWriteInputMicrosPer1M int64 `json:"cache_write_input_micros_per_1m,omitempty"`
}

// DefaultModelPricing is the built-in micro-USD list price table, assembled
// from curatedModelPricing ahead of the embedded pricing_defaults.json catalog.
// Operator overrides in gateway.modelPricing and extension catalog Overrides
// are evaluated ahead of it; extension catalog Fallbacks are evaluated after it.
//
// Entries name exact models, plus their dated versions, and never a whole
// family: a new model must be unpriced until someone adds its price, not take
// the price of an older one. The first match wins, so Bedrock entries, which
// cost more, come before the general ones.
var (
	curatedModelPricing  = buildCuratedDefaultPricing()
	embeddedModelPricing = loadEmbeddedDefaultPricing()
	DefaultModelPricing  = mergeDefaultPricing(curatedModelPricing, embeddedModelPricing)
)

// usd is a rate in USD per 1,000,000 tokens.
type usd float64

func (u usd) micros() int64 { return int64(float64(u)*1_000_000 + 0.5) }

type rates struct {
	in, out, cached, cacheWrite usd
	long                        *longRates
}

type longRates struct {
	above                       int64
	in, out, cached, cacheWrite usd
}

func (r rates) price(pattern string) ModelPrice {
	p := ModelPrice{
		Pattern:                    pattern,
		InputMicrosPer1M:           r.in.micros(),
		OutputMicrosPer1M:          r.out.micros(),
		CachedInputMicrosPer1M:     r.cached.micros(),
		CacheWriteInputMicrosPer1M: r.cacheWrite.micros(),
	}
	if r.long != nil {
		p.Long = &LongContextPrice{
			AboveInputTokens:           r.long.above,
			InputMicrosPer1M:           r.long.in.micros(),
			OutputMicrosPer1M:          r.long.out.micros(),
			CachedInputMicrosPer1M:     r.long.cached.micros(),
			CacheWriteInputMicrosPer1M: r.long.cacheWrite.micros(),
		}
	}
	return p
}

func (r rates) times(f usd) rates {
	out := rates{in: r.in * f, out: r.out * f, cached: r.cached * f, cacheWrite: r.cacheWrite * f}
	if r.long != nil {
		out.long = &longRates{
			above: r.long.above, in: r.long.in * f, out: r.long.out * f,
			cached: r.long.cached * f, cacheWrite: r.long.cacheWrite * f,
		}
	}
	return out
}

// withAnthropicCacheWrite sets the standard 5-minute Anthropic prompt cache
// write rate (1.25x input) on both base and long-context tiers.
func (r rates) withAnthropicCacheWrite() rates {
	r.cacheWrite = r.in * 1.25
	if r.long != nil {
		l := *r.long
		l.cacheWrite = l.in * 1.25
		r.long = &l
	}
	return r
}

// openAILong adds OpenAI's long-context rates: above 272,000 input tokens,
// input costs 2 times as much and output 1.5 times.
func (r rates) openAILong() rates {
	r.long = &longRates{above: 272_000, in: r.in * 2, out: r.out * 1.5, cached: r.cached * 2}
	return r
}

// bedrockRegional is what Bedrock's regional and geographic endpoints add to
// the global price, for Claude 4.5 and later.
const bedrockRegional = 1.1

func loadEmbeddedDefaultPricing() []ModelPrice {
	var cat defaultPriceCatalog
	if err := json.Unmarshal(embeddedDefaultPricingJSON, &cat); err != nil {
		panic(fmt.Sprintf("gateway: parse embedded pricing_defaults.json: %v", err))
	}
	if cat.SchemaVersion != 1 {
		panic(fmt.Sprintf("gateway: unsupported pricing_defaults.json schema_version %d", cat.SchemaVersion))
	}
	embedded := make([]ModelPrice, 0, len(cat.Prices))
	for _, r := range cat.Prices {
		p := ModelPrice{
			Pattern:                    r.Pattern,
			InputMicrosPer1M:           r.InputMicrosPer1M,
			OutputMicrosPer1M:          r.OutputMicrosPer1M,
			CachedInputMicrosPer1M:     r.CachedInputMicrosPer1M,
			CacheWriteInputMicrosPer1M: r.CacheWriteInputMicrosPer1M,
		}
		if r.Long != nil {
			p.Long = &LongContextPrice{
				AboveInputTokens:           r.Long.AboveInputTokens,
				InputMicrosPer1M:           r.Long.InputMicrosPer1M,
				OutputMicrosPer1M:          r.Long.OutputMicrosPer1M,
				CachedInputMicrosPer1M:     r.Long.CachedInputMicrosPer1M,
				CacheWriteInputMicrosPer1M: r.Long.CacheWriteInputMicrosPer1M,
			}
		}
		embedded = append(embedded, p)
	}
	return embedded
}

func mergeDefaultPricing(curated, embedded []ModelPrice) []ModelPrice {
	out := make([]ModelPrice, 0, len(curated)+len(embedded))
	seen := make(map[string]bool, len(curated)+len(embedded))
	for _, p := range curated {
		key := strings.ToLower(strings.TrimSpace(p.Pattern))
		out = append(out, p)
		seen[key] = true
	}
	for _, p := range embedded {
		key := strings.ToLower(strings.TrimSpace(p.Pattern))
		if key == "" || seen[key] {
			continue
		}
		out = append(out, p)
		seen[key] = true
	}
	return out
}

func buildCuratedDefaultPricing() []ModelPrice {
	var t []ModelPrice
	add := func(r rates, id string, suffixes ...string) {
		for _, s := range suffixes {
			t = append(t, r.price(id+s))
		}
	}

	// Anthropic Claude, called directly, on Vertex AI, or on Bedrock.
	claude := func(id string, regional usd, r rates) {
		r = r.withAnthropicCacheWrite()
		suffixes := []string{"", "-20*", "@*", "-v1*"}
		if regional != 1 {
			add(r, "*global.anthropic."+id, suffixes...)
			add(r.times(regional), "*anthropic."+id, suffixes...)
		}
		add(r, "*"+id, suffixes...)
	}
	for _, name := range []string{"fable", "mythos"} {
		claude("claude-"+name+"-5-2", bedrockRegional, rates{in: 8, out: 40, cached: 0.20})
		claude("claude-"+name+"-5-1", bedrockRegional, rates{in: 10, out: 50, cached: 0.25})
		claude("claude-"+name+"-5", bedrockRegional, rates{in: 10, out: 50, cached: 1})
	}
	claude("claude-opus-5-6", bedrockRegional, rates{in: 4, out: 20, cached: 0.20})
	claude("claude-opus-5-5", bedrockRegional, rates{in: 4, out: 20, cached: 0.20})
	for _, v := range []string{"5", "4-8", "4-7", "4-6", "4-5"} {
		claude("claude-opus-"+v, bedrockRegional, rates{in: 5, out: 25, cached: 0.50})
	}
	for _, v := range []string{"4-1", "4"} {
		claude("claude-opus-"+v, 1, rates{in: 15, out: 75, cached: 1.50})
	}
	claude("claude-sonnet-5-6", bedrockRegional, rates{in: 2, out: 10, cached: 0.10})
	claude("claude-sonnet-5-5", bedrockRegional, rates{in: 2, out: 10, cached: 0.10})
	claude("claude-sonnet-5", bedrockRegional, rates{in: 2, out: 10, cached: 0.20})
	for _, v := range []string{"4-6", "4-5"} {
		claude("claude-sonnet-"+v, bedrockRegional, rates{in: 3, out: 15, cached: 0.30})
	}
	claude("claude-sonnet-4", 1, rates{in: 3, out: 15, cached: 0.30})
	claude("claude-haiku-5-5", bedrockRegional, rates{in: 0.10, out: 0.50, cached: 0.01,
		long: &longRates{above: 100_000, in: 0.50, out: 2.50, cached: 0.05}})
	claude("claude-haiku-4-5", bedrockRegional, rates{in: 1, out: 5, cached: 0.10})
	// Retired by Anthropic, kept for installs that still reach them.
	add((rates{in: 3, out: 15, cached: 0.30}).withAnthropicCacheWrite(), "*claude-3-7-sonnet*", "")
	add((rates{in: 3, out: 15, cached: 0.30}).withAnthropicCacheWrite(), "*claude-3-5-sonnet*", "")
	add((rates{in: 0.80, out: 4, cached: 0.08}).withAnthropicCacheWrite(), "*claude-3-5-haiku*", "")

	// Amazon Ergo, Nova, and Titan.
	add(rates{in: 1.10, out: 3.30, cached: 0.033, cacheWrite: 1.375}, "*amazon.ergo-1.0", "", "-v1*")
	add(rates{in: 0.33, out: 2.75, cached: 0.0825}, "*nova-2-lite", "", "-v1*")
	add(rates{in: 0.80, out: 3.20, cached: 0.20}, "*nova-pro", "", "-v1*")
	add(rates{in: 0.06, out: 0.24, cached: 0.015}, "*nova-lite", "", "-v1*")
	add(rates{in: 0.035, out: 0.14, cached: 0.00875}, "*nova-micro", "", "-v1*")
	add(rates{in: 0.02}, "*titan-embed*", "")

	// OpenAI models on Bedrock, at its regional price.
	for id, r := range map[string]rates{
		"gpt-6.2-astra": {in: 8.80, out: 44, cached: 0.44},
		"gpt-6.2-sol":   {in: 2.20, out: 11, cached: 0.11},
		"gpt-6.1-sol":   {in: 2.20, out: 11, cached: 0.11},
		"gpt-6.1-terra": {in: 1.10, out: 5.50, cached: 0.055},
		"gpt-6-astra":   {in: 11, out: 55, cached: 1.10},
		"gpt-6-sol":     {in: 2.20, out: 11, cached: 0.22},
		"gpt-6-luna":    {in: 0.11, out: 0.55, cached: 0.011},
		"gpt-5.6-sol":   {in: 4.40, out: 22, cached: 0.44},
		"gpt-5.6-terra": {in: 2.20, out: 13.20, cached: 0.22},
		"gpt-5.6-luna":  {in: 0.22, out: 1.32, cached: 0.022},
		"gpt-5.5":       {in: 5.50, out: 33, cached: 0.55},
		"gpt-5.4":       {in: 2.75, out: 16.50, cached: 0.275},
	} {
		add(r.openAILong(), "*openai."+id, "", "-20*")
	}
	add(rates{in: 0.15, out: 0.60}, "*openai.gpt-oss-120b", "", "-1:0")
	add(rates{in: 0.07, out: 0.30}, "*openai.gpt-oss-20b", "", "-1:0")

	// OpenAI, called directly.
	for id, r := range map[string]rates{
		"gpt-6.3-astra": {in: 8, out: 40, cached: 0.40},
		"gpt-6.2-astra": {in: 8, out: 40, cached: 0.40},
		"gpt-6.2-sol":   {in: 2, out: 10, cached: 0.10},
		"gpt-6.1-sol":   {in: 2, out: 10, cached: 0.10},
		"gpt-6.1-terra": {in: 1, out: 5, cached: 0.05},
		"gpt-6-astra":   {in: 10, out: 50, cached: 1},
		"gpt-6-sol":     {in: 2, out: 10, cached: 0.20},
		"gpt-6-luna":    {in: 0.10, out: 0.50, cached: 0.01},
		"gpt-5.6-sol":   {in: 5, out: 30, cached: 0.50},
		"gpt-5.6-terra": {in: 2, out: 12, cached: 0.20},
		"gpt-5.6-luna":  {in: 0.20, out: 1.20, cached: 0.02},
		"gpt-5.5":       {in: 5, out: 30, cached: 0.50},
		"gpt-5.5-pro":   {in: 30, out: 180},
		"gpt-5.4":       {in: 2.50, out: 15, cached: 0.25},
		"gpt-5.4-pro":   {in: 30, out: 180},
	} {
		add(r.openAILong(), id, "", "-20*")
	}
	for id, r := range map[string]rates{
		"gpt-5.4-mini":  {in: 0.75, out: 4.50, cached: 0.075},
		"gpt-5.4-nano":  {in: 0.20, out: 1.25, cached: 0.02},
		"gpt-5.3-codex": {in: 1.75, out: 14, cached: 0.175},
		"gpt-5.2":       {in: 1.75, out: 14, cached: 0.175},
		"gpt-5.2-pro":   {in: 21, out: 168},
		"gpt-5.1":       {in: 1.25, out: 10, cached: 0.125},
		"gpt-4.1":       {in: 2, out: 8, cached: 0.50},
		"gpt-4.1-mini":  {in: 0.40, out: 1.60, cached: 0.10},
		"gpt-4o":        {in: 2.50, out: 10, cached: 1.25},
		"gpt-4o-mini":   {in: 0.15, out: 0.60, cached: 0.075},
		// No longer on OpenAI's price page; last known prices.
		"gpt-4.1-nano": {in: 0.10, out: 0.40, cached: 0.025},
		"o4-mini":      {in: 1.10, out: 4.40, cached: 0.275},
		"o3-mini":      {in: 1.10, out: 4.40, cached: 0.55},
		// Embeddings.
		"text-embedding-3-small": {in: 0.02},
		"text-embedding-3-large": {in: 0.13},
		"text-embedding-ada-002": {in: 0.10},
	} {
		add(r, id, "", "-20*")
	}

	// Google Gemini, at the global endpoint's price for text. Non-global
	// endpoints cost 10% more for Gemini 3 and later, and some models charge
	// more for audio; neither shows in the model name.
	for id, r := range map[string]rates{
		"gemini-4-neon":     {in: 3, out: 15, cached: 0.15},
		"gemini-4-carbon":   {in: 4, out: 20, cached: 0.20},
		"gemini-4-argon":    {in: 4, out: 20, cached: 0.20},
		"gemini-4-hydrogen": {in: 1.50, out: 7.50, cached: 0.075},
		"gemini-helium":     {in: 1.50, out: 7.50, cached: 0.075},
		// Prices from 2027-01-01. Until then Google charges half.
		"gemini-3.8-flash": {in: 1.50, out: 7.50, cached: 0.15},
		"gemini-3.7-flash": {in: 1.50, out: 7.50, cached: 0.15},
		"gemini-3.6-flash": {in: 1.50, out: 7.50, cached: 0.15},

		"gemini-3.5-flash":      {in: 1.50, out: 9, cached: 0.15},
		"gemini-3.5-flash-lite": {in: 0.30, out: 2.50, cached: 0.03},
		"gemini-3.1-flash-lite": {in: 0.25, out: 1.50, cached: 0.025},
		"gemini-3.1-pro-preview": {in: 2, out: 12, cached: 0.20,
			long: &longRates{above: 200_000, in: 4, out: 18, cached: 0.40}},
		"gemini-2.5-pro": {in: 1.25, out: 10, cached: 0.125,
			long: &longRates{above: 200_000, in: 2.50, out: 15, cached: 0.25}},
		"gemini-2.5-flash":      {in: 0.30, out: 2.50, cached: 0.03},
		"gemini-2.5-flash-lite": {in: 0.10, out: 0.40, cached: 0.01},
		"gemini-embedding-001":  {in: 0.15},
		"gemini-embedding-2":    {in: 0.20},
	} {
		add(r, "*"+id, "", "@*")
	}
	return t
}
