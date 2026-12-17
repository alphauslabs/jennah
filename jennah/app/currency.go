package app

import (
	"context"
	"sort"
	"sync"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/schemachk"
	"github.com/golang/glog"
)

// Data-plane schema currency (fix-region-schema-drift).
//
// WHY THIS IS HELD IN MEMORY AND EVALUATED ONCE. The answer changes only when an
// operator runs a migration, so asking the provider per request would put an
// INFORMATION_SCHEMA read on the hottest path the platform has in order to learn
// something that was already true at startup. Startup is also where an operator is
// already reading logs after a deploy, which is where the BEHIND line has to be to
// be seen.
//
// THE COST of that choice is stated rather than hidden: a region migrated while the
// fleet is up stays BEHIND until the instances restart. The remediation order is
// therefore MIGRATE, THEN ROLL, and it is written into the runbook. A re-evaluation
// surface (a SIGHUP, an admin RPC) is deliberately not added — the deploy already
// restarts instances, and an extra control surface is an extra thing to get wrong.

// currency holds the startup evaluation, keyed by DATABASE PATH rather than by
// region or location id, because the check is a property of a database and several
// places commonly share one. The two capabilities are held separately: they are
// provisioned independently, so one being behind says nothing about the other.
type currency struct {
	mu       sync.RWMutex
	agents   map[string]schemachk.Report
	datasets map[string]schemachk.Report
	// evaluated records that the pass ran at all, so an unevaluated deployment can be
	// told apart from one where every region came back current.
	evaluated bool
}

// SchemaReaderFn resolves a schema Reader for one database path and one inventory.
//
// A SEAM, exported for one reason: the startup pass, the BEHIND log line, the
// routing refusals and the location listing all hang off the result of this read, and
// none of them is testable against a live Spanner instance. Injecting a synthetic
// INFORMATION_SCHEMA result is what makes each of those assertable, and counting the
// reads is what makes "a current region pays nothing per request" assertable rather
// than merely intended.
type SchemaReaderFn func(dbPath string, inv schemachk.Inventory) schemachk.Reader

// EvaluateSchemaCurrency evaluates every configured region and location against the
// objects this binary requires, and records the result where routing and the
// location listing can read it.
//
// IT NEVER FAILS STARTUP, and that is a decision rather than leniency. One region
// behind must not take down a fleet that serves several regions correctly: refusing
// to start would convert a partial degradation into a total outage, and the region
// that is behind is refused per request anyway. A BEHIND region is logged at ERROR
// with the missing objects named, which is the line an operator reads after a deploy.
//
// Deduplicated by database path, exactly the way `jennah migrate` dedupes when it
// provisions: regions sharing a database are one database's worth of work, and the
// startup cost is one INFORMATION_SCHEMA read per DISTINCT database.
func (d *Data) EvaluateSchemaCurrency(ctx context.Context) {
	d.EvaluateSchemaCurrencyWith(ctx, d.defaultSchemaReader())
}

// CheckControlPlaneSchema compares MainDB with the objects this binary requires and
// logs the outcome. Like the data-plane check it never fails startup: most surfaces
// may work with one table behind, and refusing to start would turn that into a full
// outage. Unlike it, nothing is refused, because MainDB serves every surface and has
// no per-region routing to withdraw.
func CheckControlPlaneSchema(ctx context.Context, mainDB string, read schemachk.Reader, inv schemachk.Inventory) schemachk.Report {
	r := schemachk.Check(ctx, read, inv)
	switch r.Status {
	case schemachk.StatusCurrent:
		glog.Infof("schema currency: control plane (%s) is CURRENT", mainDB)
	case schemachk.StatusBehind:
		glog.Errorf("schema currency: control plane (%s) is BEHIND this binary; missing: %s. "+
			"Every request that uses one of these FAILS until they exist. "+
			"Remedy: run `jennah migrate` from this version. No restart is needed for the control plane.",
			mainDB, r.MissingSummary())
	default:
		glog.Errorf("schema currency: control plane (%s) is UNDETERMINED: %v. The server keeps serving.", mainDB, r.Err)
	}
	return r
}

// EvaluateSchemaCurrencyWith is EvaluateSchemaCurrency with the schema read
// injected. See SchemaReaderFn for why the seam exists.
func (d *Data) EvaluateSchemaCurrencyWith(ctx context.Context, read SchemaReaderFn) {
	agents := map[string]schemachk.Report{}
	datasets := map[string]schemachk.Report{}

	// Agent platform, per distinct region database.
	if d.Config.DataPlane != nil {
		for _, region := range d.Config.DataPlane.RegionIDs() {
			rc := d.Config.DataPlane.Regions[region]
			if rc == nil || rc.Database == "" {
				continue
			}
			if _, done := agents[rc.Database]; done {
				continue
			}
			r := schemachk.Check(ctx, read(rc.Database, agentstore.DataPlaneInventory), agentstore.DataPlaneInventory)
			agents[rc.Database] = r
			logCurrency("agent platform", region, rc.Database, r)
		}
	}

	// Datastore, per distinct database across all locations. NOT deduped against the
	// agent pass above: a database serving both surfaces needs both sets, and the two
	// inventories are different objects.
	if d.Config.Datastore != nil {
		for _, id := range d.Config.Datastore.LocationIDs() {
			le := d.Config.Datastore.Locations[id]
			if le == nil {
				continue
			}
			for _, db := range le.Databases {
				if db == "" {
					continue
				}
				if _, done := datasets[db]; done {
					continue
				}
				r := schemachk.Check(ctx, read(db, dsstore.DataPlaneInventory), dsstore.DataPlaneInventory)
				datasets[db] = r
				logCurrency("datastore", id, db, r)
			}
		}
	}

	d.cur.mu.Lock()
	d.cur.agents, d.cur.datasets, d.cur.evaluated = agents, datasets, true
	d.cur.mu.Unlock()
}

// defaultSchemaReader reads the live database through this Data's data-plane client
// resolver. A client that cannot be built is UNDETERMINED rather than BEHIND:
// nothing was learned about the database's objects, and a dial failure must not take
// a region out of service.
func (d *Data) defaultSchemaReader() SchemaReaderFn {
	return func(dbPath string, inv schemachk.Inventory) schemachk.Reader {
		return func(ctx context.Context) (schemachk.Present, error) {
			sc, err := d.DataPlaneClient(ctx, dbPath)
			if err != nil {
				return nil, err
			}
			return schemachk.SpannerReader(sc, inv)(ctx)
		}
	}
}

// logCurrency emits one place's outcome at the severity its outcome deserves.
//
// BEHIND is an ERROR naming the region, the database and the objects: it is an
// operator-actionable condition that is degrading live traffic, and the remedy
// (`jennah migrate`, then roll) is in the line so nobody has to remember it.
// UNDETERMINED is also an ERROR — the check malfunctioned and somebody should know —
// but it says explicitly that the place keeps serving, so the line is not read as a
// degradation it is not.
func logCurrency(surface, place, dbPath string, r schemachk.Report) {
	switch r.Status {
	case schemachk.StatusCurrent:
		glog.Infof("schema currency: %s %s (%s) is CURRENT", surface, place, dbPath)
	case schemachk.StatusBehind:
		glog.Errorf("schema currency: %s %s (%s) is BEHIND this binary; missing: %s. "+
			"Requests routed here are refused and the place is not advertised for this surface. "+
			"Remedy: run `jennah migrate` against a config carrying this place, THEN roll the fleet "+
			"(currency is evaluated at startup).",
			surface, place, dbPath, r.MissingSummary())
	default:
		glog.Errorf("schema currency: %s %s (%s) is UNDETERMINED: %v. "+
			"It KEEPS SERVING and stays advertised: a check that fails closed on its own malfunction "+
			"is an outage generator. Re-check with `jennah region-check`.",
			surface, place, dbPath, r.Err)
	}
}

// RegionCurrency reports the agent-platform currency of a region's backing
// database. An unconfigured region, or one evaluated before this pass ran, is
// UNDETERMINED — never BEHIND, so a lookup that misses cannot refuse traffic.
func (d *Data) RegionCurrency(region string) schemachk.Report {
	if d.Config.DataPlane == nil {
		return schemachk.Report{Capability: agentstore.AgentPlatformCapability}
	}
	rc := d.Config.DataPlane.Regions[region]
	if rc == nil || rc.Database == "" {
		return schemachk.Report{Capability: agentstore.AgentPlatformCapability}
	}
	d.cur.mu.RLock()
	defer d.cur.mu.RUnlock()
	return d.cur.agents[rc.Database]
}

// LocationCurrency reports the datastore currency of a location. A location may be
// backed by SEVERAL databases, and it can only serve datasets if every one of them
// is current, so the worst outcome across them is the location's: BEHIND if any is
// behind (with the union of what is missing), otherwise UNDETERMINED if any is
// undetermined, otherwise CURRENT.
func (d *Data) LocationCurrency(id string) schemachk.Report {
	out := schemachk.Report{Capability: dsstore.DatastoreCapability}
	if d.Config.Datastore == nil {
		return out
	}
	le := d.Config.Datastore.Locations[id]
	if le == nil || len(le.Databases) == 0 {
		return out
	}
	d.cur.mu.RLock()
	defer d.cur.mu.RUnlock()
	var missing []string
	worst := schemachk.StatusCurrent
	for _, db := range le.Databases {
		r := d.cur.datasets[db]
		switch r.Status {
		case schemachk.StatusBehind:
			worst = schemachk.StatusBehind
			missing = append(missing, r.Missing...)
		case schemachk.StatusUndetermined:
			if worst != schemachk.StatusBehind {
				worst = schemachk.StatusUndetermined
				out.Err = r.Err
			}
		}
	}
	out.Status = worst
	if worst == schemachk.StatusBehind {
		sort.Strings(missing)
		out.Missing = missing
	}
	return out
}

// SchemaCurrencyEvaluated reports whether the startup pass has run. Read by the
// operator surfaces so "no region is behind" is not reported from an empty map.
func (d *Data) SchemaCurrencyEvaluated() bool {
	d.cur.mu.RLock()
	defer d.cur.mu.RUnlock()
	return d.cur.evaluated
}
