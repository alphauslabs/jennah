package cpcache

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// entry is one cached row plus its ordering/tombstone metadata. A deleted entry
// is retained (not removed from the map) so that a later out-of-order upsert
// with an older commit timestamp cannot resurrect a deleted row; it is dropped
// on the next full reload (LoadAll) and its source row is GC'd in Spanner.
type entry struct {
	row      Row
	commitTs time.Time
	deleted  bool
}

// Cache is the in-process, full-replication control-plane cache. It holds three
// maps — API keys by KeyHash, enterprises by EnterpriseId, and agent-directory
// rows by (EnterpriseId, AgentInstanceId) — kept in sync by an ordered stream of
// deltas (Apply) with a periodic full reload backstop (LoadAll). All access is
// guarded by a single RWMutex: lookups are hot and take the read lock; Apply and
// LoadAll take the write lock.
type Cache struct {
	mu   sync.RWMutex
	keys map[string]entry // by ApiKeys.KeyHash
	ents map[string]entry // by Enterprises.EnterpriseId
	dirs map[string]entry // by dirKey(EnterpriseId, AgentInstanceId)
	mbrs map[string]entry // by MembershipKey(UserId, EnterpriseId)
	rols map[string]entry // by RoleKey(EnterpriseId, RoleId)
	// dsets is the dataset directory: PLACEMENT only, keyed by
	// DatasetKey(EnterpriseId, DatasetId). See TableDatasetDirectory for why the
	// schema catalog is deliberately not cached alongside it.
	dsets map[string]entry
}

// New returns an empty cache. Callers bootstrap it with LoadAll before serving.
func New() *Cache {
	return &Cache{
		keys:  map[string]entry{},
		ents:  map[string]entry{},
		dirs:  map[string]entry{},
		mbrs:  map[string]entry{},
		rols:  map[string]entry{},
		dsets: map[string]entry{},
	}
}

// mapFor returns the map backing a table, or nil for an unknown table. Caller
// holds the appropriate lock.
func (c *Cache) mapFor(table string) map[string]entry {
	switch table {
	case TableApiKeys:
		return c.keys
	case TableEnterprises:
		return c.ents
	case TableAgentDirectory:
		return c.dirs
	case TableMemberships:
		return c.mbrs
	case TableRoles:
		return c.rols
	case TableDatasetDirectory:
		return c.dsets
	default:
		return nil
	}
}

// Apply applies one delta idempotently and last-writer-wins by CommitTs. A delta
// whose commit timestamp is not newer than the currently-cached entry for the
// same key is ignored, so duplicate and out-of-order deliveries are safe. A
// delete is recorded as a retained tombstone (see entry) rather than a map
// removal, so it too participates in LWW ordering.
func (c *Cache) Apply(d Delta) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := c.mapFor(d.Table)
	if m == nil {
		return
	}
	if cur, ok := m[d.Key]; ok && !d.CommitTs.After(cur.commitTs) {
		return
	}
	m[d.Key] = entry{row: d.Row, commitTs: d.CommitTs, deleted: d.Op == OpDelete}
}

// LoadAll reads every non-tombstoned row from the three cached tables at a single
// snapshot and atomically replaces the cache contents. It is used both for
// cold-start bootstrap and for the periodic self-heal reload that converges any
// node that missed a fire-and-forget broadcast.
//
// A full replace is safe against concurrently-applied deltas because the reload
// reads at "now" while any in-flight delta carries a commit timestamp at least a
// safety margin in the past (the puller never emits rows newer than
// now-safetyMargin); the snapshot therefore already reflects every delta the
// leader could have broadcast by the time the swap happens, so it cannot regress
// a newer value.
func (c *Cache) LoadAll(ctx context.Context, sc *spanner.Client) error {
	txn := sc.ReadOnlyTransaction()
	defer txn.Close()

	loaded := map[string]map[string]entry{
		TableEnterprises:      {},
		TableApiKeys:          {},
		TableAgentDirectory:   {},
		TableMemberships:      {},
		TableRoles:            {},
		TableDatasetDirectory: {},
	}
	for _, table := range Tables {
		scan := scannerByTable[table]
		iter := txn.Read(ctx, table, spanner.AllKeys(), colsByTable[table])
		err := func() error {
			defer iter.Stop()
			for {
				r, err := iter.Next()
				if err == iterator.Done {
					return nil
				}
				if err != nil {
					return err
				}
				key, row, commitTs, deleted, serr := scan(r)
				if serr != nil {
					return serr
				}
				if deleted {
					continue // tombstoned rows are logically absent
				}
				loaded[table][key] = entry{row: row, commitTs: commitTs}
			}
		}()
		if err != nil {
			return err
		}
	}

	c.mu.Lock()
	c.ents = loaded[TableEnterprises]
	c.keys = loaded[TableApiKeys]
	c.dirs = loaded[TableAgentDirectory]
	c.mbrs = loaded[TableMemberships]
	c.rols = loaded[TableRoles]
	c.dsets = loaded[TableDatasetDirectory]
	c.mu.Unlock()
	return nil
}

// LookupAPIKey returns the cached API-key row for a key hash. found is false when
// the key is absent or tombstoned; the caller (ResolveAPIKey) still applies the
// revoked/expired validity checks and joins the enterprise's trial deadline.
func (c *Cache) LookupAPIKey(keyHash string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.keys, keyHash)
}

// LookupEnterprise returns the cached enterprise row (trial deadline and tier).
func (c *Cache) LookupEnterprise(enterpriseID string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.ents, enterpriseID)
}

// LookupAgent returns the cached agent-directory row for routing.
func (c *Cache) LookupAgent(enterpriseID, agentInstanceID string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.dirs, dirKey(enterpriseID, agentInstanceID))
}

// LookupMembership returns the cached membership row (the caller's role in the
// enterprise). found is false when absent or tombstoned (not a member).
func (c *Cache) LookupMembership(userID, enterpriseID string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.mbrs, MembershipKey(userID, enterpriseID))
}

// LookupRole returns the cached custom-role row (its permission set). found is
// false when absent or tombstoned.
func (c *Cache) LookupRole(enterpriseID, roleID string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.rols, RoleKey(enterpriseID, roleID))
}

// LookupDataset returns a dataset's cached PLACEMENT record. found is false on a
// miss or a tombstone, and the caller must fall through to Spanner — a miss is
// "unknown", never "does not exist".
func (c *Cache) LookupDataset(enterpriseID, datasetID string) (row Row, found bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return live(c.dsets, DatasetKey(enterpriseID, datasetID))
}

// CountDatasets returns how many live datasets an enterprise holds, for the
// MaxDatasets counted ceiling. Like the other Count* methods it is complete
// whenever the cache is populated, because the cache is a full table replica.
func (c *Cache) CountDatasets(enterpriseID string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	n := 0
	for _, e := range c.dsets {
		if !e.deleted && e.row.EnterpriseID == enterpriseID {
			n++
		}
	}
	return n
}

// The Count* methods below back the counted-ceiling entitlement checks: how many
// agents / API keys / members an enterprise already has. Because the cache is a
// FULL replica of each table (see LoadAll), a count taken from it is complete
// whenever the cache is populated — unlike the per-key resolvers, which must worry
// about an individual entry being absent.
//
// They scan the table's map, which is correct for these low-churn control-plane
// tables and costs nothing off-heap, and they take no freshness budget: a count is
// not a security decision the way revocation is, so the worst a stale count does
// is admit one object over a ceiling. Counter drift is add-cross-plane-
// reconciliation's problem, not the hot path's.

// CountAgents returns the number of live agent-directory rows for enterpriseID.
func (c *Cache) CountAgents(enterpriseID string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return countLive(c.dirs, enterpriseID, nil)
}

// CountScopesOfKind returns the number of live scopes in enterpriseID whose kind
// matches, treating an entry with no kind as an agent (add-memory-scopes): a
// directory row written before the column existed describes an agent workspace,
// because nothing else could have been created then.
//
// kind is compared as the stored string rather than through agentstore's constants,
// which this package cannot import (agentstore imports cpcache).
func (c *Cache) CountScopesOfKind(enterpriseID, kind string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return countLive(c.dirs, enterpriseID, func(r Row) bool {
		got := r.ScopeKind
		if got == "" {
			got = "agent"
		}
		return got == kind
	})
}

// CountMemberships returns the number of live memberships in enterpriseID — the
// enterprise's occupied seats.
func (c *Cache) CountMemberships(enterpriseID string) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return countLive(c.mbrs, enterpriseID, nil)
}

// CountActiveAPIKeys returns the number of cached keys for enterpriseID that are
// usable at now. A revoked or expired key is not counted: it cannot authenticate,
// so it occupies no slot — which also means revoking a key frees capacity
// immediately rather than at the next reload.
func (c *Cache) CountActiveAPIKeys(enterpriseID string, now time.Time) int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return countLive(c.keys, enterpriseID, func(r Row) bool {
		return r.RevokedAt.IsZero() && (r.ExpiresAt.IsZero() || now.Before(r.ExpiresAt))
	})
}

// countLive counts non-tombstoned entries in m whose row belongs to enterpriseID
// and satisfies keep (nil keeps every such row). Caller holds the read lock.
func countLive(m map[string]entry, enterpriseID string, keep func(Row) bool) int {
	var n int
	for _, e := range m {
		if e.deleted || e.row.EnterpriseID != enterpriseID {
			continue
		}
		if keep != nil && !keep(e.row) {
			continue
		}
		n++
	}
	return n
}

// live returns the entry's row unless it is absent or a tombstone. Caller holds
// the read lock and reads the map field directly (so a LoadAll pointer swap can
// never be observed half-applied).
func live(m map[string]entry, key string) (Row, bool) {
	e, ok := m[key]
	if !ok || e.deleted {
		return Row{}, false
	}
	return e.row, true
}

// Counts holds the number of entries currently stored in each cpcache table map
// (including retained tombstones).
type Counts struct {
	Keys        int
	Enterprises int
	Agents      int
	Memberships int
	Roles       int
	Datasets    int
}

// Counts returns the current entry counts across all cpcache tables in O(1) time.
func (c *Cache) Counts() Counts {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return Counts{
		Keys:        len(c.keys),
		Enterprises: len(c.ents),
		Agents:      len(c.dirs),
		Memberships: len(c.mbrs),
		Roles:       len(c.rols),
		Datasets:    len(c.dsets),
	}
}

// Dump logs the current contents of the cache.
func (c *Cache) Dump() {
	c.mu.RLock()
	defer c.mu.RUnlock()

	type dumpEntry struct {
		Row      Row       `json:"row"`
		CommitTs time.Time `json:"commitTs"`
		Deleted  bool      `json:"deleted"`
	}

	keys := make(map[string]dumpEntry, len(c.keys))
	for k, v := range c.keys {
		keys[k] = dumpEntry{Row: v.row, CommitTs: v.commitTs, Deleted: v.deleted}
	}
	ents := make(map[string]dumpEntry, len(c.ents))
	for k, v := range c.ents {
		ents[k] = dumpEntry{Row: v.row, CommitTs: v.commitTs, Deleted: v.deleted}
	}
	dirs := make(map[string]dumpEntry, len(c.dirs))
	for k, v := range c.dirs {
		dirs[k] = dumpEntry{Row: v.row, CommitTs: v.commitTs, Deleted: v.deleted}
	}
	mbrs := make(map[string]dumpEntry, len(c.mbrs))
	for k, v := range c.mbrs {
		mbrs[k] = dumpEntry{Row: v.row, CommitTs: v.commitTs, Deleted: v.deleted}
	}
	rols := make(map[string]dumpEntry, len(c.rols))
	for k, v := range c.rols {
		rols[k] = dumpEntry{Row: v.row, CommitTs: v.commitTs, Deleted: v.deleted}
	}

	b, err := json.MarshalIndent(map[string]any{
		"keys": keys,
		"ents": ents,
		"dirs": dirs,
		"mbrs": mbrs,
		"rols": rols,
	}, "", "  ")
	if err != nil {
		glog.Errorf("cpcache: dump marshal failed: %v", err)
		return
	}
	glog.Infof("cpcache: dump contents:\n%s", string(b))
}
