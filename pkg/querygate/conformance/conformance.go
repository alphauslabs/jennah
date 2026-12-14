// Package conformance verifies that any querygate.Store backend satisfies the
// daily admission counter contract.
package conformance

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/querygate"
	"github.com/google/uuid"
)

// Run executes the shared querygate.Store conformance suite against the pair
// of query and write stores produced by newStores.
func Run(t *testing.T, newStores func(t *testing.T) (queries, writes querygate.Store)) {
	t.Helper()
	ctx := context.Background()

	t.Run("DeltaZeroMissingRowReturnsZero", func(t *testing.T) {
		queries, _ := newStores(t)
		ent := "ent-" + uuid.NewString()
		day := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

		got, err := queries.Add(ctx, ent, day, 0)
		if err != nil {
			t.Fatalf("Add(delta=0): %v", err)
		}
		if got != 0 {
			t.Fatalf("Add(delta=0) = %d, want 0", got)
		}
	})

	t.Run("AccumulatesAndIsolatesDaysAndEnterprises", func(t *testing.T) {
		queries, _ := newStores(t)
		entA := "ent-a-" + uuid.NewString()
		entB := "ent-b-" + uuid.NewString()
		jst := time.FixedZone("JST", 9*3600)
		// 2026-12-12 03:00 JST is 2026-12-11 18:00 UTC.
		day1UTC := time.Date(2026, 12, 11, 18, 0, 0, 0, time.UTC)
		day1JST := time.Date(2026, 12, 12, 3, 0, 0, 0, jst)
		day2UTC := time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC)

		n, err := queries.Add(ctx, entA, day1UTC, 4)
		if err != nil || n != 4 {
			t.Fatalf("first Add = (%d, %v), want (4, nil)", n, err)
		}
		// Same UTC date passed in a non-UTC zone must land on the same row.
		n, err = queries.Add(ctx, entA, day1JST, 3)
		if err != nil || n != 7 {
			t.Fatalf("second Add (JST same UTC day) = (%d, %v), want (7, nil)", n, err)
		}
		// delta=0 reads without mutating.
		n, err = queries.Add(ctx, entA, day1UTC, 0)
		if err != nil || n != 7 {
			t.Fatalf("read-only Add(delta=0) = (%d, %v), want (7, nil)", n, err)
		}
		// Different UTC day is isolated.
		n, err = queries.Add(ctx, entA, day2UTC, 2)
		if err != nil || n != 2 {
			t.Fatalf("day2 Add = (%d, %v), want (2, nil)", n, err)
		}
		// Different enterprise is isolated.
		n, err = queries.Add(ctx, entB, day1UTC, 5)
		if err != nil || n != 5 {
			t.Fatalf("entB Add = (%d, %v), want (5, nil)", n, err)
		}
	})

	t.Run("QueryAndWriteTablesAreIsolated", func(t *testing.T) {
		queries, writes := newStores(t)
		ent := "ent-iso-" + uuid.NewString()
		day := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

		if n, err := queries.Add(ctx, ent, day, 11); err != nil || n != 11 {
			t.Fatalf("queries.Add = (%d, %v), want (11, nil)", n, err)
		}
		if n, err := writes.Add(ctx, ent, day, 0); err != nil || n != 0 {
			t.Fatalf("writes.Add(0) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := writes.Add(ctx, ent, day, 3); err != nil || n != 3 {
			t.Fatalf("writes.Add(3) = (%d, %v), want (3, nil)", n, err)
		}
		if n, err := queries.Add(ctx, ent, day, 0); err != nil || n != 11 {
			t.Fatalf("queries.Add(0) after write = (%d, %v), want (11, nil)", n, err)
		}
	})

	t.Run("ConcurrentAddsAreAtomic", func(t *testing.T) {
		queries, _ := newStores(t)
		ent := "ent-conc-" + uuid.NewString()
		day := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

		const workers = 8
		const perWorker = 5
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := queries.Add(ctx, ent, day, perWorker); err != nil {
					errCh <- err
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("concurrent Add failed: %v", err)
		}
		got, err := queries.Add(ctx, ent, day, 0)
		if err != nil {
			t.Fatalf("final read: %v", err)
		}
		if want := int64(workers * perWorker); got != want {
			t.Fatalf("final total = %d, want %d", got, want)
		}
	})
}
