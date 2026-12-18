package entitlements

import "time"

// GatewayGrace is how long a metered server keeps checking an enterprise's
// gateway traffic as usual after its plan stopped including the gateway
// (gateway-in-trial). After it, the gateway refuses the traffic with
// plan_required until the enterprise is on a plan that includes the gateway.
const GatewayGrace = 14 * 24 * time.Hour

// GatewayStopsAt reports when st's enterprise loses its gateway traffic. ok is
// false while st's plan includes the gateway. Otherwise the stop is graceStart
// plus GatewayGrace, where graceStart is when the plan stopped including the
// gateway: the enterprise's GatewayPlanEndedAt, or its TrialEndsAt when none is
// recorded. A zero graceStart gives the zero time, a stop already past: an
// enterprise without the gateway and without either date cannot hold gateway
// tokens legitimately, so its traffic fails closed.
func GatewayStopsAt(st State, graceStart time.Time) (stop time.Time, ok bool) {
	if st.Ent().GatewayGovernance {
		return time.Time{}, false
	}
	if graceStart.IsZero() {
		return time.Time{}, true
	}
	return graceStart.Add(GatewayGrace), true
}

// GatewayStopped reports whether st's enterprise's gateway traffic is refused at
// now: its plan does not include the gateway, and the grace has run out.
func GatewayStopped(st State, graceStart, now time.Time) bool {
	stop, ok := GatewayStopsAt(st, graceStart)
	return ok && now.After(stop)
}
