package gateway

import (
	"regexp"
	"strings"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// ModelPrice holds integer micro-USD rates per 1,000,000 tokens for a model
// name or '*' glob pattern (1 USD = 1,000,000 micros).
type ModelPrice struct {
	Pattern           string
	InputMicrosPer1M  int64
	OutputMicrosPer1M int64
	// CachedInputMicrosPer1M prices input tokens read from a prompt cache. Zero
	// means no cached rate is known, and charges them at the input rate.
	CachedInputMicrosPer1M int64
	// CacheWriteInputMicrosPer1M prices input tokens written to a prompt cache.
	// Zero means no cache-write rate is known, and charges them at the input rate.
	CacheWriteInputMicrosPer1M int64
	// Long replaces the rates above for every token of a request whose input is
	// longer than Long.AboveInputTokens. Nil when the model has one price.
	Long *LongContextPrice
}

// LongContextPrice holds the rates a provider charges for long prompts.
type LongContextPrice struct {
	AboveInputTokens           int64
	InputMicrosPer1M           int64
	OutputMicrosPer1M          int64
	CachedInputMicrosPer1M     int64
	CacheWriteInputMicrosPer1M int64
}

// PricingTable resolves model names to deterministic integer micro-USD costs.
type PricingTable struct {
	overrides []ModelPrice
	defaults  []ModelPrice
	embedded  []ModelPrice
	fallbacks []ModelPrice
}

// NewPricingTable builds a PricingTable merging operator overrides ahead of
// DefaultModelPricing.
func NewPricingTable(overrides []ModelPrice) *PricingTable {
	return NewPricingTableWithFallbacks(overrides, nil)
}

// NewPricingTableWithFallbacks builds a PricingTable merging overrides ahead of
// DefaultModelPricing and fallbacks behind DefaultModelPricing.
func NewPricingTableWithFallbacks(overrides, fallbacks []ModelPrice) *PricingTable {
	clean := func(in []ModelPrice) []ModelPrice {
		if len(in) == 0 {
			return nil
		}
		cp := make([]ModelPrice, 0, len(in))
		for _, o := range in {
			if pat := strings.TrimSpace(o.Pattern); pat != "" {
				o.Pattern = pat
				cp = append(cp, o)
			}
		}
		return cp
	}
	return &PricingTable{
		overrides: clean(overrides),
		defaults:  curatedModelPricing,
		embedded:  embeddedModelPricing,
		fallbacks: clean(fallbacks),
	}
}

// Lookup finds the price of model, preferring exact matches in overrides, then
// glob matches in overrides, then defaults.
func (t *PricingTable) Lookup(model string) (ModelPrice, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ModelPrice{}, false
	}
	p, origin := t.lookup(m)
	return p, origin != PriceOriginNone
}

func (t *PricingTable) lookup(lowerModel string) (ModelPrice, PriceOrigin) {
	if t == nil {
		t = &PricingTable{defaults: curatedModelPricing, embedded: embeddedModelPricing}
	}
	if p, ok := lookupSlice(t.overrides, lowerModel, undatedModel(lowerModel)); ok {
		return p, PriceOriginServer
	}
	if p, ok := lookupSlice(t.defaults, lowerModel); ok {
		return p, PriceOriginBuiltIn
	}
	if p, ok := lookupSlice(t.embedded, lowerModel); ok {
		return p, PriceOriginBuiltIn
	}
	if p, ok := lookupSlice(t.fallbacks, lowerModel, undatedModel(lowerModel)); ok {
		return p, PriceOriginServer
	}
	return ModelPrice{}, PriceOriginNone
}

var modelDateSuffix = regexp.MustCompile(`[-@]20\d{2}(-?)\d{2}(-?)\d{2}$`)

// undatedModel removes the release date that providers add to a model name, so
// that a price for "gpt-5.5" covers an answer from "gpt-5.5-2026-04-23".
func undatedModel(model string) string {
	return modelDateSuffix.ReplaceAllString(model, "")
}

// lookupSlice returns the entry named exactly lowerModel, then the one named by
// each of alsoExact, then the first whose pattern matches lowerModel.
func lookupSlice(entries []ModelPrice, lowerModel string, alsoExact ...string) (ModelPrice, bool) {
	for _, name := range append([]string{lowerModel}, alsoExact...) {
		for _, e := range entries {
			if strings.ToLower(e.Pattern) == name {
				return e, true
			}
		}
	}
	for _, e := range entries {
		if GlobMatch(strings.ToLower(e.Pattern), lowerModel) {
			return e, true
		}
	}
	return ModelPrice{}, false
}

// Compute returns the micro-USD cost of one request; see computeCost. Non-LLM
// or zero-token calls return PricingNotApplicable; unknown models with token
// usage return (0, PricingUnpriced) and never fabricate cost.
func (t *PricingTable) Compute(model string, inputTokens, outputTokens, cachedTokens int64) (int64, gatewaystore.PricingStatus) {
	return t.ComputeWithCacheWrite(model, inputTokens, outputTokens, cachedTokens, 0)
}

// ComputeWithCacheWrite returns the micro-USD cost of one request including
// prompt cache-write tokens; see computeCost.
func (t *PricingTable) ComputeWithCacheWrite(model string, inputTokens, outputTokens, cachedTokens, cacheWriteTokens int64) (int64, gatewaystore.PricingStatus) {
	return NewEnterprisePrices(t, nil).ComputeWithCacheWrite(model, inputTokens, outputTokens, cachedTokens, cacheWriteTokens)
}

// chargeable reports whether a request used tokens of a model.
func chargeable(model string, inputTokens, outputTokens, cachedTokens, cacheWriteTokens int64) bool {
	return strings.TrimSpace(model) != "" && (inputTokens > 0 || outputTokens > 0 || cachedTokens > 0 || cacheWriteTokens > 0)
}

// computeCost calculates deterministic integer micro-USD spend at price.
// inputTokens includes both cachedTokens and cacheWriteTokens, as the
// OpenTelemetry GenAI conventions define and agentgateway reports for every
// provider.
func computeCost(price ModelPrice, inputTokens, outputTokens, cachedTokens, cacheWriteTokens int64) int64 {
	inputTokens = max(inputTokens, 0)
	outputTokens = max(outputTokens, 0)
	cachedTokens = max(cachedTokens, 0)
	cacheWriteTokens = max(cacheWriteTokens, 0)

	totalInput := inputTokens
	uncached := inputTokens - cachedTokens - cacheWriteTokens
	if uncached < 0 {
		// More cache tokens than input tokens: the sender counts them separately.
		uncached = inputTokens
		totalInput = inputTokens + cachedTokens + cacheWriteTokens
	}
	in, out := price.InputMicrosPer1M, price.OutputMicrosPer1M
	cached, cacheWrite := price.CachedInputMicrosPer1M, price.CacheWriteInputMicrosPer1M
	if l := price.Long; l != nil && totalInput > l.AboveInputTokens {
		in, out = l.InputMicrosPer1M, l.OutputMicrosPer1M
		cached, cacheWrite = l.CachedInputMicrosPer1M, l.CacheWriteInputMicrosPer1M
	}
	if cached == 0 {
		cached = in
	}
	if cacheWrite == 0 {
		cacheWrite = in
	}
	// Divide with rounding down on micro-USD (1 USD = 1,000,000 micros).
	return (uncached*in + outputTokens*out + cachedTokens*cached + cacheWriteTokens*cacheWrite) / 1_000_000
}
