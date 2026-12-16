package gateway

import (
	"strings"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

// ModelPrice holds integer micro-USD rates per 1,000,000 tokens for a model
// name or '*' glob pattern (1 USD = 1,000,000 micros).
type ModelPrice struct {
	Pattern                string
	InputMicrosPer1M       int64
	OutputMicrosPer1M      int64
	CachedInputMicrosPer1M int64
}

// DefaultModelPricing is the built-in versioned micro-USD pricing table for
// common AWS Bedrock, Anthropic, and OpenAI models. Operator overrides in
// gateway.modelPricing are evaluated ahead of these defaults.
var DefaultModelPricing = []ModelPrice{
	// Anthropic Claude 4 / 3.7 / 3.5 (direct and Bedrock IDs).
	{Pattern: "*claude-opus-4*", InputMicrosPer1M: 15_000_000, OutputMicrosPer1M: 75_000_000, CachedInputMicrosPer1M: 1_500_000},
	{Pattern: "*claude-sonnet-4*", InputMicrosPer1M: 3_000_000, OutputMicrosPer1M: 15_000_000, CachedInputMicrosPer1M: 300_000},
	{Pattern: "*claude-3-7-sonnet*", InputMicrosPer1M: 3_000_000, OutputMicrosPer1M: 15_000_000, CachedInputMicrosPer1M: 300_000},
	{Pattern: "*claude-3-5-sonnet*", InputMicrosPer1M: 3_000_000, OutputMicrosPer1M: 15_000_000, CachedInputMicrosPer1M: 300_000},
	{Pattern: "*claude-haiku-4*", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 5_000_000, CachedInputMicrosPer1M: 100_000},
	{Pattern: "*claude-3-5-haiku*", InputMicrosPer1M: 800_000, OutputMicrosPer1M: 4_000_000, CachedInputMicrosPer1M: 80_000},

	// Amazon Bedrock Nova and Titan.
	{Pattern: "*nova-pro*", InputMicrosPer1M: 800_000, OutputMicrosPer1M: 3_200_000, CachedInputMicrosPer1M: 200_000},
	{Pattern: "*nova-lite*", InputMicrosPer1M: 60_000, OutputMicrosPer1M: 240_000, CachedInputMicrosPer1M: 15_000},
	{Pattern: "*nova-micro*", InputMicrosPer1M: 35_000, OutputMicrosPer1M: 140_000, CachedInputMicrosPer1M: 8_750},
	{Pattern: "*titan-embed*", InputMicrosPer1M: 20_000, OutputMicrosPer1M: 0, CachedInputMicrosPer1M: 0},

	// OpenAI GPT-4.1, GPT-4o, o-series, and embeddings.
	{Pattern: "gpt-4.1-nano*", InputMicrosPer1M: 100_000, OutputMicrosPer1M: 400_000, CachedInputMicrosPer1M: 25_000},
	{Pattern: "gpt-4.1-mini*", InputMicrosPer1M: 400_000, OutputMicrosPer1M: 1_600_000, CachedInputMicrosPer1M: 100_000},
	{Pattern: "gpt-4.1*", InputMicrosPer1M: 2_000_000, OutputMicrosPer1M: 8_000_000, CachedInputMicrosPer1M: 500_000},
	{Pattern: "gpt-4o-mini*", InputMicrosPer1M: 150_000, OutputMicrosPer1M: 600_000, CachedInputMicrosPer1M: 75_000},
	{Pattern: "gpt-4o*", InputMicrosPer1M: 2_500_000, OutputMicrosPer1M: 10_000_000, CachedInputMicrosPer1M: 1_250_000},
	{Pattern: "o4-mini*", InputMicrosPer1M: 1_100_000, OutputMicrosPer1M: 4_400_000, CachedInputMicrosPer1M: 275_000},
	{Pattern: "o3-mini*", InputMicrosPer1M: 1_100_000, OutputMicrosPer1M: 4_400_000, CachedInputMicrosPer1M: 550_000},
	{Pattern: "text-embedding-3-small*", InputMicrosPer1M: 20_000, OutputMicrosPer1M: 0, CachedInputMicrosPer1M: 0},
	{Pattern: "text-embedding-3-large*", InputMicrosPer1M: 130_000, OutputMicrosPer1M: 0, CachedInputMicrosPer1M: 0},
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
// Non-LLM or zero-token calls return PricingNotApplicable; unknown models with
// token usage return (0, PricingUnpriced) and never fabricate cost.
func (t *PricingTable) Compute(model string, inputTokens, outputTokens, cachedTokens int64) (int64, gatewaystore.PricingStatus) {
	if strings.TrimSpace(model) == "" || (inputTokens <= 0 && outputTokens <= 0 && cachedTokens <= 0) {
		return 0, gatewaystore.PricingNotApplicable
	}
	price, ok := t.Lookup(model)
	if !ok {
		return 0, gatewaystore.PricingUnpriced
	}
	if inputTokens < 0 {
		inputTokens = 0
	}
	if outputTokens < 0 {
		outputTokens = 0
	}
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	// Divide with rounding down on micro-USD (1 USD = 1,000,000 micros).
	total := (inputTokens*price.InputMicrosPer1M +
		outputTokens*price.OutputMicrosPer1M +
		cachedTokens*price.CachedInputMicrosPer1M) / 1_000_000
	return total, gatewaystore.PricingPriced
}
