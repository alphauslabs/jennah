package services

import (
	"context"
	"strings"
	"testing"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/alphauslabs/jennah/pkg/schemachk"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The advertisement and refusal halves of fix-region-schema-drift, driven by a
// synthetic INFORMATION_SCHEMA result: `us-central-1` holds every agent-platform
// object except the three metadata sidecar tables, which is exactly the production
// condition, while the datastore objects on the same database are intact.

const (
	curDBBehind = "projects/p/instances/i-behind/databases/db0001"
	curDBGood   = "projects/p/instances/i-good/databases/db0001"
)

// currencyConfig is the two-region, one-location topology the tests below share.
func currencyConfig() app.Config {
	return app.Config{
		DataPlane: &app.DataPlaneConfig{
			DefaultRegion: "ap-northeast-1",
			Regions: map[string]*app.RegionConfig{
				"ap-northeast-1": {Database: curDBGood, Location: "Tokyo", Geography: app.GeographySingleRegion},
				"us-central-1":   {Database: curDBBehind, Location: "Iowa", Geography: app.GeographySingleRegion},
			},
		},
		Datastore: &app.DatastoreConfig{
			DefaultLocation: "us-central-1",
			Locations: map[string]*app.LocationEntry{
				"us-central-1": {Description: "Iowa", Databases: []string{curDBBehind}},
			},
		},
	}
}

// driftedReader serves the observed drift on curDBBehind for the agent inventory
// only, and a complete schema everywhere else. drop lets a caller vary what is
// missing (an empty drop makes every place current, which is how the "returns to the
// listing" case is expressed with NO configuration change).
func driftedReader(drop ...string) app.SchemaReaderFn {
	return func(dbPath string, inv schemachk.Inventory) schemachk.Reader {
		return func(context.Context) (schemachk.Present, error) {
			p := schemachk.Present{}
			missing := map[string]bool{}
			if dbPath == curDBBehind && inv.Capability == agentstore.AgentPlatformCapability {
				for _, d := range drop {
					missing[d] = true
				}
			}
			for _, t := range inv.Tables {
				if missing[t.Name] {
					continue
				}
				cols := map[string]bool{}
				for _, c := range t.Columns {
					cols[c] = true
				}
				p[t.Name] = cols
			}
			return p, nil
		}
	}
}

// driftedData builds an app.Data whose currency has already been evaluated, the way
// startup evaluates it.
func driftedData(t *testing.T, drop ...string) *app.Data {
	t.Helper()
	d := &app.Data{Config: currencyConfig()}
	d.EvaluateSchemaCurrencyWith(context.Background(), driftedReader(drop...))
	return d
}

// TestBehindRegionIsNotAdvertisedForAgents is task 6.1 and 6.3. Before this change
// loc.Agents was set from the presence of a config entry alone, so `us-central-1`
// advertised agent support throughout the outage.
func TestBehindRegionIsNotAdvertisedForAgents(t *testing.T) {
	d := driftedData(t, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta")
	s := &platformService{ctx: context.Background(), appdata: d}
	res, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	locs := res.GetLocations()

	behind := byID(locs, "us-central-1")
	if behind == nil {
		t.Fatal("the behind region vanished from the listing entirely; the PLACE is still configured " +
			"and its description must still be published, it just cannot claim the agent capability")
	}
	if behind.GetAgents() != nil {
		t.Error("a BEHIND region still advertises agent support")
	}
	// Described from config, advertised from capability: the two are different things.
	if behind.GetDescription() != "Iowa" {
		t.Errorf("description = %q, want the configured one to survive", behind.GetDescription())
	}

	// The region the migration DID reach is untouched.
	good := byID(locs, "ap-northeast-1")
	if good.GetAgents() == nil {
		t.Error("a CURRENT region lost its agent support")
	}
}

// TestDatastoreIsAdvertisedWhileAgentsAreNot is task 6.2 (D4). One place, one
// database, two capabilities provisioned independently: it can serve datasets and
// cannot serve agents, and the listing says exactly that.
func TestDatastoreIsAdvertisedWhileAgentsAreNot(t *testing.T) {
	d := driftedData(t, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta")
	s := &platformService{ctx: context.Background(), appdata: d}
	res, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	loc := byID(res.GetLocations(), "us-central-1")
	if loc.GetAgents() != nil {
		t.Error("agents advertised on a region behind for the agent platform")
	}
	if loc.GetDatasets() == nil {
		t.Fatal("datasets withheld from a location whose datastore objects are all present; " +
			"the two capabilities are provisioned independently and must be evaluated independently")
	}
}

// TestRegionReturnsToTheListingWhenCurrent is the second half of 6.3: the region
// comes back with NO configuration change, purely because the objects are now there.
// The config is byte-identical to the test above; only the database's contents differ.
func TestRegionReturnsToTheListingWhenCurrent(t *testing.T) {
	d := driftedData(t) // nothing dropped: the migration has been run
	s := &platformService{ctx: context.Background(), appdata: d}
	res, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	if byID(res.GetLocations(), "us-central-1").GetAgents() == nil {
		t.Fatal("a region brought to the required level is still not advertised for agents")
	}
}

// TestUndeterminedRegionStaysAdvertised: only a POSITIVE behind answer withholds a
// capability. A check that could not read INFORMATION_SCHEMA must not empty every
// client's region picker.
func TestUndeterminedRegionStaysAdvertised(t *testing.T) {
	d := &app.Data{Config: currencyConfig()} // never evaluated: every place UNDETERMINED
	s := &platformService{ctx: context.Background(), appdata: d}
	res, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	for _, id := range []string{"ap-northeast-1", "us-central-1"} {
		if byID(res.GetLocations(), id).GetAgents() == nil {
			t.Errorf("%s: an unevaluated region lost its agent support", id)
		}
	}
}

// TestRefusalNamesTheRegionAndNotTheObjects is task 5.3, both halves. The caller gets
// a status they can act on (FailedPrecondition, the region named, the fact that the
// platform is behind); the object list is operator-facing and belongs in the log and
// in `jennah region-check`, because an API caller can do nothing with it.
func TestRefusalNamesTheRegionAndNotTheObjects(t *testing.T) {
	d := driftedData(t, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta")

	err := refuseIfRegionBehind(d, "test", "us-central-1")
	if err == nil {
		t.Fatal("a behind region was not refused")
	}
	st, _ := status.FromError(err)
	if st.Code() != codes.FailedPrecondition {
		t.Errorf("code = %v, want FailedPrecondition: the condition does not clear on its own, "+
			"and Unavailable would invite a retry loop that spins until an operator acts", st.Code())
	}
	msg := st.Message()
	if !strings.Contains(msg, "us-central-1") {
		t.Errorf("refusal does not name the region: %q", msg)
	}
	for _, obj := range []string{"AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta"} {
		if strings.Contains(msg, obj) {
			t.Errorf("refusal leaks the operator-facing object name %s to the caller: %q", obj, msg)
		}
	}

	// A current region is not refused at all.
	if err := refuseIfRegionBehind(d, "test", "ap-northeast-1"); err != nil {
		t.Errorf("a CURRENT region was refused: %v", err)
	}
	// Neither is an undetermined one, nor an unconfigured id.
	fresh := &app.Data{Config: currencyConfig()}
	if err := refuseIfRegionBehind(fresh, "test", "us-central-1"); err != nil {
		t.Errorf("an UNDETERMINED region was refused: %v", err)
	}
	if err := refuseIfRegionBehind(d, "test", "no-such-1"); err != nil {
		t.Errorf("an unconfigured region was refused as behind: %v", err)
	}
}

// TestLocationRefusalIsSeparate: the datastore surface refuses on its OWN evaluation.
// The same database that is behind for agents is current for datasets, so a dataset
// request against it proceeds.
func TestLocationRefusalIsSeparate(t *testing.T) {
	d := driftedData(t, "AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta")
	if err := refuseIfLocationBehind(d, "test", "us-central-1"); err != nil {
		t.Fatalf("a dataset request was refused because the AGENT platform is behind: %v", err)
	}

	// And when the datastore's own object is what is missing, it does refuse.
	behindDS := &app.Data{Config: currencyConfig()}
	behindDS.EvaluateSchemaCurrencyWith(context.Background(),
		func(dbPath string, inv schemachk.Inventory) schemachk.Reader {
			return func(context.Context) (schemachk.Present, error) {
				if inv.Capability == dsstore.DatastoreCapability {
					return schemachk.Present{}, nil // the commit-key table is absent
				}
				return driftedReader()(dbPath, inv)(context.Background())
			}
		})
	err := refuseIfLocationBehind(behindDS, "test", "us-central-1")
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v, want FailedPrecondition for a location missing the commit-key table", err)
	}
	if strings.Contains(status.Convert(err).Message(), dsstore.CommitKeysTable) {
		t.Error("the location refusal leaks the missing object name to the caller")
	}
}
