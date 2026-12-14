package dsstore

import (
	"container/list"
	"sync"
	"time"

	"github.com/golang/glog"
	"golang.org/x/sync/singleflight"
)

// catalogCache is an in-process cache of assembled dataset catalogs, local to one
// node (add-catalog-cache).
//
// WHAT IS CACHED IS THE ASSEMBLED SNAPSHOT — the []*Table that listTables returns —
// not the three row sets it is built from. Caching the rows would mean reassembling
// per request and would reintroduce the possibility of a table whose columns came
// from a different instant, which is the defect the pinned-read composition exists to
// prevent.
//
// WHY A STALE ENTRY IS SAFE. Schema evolution is additive (DiffDeclaration refuses a
// drop, a retype, a nullability tightening, a primary-key change), physical
// identifiers are minted deterministically and never renamed, and the only path that
// removes schema objects is dataset teardown — which stops the dataset resolving at
// all before its catalog is consulted. So a cached view can only be a SUBSET of the
// true catalog, never a contradiction of it, and its only symptom is a MISSING name.
// That is precisely what ConfirmMiss already repairs. Staleness here costs a round
// trip, not a wrong answer.
//
// The three things that bound it, in order of how load-bearing they are:
//
//  1. maxAge — the correctness floor. Bounds every staleness scenario, including any
//     not enumerated here, without depending on an invalidation being delivered.
//  2. The GENERATION check below — the one hazard confirm-on-miss cannot repair.
//  3. Invalidation (same-node inline, other nodes best-effort over hedge), which only
//     ever NARROWS the window; it is never what makes a result correct.
type catalogCache struct {
	mu      sync.Mutex
	entries map[datasetKey]*list.Element // key → its node in lru
	lru     *list.List                   // front = most recently used; values are *catalogEntry
	maxAge  time.Duration
	maxSize int
	// flight collapses concurrent refills of one key so an expiry under load costs one
	// control-plane read rather than one per in-flight request.
	flight singleflight.Group
}

// datasetKey identifies a dataset, NOT a generation. The generation lives in the
// entry and is compared on lookup (see get).
//
// Keying by (ent, ds) alone rather than by (ent, ds, createdAt) is deliberate: it
// bounds the cache at one entry per dataset instead of one per generation, and it
// keeps invalidation by (ent, ds) trivial — which matters because an invalidation
// arriving over hedge need not know which generation the receiving node holds.
type datasetKey struct {
	ent string
	ds  string
}

type catalogEntry struct {
	key datasetKey
	// createdAt is the dataset GENERATION this view describes. A dataset id is
	// reclaimable, and a recreated dataset mints the SAME physical names, so a view
	// cached against a former occupant of an id can name columns the new one does not
	// have. Confirm-on-miss cannot repair that — the cached name is PRESENT, so nothing
	// raises a miss — which is why the generation is checked here instead.
	createdAt time.Time
	tables    []*Table
	storedAt  time.Time
}

// newCatalogCache returns a cache bounded by entry count and entry age. A
// non-positive maxAge or maxSize disables caching entirely: get always misses and put
// stores nothing, so the feature flag needs no separate nil check at every call site.
func newCatalogCache(maxAge time.Duration, maxSize int) *catalogCache {
	return &catalogCache{
		entries: map[datasetKey]*list.Element{},
		lru:     list.New(),
		maxAge:  maxAge,
		maxSize: maxSize,
	}
}

// enabled reports whether this cache stores anything.
func (c *catalogCache) enabled() bool {
	return c != nil && c.maxAge > 0 && c.maxSize > 0
}

// get returns the cached tables for a dataset at the given generation.
//
// It misses — rather than returning a stale or foreign view — when the entry is
// absent, describes a DIFFERENT generation, or has reached maxAge.
//
// A ZERO createdAt NEVER HITS. Zero means the generation is unknown, not "epoch": the
// control-plane cache gained its CreatedAt column in the change before this one, so
// during a rolling deploy a delta from an older leader carries none. Treating unknown
// as a hit would cache every dataset under one indistinguishable generation, which is
// exactly the recreate hazard this check exists to close. See Placement.CreatedAt.
func (c *catalogCache) get(ent, ds string, createdAt time.Time, now time.Time) ([]*Table, bool) {
	if !c.enabled() || createdAt.IsZero() {
		return nil, false
	}
	k := datasetKey{ent: ent, ds: ds}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[k]
	if !ok {
		return nil, false
	}
	e := el.Value.(*catalogEntry)
	if !e.createdAt.Equal(createdAt) {
		// A different occupant of the same dataset id. Drop it rather than leaving it to
		// expire: it can never be served again, and holding it wastes an LRU slot.
		c.removeLocked(el)
		glog.Infof("catalogcache: generation mismatch for ent=%s ds=%s (held %v, want %v); dropped",
			ent, ds, e.createdAt, createdAt)
		return nil, false
	}
	if now.Sub(e.storedAt) >= c.maxAge {
		c.removeLocked(el)
		glog.Infof("catalogcache: expired for ent=%s ds=%s (age %v >= %v)", ent, ds, now.Sub(e.storedAt), c.maxAge)
		return nil, false
	}
	c.lru.MoveToFront(el)
	glog.Infof("catalogcache: hit for ent=%s ds=%s tables=%d", ent, ds, len(e.tables))
	return e.tables, true
}

// put stores a dataset's assembled catalog at the given generation, evicting the
// least recently used entry when the cache is full.
//
// A zero createdAt stores NOTHING, for the reason get does not hit on one: an entry
// whose generation is unknown could be served for a different dataset than the one it
// was read for.
//
// The slice is stored as given and MUST NOT be mutated afterwards. Every reader shares
// it, and listTables' callers treat the assembled catalog as immutable (Catalog builds
// its own name index over it), so copying per get would be pure cost.
func (c *catalogCache) put(ent, ds string, createdAt time.Time, tables []*Table, now time.Time) {
	if !c.enabled() || createdAt.IsZero() {
		return
	}
	k := datasetKey{ent: ent, ds: ds}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[k]; ok {
		e := el.Value.(*catalogEntry)
		e.createdAt, e.tables, e.storedAt = createdAt, tables, now
		c.lru.MoveToFront(el)
		return
	}
	el := c.lru.PushFront(&catalogEntry{key: k, createdAt: createdAt, tables: tables, storedAt: now})
	c.entries[k] = el
	for c.lru.Len() > c.maxSize {
		oldest := c.lru.Back()
		if oldest == nil {
			break
		}
		ev := oldest.Value.(*catalogEntry)
		c.removeLocked(oldest)
		glog.Infof("catalogcache: evicted ent=%s ds=%s (size %d > %d)", ev.key.ent, ev.key.ds, c.lru.Len()+1, c.maxSize)
	}
}

// loadThrough serves a dataset's catalog from the cache when it can, and otherwise
// calls load — ONCE per (dataset, generation) even under concurrent misses.
//
// fromCache is what the caller needs in order to decide whether the view may be
// treated as already reflecting completed writes. It is FALSE for every caller of a
// single shared load, including the ones that merely waited on it: they waited on a
// real control-plane read, so nothing about their view came from the cache.
//
// Single-flighting matters because the failure it prevents is the one a cache is
// supposed to avoid. Without it, an entry expiring under concurrent load turns N
// in-flight requests into N control-plane reads at once — a thundering herd aimed at
// the leader-remote instance whose latency is the reason this cache exists.
//
// The flight key includes the generation so a recreate racing a refill cannot have one
// dataset's load satisfy the other's request.
func (c *catalogCache) loadThrough(
	ent, ds string,
	createdAt, now time.Time,
	load func() ([]*Table, error),
) (tables []*Table, fromCache bool, err error) {
	if t, ok := c.get(ent, ds, createdAt, now); ok {
		return t, true, nil
	}
	if !c.enabled() {
		t, err := load()
		return t, false, err
	}
	key := ent + "\x00" + ds + "\x00" + createdAt.UTC().Format(time.RFC3339Nano)
	v, err, _ := c.flight.Do(key, func() (any, error) {
		t, lerr := load()
		if lerr != nil {
			return nil, lerr
		}
		// Stored inside the flight so the winner's result is what every waiter sees in
		// the cache too, rather than each waiter racing to store its own copy.
		c.put(ent, ds, createdAt, t, now)
		return t, nil
	})
	if err != nil {
		return nil, false, err
	}
	return v.([]*Table), false, nil
}

// drop removes a dataset's entry whatever generation it holds.
//
// Generation-independent on purpose: this serves both the writing node's own inline
// invalidation and an invalidation arriving from another node, and the latter carries
// no reliable view of which generation the receiver happens to hold.
func (c *catalogCache) drop(ent, ds string) {
	if !c.enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.entries[datasetKey{ent: ent, ds: ds}]; ok {
		c.removeLocked(el)
		glog.Infof("catalogcache: dropped ent=%s ds=%s", ent, ds)
	}
}

// removeLocked unlinks an entry. Caller holds mu.
func (c *catalogCache) removeLocked(el *list.Element) {
	e := el.Value.(*catalogEntry)
	c.lru.Remove(el)
	delete(c.entries, e.key)
}

// len reports how many entries are held, for tests and for a size gauge.
func (c *catalogCache) len() int {
	if !c.enabled() {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lru.Len()
}
