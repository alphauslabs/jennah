package pricesync

import (
	"fmt"
	"sort"
	"strings"
)

// EntryChange describes one difference between a previous and next catalog.
type EntryChange struct {
	Pattern string
	Kind    string // added, raised, lowered, changed
	Before  *Record
	After   Record
	Factor  float64 // largest multiplicative change on input or output
}

// DiffReport summarizes changes between two pricing catalogs.
type DiffReport struct {
	SourceName string
	SourceRef  string
	AsOfDate   string
	Total      int
	Added      []EntryChange
	Changed    []EntryChange
	Retained   []Record
	Anomalies  []EntryChange
	Skipped    []SkippedItem
	Notes      []string
}

// BuildDiff computes the structured diff between prev and next.
func BuildDiff(prev *Catalog, next Catalog, skipped []SkippedItem, notes []string) DiffReport {
	r := DiffReport{
		SourceName: next.Source.Name,
		SourceRef:  next.Source.Ref,
		AsOfDate:   next.Source.AsOfDate,
		Total:      len(next.Prices),
		Skipped:    skipped,
		Notes:      notes,
	}
	oldMap := map[string]Record{}
	if prev != nil {
		for _, rec := range prev.Prices {
			oldMap[rec.Pattern] = rec
		}
	}
	for _, rec := range next.Prices {
		if rec.Retained {
			r.Retained = append(r.Retained, rec)
		}
		old, ok := oldMap[rec.Pattern]
		if !ok {
			r.Added = append(r.Added, EntryChange{Pattern: rec.Pattern, Kind: "added", After: rec})
			continue
		}
		if sameRates(old, rec) {
			continue
		}
		kind := classifyChange(old, rec)
		factor := maxChangeFactor(old, rec)
		oldCopy := old
		ch := EntryChange{Pattern: rec.Pattern, Kind: kind, Before: &oldCopy, After: rec, Factor: factor}
		r.Changed = append(r.Changed, ch)
		if factor >= AnomalyFactor {
			r.Anomalies = append(r.Anomalies, ch)
		}
	}
	sort.Slice(r.Added, func(i, j int) bool { return r.Added[i].Pattern < r.Added[j].Pattern })
	sort.Slice(r.Changed, func(i, j int) bool { return r.Changed[i].Pattern < r.Changed[j].Pattern })
	sort.Slice(r.Retained, func(i, j int) bool { return r.Retained[i].Pattern < r.Retained[j].Pattern })
	sort.Slice(r.Anomalies, func(i, j int) bool { return r.Anomalies[i].Pattern < r.Anomalies[j].Pattern })
	return r
}

func sameRates(a, b Record) bool {
	return a.Terms() == b.Terms()
}

func classifyChange(old, next Record) string {
	raised := next.InputMicrosPer1M > old.InputMicrosPer1M ||
		next.OutputMicrosPer1M > old.OutputMicrosPer1M ||
		next.CachedInputMicrosPer1M > old.CachedInputMicrosPer1M ||
		next.CacheWriteInputMicrosPer1M > old.CacheWriteInputMicrosPer1M
	lowered := next.InputMicrosPer1M < old.InputMicrosPer1M ||
		next.OutputMicrosPer1M < old.OutputMicrosPer1M ||
		next.CachedInputMicrosPer1M < old.CachedInputMicrosPer1M ||
		next.CacheWriteInputMicrosPer1M < old.CacheWriteInputMicrosPer1M
	switch {
	case raised && !lowered:
		return "raised"
	case lowered && !raised:
		return "lowered"
	default:
		return "changed"
	}
}

func maxChangeFactor(old, next Record) float64 {
	f := 1.0
	check := func(a, b int64) {
		if a <= 0 || b <= 0 {
			return
		}
		ratio := float64(b) / float64(a)
		if ratio < 1 {
			ratio = float64(a) / float64(b)
		}
		if ratio > f {
			f = ratio
		}
	}
	check(old.InputMicrosPer1M, next.InputMicrosPer1M)
	check(old.OutputMicrosPer1M, next.OutputMicrosPer1M)
	return f
}

// FormatSummary renders r as Markdown suitable for a pull request description.
func FormatSummary(r DiffReport) string {
	var b strings.Builder
	b.WriteString("## Default Model Pricing Sync Summary\n\n")
	fmt.Fprintf(&b, "- Source: `%s`", r.SourceName)
	if r.SourceRef != "" {
		fmt.Fprintf(&b, " (ref `%s`)", r.SourceRef)
	}
	fmt.Fprintf(&b, ", as of `%s`\n", r.AsOfDate)
	fmt.Fprintf(&b, "- Total patterns: %d\n", r.Total)
	fmt.Fprintf(&b, "- Added: %d, Changed: %d, Retained: %d, Anomalies (>= %.1fx): %d, Skipped: %d\n\n",
		len(r.Added), len(r.Changed), len(r.Retained), AnomalyFactor, len(r.Anomalies), len(r.Skipped))

	if len(r.Anomalies) > 0 {
		b.WriteString("### Anomalies (>= 2x change)\n\n")
		b.WriteString("| Pattern | Kind | Factor | Before (in/out micros per 1M) | After (in/out micros per 1M) |\n")
		b.WriteString("| --- | --- | --- | --- | --- |\n")
		for _, ch := range r.Anomalies {
			fmt.Fprintf(&b, "| `%s` | %s | %.2fx | %d / %d | %d / %d |\n",
				ch.Pattern, ch.Kind, ch.Factor,
				ch.Before.InputMicrosPer1M, ch.Before.OutputMicrosPer1M,
				ch.After.InputMicrosPer1M, ch.After.OutputMicrosPer1M)
		}
		b.WriteString("\n")
	}

	if len(r.Changed) > 0 {
		b.WriteString("### Changed\n\n")
		b.WriteString("| Pattern | Kind | Before (in/out/cached/cache_write) | After (in/out/cached/cache_write) |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for _, ch := range limitChanges(r.Changed, 100) {
			fmt.Fprintf(&b, "| `%s` | %s | %d / %d / %d / %d | %d / %d / %d / %d |\n",
				ch.Pattern, ch.Kind,
				ch.Before.InputMicrosPer1M, ch.Before.OutputMicrosPer1M, ch.Before.CachedInputMicrosPer1M, ch.Before.CacheWriteInputMicrosPer1M,
				ch.After.InputMicrosPer1M, ch.After.OutputMicrosPer1M, ch.After.CachedInputMicrosPer1M, ch.After.CacheWriteInputMicrosPer1M)
		}
		if len(r.Changed) > 100 {
			fmt.Fprintf(&b, "\n_And %d more changed pattern(s)._\n", len(r.Changed)-100)
		}
		b.WriteString("\n")
	}

	if len(r.Added) > 0 {
		b.WriteString("### Added\n\n")
		b.WriteString("| Pattern | Provider | Input / Output / Cached / Cache write (micros per 1M) |\n")
		b.WriteString("| --- | --- | --- |\n")
		for _, ch := range limitChanges(r.Added, 100) {
			fmt.Fprintf(&b, "| `%s` | %s | %d / %d / %d / %d |\n",
				ch.Pattern, ch.After.Provider,
				ch.After.InputMicrosPer1M, ch.After.OutputMicrosPer1M, ch.After.CachedInputMicrosPer1M, ch.After.CacheWriteInputMicrosPer1M)
		}
		if len(r.Added) > 100 {
			fmt.Fprintf(&b, "\n_And %d more added pattern(s)._\n", len(r.Added)-100)
		}
		b.WriteString("\n")
	}

	if len(r.Retained) > 0 {
		b.WriteString("### Retained from previous catalog\n\n")
		for _, rec := range r.Retained {
			fmt.Fprintf(&b, "- `%s` (%s)\n", rec.Pattern, rec.Provider)
		}
		b.WriteString("\n")
	}

	if len(r.Notes) > 0 {
		b.WriteString("### Notes\n\n")
		limit := min(len(r.Notes), 50)
		for _, n := range r.Notes[:limit] {
			fmt.Fprintf(&b, "- %s\n", n)
		}
		if len(r.Notes) > limit {
			fmt.Fprintf(&b, "- ...and %d more note(s).\n", len(r.Notes)-limit)
		}
		b.WriteString("\n")
	}

	return b.String()
}

func limitChanges(in []EntryChange, max int) []EntryChange {
	if len(in) <= max {
		return in
	}
	return in[:max]
}
