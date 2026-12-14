package app

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/schemachk"
)

const (
	dbBehind = "projects/p/instances/i-behind/databases/db0001"
	dbGood   = "projects/p/instances/i-good/databases/db0001"
	dbBroken = "projects/p/instances/i-broken/databases/db0001"
)

// twoRegionData is the production shape this change came out of: two regions on
// distinct databases, one of them a migration behind.
func twoRegionData() *Data {
	return &Data{Config: Config{
		DataPlane: &DataPlaneConfig{
			DefaultRegion: "ap-northeast-1",
			Regions: map[string]*RegionConfig{
				"ap-northeast-1": {Database: dbGood, Location: "Tokyo"},
				"us-central-1":   {Database: dbBehind, Location: "Iowa"},
			},
		},
		Datastore: &DatastoreConfig{
			DefaultLocation: "us-central-1",
			Locations: map[string]*LocationEntry{
				"us-central-1": {Databases: []string{dbBehind}},
			},
		},
	}}
}

// presentFor builds a synthetic INFORMATION_SCHEMA result holding everything an
// inventory requires, minus the tables named in drop. This is how the production
// drift is reproduced without a database: us-central-1 held every object except the
// three metadata sidecar tables.
func presentFor(inv schemachk.Inventory, drop ...string) schemachk.Present {
	gone := map[string]bool{}
	for _, d := range drop {
		gone[d] = true
	}
	p := schemachk.Present{}
	for _, t := range inv.Tables {
		if gone[t.Name] {
			continue
		}
		cols := map[string]bool{}
		for _, c := range t.Columns {
			cols[c] = true
		}
		p[t.Name] = cols
	}
	return p
}

// fakeReader serves each database a fixed answer and COUNTS the reads, which is what
// makes "no per-request work" assertable.
type fakeReader struct {
	reads int
}

func (f *fakeReader) fn() SchemaReaderFn {
	return func(dbPath string, inv schemachk.Inventory) schemachk.Reader {
		return func(context.Context) (schemachk.Present, error) {
			f.reads++
			switch dbPath {
			case dbBroken:
				return nil, errors.New("permission denied on INFORMATION_SCHEMA")
			case dbBehind:
				// The observed drift, for the agent inventory only: the datastore's own
				// object is present, which is what makes the two capabilities separable.
				if inv.Capability == agentstore.AgentPlatformCapability {
					return presentFor(inv, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta"), nil
				}
				return presentFor(inv), nil
			default:
				return presentFor(inv), nil
			}
		}
	}
}

// TestBehindRegionIsRecordedAndOthersAreNot is the core of the startup pass: the
// region a migration missed is BEHIND with its missing objects named, and the region
// that migration DID reach is unaffected. A fleet serving several regions must not be
// degraded by one of them.
func TestBehindRegionIsRecordedAndOthersAreNot(t *testing.T) {
	d := twoRegionData()
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())

	behind := d.RegionCurrency("us-central-1")
	if !behind.Behind() {
		t.Fatalf("us-central-1 status = %v, want BEHIND", behind.Status)
	}
	want := "AgentExecutionLogMeta, GraphEdgeMeta, GraphNodeMeta"
	if got := behind.MissingSummary(); got != want {
		t.Errorf("missing = %q, want %q", got, want)
	}

	if got := d.RegionCurrency("ap-northeast-1"); got.Status != schemachk.StatusCurrent {
		t.Errorf("ap-northeast-1 status = %v (missing %v), want CURRENT", got.Status, got.Missing)
	}
}

// TestCapabilitiesAreEvaluatedSeparately pins D4. The same database is behind for
// the agent platform and current for the datastore, because the two blocks are
// provisioned independently; reporting one from the other would either strand
// datasets on a healthy database or advertise agents on a broken one.
func TestCapabilitiesAreEvaluatedSeparately(t *testing.T) {
	d := twoRegionData()
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())

	if !d.RegionCurrency("us-central-1").Behind() {
		t.Fatal("the agent platform should be BEHIND on this database")
	}
	if got := d.LocationCurrency("us-central-1"); got.Status != schemachk.StatusCurrent {
		t.Fatalf("datastore currency = %v (missing %v), want CURRENT: it is provisioned independently",
			got.Status, got.Missing)
	}
}

// TestUndeterminedKeepsServing is the risk D-risk names: a check that fails closed
// on its own malfunction is an outage generator. A database whose INFORMATION_SCHEMA
// cannot be read is UNDETERMINED, which must NOT read as behind anywhere a refusal or
// a de-advertisement hangs off it.
func TestUndeterminedKeepsServing(t *testing.T) {
	d := &Data{Config: Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "us-central-1",
		Regions:       map[string]*RegionConfig{"us-central-1": {Database: dbBroken}},
	}}}
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())

	r := d.RegionCurrency("us-central-1")
	if r.Status != schemachk.StatusUndetermined {
		t.Fatalf("status = %v, want UNDETERMINED", r.Status)
	}
	if r.Behind() {
		t.Fatal("an undetermined region reported Behind(); it would be refused and de-advertised for a check malfunction")
	}
	if r.Err == nil {
		t.Error("an undetermined region carries no error; the log line would say nothing actionable")
	}
}

// TestStartupSurvivesABehindRegion is task 4.3. The pass evaluates every place and
// RETURNS: there is no error to propagate and nothing that could fail startup, so one
// region behind cannot take down a fleet serving the others. Asserted by the pass
// completing with a mixed fleet and every place still answerable.
func TestStartupSurvivesABehindRegion(t *testing.T) {
	d := &Data{Config: Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "ap-northeast-1",
		Regions: map[string]*RegionConfig{
			"ap-northeast-1": {Database: dbGood},
			"us-central-1":   {Database: dbBehind},
			"eu-west-1":      {Database: dbBroken},
		},
	}}}
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())

	if !d.SchemaCurrencyEvaluated() {
		t.Fatal("the pass did not complete over a fleet holding a behind region and an unreadable one")
	}
	for region, want := range map[string]schemachk.Status{
		"ap-northeast-1": schemachk.StatusCurrent,
		"us-central-1":   schemachk.StatusBehind,
		"eu-west-1":      schemachk.StatusUndetermined,
	} {
		if got := d.RegionCurrency(region).Status; got != want {
			t.Errorf("%s = %v, want %v", region, got, want)
		}
	}
}

// TestEvaluationDedupesByDatabase: several regions commonly share one database, and
// the startup cost is one INFORMATION_SCHEMA read per DISTINCT database — the same
// dedup `jennah migrate` applies when it provisions.
func TestEvaluationDedupesByDatabase(t *testing.T) {
	d := &Data{Config: Config{DataPlane: &DataPlaneConfig{
		DefaultRegion: "a-east-1",
		Regions: map[string]*RegionConfig{
			"a-east-1": {Database: dbGood},
			"a-west-1": {Database: dbGood},
			"b-east-1": {Database: dbGood},
		},
	}}}
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())
	if f.reads != 1 {
		t.Fatalf("three regions on one database produced %d schema reads, want 1", f.reads)
	}
	for _, region := range []string{"a-east-1", "a-west-1", "b-east-1"} {
		if got := d.RegionCurrency(region).Status; got != schemachk.StatusCurrent {
			t.Errorf("%s = %v, want CURRENT (all three share one evaluated database)", region, got)
		}
	}
}

// TestCurrencyLookupsCostNoProviderRead is task 5.5 at this layer, and it is what
// keeps the design's central trade honest: currency is answered from memory, so a
// CURRENT region pays nothing per request. If this ever fails, the check has grown
// onto the hot path.
func TestCurrencyLookupsCostNoProviderRead(t *testing.T) {
	d := twoRegionData()
	f := &fakeReader{}
	d.EvaluateSchemaCurrencyWith(context.Background(), f.fn())
	after := f.reads

	for i := 0; i < 1000; i++ {
		d.RegionCurrency("ap-northeast-1")
		d.RegionCurrency("us-central-1")
		d.LocationCurrency("us-central-1")
	}
	if f.reads != after {
		t.Fatalf("3000 currency lookups issued %d provider reads; currency must be answered from memory",
			f.reads-after)
	}
}

// TestUnevaluatedIsUndetermined pins the direction a mistake here would be dangerous
// in: before the startup pass runs — and for a region absent from config — the answer
// must be UNDETERMINED. A missing map entry that read as BEHIND would refuse traffic
// nothing had examined; one that read as CURRENT would advertise it.
func TestUnevaluatedIsUndetermined(t *testing.T) {
	d := twoRegionData()
	if d.SchemaCurrencyEvaluated() {
		t.Fatal("a fresh Data claims the currency pass has run")
	}
	for _, region := range []string{"ap-northeast-1", "us-central-1", "no-such-1"} {
		r := d.RegionCurrency(region)
		if r.Status != schemachk.StatusUndetermined {
			t.Errorf("%s before evaluation = %v, want UNDETERMINED", region, r.Status)
		}
	}
	if got := d.LocationCurrency("no-such-1"); got.Status != schemachk.StatusUndetermined {
		t.Errorf("unknown location = %v, want UNDETERMINED", got.Status)
	}
}

// TestLocationTakesTheWorstOfItsDatabases: a location can be backed by several
// databases and can only serve datasets if EVERY one of them is current, so one
// behind database makes the location behind, with the union of what is missing.
func TestLocationTakesTheWorstOfItsDatabases(t *testing.T) {
	d := &Data{Config: Config{Datastore: &DatastoreConfig{
		DefaultLocation: "multi-1",
		Locations: map[string]*LocationEntry{
			"multi-1": {Databases: []string{dbGood, dbMissingKeys}},
		},
	}}}
	read := func(dbPath string, inv schemachk.Inventory) schemachk.Reader {
		return func(context.Context) (schemachk.Present, error) {
			if dbPath == dbMissingKeys {
				return presentFor(inv, dsstore.CommitKeysTable), nil
			}
			return presentFor(inv), nil
		}
	}
	d.EvaluateSchemaCurrencyWith(context.Background(), read)

	got := d.LocationCurrency("multi-1")
	if !got.Behind() {
		t.Fatalf("location status = %v, want BEHIND: one of its databases is missing the commit-key table", got.Status)
	}
	if !strings.Contains(got.MissingSummary(), dsstore.CommitKeysTable) {
		t.Errorf("missing = %q, want it to name %s", got.MissingSummary(), dsstore.CommitKeysTable)
	}
}

const dbMissingKeys = "projects/p/instances/i-nokeys/databases/db0001"
