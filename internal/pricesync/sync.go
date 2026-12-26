package pricesync

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Options controls how Sync converts upstream genai-prices data.
type Options struct {
	Providers []string
	AsOfDate  string // YYYY-MM-DD; defaults to today UTC
	SourceURL string
	SourceRef string
	Now       time.Time
}

// SkippedItem records a model or matcher skipped during sync with a reason.
type SkippedItem struct {
	Provider string
	ModelID  string
	Reason   string
}

// SyncResult captures the generated catalog and diagnostic details.
type SyncResult struct {
	Catalog       Catalog
	Diff          DiffReport
	PricesChanged bool
	Skipped       []SkippedItem
	Notes         []string
}

// Upstream pydantic/genai-prices schema types.
type upstreamProvider struct {
	ID     string          `json:"id"`
	Models []upstreamModel `json:"models"`
}

type upstreamModel struct {
	ID     string          `json:"id"`
	Match  *upstreamMatch  `json:"match"`
	Prices json.RawMessage `json:"prices"`
}

type upstreamMatch struct {
	Equals     string          `json:"equals"`
	StartsWith string          `json:"starts_with"`
	Contains   string          `json:"contains"`
	EndsWith   string          `json:"ends_with"`
	Regex      string          `json:"regex"`
	Or         []upstreamMatch `json:"or"`
}

type upstreamConditionalPrice struct {
	Constraint *upstreamConstraint `json:"constraint"`
	Prices     upstreamPriceSet    `json:"prices"`
}

type upstreamConstraint struct {
	StartDate string `json:"start_date"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
}

type upstreamPriceSet struct {
	InputMTok      *upstreamRate `json:"input_mtok"`
	OutputMTok     *upstreamRate `json:"output_mtok"`
	CacheReadMTok  *upstreamRate `json:"cache_read_mtok"`
	CacheWriteMTok *upstreamRate `json:"cache_write_mtok"`
}

type upstreamRate struct {
	Base  float64
	Tiers []upstreamTier
}

type upstreamTier struct {
	Start int64   `json:"start"`
	Price float64 `json:"price"`
}

func (r *upstreamRate) UnmarshalJSON(data []byte) error {
	var f float64
	if err := json.Unmarshal(data, &f); err == nil {
		r.Base = f
		r.Tiers = nil
		return nil
	}
	var obj struct {
		Base  float64        `json:"base"`
		Tiers []upstreamTier `json:"tiers"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("invalid rate %s: %w", string(data), err)
	}
	r.Base = obj.Base
	r.Tiers = obj.Tiers
	return nil
}

// Sync parses upstream pydantic/genai-prices JSON bytes, applies allowlist,
// date selection, safe matcher translation, deduplication, --prev retention,
// and validation, and returns the resulting Catalog and DiffReport.
func Sync(raw []byte, prev *Catalog, opt Options) (SyncResult, error) {
	now := opt.Now.UTC()
	if opt.Now.IsZero() {
		now = time.Now().UTC()
	}
	asOf := strings.TrimSpace(opt.AsOfDate)
	if asOf == "" {
		asOf = now.Format("2006-01-02")
	}
	if _, err := time.Parse("2006-01-02", asOf); err != nil {
		return SyncResult{}, fmt.Errorf("pricesync: invalid as_of_date %q: %w", asOf, err)
	}
	providers := opt.Providers
	if len(providers) == 0 {
		providers = append([]string(nil), DefaultProviders...)
	}
	allowed := make(map[string]bool, len(providers))
	normProviders := make([]string, 0, len(providers))
	for _, p := range providers {
		id := strings.ToLower(strings.TrimSpace(p))
		if id == "" || allowed[id] {
			continue
		}
		allowed[id] = true
		normProviders = append(normProviders, id)
	}
	sort.Strings(normProviders)

	sourceURL := opt.SourceURL
	if sourceURL == "" {
		sourceURL = DefaultSourceURL
	}

	var upstream []upstreamProvider
	if err := json.Unmarshal(raw, &upstream); err != nil {
		return SyncResult{}, fmt.Errorf("pricesync: parse upstream data: %w", err)
	}

	var (
		skipped []SkippedItem
		notes   []string
		byPat   = map[string]Record{}
	)

	addRecord := func(rec Record) {
		if existing, ok := byPat[rec.Pattern]; ok {
			if existing.InputMicrosPer1M == rec.InputMicrosPer1M && existing.OutputMicrosPer1M == rec.OutputMicrosPer1M {
				return
			}
			// On collision for the exact same pattern, keep the higher rate so
			// fail-closed USD budgets do not underestimate spend.
			if rec.InputMicrosPer1M > existing.InputMicrosPer1M ||
				(rec.InputMicrosPer1M == existing.InputMicrosPer1M && rec.OutputMicrosPer1M > existing.OutputMicrosPer1M) {
				notes = append(notes, fmt.Sprintf("duplicate pattern %q: kept %s (%d/%d) over %s (%d/%d)",
					rec.Pattern, rec.Provider, rec.InputMicrosPer1M, rec.OutputMicrosPer1M,
					existing.Provider, existing.InputMicrosPer1M, existing.OutputMicrosPer1M))
				byPat[rec.Pattern] = rec
			} else {
				notes = append(notes, fmt.Sprintf("duplicate pattern %q: kept %s (%d/%d) over %s (%d/%d)",
					rec.Pattern, existing.Provider, existing.InputMicrosPer1M, existing.OutputMicrosPer1M,
					rec.Provider, rec.InputMicrosPer1M, rec.OutputMicrosPer1M))
			}
			return
		}
		byPat[rec.Pattern] = rec
	}

	for _, prov := range upstream {
		pid := strings.ToLower(strings.TrimSpace(prov.ID))
		if !allowed[pid] {
			continue
		}
		for _, m := range prov.Models {
			ps, ok, reason := selectActivePrice(m.Prices, asOf)
			if !ok {
				skipped = append(skipped, SkippedItem{Provider: pid, ModelID: m.ID, Reason: reason})
				continue
			}
			recBase, ok, note, skipReason := convertPriceSet(pid, ps)
			if !ok {
				skipped = append(skipped, SkippedItem{Provider: pid, ModelID: m.ID, Reason: skipReason})
				continue
			}
			if note != "" {
				notes = append(notes, fmt.Sprintf("%s/%s: %s", pid, m.ID, note))
			}
			patterns, mSkipped := translateMatch(pid, m.Match)
			for _, ms := range mSkipped {
				skipped = append(skipped, SkippedItem{Provider: pid, ModelID: m.ID, Reason: ms})
			}
			for _, pat := range patterns {
				rec := recBase
				rec.Pattern = pat
				addRecord(rec)
			}
		}
	}

	// Retain any pattern present in prev that upstream dropped or skipped.
	if prev != nil {
		for _, old := range prev.Prices {
			pat := strings.ToLower(strings.TrimSpace(old.Pattern))
			if pat == "" {
				continue
			}
			if _, ok := byPat[pat]; ok {
				continue
			}
			kept := old
			kept.Pattern = pat
			kept.Retained = true
			byPat[pat] = kept
		}
	}

	records := make([]Record, 0, len(byPat))
	for _, r := range byPat {
		records = append(records, r)
	}
	sortRecords(records)

	cat := Catalog{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   now.Format(time.RFC3339),
		Source: SourceMeta{
			Name:      DefaultSourceName,
			URL:       sourceURL,
			Ref:       strings.TrimSpace(opt.SourceRef),
			Providers: normProviders,
			AsOfDate:  asOf,
		},
		Prices: records,
	}
	if err := ValidateCatalog(cat); err != nil {
		return SyncResult{}, err
	}
	sort.Strings(notes)
	diff := BuildDiff(prev, cat, skipped, notes)
	return SyncResult{
		Catalog:       cat,
		Diff:          diff,
		PricesChanged: !SamePrices(prev, &cat),
		Skipped:       skipped,
		Notes:         notes,
	}, nil
}

func selectActivePrice(raw json.RawMessage, asOfDate string) (upstreamPriceSet, bool, string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return upstreamPriceSet{}, false, "missing prices"
	}
	if strings.HasPrefix(trimmed, "{") {
		var ps upstreamPriceSet
		if err := json.Unmarshal(raw, &ps); err != nil {
			return upstreamPriceSet{}, false, "invalid price object: " + err.Error()
		}
		return ps, true, ""
	}
	var list []upstreamConditionalPrice
	if err := json.Unmarshal(raw, &list); err != nil {
		return upstreamPriceSet{}, false, "invalid conditional prices: " + err.Error()
	}
	var (
		hasBest      bool
		bestDate     string
		best         upstreamPriceSet
		hasFallback  bool
		fallbackSet  upstreamPriceSet
		sawTimeBound bool
	)
	for _, entry := range list {
		c := entry.Constraint
		if c != nil && (strings.TrimSpace(c.StartTime) != "" || strings.TrimSpace(c.EndTime) != "") {
			sawTimeBound = true
			continue
		}
		if c == nil || strings.TrimSpace(c.StartDate) == "" {
			if !hasFallback {
				hasFallback = true
				fallbackSet = entry.Prices
			}
			continue
		}
		sd := strings.TrimSpace(c.StartDate)
		if sd <= asOfDate && (!hasBest || sd >= bestDate) {
			hasBest = true
			bestDate = sd
			best = entry.Prices
		}
	}
	if hasBest {
		return best, true, ""
	}
	if hasFallback {
		return fallbackSet, true, ""
	}
	if sawTimeBound {
		return upstreamPriceSet{}, false, "only time-of-day discount prices available"
	}
	return upstreamPriceSet{}, false, "no active price entry for " + asOfDate
}

func convertPriceSet(provider string, ps upstreamPriceSet) (Record, bool, string, string) {
	if ps.InputMTok == nil || ps.InputMTok.Base <= 0 {
		return Record{}, false, "", "missing or non-positive input_mtok"
	}
	inMicros := usdPer1MToMicros(ps.InputMTok.Base)
	var outMicros, cachedMicros, cacheWriteMicros int64
	if ps.OutputMTok != nil {
		outMicros = usdPer1MToMicros(ps.OutputMTok.Base)
	}
	if ps.CacheReadMTok != nil {
		cachedMicros = usdPer1MToMicros(ps.CacheReadMTok.Base)
	}
	if ps.CacheWriteMTok != nil {
		cacheWriteMicros = usdPer1MToMicros(ps.CacheWriteMTok.Base)
	}
	rec := Record{
		Provider:                   provider,
		InputMicrosPer1M:           inMicros,
		OutputMicrosPer1M:          outMicros,
		CachedInputMicrosPer1M:     cachedMicros,
		CacheWriteInputMicrosPer1M: cacheWriteMicros,
	}
	var note string
	if len(ps.InputMTok.Tiers) > 0 {
		if len(ps.InputMTok.Tiers) > 1 {
			note = fmt.Sprintf("multiple input tiers (%d); used highest threshold", len(ps.InputMTok.Tiers))
		}
		tier := ps.InputMTok.Tiers[len(ps.InputMTok.Tiers)-1]
		if tier.Start > 0 {
			long := &LongContext{
				AboveInputTokens:           tier.Start,
				InputMicrosPer1M:           usdPer1MToMicros(tier.Price),
				OutputMicrosPer1M:          outMicros,
				CachedInputMicrosPer1M:     cachedMicros,
				CacheWriteInputMicrosPer1M: cacheWriteMicros,
			}
			if ps.OutputMTok != nil {
				if p, ok := tierPriceForStart(ps.OutputMTok.Tiers, tier.Start); ok {
					long.OutputMicrosPer1M = usdPer1MToMicros(p)
				}
			}
			if ps.CacheReadMTok != nil {
				if p, ok := tierPriceForStart(ps.CacheReadMTok.Tiers, tier.Start); ok {
					long.CachedInputMicrosPer1M = usdPer1MToMicros(p)
				}
			}
			if ps.CacheWriteMTok != nil {
				if p, ok := tierPriceForStart(ps.CacheWriteMTok.Tiers, tier.Start); ok {
					long.CacheWriteInputMicrosPer1M = usdPer1MToMicros(p)
				}
			}
			rec.Long = long
		}
	}
	return rec, true, note, ""
}

func tierPriceForStart(tiers []upstreamTier, start int64) (float64, bool) {
	for _, t := range tiers {
		if t.Start == start {
			return t.Price, true
		}
	}
	return 0, false
}

func usdPer1MToMicros(v float64) int64 {
	return int64(math.Round(v * 1_000_000))
}

var (
	hasDigitRe     = regexp.MustCompile(`\d`)
	hasAlphaNumRe  = regexp.MustCompile(`[a-z0-9]`)
	datedSuffixRe  = regexp.MustCompile(`[-@]20\d{2}(-?\d{2}){0,2}$`)
	shortDateEndRe = regexp.MustCompile(`-\d{4}$`)
)

func translateMatch(provider string, m *upstreamMatch) ([]string, []string) {
	if m == nil {
		return nil, []string{"missing match rule"}
	}
	seen := map[string]bool{}
	var out []string
	var skipped []string
	add := func(p string) {
		p = strings.ToLower(strings.TrimSpace(p))
		if p == "" || seen[p] || isUnsafeBroadPattern(p) || !hasAlphaNumRe.MatchString(p) {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	var walk func(node upstreamMatch)
	walk = func(node upstreamMatch) {
		if len(node.Or) > 0 {
			for _, sub := range node.Or {
				walk(sub)
			}
			return
		}
		if node.Regex != "" {
			skipped = append(skipped, fmt.Sprintf("skipped regex matcher %q", node.Regex))
			return
		}
		if node.EndsWith != "" {
			skipped = append(skipped, fmt.Sprintf("skipped ends_with matcher %q", node.EndsWith))
			return
		}
		if node.Equals != "" {
			lit := strings.ToLower(strings.TrimSpace(node.Equals))
			if strings.Contains(lit, "*") || !hasAlphaNumRe.MatchString(lit) {
				skipped = append(skipped, fmt.Sprintf("skipped unsafe equals matcher %q", node.Equals))
				return
			}
			add(lit)
			return
		}
		lit := node.StartsWith
		op := "starts_with"
		if lit == "" {
			lit = node.Contains
			op = "contains"
		}
		if lit == "" {
			return
		}
		base := strings.ToLower(strings.TrimSpace(lit))
		if !isSafeModelPrefix(base) {
			skipped = append(skipped, fmt.Sprintf("skipped broad %s matcher %q", op, lit))
			return
		}
		for _, p := range expandVersionSuffixes(provider, base) {
			add(p)
		}
	}
	walk(*m)
	return out, skipped
}

func isSafeModelPrefix(base string) bool {
	if len(base) < 5 || strings.Contains(base, "*") || strings.ContainsAny(base, " \t\n") {
		return false
	}
	if strings.HasSuffix(base, "-") || strings.HasSuffix(base, ".") || strings.HasSuffix(base, "_") {
		return false
	}
	return hasDigitRe.MatchString(base)
}

func expandVersionSuffixes(provider, base string) []string {
	hasDate := datedSuffixRe.MatchString(base) || shortDateEndRe.MatchString(base)
	switch provider {
	case "aws":
		// Prefix with '*' to match cross-region inference profile prefixes
		// (us., eu., apac.) while keeping exact/date/v1 suffixes fail-closed.
		if strings.HasSuffix(base, "@") {
			return []string{"*" + strings.TrimSuffix(base, "@") + "@*"}
		}
		res := []string{"*" + base}
		if !hasDate {
			res = append(res, "*"+base+"-20*")
		}
		if !strings.Contains(base, "-v") && !strings.Contains(base, ":") {
			res = append(res, "*"+base+"-v1*")
		}
		return res
	case "google":
		if strings.HasSuffix(base, "@") {
			return []string{"*" + strings.TrimSuffix(base, "@") + "@*"}
		}
		res := []string{"*" + base}
		if !strings.Contains(base, "@") {
			res = append(res, "*"+base+"@*")
		}
		if !hasDate && !strings.Contains(base, "@") {
			res = append(res, "*"+base+"-20*")
		}
		return res
	case "anthropic":
		if strings.HasSuffix(base, "@") {
			return []string{strings.TrimSuffix(base, "@") + "@*"}
		}
		res := []string{base}
		if !hasDate && !strings.Contains(base, "@") {
			res = append(res, base+"-20*", base+"@*")
		}
		return res
	default:
		res := []string{base}
		if !hasDate {
			res = append(res, base+"-20*")
		}
		return res
	}
}

var bedrockPrefixes = []string{
	"*anthropic.", "*amazon.", "*deepseek.", "*meta.", "*mistral.", "*openai.",
	"*cohere.", "*ai21.", "*qwen.", "*writer.", "*xai.", "*google.",
	"*minimax.", "*moonshot", "*nvidia.", "*zai.", "*titan-", "*nova-",
}

func precedenceTier(pattern string) int {
	if strings.HasPrefix(pattern, "*global.") {
		return 0
	}
	for _, p := range bedrockPrefixes {
		if strings.HasPrefix(pattern, p) {
			return 1
		}
	}
	if strings.HasPrefix(pattern, "*") {
		return 2
	}
	return 3
}

func sortRecords(records []Record) {
	slices.SortFunc(records, func(a, b Record) int {
		if ta, tb := precedenceTier(a.Pattern), precedenceTier(b.Pattern); ta != tb {
			return ta - tb
		}
		la := len(a.Pattern) - strings.Count(a.Pattern, "*")
		lb := len(b.Pattern) - strings.Count(b.Pattern, "*")
		if la != lb {
			return lb - la
		}
		return strings.Compare(a.Pattern, b.Pattern)
	})
}
