package services

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/civil"
	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func day(s string) civil.Date {
	d, err := civil.ParseDate(s)
	if err != nil {
		panic(err)
	}
	return d
}

// Days roll up to ISO weeks (Monday start, straddling years), calendar months, or
// one period, and buckets come back ordered by period then key.
func TestRollupTokenUsage(t *testing.T) {
	rows := []agentstore.TokenUsageRow{
		// Sunday and Monday of adjacent ISO weeks.
		{Day: day("2026-09-27"), Key: "m1", Formations: 1, InputTokens: 10, OutputTokens: 1, Units: 1},
		{Day: day("2026-09-28"), Key: "m1", Formations: 2, InputTokens: 20, OutputTokens: 2, Units: 3},
		{Day: day("2026-09-28"), Key: "m0", Formations: 1, InputTokens: 5, OutputTokens: 1, Units: 1},
		// The ISO week beginning Monday 2026-12-28 runs into 2027.
		{Day: day("2026-12-31"), Key: "m1", Formations: 1, InputTokens: 30, OutputTokens: 3, Units: 2},
		{Day: day("2027-01-03"), Key: "m1", Formations: 1, InputTokens: 40, OutputTokens: 4, Units: 1},
		{Day: day("2027-01-04"), Key: "m1", Formations: 1, InputTokens: 50, OutputTokens: 5, Units: 4},
	}
	type b = tokenUsageBucket
	cases := []struct {
		grain string
		want  []b
	}{
		{tokenUsageGrainDay, []b{
			{"2026-09-27", "m1", 1, 10, 1, 1}, {"2026-09-28", "m0", 1, 5, 1, 1}, {"2026-09-28", "m1", 2, 20, 2, 3},
			{"2026-12-31", "m1", 1, 30, 3, 2}, {"2027-01-03", "m1", 1, 40, 4, 1}, {"2027-01-04", "m1", 1, 50, 5, 4}}},
		{tokenUsageGrainWeek, []b{
			{"2026-09-21", "m1", 1, 10, 1, 1}, {"2026-09-28", "m0", 1, 5, 1, 1}, {"2026-09-28", "m1", 2, 20, 2, 3},
			{"2026-12-28", "m1", 2, 70, 7, 3}, {"2027-01-04", "m1", 1, 50, 5, 4}}},
		{tokenUsageGrainMonth, []b{
			{"2026-09-01", "m0", 1, 5, 1, 1}, {"2026-09-01", "m1", 3, 30, 3, 4},
			{"2026-12-01", "m1", 1, 30, 3, 2}, {"2027-01-01", "m1", 2, 90, 9, 5}}},
		{"", []b{{"", "m0", 1, 5, 1, 1}, {"", "m1", 6, 150, 15, 11}}},
	}
	for _, c := range cases {
		got := rollupTokenUsage(rows, c.grain)
		if len(got) != len(c.want) {
			t.Fatalf("grain %q: got %+v, want %+v", c.grain, got, c.want)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("grain %q bucket %d = %+v, want %+v", c.grain, i, got[i], c.want[i])
			}
		}
	}
}

// A week rollup works on calendar dates, so the days either side of a DST change
// (Europe/Berlin, Sunday 2026-10-25) land in their ISO weeks like any other.
func TestRollupTokenUsageAcrossDST(t *testing.T) {
	rows := []agentstore.TokenUsageRow{
		{Day: day("2026-10-25"), Formations: 1}, // the transition Sunday
		{Day: day("2026-10-26"), Formations: 1}, // the Monday after
	}
	got := rollupTokenUsage(rows, tokenUsageGrainWeek)
	if len(got) != 2 || got[0].periodStart != "2026-10-19" || got[1].periodStart != "2026-10-26" {
		t.Fatalf("DST week rollup = %+v, want weeks of 2026-10-19 and 2026-10-26", got)
	}
}

func TestResolveTokenUsageRange(t *testing.T) {
	now := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	check := func(name string, start, end time.Time, wantErr bool, wantEnd time.Time) {
		t.Helper()
		_, e, err := resolveTokenUsageRange(start, end, now)
		if wantErr {
			if status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s: err = %v, want InvalidArgument", name, err)
			}
			return
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		if !e.Equal(wantEnd) {
			t.Errorf("%s: end = %v, want %v", name, e, wantEnd)
		}
	}
	check("missing start", time.Time{}, now, true, time.Time{})
	check("open end is now", now.Add(-day), time.Time{}, false, now)
	check("future end is now", now.Add(-day), now.Add(day), false, now)
	check("inverted", now.Add(-day), now.Add(-2*day), true, time.Time{})
	check("empty", now.Add(-day), now.Add(-day), true, time.Time{})
	check("at retention", now.Add(-400*day), time.Time{}, false, now)
	check("past retention", now.Add(-401*day), time.Time{}, true, time.Time{})
}

func TestResolveTokenUsageZone(t *testing.T) {
	if z, err := resolveTokenUsageZone(""); err != nil || z != "UTC" {
		t.Errorf(`"" = %q, %v; want UTC`, z, err)
	}
	if z, err := resolveTokenUsageZone("Asia/Tokyo"); err != nil || z != "Asia/Tokyo" {
		t.Errorf("Asia/Tokyo = %q, %v", z, err)
	}
	for _, bad := range []string{"Mars/Olympus", "Local"} {
		_, err := resolveTokenUsageZone(bad)
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%q: err = %v, want InvalidArgument", bad, err)
		}
	}
}

func TestValidateTokenUsageCaller(t *testing.T) {
	ok := [][2]string{{"", ""}, {"user", "u1"}, {"api_key", "k1"}}
	bad := [][2]string{{"user", ""}, {"", "u1"}, {"key", "k1"}}
	for _, c := range ok {
		if err := validateTokenUsageCaller(c[0], c[1]); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
	for _, c := range bad {
		if status.Code(validateTokenUsageCaller(c[0], c[1])) != codes.InvalidArgument {
			t.Errorf("%v was accepted", c)
		}
	}
}

// A scope breakdown needs blanket reach in BOTH namespaces; either one alone, or
// no grants on the context, is refused.
func TestRequireBlanketScopeReach(t *testing.T) {
	blanket := authz.NewSelectorSet(authz.BlanketSelector)
	some, err := authz.ParseSelectorSet(authz.NamespaceAgent, []string{"team.*"})
	if err != nil {
		t.Fatal(err)
	}
	with := func(agent, subject authz.SelectorSet) context.Context {
		return authz.WithSelectors(context.Background(), authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{
			authz.NamespaceAgent: agent, authz.NamespaceSubject: subject,
		}))
	}
	if err := requireBlanketScopeReach(with(blanket, blanket)); err != nil {
		t.Errorf("blanket in both: %v", err)
	}
	if err := requireBlanketScopeReach(authz.WithSelectors(context.Background(), authz.BlanketGrants())); err != nil {
		t.Errorf("BlanketGrants (root/admin): %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"agent only":   with(blanket, authz.SelectorSet{}),
		"subject only": with(authz.SelectorSet{}, blanket),
		"partial":      with(some, blanket),
		"no grants":    context.Background(),
	} {
		if status.Code(requireBlanketScopeReach(ctx)) != codes.PermissionDenied {
			t.Errorf("%s was admitted", name)
		}
	}
}

// Every published grain and dimension maps, and a value this build does not know is
// refused rather than read as "none", which would answer a different question.
func TestTokenUsageEnumsMapExhaustively(t *testing.T) {
	for v := range billingpb.TokenUsageGrain_name {
		if _, err := tokenUsageGrainOf(billingpb.TokenUsageGrain(v)); err != nil {
			t.Errorf("grain %d: %v", v, err)
		}
	}
	for v := range billingpb.TokenUsageDimension_name {
		if _, err := tokenUsageDimensionOf(billingpb.TokenUsageDimension(v)); err != nil {
			t.Errorf("dimension %d: %v", v, err)
		}
	}
	if status.Code(func() error { _, err := tokenUsageGrainOf(99); return err }()) != codes.InvalidArgument {
		t.Error("an unknown grain was accepted")
	}
	if status.Code(func() error { _, err := tokenUsageDimensionOf(99); return err }()) != codes.InvalidArgument {
		t.Error("an unknown dimension was accepted")
	}
}
