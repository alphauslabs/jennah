package wiresmoke

// The platform category: read-only discovery endpoints (ListLocations and
// GetCapabilities) that describe the deployment independent of any single
// subsystem.

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
)

func init() {
	Register(
		Case{
			ID:       "platform-locations",
			Category: CategoryPlatform,
			Title:    "ListLocations advertises what each location is provisioned for",
			Covers:   []string{platformpb.PlatformService_ListLocations_FullMethodName},
			Run:      caseListLocations,
		},
		Case{
			ID:       "platform-capabilities",
			Category: CategoryPlatform,
			Title:    "GetCapabilities reports the active storage backend and capabilities",
			Covers:   []string{platformpb.PlatformService_GetCapabilities_FullMethodName},
			Run:      caseGetCapabilities,
		},
	)
}

func caseGetCapabilities(ctx context.Context, e *Env) error {
	var caps platformpb.GetCapabilitiesResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, CapabilitiesPath, nil, &caps); err != nil {
		return Fail("GetCapabilities", err)
	}
	if caps.GetStorageDriver() == "" {
		return fmt.Errorf("FAIL: GetCapabilities returned an empty storage_driver")
	}
	Note(fmt.Sprintf("driver=%s physicalTimeTravel=%v multiRegion=%v nativeRowTTL=%v",
		caps.GetStorageDriver(), caps.GetPhysicalTimeTravel(), caps.GetMultiRegionRouting(), caps.GetNativeRowTtl()))
	return nil
}

// caseListLocations drives the platform's own discovery surface.
//
// Every assertion is about the SHAPE of what a location reports, never about which
// locations exist: the fleet's composition is a deployment fact, and a case
// asserting it would fail the day a region is added.
func caseListLocations(ctx context.Context, e *Env) error {
	var locs platformpb.ListLocationsResponse
	if _, err := e.Client.Do(ctx, http.MethodGet, LocationsPath, nil, &locs); err != nil {
		return Fail("ListLocations", err)
	}
	if len(locs.GetLocations()) == 0 {
		return fmt.Errorf("FAIL: the fleet advertises no location at all, so nothing this run created could " +
			"have been placed anywhere")
	}
	seen := map[string]bool{}
	agentDefaults, datasetDefaults := 0, 0
	var summary []string
	for _, l := range locs.GetLocations() {
		if l.GetId() == "" {
			return fmt.Errorf("FAIL: a location is advertised with no id, so nothing can request it")
		}
		if seen[l.GetId()] {
			return fmt.Errorf("FAIL: location %q is advertised twice", l.GetId())
		}
		seen[l.GetId()] = true
		// A location that serves neither agents nor datasets is advertised for
		// nothing, and a caller reading this listing to choose a region would have no
		// way to know that.
		if l.GetAgents() == nil && l.GetDatasets() == nil {
			return fmt.Errorf("FAIL: location %q reports support for neither agents nor datasets, so it is "+
				"advertised without saying what it is provisioned for", l.GetId())
		}
		what := ""
		if l.GetAgents() != nil {
			what += "agents"
			if l.GetAgents().GetIsDefault() {
				agentDefaults++
				what += "(default)"
			}
		}
		if l.GetDatasets() != nil {
			if what != "" {
				what += "+"
			}
			what += "datasets"
			if l.GetDatasets().GetIsDefault() {
				datasetDefaults++
				what += "(default)"
			}
			// EmbeddingDimensions is 0 when no managed embedding endpoint is
			// configured for this dataset location; BYO-vector columns still work.
			if d := l.GetDatasets().GetEmbeddingDimensions(); d < 0 {
				return fmt.Errorf("FAIL: location %q serves datasets with negative embedding width %d", l.GetId(), d)
			} else if d == 0 {
				what += "(byo-vectors)"
			}
		}
		summary = append(summary, l.GetId()+"="+what)
	}
	// At most one default per capability. Two would make "the server's default"
	// ambiguous, which is what every request that names no region resolves through.
	if agentDefaults > 1 || datasetDefaults > 1 {
		return fmt.Errorf("FAIL: the fleet advertises %d default agent locations and %d default dataset "+
			"locations; a request naming no region resolves through exactly one of each",
			agentDefaults, datasetDefaults)
	}
	OK(fmt.Sprintf("%d locations advertised, each saying what it serves: %s",
		len(locs.GetLocations()), strings.Join(summary, " ")))
	return nil
}
