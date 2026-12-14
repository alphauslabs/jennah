package services

import (
	"context"
	"testing"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	jstorage "github.com/alphauslabs/jennah/pkg/storage"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func listLocations(t *testing.T, c app.Config) []*platformpb.Location {
	t.Helper()
	s := &platformService{ctx: context.Background(), appdata: &app.Data{Config: c}}
	res, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if err != nil {
		t.Fatalf("ListLocations: %v", err)
	}
	return res.GetLocations()
}

func byID(locs []*platformpb.Location, id string) *platformpb.Location {
	for _, l := range locs {
		if l.GetId() == id {
			return l
		}
	}
	return nil
}

// TestListLocationsMerge is the core guarantee: a place configured in BOTH blocks
// appears ONCE, carrying both support blocks. Two entries for one place would make a
// client render the same location twice with different capabilities.
func TestListLocationsMerge(t *testing.T) {
	locs := listLocations(t, app.Config{
		DataPlane: &app.DataPlaneConfig{
			DefaultRegion: "both",
			Regions: map[string]*app.RegionConfig{
				"both":       {Location: "Iowa", Geography: app.GeographySingleRegion},
				"agent-only": {Location: "Oregon", Geography: app.GeographySingleRegion},
			},
		},
		Datastore: &app.DatastoreConfig{
			DefaultLocation: "data-only",
			Locations: map[string]*app.LocationEntry{
				"both":      {Description: "Iowa", Geography: app.GeographySingleRegion, EmbeddingEndpoint: "//model", EmbeddingDimensions: 3072},
				"data-only": {Description: "Global", Geography: app.GeographyGlobal, EmbeddingEndpoint: "//model", EmbeddingDimensions: 768},
			},
		},
	})

	if len(locs) != 3 {
		t.Fatalf("got %d locations, want 3 (one per distinct place)", len(locs))
	}
	// Sorted by id, deterministically.
	for i, want := range []string{"agent-only", "both", "data-only"} {
		if locs[i].GetId() != want {
			t.Errorf("locs[%d] = %q, want %q (must be id-sorted)", i, locs[i].GetId(), want)
		}
	}

	// A place in both blocks: ONE entry, BOTH capabilities.
	b := byID(locs, "both")
	if b.GetAgents() == nil || b.GetDatasets() == nil {
		t.Fatalf("both: agents=%v datasets=%v, want both present", b.GetAgents(), b.GetDatasets())
	}
	if !b.GetAgents().GetIsDefault() {
		t.Error("both: should be the default AGENT location")
	}
	if b.GetDatasets().GetIsDefault() {
		t.Error("both: should NOT be the default DATASET location (that is data-only)")
	}

	// Presence is the capability signal, in each direction.
	if a := byID(locs, "agent-only"); a.GetDatasets() != nil {
		t.Error("agent-only: datasets block must be ABSENT, not empty")
	} else if a.GetAgents() == nil {
		t.Error("agent-only: agents block must be present")
	}
	if d := byID(locs, "data-only"); d.GetAgents() != nil {
		t.Error("data-only: agents block must be ABSENT, not empty")
	} else if !d.GetDatasets().GetIsDefault() {
		t.Error("data-only: should be the default dataset location")
	}

	// Geography survives from whichever block declared it.
	if got := byID(locs, "data-only").GetGeography(); got != platformpb.Geography_GEOGRAPHY_GLOBAL {
		t.Errorf("data-only geography = %v, want GLOBAL", got)
	}
}

// TestListLocationsPublishedWidthMatchesEnforced is the reason the width resolution
// is shared rather than duplicated: the number ListLocations PUBLISHES must be the
// number declare time ENFORCES, including the platform-default fallback.
func TestListLocationsPublishedWidthMatchesEnforced(t *testing.T) {
	cases := []struct {
		name     string
		entry    *app.LocationEntry
		wantWide int64
	}{
		{"explicit width", &app.LocationEntry{EmbeddingEndpoint: "//m", EmbeddingDimensions: 3072}, 3072},
		// The case a duplicated implementation gets wrong: endpoint set, width unset.
		// Publishing 0 here would announce "no managed embedding" for a location that
		// enforces the platform default.
		{"endpoint but no width", &app.LocationEntry{EmbeddingEndpoint: "//m"}, agentstore.DefaultEmbeddingDimensions},
		{"no model at all", &app.LocationEntry{}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := managedEmbeddingWidth(tc.entry); got != tc.wantWide {
				t.Fatalf("managedEmbeddingWidth = %d, want %d", got, tc.wantWide)
			}
			locs := listLocations(t, app.Config{Datastore: &app.DatastoreConfig{
				Locations: map[string]*app.LocationEntry{"x": tc.entry},
			}})
			if got := int64(locs[0].GetDatasets().GetEmbeddingDimensions()); got != tc.wantWide {
				t.Fatalf("published dimensions = %d, want %d", got, tc.wantWide)
			}
		})
	}
}

// TestListLocationsNoTopology: a deployment with neither surface must fail loudly
// rather than return an empty list that reads as a valid answer.
func TestListLocationsNoTopology(t *testing.T) {
	s := &platformService{ctx: context.Background(), appdata: &app.Data{Config: app.Config{}}}
	_, err := s.ListLocations(context.Background(), &platformpb.ListLocationsRequest{})
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v, want FailedPrecondition", err)
	}
}

// TestGeographyToProtoCoversEveryConfigValue guards the config->wire mapping: a new
// Geography constant that nobody maps would silently publish as UNSPECIFIED and
// silently drop the latency trade from every client's picker.
func TestGeographyToProtoCoversEveryConfigValue(t *testing.T) {
	for _, g := range app.Geographies() {
		if got := geographyToProto(g); got == platformpb.Geography_GEOGRAPHY_UNSPECIFIED {
			t.Errorf("config geography %q maps to UNSPECIFIED; add it to geographyToProto", g)
		}
	}
	if got := geographyToProto(""); got != platformpb.Geography_GEOGRAPHY_UNSPECIFIED {
		t.Errorf("undeclared geography = %v, want UNSPECIFIED", got)
	}
}

func TestGetCapabilities(t *testing.T) {
	ctx := context.Background()

	// Default (nil Storage bundle) reports Spanner capabilities.
	spSvc := NewPlatform(ctx, &app.Data{})
	spCaps, err := spSvc.GetCapabilities(ctx, &platformpb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities(spanner): %v", err)
	}
	if spCaps.GetStorageDriver() != string(jstorage.DriverSpanner) ||
		!spCaps.GetPhysicalTimeTravel() || !spCaps.GetMultiRegionRouting() ||
		!spCaps.GetNativeRowTtl() || !spCaps.GetLexicalSearch() || !spCaps.GetVectorSearch() {
		t.Fatalf("unexpected spanner capabilities: %+v", spCaps)
	}

	// PostgreSQL bundle reports PostgreSQL capabilities.
	pgSvc := NewPlatform(ctx, &app.Data{
		Storage: &jstorage.Bundle{
			Driver: jstorage.DriverPostgres,
			Capabilities: jstorage.Capabilities{
				PhysicalTimeTravel: false,
				MultiRegionRouting: false,
				NativeRowTTL:       false,
				LexicalSearch:      true,
				VectorSearch:       true,
			},
		},
	})
	pgCaps, err := pgSvc.GetCapabilities(ctx, &platformpb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities(postgres): %v", err)
	}
	if pgCaps.GetStorageDriver() != string(jstorage.DriverPostgres) ||
		pgCaps.GetPhysicalTimeTravel() || pgCaps.GetMultiRegionRouting() ||
		pgCaps.GetNativeRowTtl() || !pgCaps.GetLexicalSearch() || !pgCaps.GetVectorSearch() {
		t.Fatalf("unexpected postgres capabilities: %+v", pgCaps)
	}
}
