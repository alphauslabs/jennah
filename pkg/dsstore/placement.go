package dsstore

import (
	"context"
	"errors"

	"cloud.google.com/go/spanner"
	"github.com/golang/glog"
	"google.golang.org/api/iterator"
)

// Placement decides which physical data-plane database a new dataset is created
// on. It is a control-plane decision, deliberately not a per-tenant one: many
// small tenants share a database while a large dataset can be steered out, and
// neither the tenant nor the request influences the choice.
//
// Isolation does NOT come from that choice. Two datasets on the same database are
// isolated by the (EnterpriseId, DatasetId)-led primary key of every application
// table, exactly as two enterprises' agents are isolated inside one shared memory
// schema. Placement is a capacity concern; the key is the boundary.

// maxDatasetsPerDatabase is the FLEET-level packing factor: how many datasets one
// shared data-plane database may hold before placement steers new ones elsewhere.
//
// It is deliberately NOT an entitlement. Entitlement ceilings bound what a TENANT
// may declare and a tier may buy more of; this protects the platform, and no tier
// may buy past it — pricing it would promise capacity the database cannot give.
//
// Datasets rather than tables is the metric here on purpose. The real Spanner
// bound is on tables and schema-change throughput, but a dataset's table count is
// not known when it is PLACED — it has none yet — so placement must budget for
// what a dataset may grow into. The packing factor is that budget: it is the
// per-database table bound divided by the per-dataset table ceiling, held as one
// number so the two limits cannot drift into permitting a database to be
// oversubscribed.
//
// The value is a conservative placeholder pending the live-instance measurement of
// per-database table and schema-change limits. It is safe to be wrong LOW: an
// under-set factor spreads datasets across more databases than necessary, which
// costs money and no correctness. An over-set one would wedge a database at its
// hard Spanner limit, where the failure lands on a tenant's declaration and no
// amount of retrying helps.
const maxDatasetsPerDatabase = 50

// Placer chooses a data-plane database for a dataset.
type Placer struct {
	store Backend
}

// NewPlacer returns a Placer backed by the control-plane directory.
func NewPlacer(s Backend) *Placer { return &Placer{store: s} }

// Place picks a database from candidates for a new dataset on location.
//
// candidates is the operator-configured, ordered list for that configuration (see
// app.LocationEntry.Databases). Selection is first-fit in that order rather
// than least-loaded: first-fit fills a database before opening the next, which
// keeps a small fleet on one database and makes the set of databases actually in
// use predictable. Least-loaded would spread every new dataset across all of them
// and turn a two-dataset deployment into a two-database one.
//
// An empty candidate list is ErrNoPlacement, not a silent default: a configuration
// declared with no provisioned database must report that plainly, because the
// remedy (provision one) is an operator action. Creating it lazily belongs to the
// provisioning state machine, deliberately not to a second path here.
func (p *Placer) Place(ctx context.Context, location string, candidates []string) (string, error) {
	if len(candidates) == 0 {
		glog.Errorf("dsstore: no databases configured for location %q", location)
		return "", ErrNoPlacement
	}
	for _, db := range candidates {
		n, err := p.store.CountDatasetsOn(ctx, db)
		if err != nil {
			// A candidate we cannot assess is skipped, not assumed empty: assuming
			// empty would steer every dataset at a database whose load is unknown,
			// which is the wrong direction to fail in.
			glog.Errorf("dsstore: placement: cannot assess %s: %v; skipping", db, err)
			continue
		}
		if n < maxDatasetsPerDatabase {
			glog.Infof("dsstore: placement: config=%s -> %s (%d/%d datasets)", location, db, n, maxDatasetsPerDatabase)
			return db, nil
		}
		glog.Infof("dsstore: placement: %s full (%d datasets), trying next", db, n)
	}
	// Every candidate is full or unassessable. v1 CAPS here rather than
	// rebalancing an existing dataset onto a new database: an online move of live
	// tenant data is a large piece of machinery, and capping surfaces the need for
	// operator capacity plainly instead of hiding it behind a slow migration.
	glog.Errorf("dsstore: placement: every database for location %q is at capacity", location)
	return "", ErrNoPlacement
}

// CountDatasetsOn returns how many live datasets the given data-plane database
// currently holds, across every enterprise.
func (s *Store) CountDatasetsOn(ctx context.Context, database string) (int64, error) {
	return s.countDatasetsOn(ctx, database)
}

// countDatasetsOn returns how many live datasets the given data-plane database
// currently holds, across every enterprise.
//
// This is a FLEET query and is therefore the one statement in this package that
// does not clamp EnterpriseId — deliberately, and recorded as such in the tenancy
// guard's exemption list. It counts rows across tenants because that is precisely
// what a capacity question is; it returns a COUNT and no row payload, so no
// tenant's data crosses the boundary. It is never reachable from a request path:
// only placement calls it, with an operator-configured database path.
func (s *Store) countDatasetsOn(ctx context.Context, database string) (int64, error) {
	// WEAK, and staying that way. This is a fleet capacity question asked on an
	// operator-driven path, never on a request path, so a count one dataset behind
	// picks the same database; there is no caller here whose own completed write the
	// answer could contradict.
	iter := s.controlPlaneRead(readWeak).Query(ctx, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM DatasetDirectory WHERE Database = @db AND DeletedAt IS NULL`,
		Params: map[string]any{"db": database},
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
