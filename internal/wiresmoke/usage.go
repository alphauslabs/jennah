package wiresmoke

// Formation token usage over the wire: GET /v1/billing/usage/formation-tokens.
//
// Filed under the team category rather than a billing one. It is an enterprise
// reporting read gated by a permission, the same shape as the team listings, and
// it decides which contract to hold the route to from the WhoAmI fixture those
// cases already read. A billing category holding one case would be a subcommand
// that exists to run it.
//
// WHAT THIS CASE ASSERTS, AND WHAT IT DOES NOT. The buckets are the enterprise's
// real spend, so their contents are a fact about the account, not the platform
// (the reason GetBillingState is still exempt). They are reported, never asserted.
// What holds for every account: the route is served, it enforces
// billing.usage:read, it refuses a request it cannot answer, and a well-formed
// one echoes the range and zone it was computed under.
//
// The permission is outside the member bundle and the default key scope, so a
// run on an unscoped key or a plain member cannot read usage. That is not a skip:
// WhoAmI reports the permissions the interceptor enforces, and the case holds
// such a caller to the other half of the contract, a 403.

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	billingpb "github.com/alphauslabs/jennah-sdk-go/jennah/billing/v1"
)

// permBillingUsageRead is the permission the usage read is gated on.
const permBillingUsageRead = "billing.usage:read"

func init() {
	Register(Case{
		ID:       "team-formation-token-usage",
		Category: CategoryTeam,
		Title:    "GetFormationTokenUsage is routed, gated on billing.usage:read, and echoes the range it answered",
		Covers:   []string{billingpb.BillingService_GetFormationTokenUsage_FullMethodName},
		Run:      caseFormationTokenUsage,
	})
}

func caseFormationTokenUsage(ctx context.Context, e *Env) error {
	me, err := teamWhoAmI(ctx, e)
	if err != nil {
		return err
	}
	usagePath := func(q url.Values) string { return FormationTokenUsagePath + "?" + q.Encode() }
	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	valid := url.Values{"start_time": {start.Format(time.RFC3339)}, "time_zone": {"Asia/Tokyo"}}

	var out billingpb.GetFormationTokenUsageResponse
	code, cerr := e.Client.Do(ctx, http.MethodGet, usagePath(valid), nil, &out)
	if code == http.StatusNotFound {
		return fmt.Errorf("FAIL: GET %s returned 404, so GetFormationTokenUsage is not routed: the RPC is "+
			"served and every other coverage guard is quiet, because the gateway handler was never registered",
			FormationTokenUsagePath)
	}

	if !slices.Contains(me.GetPermissions(), permBillingUsageRead) {
		if code != http.StatusForbidden {
			return fmt.Errorf("FAIL: WhoAmI reports no %s, but the usage read returned HTTP %d, want 403: %v",
				permBillingUsageRead, code, cerr)
		}
		OK(fmt.Sprintf("the caller holds no %s and the usage read is refused with 403 (the route is served)",
			permBillingUsageRead))
		return nil
	}

	if cerr != nil {
		return Fail("GetFormationTokenUsage", cerr)
	}
	// The response says what question it answered. A reader aggregating buckets
	// needs the range and zone after defaults, and a handler that dropped them
	// would leave every period_start ambiguous.
	if got := out.GetTimeZone(); got != "Asia/Tokyo" {
		return fmt.Errorf("FAIL: the usage read answered in zone %q, want the requested Asia/Tokyo", got)
	}
	if got := out.GetStartTime().AsTime(); !got.Equal(start) {
		return fmt.Errorf("FAIL: the usage read answered from %s, want the requested %s",
			got.Format(time.RFC3339Nano), start.Format(time.RFC3339))
	}
	if end := out.GetEndTime().AsTime(); end.Before(start) || end.After(time.Now().Add(time.Minute)) {
		return fmt.Errorf("FAIL: the usage read answered up to %s, want the default of now (after %s)",
			end.Format(time.RFC3339Nano), start.Format(time.RFC3339))
	}
	var formations int64
	for _, b := range out.GetBuckets() {
		formations += b.GetFormations()
	}
	OK(fmt.Sprintf("the usage read echoes its range and zone; %d bucket(s), %d formation(s) in the last hour",
		len(out.GetBuckets()), formations))

	// Refusals, each a request the read cannot answer. Asserted only for a caller
	// that holds the permission, since the interceptor refuses anyone else first.
	for _, r := range []struct {
		what string
		q    url.Values
	}{
		{"no start_time", url.Values{"time_zone": {"UTC"}}},
		{"an unknown time zone", url.Values{"start_time": {start.Format(time.RFC3339)}, "time_zone": {"Not/AZone"}}},
	} {
		code, cerr := e.Client.Do(ctx, http.MethodGet, usagePath(r.q), nil, nil)
		if cerr == nil {
			return fmt.Errorf("FAIL: a usage read with %s was accepted", r.what)
		}
		if code != http.StatusBadRequest {
			return fmt.Errorf("FAIL: a usage read with %s returned HTTP %d, want 400: %v", r.what, code, cerr)
		}
		OK(fmt.Sprintf("a usage read with %s is refused with 400", r.what))
	}
	return nil
}
