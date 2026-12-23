package subcmds

import (
	"strings"
	"testing"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
)

func TestGeographyLabel(t *testing.T) {
	for _, tc := range []struct {
		geography platformpb.Geography
		want      string
	}{
		{platformpb.Geography_GEOGRAPHY_SINGLE_REGION, "single-region"},
		{platformpb.Geography_GEOGRAPHY_MULTI_REGION, "multi-region"},
		{platformpb.Geography_GEOGRAPHY_GLOBAL, "global"},
		{platformpb.Geography_GEOGRAPHY_UNSPECIFIED, "-"},
		{platformpb.Geography(99), "99"},
	} {
		if got := geographyLabel(tc.geography); got != tc.want {
			t.Errorf("geographyLabel(%v) = %q, want %q", tc.geography, got, tc.want)
		}
	}
}

func TestLocationViewIncludesGeography(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable}
	locations := []*platformpb.Location{
		{
			Id:          "ap-northeast-1",
			Description: "Tokyo",
			Geography:   platformpb.Geography_GEOGRAPHY_SINGLE_REGION,
			Agents:      &platformpb.AgentSupport{IsDefault: true},
		},
		{
			Id:          "nam3",
			Description: "North America",
			Geography:   platformpb.Geography_GEOGRAPHY_MULTI_REGION,
			Datasets:    &platformpb.DatasetSupport{EmbeddingDimensions: 768},
		},
		{
			Id:        "global-1",
			Geography: platformpb.Geography_GEOGRAPHY_GLOBAL,
		},
		{
			Id:        "legacy-1",
			Geography: platformpb.Geography_GEOGRAPHY_UNSPECIFIED,
		},
	}
	out := captureStdout(t, func() {
		if err := printListing(locationView, locations, &platformpb.ListLocationsResponse{Locations: locations}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	header := strings.Split(out, "\n")[0]
	for _, col := range []string{"LOCATION", "DESCRIPTION", "GEOGRAPHY", "SERVES", "EMBEDDING DIMS"} {
		if !strings.Contains(header, col) {
			t.Errorf("header = %q, missing %q", header, col)
		}
	}
	for _, want := range []string{"single-region", "multi-region", "global"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}
