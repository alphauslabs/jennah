package services

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	gatewaypb "github.com/alphauslabs/jennah-sdk-go/jennah/gateway/v1"
	"github.com/alphauslabs/jennah/pkg/gatewaystore"
	"github.com/hashicorp/golang-lru/simplelru"
	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"
)

const (
	defaultDashboardUsageCacheSize  = 2048
	defaultDashboardSeriesCacheSize = 2048
	defaultDashboardEventsCacheSize = 1024
	defaultTokenCountCacheSize      = 4096
)

type readCacheEntry[V any] struct {
	val      V
	cachedAt time.Time
	seq      uint64
}

type readCacheLoadResult[V any] struct {
	val       V
	cachedAt  time.Time
	fromCache bool
}

// dashboardLRUCache is a bounded, per-node LRU cache with separate singleflight
// groups for default reads and forced (bypass_cache) refreshes. A monotonic
// sequence guard prevents slower default loads from overwriting newer forced
// refreshes or resurrecting invalidated entries.
type dashboardLRUCache[V any] struct {
	mu         sync.Mutex
	lru        *simplelru.LRU
	ttl        time.Duration
	clone      func(V) V
	now        func() time.Time
	gen        uint64
	invalidGen uint64
	defaultSF  singleflight.Group
	freshSF    singleflight.Group
}

func newDashboardLRUCache[V any](capacity int, ttl time.Duration, clone func(V) V, now func() time.Time) *dashboardLRUCache[V] {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if clone == nil {
		clone = func(v V) V { return v }
	}
	var lru *simplelru.LRU
	if capacity > 0 && ttl > 0 {
		lru, _ = simplelru.NewLRU(capacity, nil)
	}
	return &dashboardLRUCache[V]{
		lru:   lru,
		ttl:   ttl,
		clone: clone,
		now:   now,
	}
}

func (c *dashboardLRUCache[V]) GetOrLoad(ctx context.Context, key string, bypass bool, load func(context.Context) (V, error)) (V, bool, time.Time, error) {
	var zero V
	if c == nil {
		v, err := load(ctx)
		if err != nil {
			return zero, false, time.Time{}, err
		}
		return v, false, time.Now().UTC(), nil
	}

	if c.ttl <= 0 || c.lru == nil {
		sf := &c.defaultSF
		if bypass {
			sf = &c.freshSF
		}
		raw, err, _ := sf.Do(key, func() (any, error) {
			v, lerr := load(ctx)
			if lerr != nil {
				return nil, lerr
			}
			return readCacheLoadResult[V]{val: v, cachedAt: c.now(), fromCache: false}, nil
		})
		if err != nil {
			return zero, false, time.Time{}, err
		}
		res := raw.(readCacheLoadResult[V])
		return c.clone(res.val), false, res.cachedAt, nil
	}

	if bypass {
		raw, err, _ := c.freshSF.Do(key, func() (any, error) {
			v, lerr := load(ctx)
			if lerr != nil {
				return nil, lerr
			}
			loadedAt := c.now()
			c.mu.Lock()
			c.gen++
			c.lru.Add(key, readCacheEntry[V]{
				val:      c.clone(v),
				cachedAt: loadedAt,
				seq:      c.gen,
			})
			c.mu.Unlock()
			return readCacheLoadResult[V]{val: v, cachedAt: loadedAt, fromCache: false}, nil
		})
		if err != nil {
			return zero, false, time.Time{}, err
		}
		res := raw.(readCacheLoadResult[V])
		return c.clone(res.val), false, res.cachedAt, nil
	}

	// Fast path: check LRU before entering singleflight.
	c.mu.Lock()
	if raw, ok := c.lru.Get(key); ok {
		ent := raw.(readCacheEntry[V])
		if c.now().Sub(ent.cachedAt) < c.ttl {
			val := c.clone(ent.val)
			at := ent.cachedAt
			c.mu.Unlock()
			return val, true, at, nil
		}
	}
	c.mu.Unlock()

	raw, err, _ := c.defaultSF.Do(key, func() (any, error) {
		// Re-check LRU in case another flight just populated it.
		c.mu.Lock()
		if existingRaw, ok := c.lru.Get(key); ok {
			ent := existingRaw.(readCacheEntry[V])
			if c.now().Sub(ent.cachedAt) < c.ttl {
				val := c.clone(ent.val)
				at := ent.cachedAt
				c.mu.Unlock()
				return readCacheLoadResult[V]{val: val, cachedAt: at, fromCache: true}, nil
			}
		}
		startGen := c.gen
		startInvalidGen := c.invalidGen
		c.mu.Unlock()

		v, lerr := load(ctx)
		if lerr != nil {
			return nil, lerr
		}
		loadedAt := c.now()

		c.mu.Lock()
		canStore := c.invalidGen == startInvalidGen
		if canStore {
			if existingRaw, ok := c.lru.Peek(key); ok {
				if existingRaw.(readCacheEntry[V]).seq > startGen {
					canStore = false
				}
			}
		}
		if canStore {
			c.gen++
			c.lru.Add(key, readCacheEntry[V]{
				val:      c.clone(v),
				cachedAt: loadedAt,
				seq:      c.gen,
			})
		}
		c.mu.Unlock()
		return readCacheLoadResult[V]{val: v, cachedAt: loadedAt, fromCache: false}, nil
	})
	if err != nil {
		return zero, false, time.Time{}, err
	}
	res := raw.(readCacheLoadResult[V])
	return c.clone(res.val), res.fromCache, res.cachedAt, nil
}

func (c *dashboardLRUCache[V]) Invalidate(key string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.invalidGen++
	if c.lru != nil {
		c.lru.Remove(key)
	}
	c.mu.Unlock()
}

func cloneProto[T proto.Message](v T) T {
	var zero T
	if proto.Equal(v, zero) {
		if !v.ProtoReflect().IsValid() {
			return zero
		}
	}
	return proto.Clone(v).(T)
}

type activeTokenCounts struct {
	gateway int32
	otlp    int32
}

type gatewayReadCache struct {
	usage      *dashboardLRUCache[*gatewaypb.GetGatewayUsageResponse]
	series     *dashboardLRUCache[*gatewaypb.GetGatewayUsageSeriesResponse]
	events     *dashboardLRUCache[*gatewaypb.ListGatewayEventsResponse]
	tokenCount *dashboardLRUCache[activeTokenCounts]
	now        func() time.Time
}

func newGatewayReadCache(usageTTL, eventsTTL, tokenTTL time.Duration, now func() time.Time) *gatewayReadCache {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &gatewayReadCache{
		usage:      newDashboardLRUCache(defaultDashboardUsageCacheSize, usageTTL, cloneProto[*gatewaypb.GetGatewayUsageResponse], now),
		series:     newDashboardLRUCache(defaultDashboardSeriesCacheSize, usageTTL, cloneProto[*gatewaypb.GetGatewayUsageSeriesResponse], now),
		events:     newDashboardLRUCache(defaultDashboardEventsCacheSize, eventsTTL, cloneProto[*gatewaypb.ListGatewayEventsResponse], now),
		tokenCount: newDashboardLRUCache[activeTokenCounts](defaultTokenCountCacheSize, tokenTTL, nil, now),
		now:        now,
	}
}

func (c *gatewayReadCache) InvalidateTokenCount(enterpriseID string) {
	if c == nil || enterpriseID == "" {
		return
	}
	c.tokenCount.Invalidate(enterpriseID)
}

func usageCacheKey(enterpriseID string, allTime bool, month string, since, until, now time.Time) string {
	if allTime {
		return enterpriseID + "|all"
	}
	if m := strings.TrimSpace(month); m != "" {
		return enterpriseID + "|m:" + m
	}
	u := until
	if u.IsZero() {
		u = now.UTC().Truncate(time.Minute)
	} else {
		u = u.UTC()
	}
	s := since
	if s.IsZero() {
		s = u.Add(-24 * time.Hour)
	} else if until.IsZero() {
		s = s.UTC().Truncate(time.Minute)
	} else {
		s = s.UTC()
	}
	return fmt.Sprintf("%s|%d|%d", enterpriseID, s.Unix(), u.Unix())
}

func canonicalizeCacheList(single string, many []string, lower bool) []string {
	seen := map[string]struct{}{}
	add := func(raw string) {
		v := strings.TrimSpace(raw)
		if v == "" {
			return
		}
		if lower {
			v = strings.ToLower(v)
		}
		seen[v] = struct{}{}
	}
	add(single)
	for _, s := range many {
		add(s)
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for v := range seen {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

func lenPrefixed(s string) string {
	return fmt.Sprintf("%d:%s", len(s), s)
}

func lenPrefixedList(xs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d:[", len(xs))
	for _, x := range xs {
		b.WriteString(lenPrefixed(x))
		b.WriteByte(',')
	}
	b.WriteByte(']')
	return b.String()
}

func usageSeriesCacheKey(enterpriseID string, gran gatewaystore.UsageGranularity, since, until time.Time, model, userID string, keyIDs, actorIDs []string, now time.Time) string {
	ref := now.UTC()
	var sKey, uKey string
	if gran == gatewaystore.GranularityMonthly {
		if until.IsZero() {
			uKey = time.Date(ref.Year(), ref.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
		} else {
			ut := until.UTC()
			uKey = time.Date(ut.Year(), ut.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
		}
		if since.IsZero() {
			sKey = "default"
		} else {
			st := since.UTC()
			sKey = time.Date(st.Year(), st.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01")
		}
	} else {
		if until.IsZero() {
			uKey = ref.Truncate(24 * time.Hour).Format("2006-01-02")
		} else {
			uKey = until.UTC().Truncate(24 * time.Hour).Format("2006-01-02")
		}
		if since.IsZero() {
			sKey = "default"
		} else {
			sKey = since.UTC().Truncate(24 * time.Hour).Format("2006-01-02")
		}
	}
	canonKeys := canonicalizeCacheList("", keyIDs, false)
	canonActors := canonicalizeCacheList("", actorIDs, true)
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s|%s",
		lenPrefixed(enterpriseID),
		gran,
		sKey,
		uKey,
		lenPrefixed(strings.TrimSpace(model)),
		lenPrefixed(strings.TrimSpace(userID)),
		lenPrefixedList(canonKeys),
		lenPrefixedList(canonActors),
	)
}

func eventsCacheKey(enterpriseID string, f gatewaystore.EventFilter) string {
	var sUnix, uUnix int64
	if !f.Since.IsZero() {
		sUnix = f.Since.UTC().Truncate(time.Minute).Unix()
	}
	if !f.Until.IsZero() {
		uUnix = f.Until.UTC().Truncate(time.Minute).Unix()
	}
	return fmt.Sprintf("%s|%d|%s|%s|%s|%s|%s|%s|%d|%d",
		enterpriseID,
		gatewaystore.NormalizePageSize(f.PageSize),
		f.Outcome,
		f.Model,
		f.MCPTool,
		f.KeyID,
		f.ActorID,
		f.GatewayTokenID,
		sUnix,
		uUnix,
	)
}
