package dsstore

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A fixed base instant. `now` is a parameter throughout catalogCache precisely so
// expiry is testable without sleeping or injecting a clock.
var cacheEpoch = time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)

func tbl(name string) []*Table { return []*Table{{LogicalName: name}} }

func TestCatalogCacheHitAndMiss(t *testing.T) {
	c := newCatalogCache(15*time.Second, 8)
	gen := cacheEpoch.Add(-time.Hour)

	if _, ok := c.get("e1", "ds1", gen, cacheEpoch); ok {
		t.Fatal("empty cache reported a hit")
	}
	c.put("e1", "ds1", gen, tbl("orders"), cacheEpoch)
	got, ok := c.get("e1", "ds1", gen, cacheEpoch)
	if !ok {
		t.Fatal("want a hit for the stored dataset")
	}
	if len(got) != 1 || got[0].LogicalName != "orders" {
		t.Fatalf("hit returned %+v, want the stored view", got)
	}
	// Another dataset, and another enterprise's same dataset id, are separate entries.
	if _, ok := c.get("e1", "ds2", gen, cacheEpoch); ok {
		t.Fatal("a different dataset id must not share an entry")
	}
	if _, ok := c.get("e2", "ds1", gen, cacheEpoch); ok {
		t.Fatal("a different enterprise must not share an entry")
	}
}

// The maximum age is the correctness floor: at or past it, the entry is not served.
func TestCatalogCacheExpiry(t *testing.T) {
	c := newCatalogCache(15*time.Second, 8)
	gen := cacheEpoch.Add(-time.Hour)
	c.put("e1", "ds1", gen, tbl("orders"), cacheEpoch)

	if _, ok := c.get("e1", "ds1", gen, cacheEpoch.Add(14*time.Second)); !ok {
		t.Fatal("inside the bound must hit")
	}
	// AT the bound, not merely past it — the spec says an entry at its maximum age is
	// not served, so the comparison must not be strictly-greater.
	if _, ok := c.get("e1", "ds1", gen, cacheEpoch.Add(15*time.Second)); ok {
		t.Fatal("an entry AT maxAge must not be served")
	}
	if c.len() != 0 {
		t.Fatalf("an expired entry should be dropped on the miss, len = %d", c.len())
	}
}

// THE RECREATE HAZARD. A dataset id is reclaimable and a recreated dataset mints the
// same physical names, so a view cached for a former occupant can name columns the new
// one does not have. Confirm-on-miss cannot repair it — the cached name is PRESENT —
// so the generation check is the only thing standing between a reclaimed id and a
// wrong answer.
func TestCatalogCacheGenerationMismatchNeverServes(t *testing.T) {
	c := newCatalogCache(15*time.Second, 8)
	oldGen := cacheEpoch.Add(-2 * time.Hour)
	newGen := cacheEpoch.Add(-time.Hour)

	c.put("e1", "ds1", oldGen, tbl("old_table"), cacheEpoch)
	if _, ok := c.get("e1", "ds1", newGen, cacheEpoch); ok {
		t.Fatal("a different generation must never be served the former dataset's view")
	}
	// Unservable, so it is dropped rather than left to occupy a slot until it expires.
	if c.len() != 0 {
		t.Fatalf("mismatched entry should be dropped, len = %d", c.len())
	}
	// And the new generation caches independently.
	c.put("e1", "ds1", newGen, tbl("new_table"), cacheEpoch)
	got, ok := c.get("e1", "ds1", newGen, cacheEpoch)
	if !ok || got[0].LogicalName != "new_table" {
		t.Fatalf("new generation get = %+v, %v; want the new view", got, ok)
	}
	if _, ok := c.get("e1", "ds1", oldGen, cacheEpoch); ok {
		t.Fatal("the old generation must not resolve against the new view either")
	}
}

// A zero generation means UNKNOWN, not epoch. It arises during a rolling deploy, when
// a delta from an older leader carries no CreatedAt. Caching under it would file every
// such dataset under one indistinguishable generation.
func TestCatalogCacheZeroGenerationNeverCaches(t *testing.T) {
	c := newCatalogCache(15*time.Second, 8)

	c.put("e1", "ds1", time.Time{}, tbl("orders"), cacheEpoch)
	if c.len() != 0 {
		t.Fatalf("a zero generation must store nothing, len = %d", c.len())
	}
	if _, ok := c.get("e1", "ds1", time.Time{}, cacheEpoch); ok {
		t.Fatal("a zero generation must never hit")
	}
	// Nor may it read a legitimately stored entry.
	c.put("e1", "ds1", cacheEpoch.Add(-time.Hour), tbl("orders"), cacheEpoch)
	if _, ok := c.get("e1", "ds1", time.Time{}, cacheEpoch); ok {
		t.Fatal("an unknown generation must not be served a known one's view")
	}
}

func TestCatalogCacheLRUEviction(t *testing.T) {
	c := newCatalogCache(time.Minute, 3)
	gen := cacheEpoch.Add(-time.Hour)
	for i := 0; i < 3; i++ {
		c.put("e1", fmt.Sprintf("ds%d", i), gen, tbl("t"), cacheEpoch)
	}
	// Touch ds0 so it is no longer the least recently used.
	if _, ok := c.get("e1", "ds0", gen, cacheEpoch); !ok {
		t.Fatal("ds0 should still be cached")
	}
	c.put("e1", "ds3", gen, tbl("t"), cacheEpoch)

	if c.len() != 3 {
		t.Fatalf("len = %d, want the cache held at its bound of 3", c.len())
	}
	if _, ok := c.get("e1", "ds1", gen, cacheEpoch); ok {
		t.Fatal("ds1 was least recently used and should have been evicted")
	}
	for _, ds := range []string{"ds0", "ds2", "ds3"} {
		if _, ok := c.get("e1", ds, gen, cacheEpoch); !ok {
			t.Fatalf("%s should have survived eviction", ds)
		}
	}
}

// A non-positive bound disables the cache outright, so the feature flag needs no
// separate nil check at every call site.
func TestCatalogCacheDisabled(t *testing.T) {
	gen := cacheEpoch.Add(-time.Hour)
	for _, c := range []*catalogCache{
		newCatalogCache(0, 8),
		newCatalogCache(15*time.Second, 0),
		nil,
	} {
		c.put("e1", "ds1", gen, tbl("orders"), cacheEpoch)
		if _, ok := c.get("e1", "ds1", gen, cacheEpoch); ok {
			t.Fatal("a disabled cache must never hit")
		}
		if c.len() != 0 {
			t.Fatal("a disabled cache must hold nothing")
		}
		c.drop("e1", "ds1") // must not panic
	}
}

func TestCatalogCacheDropIsGenerationIndependent(t *testing.T) {
	c := newCatalogCache(time.Minute, 8)
	gen := cacheEpoch.Add(-time.Hour)
	c.put("e1", "ds1", gen, tbl("orders"), cacheEpoch)

	// drop takes no generation on purpose: an invalidation arriving from another node
	// does not know which generation the receiver holds.
	c.drop("e1", "ds1")
	if _, ok := c.get("e1", "ds1", gen, cacheEpoch); ok {
		t.Fatal("dropped entry must not be served")
	}
	if c.len() != 0 {
		t.Fatalf("len = %d after drop, want 0", c.len())
	}
	c.drop("e1", "ds1") // idempotent: dropping an absent entry is a no-op
}

// loadThrough calls load once per key even under a concurrent stampede, which is the
// failure a cache is supposed to prevent rather than cause: an entry expiring under
// load must not turn N in-flight requests into N leader-remote reads.
func TestCatalogCacheLoadThroughSingleFlights(t *testing.T) {
	c := newCatalogCache(time.Minute, 8)
	gen := cacheEpoch.Add(-time.Hour)

	var calls int32
	release := make(chan struct{})
	load := func() ([]*Table, error) {
		atomic.AddInt32(&calls, 1)
		<-release // hold the flight open so every goroutine piles onto it
		return tbl("orders"), nil
	}

	const n = 12
	var wg sync.WaitGroup
	fromCache := make([]bool, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, fc, err := c.loadThrough("e1", "ds1", gen, cacheEpoch, load)
			fromCache[i], errs[i] = fc, err
		}(i)
	}
	// Give the goroutines time to converge on the flight, then let it finish.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("load called %d times, want exactly 1 — the stampede was not collapsed", got)
	}
	for i := range errs {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if fromCache[i] {
			t.Fatalf("caller %d reported fromCache=true, but it waited on a real read", i)
		}
	}
	// The winner's result is in the cache, so the next caller is a genuine hit.
	if _, fc, err := c.loadThrough("e1", "ds1", gen, cacheEpoch, load); err != nil || !fc {
		t.Fatalf("after the flight: fromCache=%v err=%v, want a hit", fc, err)
	}
}

// A failed load caches nothing and is reported to the caller.
func TestCatalogCacheLoadThroughErrorIsNotCached(t *testing.T) {
	c := newCatalogCache(time.Minute, 8)
	gen := cacheEpoch.Add(-time.Hour)
	want := errors.New("control plane unavailable")

	if _, _, err := c.loadThrough("e1", "ds1", gen, cacheEpoch, func() ([]*Table, error) {
		return nil, want
	}); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if c.len() != 0 {
		t.Fatalf("a failed load must cache nothing, len = %d", c.len())
	}
}

// With the cache disabled, loadThrough still loads — it degrades to a pass-through
// rather than to an error or an empty result.
func TestCatalogCacheLoadThroughDisabledStillLoads(t *testing.T) {
	c := newCatalogCache(0, 0)
	var calls int32
	got, fromCache, err := c.loadThrough("e1", "ds1", cacheEpoch, cacheEpoch, func() ([]*Table, error) {
		atomic.AddInt32(&calls, 1)
		return tbl("orders"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fromCache {
		t.Fatal("a disabled cache cannot serve from cache")
	}
	if len(got) != 1 || calls != 1 {
		t.Fatalf("got %+v after %d load(s), want one load and its result", got, calls)
	}
}
