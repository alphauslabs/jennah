package services

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
)

func TestDashboardLRUCacheHitMissAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var calls atomic.Int32
	c := newDashboardLRUCache(8, 60*time.Second, cloneProto[*gatewaypb.GetGatewayUsageResponse], clock)
	load := func(_ context.Context) (*gatewaypb.GetGatewayUsageResponse, error) {
		n := calls.Add(1)
		return &gatewaypb.GetGatewayUsageResponse{TotalRequests: int64(n)}, nil
	}

	v1, fc1, at1, err := c.GetOrLoad(context.Background(), "k1", false, load)
	if err != nil || fc1 || v1.GetTotalRequests() != 1 || !at1.Equal(now) {
		t.Fatalf("first load = (%+v, %v, %v, %v), want (1, false, %v, nil)", v1, fc1, at1, err, now)
	}
	// Mutating caller's copy must not affect cached entry.
	v1.TotalRequests = 999

	advance(30 * time.Second)
	v2, fc2, at2, err := c.GetOrLoad(context.Background(), "k1", false, load)
	if err != nil || !fc2 || v2.GetTotalRequests() != 1 || !at2.Equal(at1) {
		t.Fatalf("second load = (%+v, %v, %v, %v), want (1, true, %v, nil)", v2, fc2, at2, err, at1)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	advance(31 * time.Second)
	v3, fc3, at3, err := c.GetOrLoad(context.Background(), "k1", false, load)
	if err != nil || fc3 || v3.GetTotalRequests() != 2 || at3.Equal(at1) {
		t.Fatalf("expired load = (%+v, %v, %v, %v), want (2, false, newer, nil)", v3, fc3, at3, err)
	}
}

func TestDashboardLRUCacheSingleflightCoalescing(t *testing.T) {
	c := newDashboardLRUCache[int32](8, 60*time.Second, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	load := func(_ context.Context) (int32, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return 42, nil
	}

	const n = 6
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			v, _, _, err := c.GetOrLoad(context.Background(), "k", false, load)
			if err != nil || v != 42 {
				t.Errorf("GetOrLoad = (%d, %v), want (42, nil)", v, err)
			}
		}()
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("default miss calls = %d, want 1", calls.Load())
	}

	// Concurrent forced refreshes also coalesce separately.
	started2 := make(chan struct{})
	release2 := make(chan struct{})
	var freshCalls atomic.Int32
	freshLoad := func(_ context.Context) (int32, error) {
		if freshCalls.Add(1) == 1 {
			close(started2)
			<-release2
		}
		return 99, nil
	}
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			v, fc, _, err := c.GetOrLoad(context.Background(), "k", true, freshLoad)
			if err != nil || fc || v != 99 {
				t.Errorf("fresh GetOrLoad = (%d, %v, %v), want (99, false, nil)", v, fc, err)
			}
		}()
	}
	<-started2
	time.Sleep(15 * time.Millisecond)
	close(release2)
	wg.Wait()

	if freshCalls.Load() != 1 {
		t.Fatalf("fresh calls = %d, want 1", freshCalls.Load())
	}
	// Cache must now hold the fresh value for subsequent default reads.
	v, fc, _, err := c.GetOrLoad(context.Background(), "k", false, freshLoad)
	if err != nil || !fc || v != 99 || freshCalls.Load() != 1 {
		t.Fatalf("post-fresh default = (%d, %v, %v), calls=%d", v, fc, err, freshCalls.Load())
	}
}

func TestDashboardLRUCacheStaleDefaultDoesNotOverwriteFresh(t *testing.T) {
	c := newDashboardLRUCache[int32](8, 60*time.Second, nil, nil)
	defaultStarted := make(chan struct{})
	releaseDefault := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		v, _, _, err := c.GetOrLoad(context.Background(), "k", false, func(_ context.Context) (int32, error) {
			close(defaultStarted)
			<-releaseDefault
			return 1, nil // stale value
		})
		if err != nil || v != 1 {
			t.Errorf("default load = (%d, %v), want (1, nil)", v, err)
		}
	}()
	<-defaultStarted

	// Forced refresh completes while default load is still in flight.
	fv, fc, _, err := c.GetOrLoad(context.Background(), "k", true, func(_ context.Context) (int32, error) {
		return 2, nil // fresh value
	})
	if err != nil || fc || fv != 2 {
		t.Fatalf("fresh load = (%d, %v, %v), want (2, false, nil)", fv, fc, err)
	}

	close(releaseDefault)
	wg.Wait()

	// Cached value must remain 2, not overwritten by stale 1.
	got, fc, _, err := c.GetOrLoad(context.Background(), "k", false, func(_ context.Context) (int32, error) {
		return 3, nil
	})
	if err != nil || !fc || got != 2 {
		t.Fatalf("after race cached = (%d, %v, %v), want (2, true, nil)", got, fc, err)
	}
}

func TestDashboardLRUCacheInvalidatePreventsResurrection(t *testing.T) {
	c := newDashboardLRUCache[int32](8, 60*time.Second, nil, nil)
	started := make(chan struct{})
	release := make(chan struct{})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _, _ = c.GetOrLoad(context.Background(), "k", false, func(_ context.Context) (int32, error) {
			close(started)
			<-release
			return 10, nil
		})
	}()
	<-started
	c.Invalidate("k")
	close(release)
	wg.Wait()

	got, fc, _, err := c.GetOrLoad(context.Background(), "k", false, func(_ context.Context) (int32, error) {
		return 20, nil
	})
	if err != nil || fc || got != 20 {
		t.Fatalf("post-invalidate load = (%d, %v, %v), want (20, false, nil)", got, fc, err)
	}
}

func TestDashboardLRUCacheEvictionAndZeroTTL(t *testing.T) {
	c := newDashboardLRUCache[int32](2, 60*time.Second, nil, nil)
	for _, k := range []string{"a", "b", "c"} {
		_, _, _, _ = c.GetOrLoad(context.Background(), k, false, func(_ context.Context) (int32, error) { return 1, nil })
	}
	if _, fc, _, _ := c.GetOrLoad(context.Background(), "a", false, func(_ context.Context) (int32, error) { return 2, nil }); fc {
		t.Fatalf("expected evicted key 'a' to miss")
	}

	disabled := newDashboardLRUCache[int32](8, 0, nil, nil)
	var calls atomic.Int32
	for i := 0; i < 3; i++ {
		_, fc, _, err := disabled.GetOrLoad(context.Background(), "k", false, func(_ context.Context) (int32, error) {
			return calls.Add(1), nil
		})
		if err != nil || fc {
			t.Fatalf("disabled cache call %d = (fc=%v, err=%v), want (false, nil)", i, fc, err)
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("disabled cache calls = %d, want 3", calls.Load())
	}
}

func TestDashboardCacheKeyNormalization(t *testing.T) {
	t1 := time.Date(2026, 12, 28, 12, 34, 5, 0, time.UTC)
	t2 := time.Date(2026, 12, 28, 12, 34, 59, 0, time.UTC)
	t3 := time.Date(2026, 12, 28, 12, 35, 0, 0, time.UTC)

	if k1, k2 := usageCacheKey("ent", false, "", time.Time{}, time.Time{}, t1),
		usageCacheKey("ent", false, "", time.Time{}, time.Time{}, t2); k1 != k2 {
		t.Fatalf("same-minute keys differ: %q vs %q", k1, k2)
	}
	if k1, k3 := usageCacheKey("ent", false, "", time.Time{}, time.Time{}, t1),
		usageCacheKey("ent", false, "", time.Time{}, time.Time{}, t3); k1 == k3 {
		t.Fatalf("different-minute keys equal: %q", k1)
	}
	if ka, kb := usageCacheKey("ent", true, "", time.Time{}, time.Time{}, t1),
		usageCacheKey("ent", true, "", time.Time{}, time.Time{}, t3); ka != kb {
		t.Fatalf("all-time keys should ignore clock: %q vs %q", ka, kb)
	}
	// Month keys isolate distinct months and ignore clock.
	km1 := usageCacheKey("ent", false, "2026-11", time.Time{}, time.Time{}, t1)
	km2 := usageCacheKey("ent", false, "2026-11", time.Time{}, time.Time{}, t3)
	km3 := usageCacheKey("ent", false, "2026-10", time.Time{}, time.Time{}, t1)
	ka := usageCacheKey("ent", true, "", time.Time{}, time.Time{}, t1)
	if km1 != km2 || km1 == km3 || km1 == ka {
		t.Fatalf("month keys incorrect: m1=%q m2=%q m3=%q all=%q", km1, km2, km3, ka)
	}
	// Closed bounded UTC-day windows remain stable across minute boundaries.
	cs := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cu := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if c1, c2 := usageCacheKey("ent", false, "", cs, cu, t1),
		usageCacheKey("ent", false, "", cs, cu, t3); c1 != c2 {
		t.Fatalf("closed bounded keys changed across minutes: %q vs %q", c1, c2)
	}

	sk1 := usageSeriesCacheKey("ent", gatewaystore.GranularityDaily, time.Time{}, time.Time{}, "gpt-4o", "", nil, nil, t1)
	sk2 := usageSeriesCacheKey("ent", gatewaystore.GranularityDaily, time.Time{}, time.Time{}, "gpt-4o", "", nil, nil, t3)
	if sk1 != sk2 {
		t.Fatalf("same-day series keys differ: %q vs %q", sk1, sk2)
	}
	sk3 := usageSeriesCacheKey("ent", gatewaystore.GranularityDaily, time.Time{}, time.Time{}, "claude", "", nil, nil, t1)
	if sk1 == sk3 {
		t.Fatalf("different-model series keys equal: %q", sk1)
	}
	// Actor/key lists canonicalize order, case (actors), and duplicates.
	sa1 := usageSeriesCacheKey("ent", gatewaystore.GranularityMonthly, time.Time{}, time.Time{}, "", "", []string{"k2", "k1"}, []string{"Bob@Example.com", "alice@example.com"}, t1)
	sa2 := usageSeriesCacheKey("ent", gatewaystore.GranularityMonthly, time.Time{}, time.Time{}, "", "", []string{"k1", "k2", "k1"}, []string{"alice@example.com", "bob@example.com"}, t1)
	sa3 := usageSeriesCacheKey("ent", gatewaystore.GranularityMonthly, time.Time{}, time.Time{}, "", "u-1", nil, nil, t1)
	if sa1 != sa2 {
		t.Fatalf("canonical series keys differ: %q vs %q", sa1, sa2)
	}
	if sa1 == sa3 {
		t.Fatalf("user_id key collided with explicit caller lists: %q", sa1)
	}
	// Length-prefixed encoding prevents delimiter collisions.
	sc1 := usageSeriesCacheKey("ent", gatewaystore.GranularityDaily, time.Time{}, time.Time{}, "", "", []string{"a,b"}, nil, t1)
	sc2 := usageSeriesCacheKey("ent", gatewaystore.GranularityDaily, time.Time{}, time.Time{}, "", "", []string{"a", "b"}, nil, t1)
	if sc1 == sc2 {
		t.Fatalf("delimiter collision between single key and split keys: %q", sc1)
	}

	ek1 := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t1})
	ek2 := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t2})
	if ek1 != ek2 {
		t.Fatalf("same-minute event keys differ: %q vs %q", ek1, ek2)
	}

	ekAlice := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t1, ActorID: "alice@example.com"})
	ekBob := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t1, ActorID: "bob@example.com"})
	ekKeyX := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t1, KeyID: "x"})
	ekActorX := eventsCacheKey("ent", gatewaystore.EventFilter{PageSize: 50, Since: t1, ActorID: "x"})
	if ek1 == ekAlice || ek1 == ekBob || ekAlice == ekBob {
		t.Fatalf("distinct actorId event keys collided: none=%q alice=%q bob=%q", ek1, ekAlice, ekBob)
	}
	if ekKeyX == ekActorX {
		t.Fatalf("keyId and actorId event keys collided: key=%q actor=%q", ekKeyX, ekActorX)
	}
}
