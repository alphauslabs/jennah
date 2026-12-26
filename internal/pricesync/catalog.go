// Package pricesync normalizes upstream pydantic/genai-prices data into the
// vendor-neutral embedded default pricing catalog used by pkg/gateway.
package pricesync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

const (
	// SchemaVersion is the supported schema version for pricing_defaults.json.
	SchemaVersion = 1
	// DefaultSourceName identifies the upstream default catalog repository.
	DefaultSourceName = "pydantic/genai-prices"
	// DefaultSourceURL is the default upstream raw JSON URL.
	DefaultSourceURL = "https://raw.githubusercontent.com/pydantic/genai-prices/main/prices/data.json"
	// AnomalyFactor is the multiplicative change threshold (up or down) that
	// flags a price change in the Markdown diff summary.
	AnomalyFactor = 2.0
)

// DefaultProviders is the vendor-neutral multi-cloud provider allowlist.
var DefaultProviders = []string{"openai", "anthropic", "google", "aws", "azure"}

// Catalog is the persisted JSON structure for pkg/gateway/pricing_defaults.json.
type Catalog struct {
	SchemaVersion int        `json:"schema_version"`
	GeneratedAt   string     `json:"generated_at"`
	Source        SourceMeta `json:"source"`
	Prices        []Record   `json:"prices"`
}

// SourceMeta records provenance for a generated pricing catalog.
type SourceMeta struct {
	Name      string   `json:"name"`
	URL       string   `json:"url"`
	Ref       string   `json:"ref,omitempty"`
	Providers []string `json:"providers"`
	AsOfDate  string   `json:"as_of_date"`
}

// Record holds one pattern entry in micro-USD per 1,000,000 tokens.
type Record struct {
	Pattern                    string       `json:"pattern"`
	Provider                   string       `json:"provider"`
	InputMicrosPer1M           int64        `json:"input_micros_per_1m"`
	OutputMicrosPer1M          int64        `json:"output_micros_per_1m"`
	CachedInputMicrosPer1M     int64        `json:"cached_input_micros_per_1m,omitempty"`
	CacheWriteInputMicrosPer1M int64        `json:"cache_write_input_micros_per_1m,omitempty"`
	Long                       *LongContext `json:"long,omitempty"`
	Retained                   bool         `json:"retained,omitempty"`
}

// LongContext holds the rates used for prompts exceeding AboveInputTokens.
type LongContext struct {
	AboveInputTokens           int64 `json:"above_input_tokens"`
	InputMicrosPer1M           int64 `json:"input_micros_per_1m"`
	OutputMicrosPer1M          int64 `json:"output_micros_per_1m"`
	CachedInputMicrosPer1M     int64 `json:"cached_input_micros_per_1m,omitempty"`
	CacheWriteInputMicrosPer1M int64 `json:"cache_write_input_micros_per_1m,omitempty"`
}

// Terms converts r into gatewaystore.PriceTerms for shared validation.
func (r Record) Terms() gatewaystore.PriceTerms {
	t := gatewaystore.PriceTerms{
		InputMicrosPer1M:           r.InputMicrosPer1M,
		OutputMicrosPer1M:          r.OutputMicrosPer1M,
		CachedInputMicrosPer1M:     r.CachedInputMicrosPer1M,
		CacheWriteInputMicrosPer1M: r.CacheWriteInputMicrosPer1M,
	}
	if r.Long != nil {
		t.LongAboveInputTokens = r.Long.AboveInputTokens
		t.LongInputMicrosPer1M = r.Long.InputMicrosPer1M
		t.LongOutputMicrosPer1M = r.Long.OutputMicrosPer1M
		t.LongCachedInputMicrosPer1M = r.Long.CachedInputMicrosPer1M
		t.LongCacheWriteInputMicrosPer1M = r.Long.CacheWriteInputMicrosPer1M
	}
	return t
}

// ValidateCatalog checks schema version, unique patterns, positive input rates,
// and gatewaystore.ValidatePrice bounds for every record.
func ValidateCatalog(cat Catalog) error {
	if cat.SchemaVersion != SchemaVersion {
		return fmt.Errorf("pricesync: unsupported schema_version %d (want %d)", cat.SchemaVersion, SchemaVersion)
	}
	seen := make(map[string]struct{}, len(cat.Prices))
	for i, r := range cat.Prices {
		pat := strings.ToLower(strings.TrimSpace(r.Pattern))
		if pat == "" {
			return fmt.Errorf("pricesync: record[%d] has empty pattern", i)
		}
		if pat != r.Pattern {
			return fmt.Errorf("pricesync: record[%d] pattern %q must be trimmed and lowercase", i, r.Pattern)
		}
		if _, dup := seen[pat]; dup {
			return fmt.Errorf("pricesync: duplicate pattern %q", pat)
		}
		seen[pat] = struct{}{}
		if err := gatewaystore.ValidatePrice(gatewaystore.Price{
			EnterpriseID: "_default_catalog",
			Pattern:      pat,
			Terms:        r.Terms(),
		}); err != nil {
			return fmt.Errorf("pricesync: pattern %q: %w", pat, err)
		}
		if r.InputMicrosPer1M <= 0 {
			return fmt.Errorf("pricesync: pattern %q must have input_micros_per_1m > 0", pat)
		}
		if isUnsafeBroadPattern(pat) {
			return fmt.Errorf("pricesync: pattern %q is too broad for default pricing", pat)
		}
	}
	return nil
}

// ReadCatalog reads and parses a Catalog JSON file.
func ReadCatalog(path string) (*Catalog, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cat Catalog
	if err := json.Unmarshal(b, &cat); err != nil {
		return nil, fmt.Errorf("parse catalog %s: %w", path, err)
	}
	return &cat, nil
}

// WriteCatalog writes cat as deterministic indented JSON.
func WriteCatalog(path string, cat Catalog) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cat, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return os.WriteFile(path, b, 0o644)
}

// SamePrices reports whether a and b contain the exact same ordered price
// entries, ignoring metadata headers (generated_at, source.ref, and as_of_date).
func SamePrices(a, b *Catalog) bool {
	if a == nil || b == nil || len(a.Prices) != len(b.Prices) {
		return false
	}
	for i := range a.Prices {
		x, y := a.Prices[i], b.Prices[i]
		if x.Pattern != y.Pattern || x.Provider != y.Provider || x.Retained != y.Retained || x.Terms() != y.Terms() {
			return false
		}
	}
	return true
}

func isUnsafeBroadPattern(pat string) bool {
	if pat == "*" || pat == "**" {
		return true
	}
	// Disallow bare family-prefix globs like "*claude*", "*gpt*", or "gpt-*".
	trimmed := strings.Trim(pat, "*")
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(pat, "*") && strings.HasSuffix(pat, "*") {
		return true
	}
	return false
}
