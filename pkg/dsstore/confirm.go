package dsstore

import (
	"context"
	"errors"
	"time"

	"github.com/golang/glog"
)

// ConfirmingResolver is a Resolver that can re-read its dataset's catalog with a
// read reflecting all completed writes.
//
// It is OPTIONAL, and deliberately separate from Resolver rather than folded into
// it. A Resolver built over a caller-supplied table set — NewResolver, which the
// tests and the e2e harness use — has nothing to re-read and no store to re-read it
// from; requiring the method would force those to grow a meaningless one. Call sites
// assert for this interface and simply skip confirmation when it is absent, which is
// the correct behavior for a resolver whose table set did not come from the catalog.
type ConfirmingResolver interface {
	Resolver
	// Confirm re-reads the catalog authoritatively, replacing the resolver's view.
	// It is idempotent: after the view has been confirmed once, or on a deployment
	// whose reads are already authoritative, it is a no-op reporting success.
	Confirm(ctx context.Context) error
}

// Catalog is a Resolver over a dataset's catalog that can confirm a miss.
//
// One per request. It holds the table set the request resolved against, so every
// statement of one operation is compiled against ONE view of the schema, and it
// remembers whether it has already been confirmed so an operation with several
// misses still costs at most one authoritative read.
type Catalog struct {
	enterpriseID string
	datasetID    string
	tables       tableSet
	// confirmed records that this view either came from an authoritative read or has
	// already been refreshed by one. It is what bounds confirmation at one extra read
	// per operation.
	confirmed bool
	// refresh performs the authoritative re-read. A field rather than a direct store
	// call so the confirmation can be driven in a test by a stale view that becomes
	// fresh — the behavior under test is "what does a lagging read do", which a real
	// backend cannot be asked to reproduce on demand. Nil means nothing to re-read.
	refresh func(context.Context) ([]*Table, error)
}

// NewCatalog builds a confirming Resolver over a dataset's catalog tables.
//
// fromCache states whether `tables` was served from this node's catalog cache rather
// than read from Spanner for this request. IT IS NOT AN OPTIMIZATION HINT — it is
// load-bearing, and passing it wrongly is a correctness bug rather than a slow path.
// See the `confirmed` initialization below.
//
// generation is the dataset's CreatedAt, carried so a confirming read can REPLACE the
// cached view rather than leave a superseded one behind. It is passed in rather than
// looked up because looking it up would add a control-plane read to the confirm path —
// the one path already paying for an authoritative read. A ZERO generation simply
// means the cache is not updated, which is correct for every caller that has no
// placement in hand (the tests and the smoke harness).
func NewCatalog(s Backend, enterpriseID, datasetID string, tables []*Table, generation time.Time, fromCache bool) *Catalog {
	c := &Catalog{enterpriseID: enterpriseID, datasetID: datasetID}
	c.set(tables)
	if s == nil {
		return c
	}
	if sp, ok := s.(*Store); ok && sp == nil {
		return c
	}
	c.refresh = func(ctx context.Context) ([]*Table, error) {
		fresh, err := s.ListTablesStrong(ctx, enterpriseID, datasetID)
		if err != nil {
			return nil, err
		}
		// The confirming read is authoritative, so it also REPLACES the cached view
		// rather than leaving a superseded one to be served for the rest of its window.
		// Without this, a confirm repairs the request that paid for it and nothing else,
		// and every subsequent request inside the window pays for its own.
		if sp, ok := s.(*Store); ok {
			sp.catalog.put(enterpriseID, datasetID, generation, fresh, time.Now())
		}
		return fresh, nil
	}
	// A view that came from the CACHE is never pre-confirmed, whatever the read mode.
	//
	// `confirmed` means "this view already reflects all completed writes". A store with
	// no staleness bound satisfies that for a view it just read — but NOT for one
	// handed to it out of a cache, which may be up to the cache's maximum age old.
	//
	// Getting this wrong is invisible and only bites the deployment least likely to be
	// suspected: on a leader-local MIG (readMaxStaleness "0s"), a stale cached view
	// missing a table would skip the confirming read and refuse a table that exists.
	// That is why the flag is derived from HOW THE VIEW WAS OBTAINED and not from the
	// deployment's read mode alone.
	if sp, ok := s.(*Store); ok {
		c.confirmed = sp.strongByDefault() && !fromCache
	} else {
		c.confirmed = !fromCache
	}
	return c
}

func (c *Catalog) set(tables []*Table) { c.tables = newTableSet(tables) }

// Table resolves a logical name against the current view. It performs no I/O — a
// miss is reported as ErrTableNotFound and the CALLER decides whether that answer is
// trustworthy, which is what keeps the confirmation on the one path that needs it.
func (c *Catalog) Table(logical string) (*Table, error) { return c.tables.Table(logical) }

// Confirm re-reads the catalog with a read reflecting all completed writes.
func (c *Catalog) Confirm(ctx context.Context) error {
	if c.confirmed || c.refresh == nil {
		return nil
	}
	tables, err := c.refresh(ctx)
	if err != nil {
		return err
	}
	c.set(tables)
	c.confirmed = true
	return nil
}

var _ ConfirmingResolver = (*Catalog)(nil)

// catalogMissErrors are the refusals a catalog read lagging behind the caller's own
// completed write can produce, and the ONLY ones that may spend a confirming read.
//
// The distinction is the point. An invalid query, a write to a platform-managed
// column, or a write to a tenancy column is a caller error at every freshness: no
// re-read can change the answer, so confirming one would buy a cross-region round
// trip to return the identical refusal. These four, by contrast, are exactly the
// answers an additive catalog can be wrong about.
//
// ErrTablePending is here for a REASON THE OTHER THREE DO NOT SHARE, and it is the
// one entry whose omission would be silent. The others are absences, and an absence
// is monotone: a fresher read can only turn it into a presence, so confirming it is
// about catching up. PENDING is the catalog's first NON-MONOTONE answer — an entry
// that was pending when the view was taken may be READY now, and the view itself
// carries no hint that it is stale. Refused without a confirming read, a caller
// would be told to wait for a table the data plane already holds, and the cached
// view would keep saying so for the rest of its window.
var catalogMissErrors = []error{ErrTableNotFound, ErrColumnNotFound, ErrUncatalogedTable, ErrTablePending}

// IsCatalogMiss reports whether err is a refusal that a lagging catalog read could
// have caused.
func IsCatalogMiss(err error) bool {
	for _, target := range catalogMissErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// ConfirmMiss reports whether err is worth retrying against a confirmed catalog, and
// confirms it as a side effect.
//
// It returns true only when the resolution is worth making again: err was a catalog
// miss, res can confirm, and the confirming read succeeded. Callers retry the
// resolution EXACTLY ONCE on true and return their original error otherwise — a
// second refusal after an authoritative read is authoritative, and is returned
// unchanged so a genuinely absent name yields the same error value and the same gRPC
// code it does today.
//
// A failed confirming read returns false rather than an error: the caller already
// holds a refusal that describes what the request got wrong, and replacing it with a
// backend error would tell them less.
func ConfirmMiss(ctx context.Context, res Resolver, err error) bool {
	if !IsCatalogMiss(err) {
		return false
	}
	c, ok := res.(ConfirmingResolver)
	if !ok {
		return false
	}
	if cerr := c.Confirm(ctx); cerr != nil {
		glog.Warningf("dsstore: confirming catalog read failed, keeping the original refusal: %v", cerr)
		return false
	}
	return true
}
