package dsstore

import (
	"context"
	"errors"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"github.com/alphauslabs/jennah/pkg/pagetoken"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Store-level errors. These map to gRPC codes in the handler layer.
var (
	// ErrDatasetNotFound is returned when a dataset id resolves to no live
	// DatasetDirectory row under the enterprise. A dataset owned by ANOTHER
	// enterprise resolves to this too — a foreign id is indistinguishable from a
	// nonexistent one, which is what keeps the directory from confirming that some
	// other tenant holds a given name.
	ErrDatasetNotFound = errors.New("dataset not found")
	// ErrDatasetExists is returned when a dataset id is already taken within the
	// enterprise.
	ErrDatasetExists = errors.New("dataset already exists")
	// ErrNoPlacement is returned when no data-plane database is available for the
	// requested location — the configuration is declared but has no
	// provisioned database, or every candidate is full.
	ErrNoPlacement = errors.New("no capacity available for this location")
)

// defaultListPageSize / maxListPageSize bound a ListDatasets page, matching the
// agent directory's listing so the two surfaces page identically.
const (
	defaultListPageSize = 50
	maxListPageSize     = 200
)

// Dataset is a control-plane dataset directory record.
type Dataset struct {
	EnterpriseID string
	DatasetID    string
	DisplayName  string
	Location     string
	// Database is the physical data-plane database this dataset was placed on.
	// Several datasets share one; isolation is the (EnterpriseId, DatasetId)-led
	// key of every application table, never a database boundary.
	Database     string
	Status       string
	StatusDetail string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Store is the application-datastore data layer. It holds the control-plane
// Spanner client; data-plane access is resolved per dataset through the directory.
type Store struct {
	sc *spanner.Client
	// dbAdmin issues DDL against a data-plane database. Nil disables schema
	// declaration entirely (the handler reports FailedPrecondition) rather than
	// letting a declaration half-apply.
	dbAdmin *database.DatabaseAdminClient
	// dpClient resolves a Spanner client for a data-plane database path. Injected
	// rather than built here so the store shares the app's client cache — a fresh
	// client per request would open a session pool per request.
	dpClient func(context.Context, string) (*spanner.Client, error)
	// cache is the control-plane cache, when enabled. It fronts placement
	// resolution (Resolve) and the dataset count only; nil disables both
	// fast paths and every read goes to Spanner.
	cache *cpcache.Cache
	// catalog is the per-dataset assembled-catalog cache (add-catalog-cache). It is
	// SEPARATE from `cache` above and deliberately not a table within it: a catalog is
	// per-dataset, large, and assembled from three row sets, none of which suits a
	// full-replication per-row delta cache. Nil or unconfigured means every catalog
	// resolution reads Spanner, which is the pre-existing behavior.
	catalog *catalogCache
	// publishCatalogInvalidation, when set, tells the rest of the fleet to drop its
	// cached view of a dataset. Injected at startup because the broadcast lives in
	// jennah/fleet and this package must not import upward — the same seam
	// authstore.publishKey uses, for the same reason.
	//
	// Left nil, catalog invalidation is LOCAL ONLY: this node stays correct, and other
	// nodes converge when their entries reach the maximum age. That is a degraded
	// window, never a wrong answer, which is what makes the injection optional rather
	// than required.
	publishCatalogInvalidation func(enterpriseID, datasetID string)
	// readMaxStaleness mirrors agentstore's: bounded-staleness control-plane reads
	// on a leader-remote instance, strong when zero.
	readMaxStaleness time.Duration
}

// New returns a Store over the control-plane Spanner client and the database
// admin client used to issue application DDL.
func New(sc *spanner.Client, dbAdmin *database.DatabaseAdminClient, dpClient func(context.Context, string) (*spanner.Client, error)) *Store {
	return &Store{sc: sc, dbAdmin: dbAdmin, dpClient: dpClient}
}

// SetReadMaxStaleness configures the control-plane read mode. Zero means strong.
func (s *Store) SetReadMaxStaleness(d time.Duration) { s.readMaxStaleness = d }

// UseCache attaches the control-plane cache so placement resolves from memory.
func (s *Store) UseCache(c *cpcache.Cache) { s.cache = c }

// UseCatalogCache enables the per-dataset catalog cache with the given bounds. A
// non-positive maxAge or maxSize leaves catalog resolution reading Spanner every
// time, which is how the feature ships disabled.
//
// maxAge MUST NOT exceed readMaxStaleness. Both windows expose the same worst-case
// skew — a view missing a name, repaired by the same confirming read — so a cache
// wider than the read it replaces would widen the declare-then-use window for no
// corresponding benefit.
func (s *Store) UseCatalogCache(maxAge time.Duration, maxSize int) {
	s.catalog = newCatalogCache(maxAge, maxSize)
	if maxAge > 0 && maxSize > 0 {
		glog.Infof("catalogcache: ENABLED (maxAge=%v maxEntries=%d)", maxAge, maxSize)
	}
}

// SetCatalogInvalidationPublisher installs the fleet-wide invalidation publisher (see
// the publishCatalogInvalidation field). Called once at startup; left unset,
// invalidation is local-only and other nodes converge by maximum age.
func (s *Store) SetCatalogInvalidationPublisher(fn func(enterpriseID, datasetID string)) {
	s.publishCatalogInvalidation = fn
}

// InvalidateCatalog drops a dataset's cached catalog on THIS node.
//
// Exported because two callers need it and neither is inside this package: the fleet
// handler applying an invalidation broadcast from another node, and any operator path
// that has just changed a dataset's schema out of band.
//
// It does NOT re-broadcast. A node applying an invalidation it received must not send
// one back, or every invalidation would echo around the group forever. The store's own
// write paths use invalidateAndPublish instead.
func (s *Store) InvalidateCatalog(enterpriseID, datasetID string) {
	s.catalog.drop(enterpriseID, datasetID)
}

// invalidateAndPublish drops this node's cached catalog for a dataset and tells the
// rest of the fleet to do the same.
//
// LOCAL FIRST, ALWAYS. The local drop is what makes a declaration visible to its own
// node, and it must not depend on a publisher being injected, on a broadcast
// succeeding, or on any peer being reachable.
//
// GENERATION-INDEPENDENT on purpose, here and on every receiver: a node that lagged
// through a teardown and reclaim holds the FORMER occupant's view and has to lose that
// too, so an invalidation that only matched the current generation would strand exactly
// the entry that is most wrong.
func (s *Store) invalidateAndPublish(enterpriseID, datasetID string) {
	s.catalog.drop(enterpriseID, datasetID)
	if s.publishCatalogInvalidation != nil {
		s.publishCatalogInvalidation(enterpriseID, datasetID)
	}
}

// Placement is a dataset's routing answer: which physical data-plane database
// holds it, and whether it is in a state that accepts requests.
type Placement struct {
	Database string
	Location string
	Status   string
	// CreatedAt is the dataset's GENERATION, not decoration. A dataset id is
	// reclaimable after teardown (see InsertDataset), and physical identifiers are
	// minted deterministically from (EnterpriseId, DatasetId, LogicalName) — so a
	// recreated dataset mints the SAME physical names as the one it replaced. Anything
	// that caches a per-dataset answer keyed only by the id can therefore serve the
	// former dataset's answer for the new one, and confirm-on-miss cannot repair it:
	// the cached name is PRESENT, so nothing raises a miss.
	//
	// BOTH RESOLUTION PATHS MUST REPORT THE SAME VALUE. A caller cannot tell whether
	// the cache or Spanner served it, so if the two could disagree, a cached view would
	// be valid on one node and not another.
	//
	// It may be ZERO, and zero means UNKNOWN rather than "epoch". The control-plane
	// cache gained this column in the same change that added this field, so during a
	// rolling deploy a delta from an older leader carries no CreatedAt. A consumer that
	// needs the generation must treat zero as unknown and read through rather than
	// caching under it.
	CreatedAt time.Time
}

// Resolve returns a dataset's placement, cache-first.
//
// This is the hot path: every application read and write resolves its target
// database through it, which is why placement is cached at all. A cache MISS
// falls through to Spanner — a miss means "unknown", never "does not exist" —
// so a cold or lagging node is slow, never wrong.
//
// The staleness window that matters here is a DELETE: a tombstoned dataset can
// linger in a follower's cache for the cache's convergence bound, so a request
// could resolve a placement for a dataset whose teardown has begun. That is
// bounded and safe rather than dangerous: the tables are already dropped, so the
// clamped statement finds nothing. Placement resolving stale can misroute a
// request to an empty slice; it can never route it into another tenant's, because
// the (EnterpriseId, DatasetId) clamp travels with the statement and not with the
// placement.
func (s *Store) Resolve(ctx context.Context, enterpriseID, datasetID string) (*Placement, error) {
	if s.cache != nil {
		if row, ok := s.cache.LookupDataset(enterpriseID, datasetID); ok {
			return &Placement{
				Database:  row.Database,
				Location:  row.Location,
				Status:    row.Status,
				CreatedAt: row.CreatedAt,
			}, nil
		}
	}
	d, err := s.GetDataset(ctx, enterpriseID, datasetID)
	if err != nil {
		return nil, err
	}
	return &Placement{
		Database:  d.Database,
		Location:  d.Location,
		Status:    d.Status,
		CreatedAt: d.CreatedAt,
	}, nil
}

// readMode names the freshness a control-plane read asks for. It is a type, and
// every read names one, for the reason agentstore's identical type exists: when the
// mode was baked into a single accessor, every read in this package silently
// inherited bounded staleness — including the ones whose answer a caller can
// contradict from their own completed write. Naming it per read means a read added
// later has to say which it wants.
type readMode int

const (
	// readWeak reads at the configured bounded staleness: a caller-local replica, no
	// hop to the control-plane leader. Sound for an answer that FINDS what it looked
	// for — within a dataset's life the catalog is additive and placement is fixed at
	// creation, so a row found at an earlier instant says the same thing now.
	readWeak readMode = iota

	// readStrong reads at the latest committed state, reflecting every completed
	// write. Required wherever a negative, a set-valued answer, or a read-modify-write
	// would otherwise contradict the caller's own write.
	readStrong
)

// String renders a read mode for logs and test failures.
func (m readMode) String() string {
	if m == readWeak {
		return "weak"
	}
	return "strong"
}

// controlPlaneRead returns a single-use read transaction in the requested mode.
// readWeak collapses to a strong read when readMaxStaleness is <= 0 (a leader-local
// MIG), which is why strongByDefault exists: there is nothing to confirm when the
// first read was already authoritative.
func (s *Store) controlPlaneRead(m readMode) *spanner.ReadOnlyTransaction {
	if m == readWeak && s.readMaxStaleness > 0 {
		return s.sc.Single().WithTimestampBound(spanner.MaxStaleness(s.readMaxStaleness))
	}
	return s.sc.Single()
}

// strongByDefault reports whether readWeak is already a strong read, i.e. this
// deployment is configured with no staleness bound. Nothing is confirmed on such a
// deployment: the first read already reflected every completed write, so a
// confirming read would be a second identical round trip.
func (s *Store) strongByDefault() bool { return s.readMaxStaleness <= 0 }

// logModeRead reports one control-plane read's mode, outcome and latency, following
// authstore's convention of the same name. The mode is in the line on purpose: it
// makes the cost of a strong confirmation comparable against the weak read it
// followed, from the same process against the same instance. `found=` carries the
// outcome so a normal absence is not logged as a failure — an absent row is an
// ANSWER, not an error, which is the distinction this whole change rests on.
func logModeRead(op string, m readMode, start time.Time, found bool, err error) {
	glog.Infof("[spanner] Read %s: mode=%v found=%v latency=%v err=%v", op, m, found, time.Since(start), err)
}

// datasetColumns is the column set read back for a Dataset.
var datasetColumns = []string{
	"EnterpriseId", "DatasetId", "DisplayName", "Location",
	"Database", "Status", "StatusDetail", "CreatedAt", "UpdatedAt",
}

// InsertDataset registers a new dataset in the directory. It fails with
// ErrDatasetExists when the id is already taken under the enterprise, checked
// INSIDE the transaction so two concurrent creates cannot both win.
//
// A TOMBSTONED ROW IS A FREE ID, AND IS RECLAIMED. The three cases:
//
//	row absent                  -> insert
//	row present, DeletedAt set  -> reclaim: overwrite with this dataset's location,
//	                               database and CreatedAt; clear DeletedAt
//	row present, DeletedAt null -> ErrDatasetExists
//
// Reclaiming is not a convenience. The tombstone cannot go — the control-plane
// cache poller observes changes by commit timestamp, so a row that simply vanished
// would leave every follower serving the deleted dataset from cache (see
// TombstoneDataset) — and treating it as taken made the id simultaneously
// nonexistent to every reader and unusable to every writer, with no API able to
// resolve the contradiction. Dataset ids are tenant-chosen and meaningful, so
// "you may never use this name again because you once deleted it" is not a
// contract to hand a tenant.
//
// A read-write transaction rather than agentstore.InsertAgent's unconditional
// InsertOrUpdate + `"DeletedAt": nil`. The idiom is that one, and the divergence is
// worth stating so the next reader need not re-derive it: an agent's authoritative
// uniqueness check is the DATA-PLANE AgentInstances row, which is hard-deleted on
// destroy, so a surviving directory tombstone is knowably stale and safe to
// overwrite without looking. A dataset has no such row — this directory row IS the
// uniqueness authority — so live and tombstoned have to be distinguished in the same
// place uniqueness is enforced, which only a transaction can do.
//
// SAFE ONLY BECAUSE TEARDOWN ACTUALLY DROPS. A reclaimed id inherits its
// predecessor's entire physical namespace: MintTableName is a pure function of
// (EnterpriseId, DatasetId), so a re-created dataset's "orders" is the same physical
// table as the old one's. That is why DropDatasetTables had to be implemented first
// and why the two must ship in that order.
func (s *Store) InsertDataset(ctx context.Context, d *Dataset) error {
	reclaimed := false
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		// Reset per attempt: Spanner may retry the closure, and a verdict carried
		// over from a prior attempt would describe a row this one did not read.
		reclaimed = false
		row, rerr := txn.ReadRow(ctx, "DatasetDirectory", spanner.Key{d.EnterpriseID, d.DatasetID}, []string{"DeletedAt"})
		if rerr != nil && spanner.ErrCode(rerr) != codes.NotFound {
			return rerr
		}
		if rerr == nil && row != nil {
			var deletedAt spanner.NullTime
			if err := row.Column(0, &deletedAt); err != nil {
				return err
			}
			if !deletedAt.Valid {
				return ErrDatasetExists
			}
			reclaimed = true
		}
		fields := map[string]any{
			"EnterpriseId": d.EnterpriseID,
			"DatasetId":    d.DatasetID,
			"DisplayName":  d.DisplayName,
			"Location":     d.Location,
			"Database":     d.Database,
			"Status":       d.Status,
			"StatusDetail": d.StatusDetail,
			"CreatedAt":    spanner.CommitTimestamp,
			"UpdatedAt":    spanner.CommitTimestamp,
			// Explicitly NULL. On the insert path it is already null and saying so
			// costs nothing; on the reclaim path it is the whole point.
			"DeletedAt": nil,
		}
		if reclaimed {
			// InsertOrUpdate only where a row is known to exist. Keeping Insert on the
			// absent path means the backend still enforces uniqueness there, so a
			// missed conflict would fail loudly rather than silently overwrite.
			return txn.BufferWrite([]*spanner.Mutation{spanner.InsertOrUpdateMap("DatasetDirectory", fields)})
		}
		return txn.BufferWrite([]*spanner.Mutation{spanner.InsertMap("DatasetDirectory", fields)})
	})
	if err != nil {
		return err
	}
	glog.Infof("[spanner] InsertDataset ent=%v dataset=%v config=%v db=%v reclaimed=%v",
		d.EnterpriseID, d.DatasetID, d.Location, d.Database, reclaimed)
	return nil
}

// GetDataset reads one dataset scoped to the enterprise. An id not owned by the
// enterprise, or one that is tombstoned, is ErrDatasetNotFound.
//
// A NEGATIVE ANSWER IS CONFIRMED BEFORE IT IS BELIEVED. The first read is weak:
// bounded staleness on a leader-remote MIG, already strong on a leader-local one. A
// weak read that FINDS a live row is honored as-is — placement is fixed when the
// dataset is created, so the database a row named at an earlier instant is the
// database it names now, and the fast path pays nothing.
//
// A weak read that finds NOTHING proves nothing. An absence at T-readMaxStaleness
// carries no information about now, and the sequence that exposes it is one the
// platform promises works: create a dataset, then declare a table in it. Before this
// confirmation the answer was NOT_FOUND for a dataset the caller had just created
// and been told about.
//
// BOTH negative shapes are confirmed, not just the absent row. A tombstone can also
// be stale: a deleted dataset id is reclaimable and InsertDataset resurrects the row
// by writing DeletedAt=NULL, so a weak read can return a tombstone for an id that is
// live again.
//
// Confirmation is bounded at exactly one extra read, on the answer that would
// otherwise be wrong, and cannot widen what the caller reaches: the confirming read
// carries the same (EnterpriseId, DatasetId) key as the read it confirms, so an id
// that is genuinely absent — or owned by another enterprise — stays not-found.
func (s *Store) GetDataset(ctx context.Context, enterpriseID, datasetID string) (*Dataset, error) {
	d, deletedAt, found, err := s.readDatasetRow(ctx, readWeak, enterpriseID, datasetID)
	if err != nil {
		return nil, err
	}
	// strongByDefault: on a deployment with no bound the first read was already
	// authoritative, so confirming it would be a second identical read.
	if (!found || deletedAt.Valid) && !s.strongByDefault() {
		d, deletedAt, found, err = s.readDatasetRow(ctx, readStrong, enterpriseID, datasetID)
		if err != nil {
			return nil, err
		}
	}
	if !found || deletedAt.Valid {
		return nil, ErrDatasetNotFound
	}
	return d, nil
}

// readDatasetRow reads one directory row in the given mode. found is false when the
// row is absent, and the tombstone is returned rather than collapsed into the
// outcome, so a caller can decide whether either negative is trustworthy instead of
// having both folded into an error it cannot question.
func (s *Store) readDatasetRow(ctx context.Context, m readMode, enterpriseID, datasetID string) (
	d *Dataset, deletedAt spanner.NullTime, found bool, err error) {
	cols := append(append([]string{}, datasetColumns...), "DeletedAt")
	start := time.Now()
	row, rerr := s.controlPlaneRead(m).ReadRow(ctx, "DatasetDirectory", spanner.Key{enterpriseID, datasetID}, cols)
	if spanner.ErrCode(rerr) == codes.NotFound {
		logModeRead("DatasetDirectory.get", m, start, false, nil)
		return nil, deletedAt, false, nil
	}
	if rerr != nil {
		logModeRead("DatasetDirectory.get", m, start, false, rerr)
		return nil, deletedAt, false, rerr
	}
	d, deletedAt, err = scanDatasetWithTombstone(row)
	if err != nil {
		logModeRead("DatasetDirectory.get", m, start, false, err)
		return nil, deletedAt, false, err
	}
	logModeRead("DatasetDirectory.get", m, start, true, nil)
	return d, deletedAt, true, nil
}

// ListDatasets returns an enterprise's datasets in DatasetId order, keyset
// paginated, FILTERED to the caller's dataset reach.
//
// The contract is the platform's, and is reproduced here rather than reinvented:
// the cursor is positional by DatasetId; an empty returned token means the listing
// is EXHAUSTED, not merely that a page ended; and a cursor the server cannot
// decode is rejected with InvalidArgument rather than silently restarting, because
// a silent restart hands a caller walking to exhaustion a partial listing that
// looks complete.
//
// visible is the caller's DATASET reach — never its agent reach. Only datasets it
// matches are returned, and one it does not match is indistinguishable from one
// that does not exist. An EMPTY set returns an empty page without querying at all:
// that is the default for a member with no granted selectors, and it is a normal
// answer rather than an error, which is why this is a FILTERED listing and not a
// gated one.
func (s *Store) ListDatasets(ctx context.Context, enterpriseID string, pageSize int32, pageToken string, visible authz.SelectorSet) ([]*Dataset, string, error) {
	limit := int64(pageSize)
	switch {
	case limit <= 0:
		limit = defaultListPageSize
	case limit > maxListPageSize:
		limit = maxListPageSize
	}
	after := ""
	if pageToken != "" {
		raw, err := pagetoken.Decode(pageToken)
		if err != nil {
			return nil, "", status.Error(codes.InvalidArgument, pagetoken.Message)
		}
		after = string(raw)
	}
	if visible.IsEmpty() {
		glog.Infof("[spanner] ListDatasets ent=%v: caller has no dataset selectors, empty page", enterpriseID)
		return []*Dataset{}, "", nil
	}
	// The filter is expressed ONCE, as a plain string literal with every value
	// bound — no fmt.Sprintf, no concatenation — because this package's tenancy
	// guard rejects assembled query text, which is what keeps the EnterpriseId
	// clamp statically verifiable. The selector terms are the same three bound
	// shapes ListAgents uses; see authz.SelectorSet for why the grammar is
	// restricted enough to translate into key ranges exactly.
	lo, hi := visible.Bound()
	ranges := visible.KeyRanges()
	rangeLos := make([]string, 0, len(ranges))
	rangeHis := make([]string, 0, len(ranges))
	for _, r := range ranges {
		rangeLos = append(rangeLos, r.Lo)
		rangeHis = append(rangeHis, r.Hi)
	}
	stmt := spanner.Statement{
		SQL: `SELECT EnterpriseId, DatasetId, DisplayName, Location, Database, Status, StatusDetail, CreatedAt, UpdatedAt
		      FROM DatasetDirectory
		      WHERE EnterpriseId = @ent AND DatasetId > @after AND DeletedAt IS NULL
		        AND DatasetId >= @lo AND DatasetId < @hi
		        AND (@unrestricted
		             OR DatasetId IN UNNEST(@exact)
		             OR EXISTS (SELECT 1 FROM UNNEST(@rangeLos) AS rlo WITH OFFSET roff
		                        WHERE DatasetId >= rlo AND DatasetId < @rangeHis[OFFSET(roff)]))
		      ORDER BY DatasetId
		      LIMIT @lim`,
		Params: map[string]any{
			"ent":          enterpriseID,
			"after":        after,
			"lim":          limit + 1,
			"lo":           lo,
			"hi":           hi,
			"unrestricted": visible.IsBlanket(),
			"exact":        visible.Exacts(),
			"rangeLos":     rangeLos,
			"rangeHis":     rangeHis,
		},
	}
	glog.Infof("[spanner] ListDatasets ent=%v lim=%v selectors=%v", enterpriseID, limit, visible.Strings())
	// AUTHORITATIVE, and it is the one read here that cannot be rescued by
	// confirmation. A listing returns a SET: one short by a dataset the caller just
	// created is indistinguishable from a correct one, so there is no specific
	// absence to re-check. The presence/absence asymmetry that lets GetDataset read
	// weakly has nothing to work with here.
	iter := s.controlPlaneRead(readStrong).Query(ctx, stmt)
	defer iter.Stop()

	out := make([]*Dataset, 0, limit)
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		d, err := scanDataset(row)
		if err != nil {
			return nil, "", err
		}
		out = append(out, d)
	}
	// One row beyond the limit was requested, so its presence — and only its
	// presence — means there is another page. That is what makes an empty token
	// mean exhausted rather than "this page happened to fill".
	next := ""
	if int64(len(out)) > limit {
		out = out[:limit]
		next = pagetoken.Encode([]byte(out[len(out)-1].DatasetID))
	}
	return out, next, nil
}

// CountDatasets returns how many live datasets the enterprise has, for the
// MaxDatasets counted-ceiling check on the create path.
//
// Like CountAgents this is not a hard transactional invariant: a race between two
// creates can admit one dataset over the ceiling. That is the accepted trade for
// keeping the create path off a serialized count, and drift is reconciled out of
// band.
func (s *Store) CountDatasets(ctx context.Context, enterpriseID string) (int64, error) {
	if s.cache != nil {
		return int64(s.cache.CountDatasets(enterpriseID)), nil
	}
	// Deliberately WEAK, and deliberately not upgraded alongside the schema ceilings.
	// A counted ceiling that admits one dataset over its limit is a bounded
	// approximation, reconciled out of band — the trade platform-routing already
	// licenses. An incorrect REFUSAL is not that, which is why the reads that can
	// produce one were upgraded and this one was not.
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM DatasetDirectory WHERE EnterpriseId = @ent AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// SetDatasetStatus moves a dataset's lifecycle status, stamping UpdatedAt so the
// control-plane cache poller observes the change.
// extra are additional mutations to commit ATOMICALLY with this directory write.
//
// They exist for the lifecycle-intent journal: an intent that records "a teardown of
// this dataset has begun" is only worth anything if it cannot be separated from the
// write that began it. A second Apply would leave a window where the status moved and
// no intent exists — precisely the state that used to be unrecoverable.
//
// This package deliberately does NOT import the journal. The caller builds the
// mutation and hands it in, so the dataset store stays unaware of who else writes to
// MainDB and the two packages keep no dependency on each other.
func (s *Store) SetDatasetStatus(ctx context.Context, enterpriseID, datasetID, status, detail string, extra ...*spanner.Mutation) error {
	muts := append([]*spanner.Mutation{
		spanner.UpdateMap("DatasetDirectory", map[string]any{
			"EnterpriseId": enterpriseID,
			"DatasetId":    datasetID,
			"Status":       status,
			"StatusDetail": detail,
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	}, extra...)
	_, err := s.sc.Apply(ctx, muts)
	return err
}

// TombstoneDataset soft-deletes a dataset's directory row.
//
// Soft rather than hard, for the same reason the agent directory tombstones: the
// control-plane cache poller observes changes by commit timestamp, so a row that
// simply vanished would be invisible to it and every follower would keep serving
// the deleted dataset from cache until a full reload. A tombstone is a delta.
//
// This is the LAST step of a teardown, after the physical tables are dropped. The
// DELETING status set beforehand is what makes a crash between the two steps
// discoverable rather than looking like a live dataset.
// extra are additional mutations committed ATOMICALLY with the tombstone, for the
// same reason SetDatasetStatus takes them — and here the atomicity matters in the
// other direction. This is where a teardown's intent is RESOLVED, and an intent
// resolved in a separate commit could outlive its subject the wrong way round: a
// crash between the two would leave a finished teardown with a pending intent (a
// sweep re-runs it, which is harmless) or a resolved intent over an unfinished
// teardown (which no sweep would ever find). One commit removes the second case.
func (s *Store) TombstoneDataset(ctx context.Context, enterpriseID, datasetID string, extra ...*spanner.Mutation) error {
	muts := append([]*spanner.Mutation{
		spanner.UpdateMap("DatasetDirectory", map[string]any{
			"EnterpriseId": enterpriseID,
			"DatasetId":    datasetID,
			"Status":       StatusDeleting,
			"DeletedAt":    time.Now(), // app-side; DeletedAt has no allow_commit_timestamp
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	}, extra...)
	_, err := s.sc.Apply(ctx, muts)
	if err != nil {
		return err
	}
	// Free the cached catalog on this node. NOT load-bearing for correctness — a torn
	// down dataset stops resolving at placement before its catalog is consulted, and a
	// reclaimed id gets a new generation the old entry cannot match — but leaving an
	// unreachable entry to occupy an LRU slot until it expires is pure waste, and a
	// teardown is exactly when the entry is known to be dead.
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// scanDataset maps a DatasetDirectory row (datasetColumns) to a Dataset,
// collapsing NULL display name / detail / UpdatedAt to zero values.
func scanDataset(row *spanner.Row) (*Dataset, error) {
	var (
		d                       Dataset
		displayName, detail     spanner.NullString
		updatedAt               spanner.NullTime
		createdAt               time.Time
		entID, dsID, cfg, dbase string
		st                      string
	)
	if err := row.Columns(&entID, &dsID, &displayName, &cfg, &dbase, &st, &detail, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	d.EnterpriseID, d.DatasetID, d.Location, d.Database, d.Status = entID, dsID, cfg, dbase, st
	d.DisplayName, d.StatusDetail, d.CreatedAt = displayName.StringVal, detail.StringVal, createdAt
	if updatedAt.Valid {
		d.UpdatedAt = updatedAt.Time
	}
	return &d, nil
}

// scanDatasetWithTombstone maps a row of datasetColumns + DeletedAt.
func scanDatasetWithTombstone(row *spanner.Row) (*Dataset, spanner.NullTime, error) {
	var (
		d                       Dataset
		displayName, detail     spanner.NullString
		updatedAt, deletedAt    spanner.NullTime
		createdAt               time.Time
		entID, dsID, cfg, dbase string
		st                      string
	)
	if err := row.Columns(&entID, &dsID, &displayName, &cfg, &dbase, &st, &detail, &createdAt, &updatedAt, &deletedAt); err != nil {
		return nil, spanner.NullTime{}, err
	}
	d.EnterpriseID, d.DatasetID, d.Location, d.Database, d.Status = entID, dsID, cfg, dbase, st
	d.DisplayName, d.StatusDetail, d.CreatedAt = displayName.StringVal, detail.StringVal, createdAt
	if updatedAt.Valid {
		d.UpdatedAt = updatedAt.Time
	}
	return &d, deletedAt, nil
}

// DropDatasetTables removes every physical table the dataset declared, returning
// how many were dropped and the rows removed from each by logical name.
//
// THIS IS THE PLATFORM'S ERASURE PATH, and the three steps are ordered for one
// reason each:
//
//  1. COUNT the rows per table, before anything is dropped, so the receipt states
//     what was removed rather than an estimate the caller cannot check. All counts
//     read at ONE snapshot; after the drop there is nothing left to count.
//  2. DROP the schema objects — indexes then tables, the only order the backend
//     accepts — using catalog-minted identifiers ONLY (see DropDatasetDDL, which
//     owns that invariant and is tested for it). The physical table belongs to
//     exactly one dataset, so dropping it rather than deleting its rows is both
//     correct and the only way to release the schema object; a row-range delete
//     would leave an empty table per deleted dataset against the database's object
//     budget.
//  3. PURGE the catalog rows that named them.
//
// The catalog rows are DELETED, not tombstoned — the one place this diverges from
// the directory. The directory tombstones because the control-plane cache poller
// observes changes by commit timestamp; the catalog is deliberately NOT cached (see
// CatalogDDL), so that reason does not carry over, and copying the mechanism without
// it would leave rows that every catalog read filters out but that a reclaimed id
// still inherits. Deleting the DatasetTables row takes its interleaved column and
// index rows with it by ON DELETE CASCADE, which makes "the table row is gone but
// its columns are not" unrepresentable rather than merely unlikely.
//
// Steps 2 and 3 are not one atomic act — DDL and a mutation cannot be. Failing
// between them leaves a catalog describing objects that are already gone, which is
// why the drops are IF EXISTS: re-running this converges instead of answering
// NotFound forever. Finishing an INTERRUPTED teardown is add-cross-plane-
// reconciliation's; being retryable without a sweep is this path's own.
func (s *Store) DropDatasetTables(ctx context.Context, d *Dataset) (int64, []string, error) {
	// AUTHORITATIVE. This enumeration decides what gets dropped, so it must be
	// COMPLETE rather than merely fresh enough: a table declared shortly before the
	// teardown and missing from a weak listing is not dropped, and becomes a schema
	// object that outlives the dataset that owned it — invisible to the catalog and
	// reachable only through the operator repair path.
	tables, err := s.ListTablesStrong(ctx, d.EnterpriseID, d.DatasetID)
	if err != nil {
		return 0, nil, err
	}
	// Commit keys go FIRST, and before the no-tables return below. First because the
	// failure directions are not symmetric: losing keys early is harmless (the
	// dataset is being erased and accepts no writes while DELETING), whereas leaving
	// them behind hands a reclaimed dataset id its predecessor's records. Before the
	// early return because a keyed commit needs no table to have recorded a key — an
	// empty operation list is a valid no-op commit — so "no declared tables" does not
	// imply "no keys".
	if err := s.PurgeDatasetCommitKeys(ctx, d.Database, d.EnterpriseID, d.DatasetID); err != nil {
		return 0, nil, err
	}
	if len(tables) == 0 {
		glog.Infof("[spanner] DropDatasetTables ent=%v dataset=%v db=%v: no declared tables",
			d.EnterpriseID, d.DatasetID, d.Database)
		return 0, nil, nil
	}
	present, err := s.presentDatasetTables(ctx, d, tables)
	if err != nil {
		return 0, nil, err
	}
	if err := s.ApplyDDL(ctx, d.Database, "drop dataset "+d.DatasetID, DropDatasetDDL(tables)); err != nil {
		return 0, nil, err
	}
	if err := s.purgeDatasetCatalog(ctx, d.EnterpriseID, d.DatasetID); err != nil {
		return 0, nil, err
	}
	glog.Infof("[spanner] DropDatasetTables ent=%v dataset=%v db=%v tables=%d present=%v",
		d.EnterpriseID, d.DatasetID, d.Database, len(tables), present)
	return int64(len(tables)), present, nil
}

// ApplyMutations commits control-plane mutations the CALLER built, in one commit.
//
// It exists so a handler can write a lifecycle intent without this package importing
// the journal and without handing out the Spanner client. The mutations are opaque
// here on purpose: what they mean is the caller's business, and keeping them opaque is
// what stops the dataset store from growing a dependency on every other MainDB writer.
//
// Use it only where there is genuinely nothing to join the write to — a declaration's
// intent must land BEFORE its DDL is issued, and DDL is not transactional, so that
// intent has no transactional partner. Where a partner does exist, pass the mutation
// to the write that has it (SetDatasetStatus, TombstoneDataset, RecordTable) so the
// two cannot be separated by a crash.
func (s *Store) ApplyMutations(ctx context.Context, muts ...*spanner.Mutation) error {
	if len(muts) == 0 {
		return nil
	}
	_, err := s.sc.Apply(ctx, muts)
	return err
}

// FinishTeardown drives a dataset that is ALREADY in DELETING to its terminal state:
// drop the physical tables, then tombstone the directory row, returning what a
// first-attempt teardown returns — the number of tables the catalog named, and the
// logical names the database physically held.
//
// ONE CODE PATH, TWO CALLERS, and that is the whole point of extracting it. The
// request handler calls it after marking DELETING, and the reconciliation sweep calls
// it when it finds a dataset stuck in DELETING past its deadline. Two
// implementations of "finish this teardown" would be two notions of when a teardown is
// done, drifting apart exactly where nobody looks — which is the failure this change
// exists to stop repeating, one level up.
//
// It is IDEMPOTENT because every step already is. DropDatasetTables re-enumerates the
// catalog, skips tables the database no longer holds (the state a retry starts from
// when a previous attempt dropped but did not purge), and purges commit keys first;
// the tombstone is an UpdateMap that is happy to re-write the same values. So calling
// it twice, or calling it after a partial first attempt, converges.
//
// resolve are mutations committed with the tombstone — the caller's intent
// resolution. Passing them here rather than resolving separately is what makes
// "teardown finished" and "intent resolved" one fact.
//
// The dataset is NEVER returned to ACTIVE by this path, on any failure. A teardown
// that got as far as dropping some tables cannot be presented as healthy, so the
// terminal state of a DELETING dataset is deleted; an error leaves it in DELETING for
// the next attempt, with its intent still recording that the work is unfinished.
func (s *Store) FinishTeardown(ctx context.Context, d *Dataset, resolve ...*spanner.Mutation) (int64, []string, error) {
	dropped, present, err := s.DropDatasetTables(ctx, d)
	if err != nil {
		return 0, nil, err
	}
	if err := s.TombstoneDataset(ctx, d.EnterpriseID, d.DatasetID, resolve...); err != nil {
		return 0, nil, err
	}
	return dropped, present, nil
}

// presentDatasetTables returns the logical names of the dataset's catalog tables
// that the DATABASE actually holds.
//
// A table the catalog names but the database does not is omitted rather than
// treated as an error: that is the state a retried teardown starts from (the drop
// applied, the catalog purge did not). Presence is established by ASKING the
// database which of these objects exist, not by classifying the error a query
// returns — Spanner reports an absent table in a query as InvalidArgument, which is
// also what a genuinely malformed statement returns, so error text is the one signal
// that must not be load-bearing here.
//
// This used to also COUNT each table's rows, for the erasure receipt's per-table
// figures; drop-erasure-counts removed those, and the presence set is what survives
// because reconciliation still needs it — it is how a repair that really dropped
// something is told apart from one that only cleared catalog rows for objects that
// were already gone.
func (s *Store) presentDatasetTables(ctx context.Context, d *Dataset, tables []*Table) ([]string, error) {
	client, err := s.dataPlane(ctx, d.Database)
	if err != nil {
		return nil, err
	}
	present, err := presentTables(ctx, client, tables)
	if err != nil {
		return nil, err
	}
	// Status-blind: a teardown drops what the DATABASE holds. A table whose
	// declaration had not settled when the dataset was deleted still has an object to
	// drop, and refusing to resolve it here would abort the teardown rather than
	// protect anyone.
	out := make([]string, 0, len(tables))
	for _, t := range tables {
		if !present[t.PhysicalName] {
			glog.Warningf("[spanner] presentDatasetTables ent=%v dataset=%v table=%v (%v): the catalog names a table the database does not hold",
				d.EnterpriseID, d.DatasetID, t.LogicalName, t.PhysicalName)
			continue
		}
		out = append(out, t.LogicalName)
	}
	return out, nil
}

// presentTables reports which of the given catalog tables physically exist on the
// data-plane database.
//
// It is the one statement in this package that clamps NEITHER tenancy key, because
// INFORMATION_SCHEMA has no such columns to clamp. It is safe for the reason the
// guard's exemption list demands rather than by a clamp: it returns a SUBSET OF ITS
// OWN INPUT — the physical names the caller already read out of this dataset's
// catalog — and no row payload, so nothing it can answer tells the caller anything
// it did not already know, about its own tenant or any other.
func presentTables(ctx context.Context, client *spanner.Client, tables []*Table) (map[string]bool, error) {
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		names = append(names, t.PhysicalName)
	}
	// Application tables live in the DEFAULT schema, unqualified — see CreateTableDDL
	// for why a named schema is not available on this backend.
	iter := client.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES
		      WHERE TABLE_SCHEMA = '' AND TABLE_NAME IN UNNEST(@names)`,
		Params: map[string]any{"names": names},
	})
	defer iter.Stop()
	out := make(map[string]bool, len(names))
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var name string
		if err := row.Column(0, &name); err != nil {
			return nil, err
		}
		out[name] = true
	}
}

// purgeDatasetCatalog removes every catalog row for a dataset.
//
// A key-PREFIX delete rather than one delete per table read back from ListTables:
// the range covers rows a listing cannot see (anything already tombstoned by some
// other path), which is what makes "a reclaimed id inherits no catalog entry" true
// of the row set rather than only of the visible one. DatasetColumns and
// DatasetIndexes are interleaved ON DELETE CASCADE, so they go with their parents.
//
// Unexported as of the ds-reclaim retirement. It was public because that operator
// command purged the catalog for a dataset whose teardown had left rows behind; the
// sweep that replaced it goes through FinishTeardown, which reaches this the same way
// the request path does. Keeping it exported would advertise a second way in to an act
// that must have exactly one — two implementations of "remove a dataset's catalog" are
// two chances to miss a table.
func (s *Store) purgeDatasetCatalog(ctx context.Context, enterpriseID, datasetID string) error {
	prefix := spanner.Key{enterpriseID, datasetID}
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.Delete("DatasetTables", spanner.KeyRange{Start: prefix, End: prefix, Kind: spanner.ClosedClosed}),
	})
	return err
}

// IndexState is what the data plane says about one secondary index.
type IndexState int

const (
	// IndexAbsent: the database does not list the index at all.
	IndexAbsent IndexState = iota
	// IndexBuilding: the database lists the index but has not finished building it
	// (backfill or, for a UNIQUE index, validation still running). It exists and is
	// NOT built; a reconciler must leave it alone.
	IndexBuilding
	// IndexBuilt: the index is complete and serving reads.
	IndexBuilt
)

// indexStateOf decodes INFORMATION_SCHEMA.INDEXES.INDEX_STATE (design D3).
//
// Only READ_WRITE is built. Spanner lists an index while it is still being
// backfilled (WRITE_ONLY) or prepared (PREPARE_ONLY), so presence alone is not
// readiness: harmless for an index created with an empty table, wrong for one built
// over existing rows. Any other value, including one this build has never seen, is
// "not built", because the two ways to be wrong do not cost the same: calling a
// building index built lets the query builder rely on a uniqueness not yet enforced.
func indexStateOf(state spanner.NullString) IndexState {
	if state.Valid && state.StringVal == "READ_WRITE" {
		return IndexBuilt
	}
	return IndexBuilding
}

// presentIndexes reports the state of each of the given physical index names on the
// data-plane database. A name absent from the result is IndexAbsent.
//
// It carries the same INFORMATION_SCHEMA exemption as presentTables and is safe for
// the same reason: it returns a SUBSET OF ITS OWN INPUT — names the caller already
// minted from this dataset's own catalog — and no row payload.
func presentIndexes(ctx context.Context, client *spanner.Client, names []string) (map[string]IndexState, error) {
	out := make(map[string]IndexState, len(names))
	if len(names) == 0 {
		return out, nil
	}
	iter := client.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT INDEX_NAME, INDEX_STATE FROM INFORMATION_SCHEMA.INDEXES
		      WHERE TABLE_SCHEMA = '' AND INDEX_NAME IN UNNEST(@names)`,
		Params: map[string]any{"names": names},
	})
	defer iter.Stop()
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var name string
		var state spanner.NullString
		if err := row.Columns(&name, &state); err != nil {
			return nil, err
		}
		out[name] = indexStateOf(state)
	}
}

// physicalIndexName is the identifier the catalog holds for one of t's indexes,
// re-minted only for an IndexDecl that was not read from the catalog. Same
// preference as DropTableAndIndexesDDL.
func physicalIndexName(t *Table, ix IndexDecl) string {
	if ix.PhysicalName != "" {
		return ix.PhysicalName
	}
	return MintIndexName(t.EnterpriseID, t.DatasetID, t.LogicalName, ix.Name)
}

// IndexStates reports the data plane's state for each of the named indexes of t, keyed
// by LOGICAL index name. A name t does not hold is skipped.
func (s *Store) IndexStates(ctx context.Context, dbPath string, t *Table, names []string) (map[string]IndexState, error) {
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	byPhysical := map[string]string{}
	physical := make([]string, 0, len(names))
	for _, ix := range t.Indexes {
		if !want[ix.Name] {
			continue
		}
		p := physicalIndexName(t, ix)
		byPhysical[p] = ix.Name
		physical = append(physical, p)
	}
	states, err := presentIndexes(ctx, client, physical)
	if err != nil {
		return nil, err
	}
	out := make(map[string]IndexState, len(byPhysical))
	for p, logical := range byPhysical {
		out[logical] = states[p] // absent from states is IndexAbsent, the zero value
	}
	return out, nil
}

// DeclaredState reports what the data plane holds of a table's declaration: whether
// the table itself exists, and whether EVERY index the catalog names for it is fully
// built.
//
// The two answers are separate because a caller deciding to WITHDRAW an entry needs
// the first alone: a table that exists while one of its indexes is still building is
// not absent, and removing its row would orphan it. ConfirmDeclared is the "may this
// be promoted" question and needs both.
func (s *Store) DeclaredState(ctx context.Context, dbPath string, t *Table) (tablePresent, built bool, err error) {
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return false, false, err
	}
	present, err := presentTables(ctx, client, []*Table{t})
	if err != nil {
		return false, false, err
	}
	if !present[t.PhysicalName] {
		return false, false, nil
	}
	if len(t.Indexes) == 0 {
		return true, true, nil
	}
	names := make([]string, 0, len(t.Indexes))
	for _, ix := range t.Indexes {
		names = append(names, physicalIndexName(t, ix))
	}
	states, err := presentIndexes(ctx, client, names)
	if err != nil {
		return true, false, err
	}
	for _, n := range names {
		if states[n] != IndexBuilt {
			return true, false, nil
		}
	}
	return true, true, nil
}

// ConfirmDeclared reports whether EVERY physical object a table's declaration named
// exists on the data-plane database, built: the table itself and each index it
// declared, each index fully built (INDEX_STATE = READ_WRITE, design D3).
//
// This is what decides a PENDING entry's promotion, and it asks the DATABASE rather
// than the operation that created it. That choice follows the rule the lifecycle
// journal already established: detect on persisted STATE, not liveness. An
// operation is a fact about a call: it expires, it is invisible to a process that did
// not issue it, and after a restart it answers nothing. Whether the object exists is
// answerable by anyone, at any time, and is the question that actually matters.
//
// Checking the INDEXES and not only the table is what closes the partial-application
// gap. UpdateDatabaseDdl applies a batch's statements in order and can stop part-way,
// so a table+index declaration can leave the table created and the index missing;
// confirming on the table alone would promote that to READY and the catalog would
// then advertise an index the data plane never created.
//
// Checking that each index is BUILT and not merely listed is what keeps a create
// whose index is still backfilling PENDING. This tightens, never loosens, the rule
// above.
func (s *Store) ConfirmDeclared(ctx context.Context, dbPath string, t *Table) (bool, error) {
	_, built, err := s.DeclaredState(ctx, dbPath, t)
	return built, err
}

// PromoteTable flips a confirmed declaration's entry to READY and resolves its
// declare intent in ONE transaction, so "the catalog reflects the change" and "the
// declaration finished" are one fact rather than two that can disagree.
//
// indexes names the table's index rows to promote with it: every index the
// declaration created, which ConfirmDeclared has just confirmed built. They were
// recorded with the table's PENDING status, and promoting the table without them
// would leave built indexes hidden from the served view (Table.Served).
//
// Idempotent, and it has to be: a caller's poll and the reconciliation sweep can both
// confirm the same declaration, and resolving an intent twice is a delete of a row
// that is already gone.
func (s *Store) PromoteTable(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, resolve *spanner.Mutation) error {
	muts := []*spanner.Mutation{
		spanner.UpdateMap("DatasetTables", map[string]any{
			"EnterpriseId": enterpriseID,
			"DatasetId":    datasetID,
			"LogicalName":  logical,
			"Status":       SchemaReady,
			"StatusDetail": "",
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	}
	for _, ix := range indexes {
		muts = append(muts, IndexStatusMutation(enterpriseID, datasetID, logical, ix, SchemaReady))
	}
	if resolve != nil {
		muts = append(muts, resolve)
	}
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		return err
	}
	// Status is part of the cached view, and PENDING is the one status a stale cached
	// copy can be WRONG about rather than merely behind: an entry cached as PENDING
	// would keep costing a confirming read on every operation until the generation
	// turned over. Same after-the-commit ordering as RecordTable.
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}
