// Command syncprices fetches or reads pydantic/genai-prices data, normalizes
// it into pkg/gateway/pricing_defaults.json, validates all invariants, and
// optionally writes a Markdown diff summary.
package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alphauslabs/jennah/internal/pricesync"
)

func main() {
	var (
		inPath    = flag.String("in", pricesync.DefaultSourceURL, "path or http(s) URL to pydantic/genai-prices prices/data.json")
		ref       = flag.String("ref", "", "upstream commit SHA or tag recorded in source.ref")
		providers = flag.String("providers", strings.Join(pricesync.DefaultProviders, ","), "comma-separated provider allowlist")
		asOf      = flag.String("as-of", time.Now().UTC().Format("2006-01-02"), "effective date (YYYY-MM-DD) for conditional prices")
		prevPath  = flag.String("prev", "", "previous catalog JSON path for retention and diffing")
		outPath   = flag.String("out", "pkg/gateway/pricing_defaults.json", "output catalog JSON path")
		sumPath   = flag.String("summary", "", "optional path to write a Markdown diff summary")
	)
	flag.Parse()

	raw, err := readInput(*inPath)
	if err != nil {
		fatal(err)
	}

	var prev *pricesync.Catalog
	if *prevPath != "" {
		if _, statErr := os.Stat(*prevPath); statErr == nil {
			prev, err = pricesync.ReadCatalog(*prevPath)
			if err != nil {
				fatal(err)
			}
		} else if !os.IsNotExist(statErr) {
			fatal(statErr)
		}
	}

	sourceURL := *inPath
	if !strings.HasPrefix(sourceURL, "http://") && !strings.HasPrefix(sourceURL, "https://") {
		sourceURL = pricesync.DefaultSourceURL
	}

	res, err := pricesync.Sync(raw, prev, pricesync.Options{
		Providers: splitCSV(*providers),
		AsOfDate:  *asOf,
		SourceURL: sourceURL,
		SourceRef: *ref,
		Now:       time.Now().UTC(),
	})
	if err != nil {
		fatal(err)
	}
	summary := pricesync.FormatSummary(res.Diff)
	if *sumPath != "" {
		if err := os.WriteFile(*sumPath, []byte(summary), 0o644); err != nil {
			fatal(err)
		}
	}
	if prev != nil && !res.PricesChanged && filepath.Clean(*outPath) == filepath.Clean(*prevPath) {
		fmt.Printf("no price changes; left %s unchanged (%d pattern(s))\n", *outPath, len(res.Catalog.Prices))
		return
	}
	if err := pricesync.WriteCatalog(*outPath, res.Catalog); err != nil {
		fatal(err)
	}
	fmt.Printf("wrote %d price pattern(s) to %s (added=%d changed=%d retained=%d anomalies=%d skipped=%d)\n",
		len(res.Catalog.Prices), *outPath, len(res.Diff.Added), len(res.Diff.Changed),
		len(res.Diff.Retained), len(res.Diff.Anomalies), len(res.Diff.Skipped))
}

func readInput(src string) ([]byte, error) {
	if !strings.HasPrefix(src, "http://") && !strings.HasPrefix(src, "https://") {
		return os.ReadFile(src)
	}
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(src)
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", src, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch %s: HTTP %s", src, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "syncprices: %v\n", err)
	os.Exit(1)
}
