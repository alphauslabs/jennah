package services

import (
	"context"
	"sort"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// platformService serves facts about the platform itself rather than about any
// enterprise's resources.
type platformService struct {
	platformpb.UnimplementedPlatformServiceServer
	ctx     context.Context
	appdata *app.Data
}

// NewPlatform returns the PlatformService implementation.
func NewPlatform(ctx context.Context, appdata *app.Data) platformpb.PlatformServiceServer {
	return &platformService{ctx: ctx, appdata: appdata}
}

// ListLocations returns every configured place and what each is provisioned for,
// merging the two config blocks into ONE entry per place.
//
// It replaces AgentService.ListRegions. That listing lived on the agent service
// because agent workspaces were once the only thing with a placement; the
// application datastore gave locations a second consumer, and a caller holding only
// datastore permissions should not have to ask the agent surface where its data can
// go.
//
// The merge is by place id, which is what makes a single entry possible: a region
// and a location are the same kind of thing (an operator-defined placement id,
// allowlist-validated, not required to name a single cloud region), configured in
// two blocks only because a place is provisioned per surface. Presence of the
// per-surface support message is the capability signal, so there is no way to
// report a place as serving a surface it has no configuration for.
//
// Public, like the RPC it replaces: the set is operator topology, identical for
// every enterprise and non-sensitive, so it is allowlisted in authmw and reads no
// caller identity. A pre-login picker needs it before any resource exists to
// authorize against.
func (s *platformService) ListLocations(ctx context.Context, in *platformpb.ListLocationsRequest) (*platformpb.ListLocationsResponse, error) {
	dp := s.appdata.Config.DataPlane
	ds := s.appdata.Config.Datastore
	if dp == nil && ds == nil {
		// Neither surface configured. FailedPrecondition rather than an empty list:
		// "this deployment offers nowhere to put anything" is a deployment fault, and
		// an empty list would read as a valid answer.
		return nil, status.Error(codes.FailedPrecondition, "No placement topology is configured.")
	}

	// Union of ids across both blocks, sorted so the response is deterministic and
	// a client can render a stable list.
	seen := map[string]bool{}
	if dp != nil {
		for _, id := range dp.RegionIDs() {
			seen[id] = true
		}
	}
	if ds != nil {
		for _, id := range ds.LocationIDs() {
			seen[id] = true
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	out := make([]*platformpb.Location, 0, len(ids))
	for _, id := range ids {
		loc := &platformpb.Location{Id: id}

		// Description and geography are place-level facts held in both blocks. The
		// agent block is read first and the datastore block fills only what is still
		// empty, so a value declared once is used and a value declared twice agrees —
		// Config.ValidateGeographies has already refused startup on a conflicting
		// geography, which is why this can prefer one side without choosing a winner.
		if dp != nil {
			if rc := dp.Regions[id]; rc != nil {
				loc.Description = rc.Location
				loc.Geography = geographyToProto(rc.Geography)
				// The place is DESCRIBED from configuration and the capability is
				// ADVERTISED from what it can actually serve. Before
				// fix-region-schema-drift these were the same thing: loc.Agents was set
				// from the presence of a config entry and nothing else, so `us-central-1`
				// went on advertising agent support for as long as it was a migration
				// behind and answering 500 to every log read.
				//
				// An advertisement is a promise a caller acts on — a console region picker,
				// an SDK default, wire-smoke's own second-region auto-pick — so reporting
				// support from configuration alone converts an operator's incomplete
				// migration into a caller's unexplained failure.
				//
				// Only a POSITIVE behind answer withholds it. A region whose currency could
				// not be determined is advertised exactly as before, because a check that
				// fails closed on its own malfunction would take healthy regions out of
				// every picker.
				if !s.appdata.RegionCurrency(id).Behind() {
					loc.Agents = &platformpb.AgentSupport{IsDefault: id == dp.DefaultRegion}
				}
			}
		}
		if ds != nil {
			if le := ds.Locations[id]; le != nil {
				if loc.Description == "" {
					loc.Description = le.Description
				}
				if loc.Geography == platformpb.Geography_GEOGRAPHY_UNSPECIFIED {
					loc.Geography = geographyToProto(le.Geography)
				}
				// Evaluated on the DATASTORE's own inventory, separately from the agent
				// block above (D4): the two are provisioned independently, so a place
				// behind for agents and current for datasets advertises datasets and not
				// agents, which is what it can actually serve. Folding them into one
				// answer would either strand datasets on a healthy database or advertise
				// agents on a broken one.
				if !s.appdata.LocationCurrency(id).Behind() {
					loc.Datasets = &platformpb.DatasetSupport{
						IsDefault: id == ds.DefaultLocation,
						// Width of the model registered here, or 0 when none is. 0 is the
						// signal that a server-generated vector column is refused at this
						// location; a caller-supplied vector column still works.
						EmbeddingDimensions: int32(managedEmbeddingWidth(le)),
					}
				}
			}
		}
		out = append(out, loc)
	}
	return &platformpb.ListLocationsResponse{Locations: out}, nil
}

// GetCapabilities reports the active storage backend driver and its declared
// capabilities so clients, CLIs, and web consoles adapt cleanly between
// PostgreSQL and Spanner deployments. Public discovery (authmw-exempt).
func (s *platformService) GetCapabilities(_ context.Context, _ *platformpb.GetCapabilitiesRequest) (*platformpb.GetCapabilitiesResponse, error) {
	caps := s.appdata.StorageCapabilities()
	return &platformpb.GetCapabilitiesResponse{
		StorageDriver:      string(s.appdata.StorageDriver()),
		PhysicalTimeTravel: caps.PhysicalTimeTravel,
		MultiRegionRouting: caps.MultiRegionRouting,
		NativeRowTtl:       caps.NativeRowTTL,
		LexicalSearch:      caps.LexicalSearch,
		VectorSearch:       caps.VectorSearch,
	}, nil
}

// geographyToProto maps the config spelling onto the wire enum. The config values
// are chosen to make this a straight lookup; an unrecognised value cannot reach
// here because ValidateGeographies fails startup on one, and an empty value is a
// deliberate "undeclared" that publishes as unspecified.
func geographyToProto(g app.Geography) platformpb.Geography {
	switch g {
	case app.GeographySingleRegion:
		return platformpb.Geography_GEOGRAPHY_SINGLE_REGION
	case app.GeographyMultiRegion:
		return platformpb.Geography_GEOGRAPHY_MULTI_REGION
	case app.GeographyGlobal:
		return platformpb.Geography_GEOGRAPHY_GLOBAL
	default:
		return platformpb.Geography_GEOGRAPHY_UNSPECIFIED
	}
}

// managedEmbeddingWidth is the managed-embedding width for a datastore location:
// the configured dimensions when a model is registered, the platform default when
// one is registered without an explicit width, and 0 when none is registered.
//
// This is the SINGLE resolution, shared with dataService.modelWidth rather than
// duplicated, because the width this listing PUBLISHES has to be the width declare
// time ENFORCES. Two copies would drift into announcing a location as offering no
// managed embedding while its declarations were still checked against the default —
// the published constraint and the enforced one must be the same number.
func managedEmbeddingWidth(le *app.LocationEntry) int64 {
	if le == nil || le.EmbeddingEndpoint == "" {
		return 0
	}
	if le.EmbeddingDimensions > 0 {
		return int64(le.EmbeddingDimensions)
	}
	return agentstore.DefaultEmbeddingDimensions
}
