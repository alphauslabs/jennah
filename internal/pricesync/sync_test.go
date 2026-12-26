package pricesync

import (
	"strings"
	"testing"
	"time"
)

const testUpstreamJSON = `[
  {
    "id": "openai",
    "models": [
      {
        "id": "gpt-5.4",
        "match": {
          "or": [
            {"equals": "gpt-5.4"},
            {"equals": "gpt-5.4-2026-03-05"}
          ]
        },
        "prices": {
          "input_mtok": {"base": 2.5, "tiers": [{"start": 272000, "price": 5.0}]},
          "output_mtok": {"base": 15.0, "tiers": [{"start": 272000, "price": 22.5}]},
          "cache_read_mtok": {"base": 0.25, "tiers": [{"start": 272000, "price": 0.5}]}
        }
      },
      {
        "id": "unsafe-model",
        "match": {
          "or": [
            {"regex": "unsafe-.*"},
            {"starts_with": "gpt-"},
            {"ends_with": "-beta"}
          ]
        },
        "prices": {"input_mtok": 1.0, "output_mtok": 2.0}
      },
      {
        "id": "zero-input",
        "match": {"equals": "free-model"},
        "prices": {"input_mtok": 0, "output_mtok": 0}
      }
    ]
  },
  {
    "id": "anthropic",
    "models": [
      {
        "id": "claude-opus-4-6",
        "match": {"starts_with": "claude-opus-4-6"},
        "prices": [
          {
            "constraint": {"start_date": "2026-01-01"},
            "prices": {"input_mtok": 4.0, "output_mtok": 20.0, "cache_read_mtok": 0.4}
          },
          {
            "constraint": {"start_date": "2026-06-01"},
            "prices": {"input_mtok": 5.0, "output_mtok": 25.0, "cache_read_mtok": 0.5}
          },
          {
            "constraint": {"start_date": "2027-01-01"},
            "prices": {"input_mtok": 9.0, "output_mtok": 45.0}
          },
          {
            "constraint": {"start_time": "16:30:00", "end_time": "00:30:00"},
            "prices": {"input_mtok": 1.0, "output_mtok": 5.0}
          }
        ]
      }
    ]
  },
  {
    "id": "aws",
    "models": [
      {
        "id": "global.anthropic.claude-opus-4-6-v1:0",
        "match": {"contains": "global.anthropic.claude-opus-4-6"},
        "prices": {"input_mtok": 5.0, "output_mtok": 25.0, "cache_read_mtok": 0.5}
      },
      {
        "id": "anthropic.claude-opus-4-6-v1:0",
        "match": {"contains": "anthropic.claude-opus-4-6"},
        "prices": {"input_mtok": 5.5, "output_mtok": 27.5, "cache_read_mtok": 0.55}
      }
    ]
  },
  {
    "id": "unlisted-provider",
    "models": [
      {
        "id": "foo-1",
        "match": {"equals": "foo-1"},
        "prices": {"input_mtok": 1.0, "output_mtok": 1.0}
      }
    ]
  }
]`

func TestSyncNormalizeRetainAndDiff(t *testing.T) {
	prev := &Catalog{
		SchemaVersion: SchemaVersion,
		Prices: []Record{
			{Pattern: "retired-model-1", Provider: "openai", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 2_000_000},
			{Pattern: "gpt-5.4", Provider: "openai", InputMicrosPer1M: 1_000_000, OutputMicrosPer1M: 15_000_000},
		},
	}
	res, err := Sync([]byte(testUpstreamJSON), prev, Options{
		AsOfDate:  "2026-12-22",
		SourceRef: "abc123",
		Now:       time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}

	byPat := map[string]Record{}
	for _, r := range res.Catalog.Prices {
		byPat[r.Pattern] = r
	}

	// Tiered long-context mapping.
	gpt, ok := byPat["gpt-5.4"]
	if !ok {
		t.Fatalf("missing gpt-5.4 in %v", byPat)
	}
	if gpt.InputMicrosPer1M != 2_500_000 || gpt.OutputMicrosPer1M != 15_000_000 || gpt.CachedInputMicrosPer1M != 250_000 {
		t.Fatalf("gpt-5.4 base = %+v", gpt)
	}
	if gpt.Long == nil || gpt.Long.AboveInputTokens != 272000 || gpt.Long.InputMicrosPer1M != 5_000_000 ||
		gpt.Long.OutputMicrosPer1M != 22_500_000 || gpt.Long.CachedInputMicrosPer1M != 500_000 {
		t.Fatalf("gpt-5.4 long = %+v", gpt.Long)
	}

	// Active start_date selection ignores future dates and time-of-day discounts.
	opus, ok := byPat["claude-opus-4-6"]
	if !ok || opus.InputMicrosPer1M != 5_000_000 || opus.OutputMicrosPer1M != 25_000_000 || opus.CachedInputMicrosPer1M != 500_000 {
		t.Fatalf("claude-opus-4-6 = %+v (ok=%v), want 5M/25M/500k", opus, ok)
	}

	// Precedence: *global.* must precede regional *anthropic.*, which precedes direct.
	idx := func(pat string) int {
		for i, r := range res.Catalog.Prices {
			if r.Pattern == pat {
				return i
			}
		}
		return -1
	}
	ig, ir, id := idx("*global.anthropic.claude-opus-4-6"), idx("*anthropic.claude-opus-4-6"), idx("claude-opus-4-6")
	if ig < 0 || ir < 0 || id < 0 || !(ig < ir && ir < id) {
		t.Fatalf("bad precedence order: global=%d regional=%d direct=%d", ig, ir, id)
	}

	// Unsafe matchers, free models, and unlisted providers must be skipped.
	for _, forbidden := range []string{"unsafe-*", "gpt-", "gpt-*", "-beta", "free-model", "foo-1"} {
		if _, exists := byPat[forbidden]; exists {
			t.Errorf("pattern %q should not have been emitted", forbidden)
		}
	}

	// Retained model carried forward from prev.
	ret, ok := byPat["retired-model-1"]
	if !ok || !ret.Retained {
		t.Fatalf("retired-model-1 = %+v (ok=%v), want retained=true", ret, ok)
	}

	// Anomaly detection (>= 2x change on gpt-5.4 input: 1M -> 2.5M = 2.5x).
	if len(res.Diff.Anomalies) != 1 || res.Diff.Anomalies[0].Pattern != "gpt-5.4" {
		t.Fatalf("Anomalies = %+v, want [gpt-5.4]", res.Diff.Anomalies)
	}
	summary := FormatSummary(res.Diff)
	for _, want := range []string{"### Anomalies (>= 2x change)", "`gpt-5.4`", "### Retained from previous catalog", "`retired-model-1`", "abc123"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
}

func TestSyncDuplicatePrecedenceAndValidation(t *testing.T) {
	// Same pattern with conflicting prices keeps the higher rate.
	dupJSON := `[
	  {"id": "openai", "models": [
	    {"id": "m1", "match": {"equals": "dup-1"}, "prices": {"input_mtok": 1.0, "output_mtok": 2.0}},
	    {"id": "m2", "match": {"equals": "dup-1"}, "prices": {"input_mtok": 3.0, "output_mtok": 4.0}}
	  ]}
	]`
	res, err := Sync([]byte(dupJSON), nil, Options{AsOfDate: "2026-12-22"})
	if err != nil {
		t.Fatalf("Sync dup: %v", err)
	}
	if len(res.Catalog.Prices) != 1 || res.Catalog.Prices[0].InputMicrosPer1M != 3_000_000 {
		t.Fatalf("dup prices = %+v, want single 3M entry", res.Catalog.Prices)
	}
	if len(res.Notes) == 0 {
		t.Fatalf("expected duplicate note")
	}

	// Bounds validation rejects overflow rate.
	bad := Catalog{
		SchemaVersion: SchemaVersion,
		Prices: []Record{{
			Pattern:           "bad-1",
			Provider:          "openai",
			InputMicrosPer1M:  2_000_000_000,
			OutputMicrosPer1M: 1,
		}},
	}
	if err := ValidateCatalog(bad); err == nil {
		t.Fatalf("expected ValidateCatalog error for overflow rate")
	}
	// Broad wildcard rejected.
	broad := Catalog{
		SchemaVersion: SchemaVersion,
		Prices: []Record{{
			Pattern:          "*claude*",
			Provider:         "aws",
			InputMicrosPer1M: 100,
		}},
	}
	if err := ValidateCatalog(broad); err == nil {
		t.Fatalf("expected ValidateCatalog error for broad pattern")
	}
}

func TestSyncPricesChangedFlag(t *testing.T) {
	first, err := Sync([]byte(testUpstreamJSON), nil, Options{
		AsOfDate:  "2026-12-21",
		SourceRef: "ref-1",
		Now:       time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	if !first.PricesChanged {
		t.Fatalf("expected PricesChanged=true when prev is nil")
	}

	// Re-syncing identical upstream data with different metadata must be a no-op.
	second, err := Sync([]byte(testUpstreamJSON), &first.Catalog, Options{
		AsOfDate:  "2026-12-22",
		SourceRef: "ref-2",
		Now:       time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if second.PricesChanged || !SamePrices(&first.Catalog, &second.Catalog) {
		t.Fatalf("expected PricesChanged=false when only metadata headers changed")
	}

	// Changing a rate or Retained flag must report PricesChanged=true.
	modRate := first.Catalog
	modRate.Prices = append([]Record(nil), first.Catalog.Prices...)
	modRate.Prices[0].InputMicrosPer1M++
	if SamePrices(&first.Catalog, &modRate) {
		t.Fatalf("expected SamePrices=false after rate change")
	}
	modRetained := first.Catalog
	modRetained.Prices = append([]Record(nil), first.Catalog.Prices...)
	modRetained.Prices[0].Retained = true
	if SamePrices(&first.Catalog, &modRetained) {
		t.Fatalf("expected SamePrices=false after Retained change")
	}
}

func TestSyncCacheWriteRates(t *testing.T) {
	cwJSON := `[
	  {"id": "anthropic", "models": [
	    {
	      "id": "claude-sonnet-cw",
	      "match": {"equals": "claude-sonnet-cw"},
	      "prices": {
	        "input_mtok": {"base": 3.0, "tiers": [{"start": 200000, "price": 6.0}]},
	        "output_mtok": {"base": 15.0, "tiers": [{"start": 200000, "price": 22.5}]},
	        "cache_read_mtok": {"base": 0.3, "tiers": [{"start": 200000, "price": 0.6}]},
	        "cache_write_mtok": {"base": 3.75, "tiers": [{"start": 200000, "price": 7.5}]}
	      }
	    }
	  ]}
	]`
	res, err := Sync([]byte(cwJSON), nil, Options{AsOfDate: "2026-12-26"})
	if err != nil {
		t.Fatalf("Sync cache write: %v", err)
	}
	if len(res.Catalog.Prices) != 1 {
		t.Fatalf("got %d records, want 1", len(res.Catalog.Prices))
	}
	rec := res.Catalog.Prices[0]
	if rec.CacheWriteInputMicrosPer1M != 3_750_000 {
		t.Fatalf("CacheWriteInputMicrosPer1M = %d, want 3750000", rec.CacheWriteInputMicrosPer1M)
	}
	if rec.Long == nil || rec.Long.CacheWriteInputMicrosPer1M != 7_500_000 {
		t.Fatalf("Long = %+v, want CacheWriteInputMicrosPer1M=7500000", rec.Long)
	}
}
