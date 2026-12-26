package conformance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

func testPrices(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	set := func(ent, pattern, by string, terms gatewaystore.PriceTerms) gatewaystore.Price {
		t.Helper()
		p, err := st.SetPrice(ctx, gatewaystore.Price{EnterpriseID: ent, Pattern: pattern, Terms: terms, UpdatedBy: by})
		if err != nil {
			t.Fatalf("SetPrice %s %s: %v", ent, pattern, err)
		}
		return p
	}

	full := gatewaystore.PriceTerms{
		InputMicrosPer1M: 1, OutputMicrosPer1M: 2, CachedInputMicrosPer1M: 3, CacheWriteInputMicrosPer1M: 8, LongAboveInputTokens: 4,
		LongInputMicrosPer1M: 5, LongOutputMicrosPer1M: 6, LongCachedInputMicrosPer1M: 7, LongCacheWriteInputMicrosPer1M: 9,
	}
	cheaper := gatewaystore.PriceTerms{InputMicrosPer1M: 1}
	created := set("ent-price", "  GPT-6.2-Sol ", "u-1", full)
	if created.Pattern != "gpt-6.2-sol" || created.Terms != full || created.UpdatedBy != "u-1" ||
		created.CreatedAt.IsZero() || !created.UpdatedAt.Equal(created.CreatedAt) {
		t.Fatalf("created = %+v", created)
	}
	set("ent-price", "Gemini-*", "u-1", gatewaystore.PriceTerms{})
	set("ent-price-other", "other-model", "u-9", full)

	// The rates it already has: nothing changes, not even who set it.
	if same := set("ent-price", "gpt-6.2-sol", "u-2", full); same != created {
		t.Fatalf("unchanged set = %+v, want %+v", same, created)
	}
	updated := set("ent-price", "gpt-6.2-sol", "u-2", cheaper)
	if updated.Terms != cheaper || updated.UpdatedBy != "u-2" || !updated.CreatedAt.Equal(created.CreatedAt) || updated.UpdatedAt.Before(created.UpdatedAt) {
		t.Fatalf("updated = %+v, created = %+v", updated, created)
	}

	list, err := st.ListPrices(ctx, "ent-price")
	if err != nil {
		t.Fatalf("ListPrices: %v", err)
	}
	if len(list) != 2 || list[0].Pattern != "gemini-*" || list[0].Terms != (gatewaystore.PriceTerms{}) || list[1] != updated {
		t.Fatalf("ListPrices = %+v", list)
	}

	// Deleting is limited to the enterprise, and records only real deletes.
	if ok, err := st.DeletePrice(ctx, "ent-price", "other-model", "u-3"); err != nil || ok {
		t.Fatalf("cross-enterprise DeletePrice = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := st.DeletePrice(ctx, "ent-price", " GPT-6.2-sol", "u-3"); err != nil || !ok {
		t.Fatalf("DeletePrice = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := st.DeletePrice(ctx, "ent-price", "gpt-6.2-sol", "u-3"); err != nil || ok {
		t.Fatalf("second DeletePrice = (%v, %v), want (false, nil)", ok, err)
	}
	if other, err := st.ListPrices(ctx, "ent-price-other"); err != nil || len(other) != 1 || other[0].Terms != full {
		t.Fatalf("ListPrices other = (%+v, %v)", other, err)
	}

	changes, err := st.ListPriceChanges(ctx, "ent-price", 0)
	if err != nil {
		t.Fatalf("ListPriceChanges: %v", err)
	}
	var got []string
	ids := map[string]bool{}
	for _, c := range changes {
		got = append(got, fmt.Sprintf("%s %s %s>%s", c.ChangedBy, c.Pattern, describeTerms(c.Before), describeTerms(c.After)))
		ids[c.ChangeID] = true
		if c.ChangedAt.IsZero() || c.EnterpriseID != "ent-price" {
			t.Errorf("change = %+v", c)
		}
	}
	want := []string{
		"u-3 gpt-6.2-sol " + describeTerms(&cheaper) + ">none",
		"u-2 gpt-6.2-sol " + describeTerms(&full) + ">" + describeTerms(&cheaper),
		"u-1 gemini-* none>" + describeTerms(&gatewaystore.PriceTerms{}),
		"u-1 gpt-6.2-sol none>" + describeTerms(&full),
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || len(ids) != len(want) {
		t.Fatalf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if newest, err := st.ListPriceChanges(ctx, "ent-price", 1); err != nil || len(newest) != 1 || newest[0].ChangeID != changes[0].ChangeID {
		t.Fatalf("ListPriceChanges limit 1 = (%+v, %v)", newest, err)
	}

	for name, p := range map[string]gatewaystore.Price{
		"no enterprise":   {Pattern: "m"},
		"no pattern":      {EnterpriseID: "ent-price", Pattern: "  "},
		"matches all":     {EnterpriseID: "ent-price", Pattern: "**"},
		"long pattern":    {EnterpriseID: "ent-price", Pattern: strings.Repeat("m", 257)},
		"negative":        {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{OutputMicrosPer1M: -1}},
		"neg cache write": {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{CacheWriteInputMicrosPer1M: -1}},
		"too high":        {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{LongAboveInputTokens: 1, LongInputMicrosPer1M: gatewaystore.MaxPriceMicrosPer1M + 1}},
		"no threshold":    {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{LongOutputMicrosPer1M: 1}},
		"no threshold cw": {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{LongCacheWriteInputMicrosPer1M: 1}},
		"bad threshold":   {EnterpriseID: "ent-price", Pattern: "m", Terms: gatewaystore.PriceTerms{LongAboveInputTokens: -1}},
	} {
		if _, err := st.SetPrice(ctx, p); !errors.Is(err, gatewaystore.ErrInvalidRule) {
			t.Errorf("%s: SetPrice error = %v, want ErrInvalidRule", name, err)
		}
	}
}

func describeTerms(terms *gatewaystore.PriceTerms) string {
	if terms == nil {
		return "none"
	}
	return fmt.Sprintf("%v", *terms)
}

// testPricesConcurrent checks that simultaneous writes neither exceed the price
// limit nor record a history that does not follow from itself.
func testPricesConcurrent(t *testing.T, env Env) {
	ctx := context.Background()
	st := env.Store
	const spare = 2
	for i := range gatewaystore.MaxPricesPerEnterprise - spare {
		if _, err := st.SetPrice(ctx, gatewaystore.Price{EnterpriseID: "ent-price-limit", Pattern: fmt.Sprintf("seed-%03d", i)}); err != nil {
			t.Fatalf("seed price %d: %v", i, err)
		}
	}

	const writers = 8
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			_, errs[i] = st.SetPrice(ctx, gatewaystore.Price{EnterpriseID: "ent-price-limit", Pattern: fmt.Sprintf("new-%d", i)})
		})
	}
	wg.Wait()
	var saved int
	for _, err := range errs {
		switch {
		case err == nil:
			saved++
		case !errors.Is(err, gatewaystore.ErrPriceLimit):
			t.Errorf("concurrent create: %v", err)
		}
	}
	list, err := st.ListPrices(ctx, "ent-price-limit")
	if err != nil || saved != spare || len(list) != gatewaystore.MaxPricesPerEnterprise {
		t.Fatalf("at the limit: %d creates succeeded and %d prices exist (%v), want %d and %d",
			saved, len(list), err, spare, gatewaystore.MaxPricesPerEnterprise)
	}
	// The limit is for new prices: existing ones can still change.
	if _, err := st.SetPrice(ctx, gatewaystore.Price{EnterpriseID: "ent-price-limit", Pattern: "seed-000", Terms: gatewaystore.PriceTerms{InputMicrosPer1M: 1}}); err != nil {
		t.Fatalf("update at the limit: %v", err)
	}

	for i := range writers {
		wg.Go(func() {
			_, errs[i] = st.SetPrice(ctx, gatewaystore.Price{EnterpriseID: "ent-price-race", Pattern: "shared",
				Terms: gatewaystore.PriceTerms{InputMicrosPer1M: int64(i + 1)}})
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("concurrent sets of one price: %v", err)
	}
	changes, err := st.ListPriceChanges(ctx, "ent-price-race", 0)
	if err != nil || len(changes) != writers {
		t.Fatalf("ListPriceChanges = %d changes (%v), want %d", len(changes), err, writers)
	}
	seen := map[int64]bool{}
	creations := 0
	for _, c := range changes {
		if c.Before == nil {
			creations++
			continue
		}
		if seen[c.Before.InputMicrosPer1M] {
			t.Errorf("two changes replaced the same price %+v", *c.Before)
		}
		seen[c.Before.InputMicrosPer1M] = true
	}
	if creations != 1 {
		t.Errorf("%d changes created the price, want 1", creations)
	}
}
