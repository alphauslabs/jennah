package gateway

import (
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
	// Long replaces the rates above for every token of a request whose input is
	// longer than Long.AboveInputTokens. Nil when the model has one price.
	Long *LongContextPrice
}

// LongContextPrice holds the rates a provider charges for long prompts.
type LongContextPrice struct {
	AboveInputTokens       int64
	InputMicrosPer1M       int64
	OutputMicrosPer1M      int64
	CachedInputMicrosPer1M int64
}

// PricingTable resolves model names to deterministic integer micro-USD costs.
type PricingTable struct {
	overrides []ModelPrice
	defaults  []ModelPrice
}

// NewPricingTable builds a PricingTable merging operator overrides ahead of
// DefaultModelPricing.
func NewPricingTable(overrides []ModelPrice) *PricingTable {
	cp := make([]ModelPrice, 0, len(overrides))
	for _, o := range overrides {
		if pat := strings.TrimSpace(o.Pattern); pat != "" {
			o.Pattern = pat
			cp = append(cp, o)
		}
	}
	return &PricingTable{
		overrides: cp,
		defaults:  DefaultModelPricing,
	}
}

// Lookup finds the first matching ModelPrice for model, preferring exact
// matches in overrides, then glob matches in overrides, then defaults.
func (t *PricingTable) Lookup(model string) (ModelPrice, bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ModelPrice{}, false
	}
	if t == nil {
		return lookupSlice(DefaultModelPricing, m)
	}
	if p, ok := lookupSlice(t.overrides, m); ok {
		return p, true
	}
	return lookupSlice(t.defaults, m)
}

func lookupSlice(entries []ModelPrice, lowerModel string) (ModelPrice, bool) {
	// Prefer exact match first within the tier.
	for _, e := range entries {
		pat := strings.ToLower(e.Pattern)
		if !strings.Contains(pat, "*") && pat == lowerModel {
			return e, true
		}
	}
	for _, e := range entries {
		pat := strings.ToLower(e.Pattern)
		if GlobMatch(pat, lowerModel) {
			return e, true
		}
	}
	return ModelPrice{}, false
}

// Compute calculates deterministic integer micro-USD spend for an event.
// inputTokens includes cachedTokens, as the OpenTelemetry GenAI conventions
// define and agentgateway reports for every provider. Non-LLM or zero-token
// calls return PricingNotApplicable; unknown models with token usage return
// (0, PricingUnpriced) and never fabricate cost.
func (t *PricingTable) Compute(model string, inputTokens, outputTokens, cachedTokens int64) (int64, gatewaystore.PricingStatus) {
	if strings.TrimSpace(model) == "" || (inputTokens <= 0 && outputTokens <= 0 && cachedTokens <= 0) {
		return 0, gatewaystore.PricingNotApplicable
	}
	price, ok := t.Lookup(model)
	if !ok {
		return 0, gatewaystore.PricingUnpriced
	}
	inputTokens = max(inputTokens, 0)
	outputTokens = max(outputTokens, 0)
	cachedTokens = max(cachedTokens, 0)

	uncached := inputTokens - cachedTokens
	if uncached < 0 {
		// More cached than input tokens: the sender counts them separately.
		uncached = inputTokens
		inputTokens += cachedTokens
	}
	in, out, cached := price.InputMicrosPer1M, price.OutputMicrosPer1M, price.CachedInputMicrosPer1M
	if l := price.Long; l != nil && inputTokens > l.AboveInputTokens {
		in, out, cached = l.InputMicrosPer1M, l.OutputMicrosPer1M, l.CachedInputMicrosPer1M
	}
	if cached == 0 {
		cached = in
	}
	// Divide with rounding down on micro-USD (1 USD = 1,000,000 micros).
	return (uncached*in + outputTokens*out + cachedTokens*cached) / 1_000_000, gatewaystore.PricingPriced
}
