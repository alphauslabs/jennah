package gatewaystore

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestNormalizeUsageSeriesQueryCallerFilters(t *testing.T) {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	nq, err := NormalizeUsageSeriesQuery(UsageSeriesQuery{
		Granularity: GranularityDaily,
		KeyID:       " k-2 ",
		KeyIDs:      []string{"k-1", "k-2", ""},
		ActorID:     " Alice@Example.com ",
		ActorIDs:    []string{"bob@example.com", "alice@example.com", " "},
	}, now)
	if err != nil {
		t.Fatalf("NormalizeUsageSeriesQuery: %v", err)
	}
	if !slices.Equal(nq.KeyIDs, []string{"k-1", "k-2"}) || nq.KeyID != "" {
		t.Fatalf("KeyIDs=%v KeyID=%q, want [k-1 k-2] and empty KeyID", nq.KeyIDs, nq.KeyID)
	}
	if !slices.Equal(nq.ActorIDs, []string{"alice@example.com", "bob@example.com"}) || nq.ActorID != "" {
		t.Fatalf("ActorIDs=%v ActorID=%q, want [alice@example.com bob@example.com] and empty ActorID", nq.ActorIDs, nq.ActorID)
	}

	single, err := NormalizeUsageSeriesQuery(UsageSeriesQuery{
		Granularity: GranularityMonthly,
		KeyIDs:      []string{"k-1"},
		ActorIDs:    []string{"Alice@Example.com"},
	}, now)
	if err != nil {
		t.Fatalf("single filters: %v", err)
	}
	if single.KeyID != "k-1" || single.ActorID != "alice@example.com" {
		t.Fatalf("single KeyID=%q ActorID=%q", single.KeyID, single.ActorID)
	}

	if _, err := NormalizeUsageSeriesQuery(UsageSeriesQuery{
		Granularity: GranularityDaily,
		Model:       "claude-sonnet",
		ActorID:     "alice@example.com",
	}, now); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("model+actor err = %v, want ErrInvalidRule", err)
	}

	if _, err := NormalizeUsageSeriesQuery(UsageSeriesQuery{
		Granularity: GranularityDaily,
		Model:       "claude-sonnet",
		ActorIDs:    []string{"alice@example.com"},
	}, now); !errors.Is(err, ErrInvalidRule) {
		t.Fatalf("model+actorIDs err = %v, want ErrInvalidRule", err)
	}
}
