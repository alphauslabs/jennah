package subcmds

import (
	"strconv"
	"strings"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
)

// agentLocations returns the places that serve agents.
//
// The per-surface support blocks are POINTERS in the published message, and that
// is the capability signal: nil means the location does not serve that surface,
// which is a different fact from serving it with zero-valued settings. Filtering
// on the pointer rather than on a flag inside it is what keeps those two apart.
func agentLocations(in *platformpb.ListLocationsResponse) []*platformpb.Location {
	out := make([]*platformpb.Location, 0, len(in.GetLocations()))
	for _, e := range in.GetLocations() {
		if e.GetAgents() != nil {
			out = append(out, e)
		}
	}
	return out
}

// datasetLocations returns the places that serve the application datastore.
func datasetLocations(in *platformpb.ListLocationsResponse) []*platformpb.Location {
	out := make([]*platformpb.Location, 0, len(in.GetLocations()))
	for _, e := range in.GetLocations() {
		if e.GetDatasets() != nil {
			out = append(out, e)
		}
	}
	return out
}

// LocationsCmd lists the platform's placement topology: every place tenant
// resources can live and what each is provisioned for.
//
// Top-level rather than under `agents` because the listing is no longer
// agent-specific — the application datastore is a second consumer, and a caller
// working only with datasets should not have to look under `agents` to find where
// its data can go. `jnh agents regions` remains as the agent-filtered view, since
// that one is genuinely the companion to `create --region`.
//
// Public, so it needs no login: when logged in it targets the stored session
// endpoint (honoring a custom origin); otherwise it uses --endpoint. No credential
// is ever sent.
func LocationsCmd() *cobra.Command {
	var surface string
	cmd := &cobra.Command{
		Use:   "locations",
		Short: "List the locations you can place resources in (no login required)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			endpoint := params.Endpoint
			if !cmd.Flags().Changed("endpoint") {
				if creds, err := loadCredentials(); err == nil && creds.Endpoint != "" {
					endpoint = creds.Endpoint
				}
			}
			var out platformpb.ListLocationsResponse
			if err := newClient(endpoint).listLocations(cmd.Context(), &out); err != nil {
				return err
			}
			locations := out.GetLocations()
			switch surface {
			case "agents":
				locations = agentLocations(&out)
			case "datasets":
				locations = datasetLocations(&out)
			}
			return printListing(locationView, locations,
				&platformpb.ListLocationsResponse{Locations: locations},
				listNotes{empty: "No locations serve that surface."})
		},
	}
	cmd.Flags().StringVar(&surface, "surface", "", "show only locations serving a surface: agents|datasets (default: all)")
	return cmd
}

// locationView presents one location. SERVES is computed from the two per-surface
// blocks rather than printed as nested objects: what a caller placing a resource
// needs to know is which surfaces this location can hold, and a default marker
// for the one they get by saying nothing.
var locationView = view[*platformpb.Location]{
	id: "id",
	cols: []column[*platformpb.Location]{
		{name: "id", header: "LOCATION", value: func(l *platformpb.Location) string { return l.GetId() }},
		{name: "description", header: "DESCRIPTION", value: func(l *platformpb.Location) string { return dashIfEmpty(l.GetDescription()) }},
		{name: "geography", header: "GEOGRAPHY", value: func(l *platformpb.Location) string { return geographyLabel(l.GetGeography()) }},
		{name: "serves", header: "SERVES", value: func(l *platformpb.Location) string { return servesLabel(l) }},
		{name: "embeddingDimensions", header: "EMBEDDING DIMS", value: func(l *platformpb.Location) string {
			if d := l.GetDatasets().GetEmbeddingDimensions(); d > 0 {
				return strconv.FormatInt(int64(d), 10)
			}
			return "-"
		}},
	},
}

// servesLabel lists the surfaces a location serves, marking the one that is the
// platform default for that surface.
func servesLabel(l *platformpb.Location) string {
	var parts []string
	if l.GetAgents() != nil {
		parts = append(parts, surfaceLabel("agents", l.GetAgents().GetIsDefault()))
	}
	if l.GetDatasets() != nil {
		parts = append(parts, surfaceLabel("datasets", l.GetDatasets().GetIsDefault()))
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func surfaceLabel(name string, isDefault bool) string {
	if isDefault {
		return name + " (default)"
	}
	return name
}

func geographyLabel(g platformpb.Geography) string {
	switch g {
	case platformpb.Geography_GEOGRAPHY_SINGLE_REGION:
		return "single-region"
	case platformpb.Geography_GEOGRAPHY_MULTI_REGION:
		return "multi-region"
	case platformpb.Geography_GEOGRAPHY_GLOBAL:
		return "global"
	case platformpb.Geography_GEOGRAPHY_UNSPECIFIED:
		return "-"
	default:
		return g.String()
	}
}
