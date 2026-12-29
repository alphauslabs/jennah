package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/alphauslabs/jennah/pkg/extension"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/golang/glog"
	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/sync/singleflight"
)

// PriceOrigin says where a model's price comes from, in lookup order.
type PriceOrigin int

const (
	PriceOriginNone PriceOrigin = iota
	PriceOriginEnterprise
	PriceOriginServer
	PriceOriginBuiltIn
)

// errPricesUnavailable wraps every failure to read an enterprise's prices.
var errPricesUnavailable = errors.New("gateway: enterprise prices unavailable")

// PriceSourceConfig wires dependencies into PriceSource.
type PriceSourceConfig struct {
	// Table holds the server's prices. Nil uses the built-in table only.
	Table *PricingTable
	// Catalog optionally supplies live-reloaded extension overrides and
	// fallbacks. Overrides apply after Table's overrides and ahead of built-in
	// defaults; fallbacks apply only when built-in defaults do not match.
	Catalog extension.GatewayPriceCatalog
	// Store holds the enterprises' own prices. Nil means there are none.
	Store gatewaystore.Backend
	// CacheTTL bounds how long an enterprise's prices stay cached (default 5s).
	CacheTTL time.Duration
	Now      func() time.Time
}

// hotPriceReader is optionally implemented by *gatewaystore.Store to serve
// hot-path price misses with bounded staleness.
type hotPriceReader interface {
	ListPricesHot(ctx context.Context, enterpriseID string) ([]gatewaystore.Price, error)
}

// PriceSource resolves a model's price for one enterprise: its own prices
// first, then the server's. ext_authz and OTLP ingestion share one, so the
// price that lets a request through is the price its cost is recorded at.
type PriceSource struct {
	cfg            PriceSourceConfig
	baseOverrides  []ModelPrice
	mu             sync.Mutex
	table          *PricingTable
	catalogVersion string
	catalogInit    bool
	cache          *simplelru.LRU
	generation     uint64
	sf             singleflight.Group
}

type cachedPrices struct {
	loadedAt time.Time
	prices   *EnterprisePrices
}

// NewPriceSource constructs a PriceSource from cfg.
func NewPriceSource(cfg PriceSourceConfig) *PriceSource {
	if cfg.Table == nil {
		cfg.Table = NewPricingTable(nil)
	}
	if cfg.CacheTTL <= 0 {
		cfg.CacheTTL = defaultPolicyCacheTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	cache, err := simplelru.NewLRU(defaultEnterpriseCacheSize, nil)
	if err != nil {
		panic(err) // Only a non-positive size fails.
	}
	s := &PriceSource{
		cfg:           cfg,
		baseOverrides: slices.Clone(cfg.Table.overrides),
		table:         cfg.Table,
		cache:         cache,
	}
	if cfg.Catalog != nil {
		s.currentTable()
	}
	return s
}

// Table returns the server's current prices, reloading from cfg.Catalog when
// its snapshot version has changed.
func (s *PriceSource) Table() *PricingTable { return s.currentTable() }

func (s *PriceSource) currentTable() *PricingTable {
	if s.cfg.Catalog == nil {
		s.mu.Lock()
		t := s.table
		s.mu.Unlock()
		return t
	}
	snap := s.cfg.Catalog.Snapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.catalogInit && snap.Version == s.catalogVersion {
		return s.table
	}
	validOverrides := validateCatalogEntries("override", snap.Overrides)
	validFallbacks := validateCatalogEntries("fallback", snap.Fallbacks)
	mergedOverrides := make([]ModelPrice, 0, len(s.baseOverrides)+len(validOverrides))
	mergedOverrides = append(mergedOverrides, s.baseOverrides...)
	mergedOverrides = append(mergedOverrides, validOverrides...)
	s.table = NewPricingTableWithFallbacks(mergedOverrides, validFallbacks)
	s.catalogVersion = snap.Version
	s.catalogInit = true
	s.generation++
	s.cache.Purge()
	return s.table
}

func validateCatalogEntries(kind string, entries []extension.GatewayPriceEntry) []ModelPrice {
	if len(entries) == 0 {
		return nil
	}
	out := make([]ModelPrice, 0, len(entries))
	for _, e := range entries {
		pat := gatewaystore.NormalizePricePattern(e.Pattern)
		if err := gatewaystore.ValidatePrice(gatewaystore.Price{
			EnterpriseID: "_catalog",
			Pattern:      pat,
			Terms:        e.Terms,
		}); err != nil {
			glog.Warningf("gateway prices: skipping invalid extension %s entry %q: %v", kind, e.Pattern, err)
			continue
		}
		out = append(out, modelPriceFromTerms(pat, e.Terms))
	}
	return out
}

// For returns enterpriseID's prices, at most CacheTTL old. It fails rather than
// fall back to the server's prices, because recorded costs are permanent.
// Concurrent misses for the same enterprise coalesce into one store read.
func (s *PriceSource) For(ctx context.Context, enterpriseID string) (*EnterprisePrices, error) {
	table := s.currentTable()
	if s.cfg.Store == nil {
		return NewEnterprisePrices(table, nil), nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := s.cfg.Now()
	s.mu.Lock()
	v, ok := s.cache.Get(enterpriseID)
	gen := s.generation
	s.mu.Unlock()
	if ok {
		if c := v.(*cachedPrices); now.Sub(c.loadedAt) < s.cfg.CacheTTL {
			return c.prices, nil
		}
	}

	ch := s.sf.DoChan(enterpriseID, func() (any, error) {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		defer cancel()
		var (
			rows []gatewaystore.Price
			err  error
		)
		if hr, ok := s.cfg.Store.(hotPriceReader); ok {
			rows, err = hr.ListPricesHot(loadCtx, enterpriseID)
		} else {
			rows, err = s.cfg.Store.ListPrices(loadCtx, enterpriseID)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errPricesUnavailable, err)
		}
		prices := NewEnterprisePrices(s.currentTable(), rows)
		s.mu.Lock()
		if s.generation == gen {
			s.cache.Add(enterpriseID, &cachedPrices{loadedAt: s.cfg.Now(), prices: prices})
		}
		s.mu.Unlock()
		return prices, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*EnterprisePrices), nil
	}
}

// Invalidate makes the next For call read enterpriseID's prices again.
func (s *PriceSource) Invalidate(enterpriseID string) {
	s.mu.Lock()
	s.generation++
	s.cache.Remove(enterpriseID)
	s.sf.Forget(enterpriseID)
	s.mu.Unlock()
}

// EnterprisePrices is one enterprise's prices over the server's. It does not
// change once built.
type EnterprisePrices struct {
	exact    map[string]ModelPrice
	patterns []ModelPrice // most literal characters first
	table    *PricingTable
}

// NewEnterprisePrices combines an enterprise's stored prices with table.
func NewEnterprisePrices(table *PricingTable, rows []gatewaystore.Price) *EnterprisePrices {
	e := &EnterprisePrices{exact: map[string]ModelPrice{}, table: table}
	for _, r := range rows {
		p := modelPriceFromTerms(r.Pattern, r.Terms)
		if strings.Contains(r.Pattern, "*") {
			e.patterns = append(e.patterns, p)
		} else {
			e.exact[r.Pattern] = p
		}
	}
	literals := func(p ModelPrice) int { return len(p.Pattern) - strings.Count(p.Pattern, "*") }
	slices.SortFunc(e.patterns, func(a, b ModelPrice) int {
		if d := literals(b) - literals(a); d != 0 {
			return d
		}
		return strings.Compare(a.Pattern, b.Pattern)
	})
	return e
}

// Lookup returns the price of model and where it comes from, or
// PriceOriginNone when it has no price.
func (e *EnterprisePrices) Lookup(model string) (ModelPrice, PriceOrigin) {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ModelPrice{}, PriceOriginNone
	}
	if len(e.exact) > 0 {
		if p, ok := e.exact[m]; ok {
			return p, PriceOriginEnterprise
		}
		if u := undatedModel(m); u != m {
			if p, ok := e.exact[u]; ok {
				return p, PriceOriginEnterprise
			}
		}
	}
	for _, p := range e.patterns {
		if GlobMatch(p.Pattern, m) {
			return p, PriceOriginEnterprise
		}
	}
	return e.table.lookup(m)
}

// Compute returns the micro-USD cost of one request; see computeCost.
func (e *EnterprisePrices) Compute(model string, inputTokens, outputTokens, cachedTokens int64) (int64, gatewaystore.PricingStatus) {
	return e.ComputeWithCacheWrite(model, inputTokens, outputTokens, cachedTokens, 0)
}

// ComputeWithCacheWrite returns the micro-USD cost of one request including
// prompt cache-write tokens; see computeCost.
func (e *EnterprisePrices) ComputeWithCacheWrite(model string, inputTokens, outputTokens, cachedTokens, cacheWriteTokens int64) (int64, gatewaystore.PricingStatus) {
	if !chargeable(model, inputTokens, outputTokens, cachedTokens, cacheWriteTokens) {
		return 0, gatewaystore.PricingNotApplicable
	}
	price, origin := e.Lookup(model)
	if origin == PriceOriginNone {
		return 0, gatewaystore.PricingUnpriced
	}
	return computeCost(price, inputTokens, outputTokens, cachedTokens, cacheWriteTokens), gatewaystore.PricingPriced
}

func modelPriceFromTerms(pattern string, t gatewaystore.PriceTerms) ModelPrice {
	p := ModelPrice{
		Pattern:                    pattern,
		InputMicrosPer1M:           t.InputMicrosPer1M,
		OutputMicrosPer1M:          t.OutputMicrosPer1M,
		CachedInputMicrosPer1M:     t.CachedInputMicrosPer1M,
		CacheWriteInputMicrosPer1M: t.CacheWriteInputMicrosPer1M,
	}
	if t.LongAboveInputTokens > 0 {
		p.Long = &LongContextPrice{
			AboveInputTokens:           t.LongAboveInputTokens,
			InputMicrosPer1M:           t.LongInputMicrosPer1M,
			OutputMicrosPer1M:          t.LongOutputMicrosPer1M,
			CachedInputMicrosPer1M:     t.LongCachedInputMicrosPer1M,
			CacheWriteInputMicrosPer1M: t.LongCacheWriteInputMicrosPer1M,
		}
	}
	return p
}

// Terms returns the rates of p in their stored form.
func (p ModelPrice) Terms() gatewaystore.PriceTerms {
	t := gatewaystore.PriceTerms{
		InputMicrosPer1M:           p.InputMicrosPer1M,
		OutputMicrosPer1M:          p.OutputMicrosPer1M,
		CachedInputMicrosPer1M:     p.CachedInputMicrosPer1M,
		CacheWriteInputMicrosPer1M: p.CacheWriteInputMicrosPer1M,
	}
	if l := p.Long; l != nil {
		t.LongAboveInputTokens = l.AboveInputTokens
		t.LongInputMicrosPer1M = l.InputMicrosPer1M
		t.LongOutputMicrosPer1M = l.OutputMicrosPer1M
		t.LongCachedInputMicrosPer1M = l.CachedInputMicrosPer1M
		t.LongCacheWriteInputMicrosPer1M = l.CacheWriteInputMicrosPer1M
	}
	return t
}
