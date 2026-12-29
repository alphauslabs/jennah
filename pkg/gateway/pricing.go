package gateway

import (
	"regexp"
	"strings"
	"sync"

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

type lowerModelPrice struct {
	lowerPattern string
	price        ModelPrice
}

type priceIndex struct {
	exact map[string]ModelPrice // first entry per lowercased pattern
	globs []lowerModelPrice     // entries containing '*', in original order, pre-lowercased
}

func buildPriceIndex(entries []ModelPrice) priceIndex {
	if len(entries) == 0 {
		return priceIndex{}
	}
	exact := make(map[string]ModelPrice, len(entries))
	var globs []lowerModelPrice
	for _, e := range entries {
		lp := strings.ToLower(e.Pattern)
		if _, exists := exact[lp]; !exists {
			exact[lp] = e
		}
		if strings.Contains(lp, "*") {
			globs = append(globs, lowerModelPrice{lowerPattern: lp, price: e})
		}
	}
	return priceIndex{exact: exact, globs: globs}
}

func (idx *priceIndex) lookup(lowerModel, undated string) (ModelPrice, bool) {
	if idx == nil || (len(idx.exact) == 0 && len(idx.globs) == 0) {
		return ModelPrice{}, false
	}
	if p, ok := idx.exact[lowerModel]; ok {
		return p, true
	}
	if undated != "" && undated != lowerModel {
		if p, ok := idx.exact[undated]; ok {
			return p, true
		}
	}
	for _, g := range idx.globs {
		if GlobMatch(g.lowerPattern, lowerModel) {
			return g.price, true
		}
	}
	return ModelPrice{}, false
}

type cachedPriceLookup struct {
	price  ModelPrice
	origin PriceOrigin
}

const (
	maxPricingCacheEntries       = 4096
	maxPricingMissCacheThreshold = 2048
)

var (
	defaultCuratedIndex  = buildPriceIndex(curatedModelPricing)
	defaultEmbeddedIndex = buildPriceIndex(embeddedModelPricing)
	defaultPricingTable  = NewPricingTable(nil)
)

// PricingTable resolves model names to deterministic integer micro-USD costs.
type PricingTable struct {
	overrides   []ModelPrice
	overrideIdx priceIndex
	defaultsIdx *priceIndex
	embeddedIdx *priceIndex
	fallbackIdx priceIndex

	cacheMu sync.RWMutex
	cache   map[string]cachedPriceLookup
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
	cleanOverrides := clean(overrides)
	cleanFallbacks := clean(fallbacks)
	return &PricingTable{
		overrides:   cleanOverrides,
		overrideIdx: buildPriceIndex(cleanOverrides),
		defaultsIdx: &defaultCuratedIndex,
		embeddedIdx: &defaultEmbeddedIndex,
		fallbackIdx: buildPriceIndex(cleanFallbacks),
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
		return defaultPricingTable.lookup(lowerModel)
	}
	t.cacheMu.RLock()
	if cached, ok := t.cache[lowerModel]; ok {
		t.cacheMu.RUnlock()
		return cached.price, cached.origin
	}
	t.cacheMu.RUnlock()

	p, origin := t.lookupUncached(lowerModel)

	t.cacheMu.Lock()
	if t.cache == nil {
		t.cache = make(map[string]cachedPriceLookup)
	}
	if len(t.cache) < maxPricingCacheEntries && (origin != PriceOriginNone || len(t.cache) < maxPricingMissCacheThreshold) {
		t.cache[lowerModel] = cachedPriceLookup{price: p, origin: origin}
	}
	t.cacheMu.Unlock()
	return p, origin
}

func (t *PricingTable) lookupUncached(lowerModel string) (ModelPrice, PriceOrigin) {
	var undated string
	if len(t.overrideIdx.exact) > 0 || len(t.fallbackIdx.exact) > 0 {
		undated = undatedModel(lowerModel)
	}
	if p, ok := t.overrideIdx.lookup(lowerModel, undated); ok {
		return p, PriceOriginServer
	}
	if p, ok := t.defaultsIdx.lookup(lowerModel, ""); ok {
		return p, PriceOriginBuiltIn
	}
	if p, ok := t.embeddedIdx.lookup(lowerModel, ""); ok {
		return p, PriceOriginBuiltIn
	}
	if p, ok := t.fallbackIdx.lookup(lowerModel, undated); ok {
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

// Compute returns the micro-USD cost of one request; see computeCost. Non-LLM
// or zero-token calls return PricingNotApplicable; unknown models with token
// usage return (0, PricingUnpriced) and never fabricate cost.
func (t *PricingTable) Compute(model string, inputTokens, outputTokens, cachedTokens int64) (int64, gatewaystore.PricingStatus) {
	return t.ComputeWithCacheWrite(model, inputTokens, outputTokens, cachedTokens, 0)
}

// ComputeWithCacheWrite returns the micro-USD cost of one request including
// prompt cache-write tokens; see computeCost.
func (t *PricingTable) ComputeWithCacheWrite(model string, inputTokens, outputTokens, cachedTokens, cacheWriteTokens int64) (int64, gatewaystore.PricingStatus) {
	if !chargeable(model, inputTokens, outputTokens, cachedTokens, cacheWriteTokens) {
		return 0, gatewaystore.PricingNotApplicable
	}
	price, ok := t.Lookup(model)
	if !ok {
		return 0, gatewaystore.PricingUnpriced
	}
	return computeCost(price, inputTokens, outputTokens, cachedTokens, cacheWriteTokens), gatewaystore.PricingPriced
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
