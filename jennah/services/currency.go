package services

import (
	"github.com/alphauslabs/jennah/jennah/app"
	"github.com/golang/glog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Refusal at the routing boundary for a region whose data plane is behind the
// running binary (fix-region-schema-drift).
//
// WHY A REFUSAL AND NOT THE FAILURE ITSELF. Without this, a request routed to a
// region a migration missed reaches the store, the store issues a statement naming
// an object that does not exist, Spanner refuses to compile it, and the caller
// receives `Internal: Failed to query memory.` — a message that names nothing, is
// indistinguishable from a genuine bug, and is only diagnosable by someone with
// access to the server logs and knowledge of the deploy ordering. That was the
// production condition: `us-central-1` answered HTTP 500 to every execution-log read
// for as long as it was behind, and nothing in the response said why.

// refuseIfRegionBehind returns a refusal when region's data plane is positively
// known to be BEHIND the running binary, and nil otherwise.
//
// FailedPrecondition, deliberately, and not Unavailable: the condition does not
// clear on its own. gRPC's own guidance is that a client should not retry a
// failed-precondition until the system state has been explicitly fixed, which is
// exactly this case — a retry loop against Unavailable would spin until an operator
// ran a migration. It is likewise not an empty result, for the same reason a reach
// refusal never is: a read answering "no rows" because it could not run is
// indistinguishable from a scope that holds nothing, and the caller cannot tell that
// their data is unreachable rather than absent.
//
// THE MISSING OBJECT NAMES ARE NOT IN THE MESSAGE (D3). Which objects a deployment
// lacks is operator-facing detail: it is in the startup log and in
// `jennah region-check`, and an API caller can do nothing with it. What a caller can
// act on is the region name and the fact that the platform, not their request, is
// what is wrong — so that is what the refusal carries, and the object list goes to
// the log line here.
//
// Only a POSITIVE answer refuses. An UNDETERMINED region (the check could not read
// INFORMATION_SCHEMA) serves exactly as it did before this existed, because a check
// that fails closed on its own malfunction is an outage generator.
func refuseIfRegionBehind(appdata *app.Data, op, region string) error {
	r := appdata.RegionCurrency(region)
	if !r.Behind() {
		return nil
	}
	glog.Errorf("%s: REFUSED, region %s data plane is BEHIND this binary; missing: %s. "+
		"Run `jennah migrate` against a config carrying this region, then roll the fleet.",
		op, region, r.MissingSummary())
	return status.Errorf(codes.FailedPrecondition,
		"The region %q is behind the deployed platform version and cannot serve this request. "+
			"Its data plane is missing objects this version requires; ask your operator to migrate it. "+
			"Retrying will not help until they do.", region)
}

// refuseIfLocationBehind is the datastore counterpart, on the same terms. It exists
// because the two capabilities are provisioned independently: a place that cannot
// serve agents may serve datasets perfectly well, and each surface refuses on its
// own evaluation rather than on the other's.
func refuseIfLocationBehind(appdata *app.Data, op, location string) error {
	r := appdata.LocationCurrency(location)
	if !r.Behind() {
		return nil
	}
	glog.Errorf("%s: REFUSED, location %s data plane is BEHIND this binary; missing: %s. "+
		"Run `jennah migrate` against a config carrying this location, then roll the fleet.",
		op, location, r.MissingSummary())
	return status.Errorf(codes.FailedPrecondition,
		"The location %q is behind the deployed platform version and cannot serve this request. "+
			"Its data plane is missing objects this version requires; ask your operator to migrate it. "+
			"Retrying will not help until they do.", location)
}
