package gatewaystore

import (
	"testing"
	"time"
)

func TestDiffUsageDay(t *testing.T) {
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)

	t.Run("empty maps", func(t *testing.T) {
		diff, changed := diffUsageDay("ent-1", day, nil, nil)
		if changed {
			t.Fatalf("expected unchanged, got diff=%+v", diff)
		}
		if diff.EnterpriseID != "ent-1" || !diff.Day.Equal(day) {
			t.Fatalf("unexpected identity: %+v", diff)
		}
	})

	t.Run("identical maps", func(t *testing.T) {
		k := dailyUsageKey{model: "claude-sonnet", keyID: "k-1"}
		r := dailyUsageRow{
			total: 3, allowed: 2, denied: 1, errReq: 0, unpriced: 1,
			inTok: 100, outTok: 50, cTok: 20, cwTok: 10, totalTok: 150, usd: 500,
		}
		want := map[dailyUsageKey]*dailyUsageRow{k: &r}
		have := map[dailyUsageKey]dailyUsageRow{k: r}
		diff, changed := diffUsageDay("ent-1", day, want, have)
		if changed {
			t.Fatalf("expected unchanged, got diff=%+v", diff)
		}
	})

	t.Run("missing rollup row upserts", func(t *testing.T) {
		k := dailyUsageKey{model: "claude-sonnet", keyID: ""}
		w := dailyUsageRow{
			total: 2, allowed: 1, denied: 0, errReq: 1, unpriced: 0,
			inTok: 80, outTok: 40, cTok: 15, cwTok: 5, totalTok: 120, usd: 300,
		}
		diff, changed := diffUsageDay("ent-1", day, map[dailyUsageKey]*dailyUsageRow{k: &w}, nil)
		if !changed {
			t.Fatal("expected changed")
		}
		if diff.RowsDeleted != 0 || diff.RowsUpserted != 1 {
			t.Fatalf("unexpected row counts: %+v", diff)
		}
		if diff.DeltaTotalRequests != 2 || diff.DeltaAllowed != 1 || diff.DeltaError != 1 ||
			diff.DeltaInputTokens != 80 || diff.DeltaOutputTokens != 40 ||
			diff.DeltaCachedTokens != 15 || diff.DeltaCacheWriteTokens != 5 ||
			diff.DeltaTotalTokens != 120 || diff.DeltaUSDMicros != 300 {
			t.Fatalf("unexpected deltas: %+v", diff)
		}
	})

	t.Run("stale rollup row deletes", func(t *testing.T) {
		k := dailyUsageKey{model: "gpt-4o", keyID: "k-stale"}
		cur := dailyUsageRow{
			total: 4, allowed: 3, denied: 1, errReq: 0, unpriced: 1,
			inTok: 200, outTok: 100, cTok: 50, cwTok: 25, totalTok: 300, usd: 1200,
		}
		diff, changed := diffUsageDay("ent-1", day, nil, map[dailyUsageKey]dailyUsageRow{k: cur})
		if !changed {
			t.Fatal("expected changed")
		}
		if diff.RowsDeleted != 1 || diff.RowsUpserted != 0 {
			t.Fatalf("unexpected row counts: %+v", diff)
		}
		if diff.DeltaTotalRequests != -4 || diff.DeltaAllowed != -3 || diff.DeltaDenied != -1 ||
			diff.DeltaUnpriced != -1 || diff.DeltaInputTokens != -200 || diff.DeltaOutputTokens != -100 ||
			diff.DeltaCachedTokens != -50 || diff.DeltaCacheWriteTokens != -25 ||
			diff.DeltaTotalTokens != -300 || diff.DeltaUSDMicros != -1200 {
			t.Fatalf("unexpected deltas: %+v", diff)
		}
	})

	t.Run("mismatched counters including cache write", func(t *testing.T) {
		kSame := dailyUsageKey{model: "same", keyID: "k-0"}
		same := dailyUsageRow{total: 1, allowed: 1, inTok: 10, outTok: 5, totalTok: 15, usd: 50}

		kMod := dailyUsageKey{model: "claude-opus", keyID: "k-1"}
		cur := dailyUsageRow{
			total: 5, allowed: 4, denied: 1, errReq: 0, unpriced: 2,
			inTok: 100, outTok: 50, cTok: 30, cwTok: 40, totalTok: 150, usd: 1000,
		}
		w := dailyUsageRow{
			total: 6, allowed: 4, denied: 0, errReq: 2, unpriced: 1,
			inTok: 120, outTok: 45, cTok: 45, cwTok: 15, totalTok: 165, usd: 900,
		}

		diff, changed := diffUsageDay(
			"ent-1",
			day,
			map[dailyUsageKey]*dailyUsageRow{kSame: &same, kMod: &w},
			map[dailyUsageKey]dailyUsageRow{kSame: same, kMod: cur},
		)
		if !changed {
			t.Fatal("expected changed")
		}
		if diff.RowsDeleted != 0 || diff.RowsUpserted != 1 {
			t.Fatalf("unexpected row counts: %+v", diff)
		}
		if diff.DeltaTotalRequests != 1 || diff.DeltaAllowed != 0 || diff.DeltaDenied != -1 ||
			diff.DeltaError != 2 || diff.DeltaUnpriced != -1 ||
			diff.DeltaInputTokens != 20 || diff.DeltaOutputTokens != -5 ||
			diff.DeltaCachedTokens != 15 || diff.DeltaCacheWriteTokens != -25 ||
			diff.DeltaTotalTokens != 15 || diff.DeltaUSDMicros != -100 {
			t.Fatalf("unexpected deltas: %+v", diff)
		}
	})
}

func TestDiffActorUsageDay(t *testing.T) {
	ak1 := actorUsageKey{actorID: "alice@example.com", authType: "otlp_claude_code"}
	ak2 := actorUsageKey{actorID: "bob@example.com", authType: "otlp_claude_code"}
	r1 := dailyUsageRow{total: 2, allowed: 2, inTok: 100, outTok: 50, totalTok: 150, usd: 400}
	r2 := dailyUsageRow{total: 3, allowed: 3, inTok: 150, outTok: 60, totalTok: 210, usd: 600}

	if del, up, ch := diffActorUsageDay(nil, nil); ch || del != 0 || up != 0 {
		t.Fatalf("empty = (%d, %d, %v), want (0, 0, false)", del, up, ch)
	}
	if del, up, ch := diffActorUsageDay(map[actorUsageKey]*dailyUsageRow{ak1: &r1}, map[actorUsageKey]dailyUsageRow{ak1: r1}); ch || del != 0 || up != 0 {
		t.Fatalf("identical = (%d, %d, %v), want (0, 0, false)", del, up, ch)
	}
	if del, up, ch := diffActorUsageDay(map[actorUsageKey]*dailyUsageRow{ak1: &r1}, nil); !ch || del != 0 || up != 1 {
		t.Fatalf("insert = (%d, %d, %v), want (0, 1, true)", del, up, ch)
	}
	if del, up, ch := diffActorUsageDay(nil, map[actorUsageKey]dailyUsageRow{ak2: r2}); !ch || del != 1 || up != 0 {
		t.Fatalf("delete = (%d, %d, %v), want (1, 0, true)", del, up, ch)
	}
	if del, up, ch := diffActorUsageDay(
		map[actorUsageKey]*dailyUsageRow{ak1: &r2},
		map[actorUsageKey]dailyUsageRow{ak1: r1, ak2: r2},
	); !ch || del != 1 || up != 1 {
		t.Fatalf("update+delete = (%d, %d, %v), want (1, 1, true)", del, up, ch)
	}
}
