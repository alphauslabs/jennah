package subcmds

import (
	"os"
	"strings"
	"testing"
)

// EVERY SERVED SERVICE MUST ALSO BE REGISTERED WITH THE HTTP GATEWAY.
//
// The two registrations are in different binaries — the gRPC service in
// jennah/subcmds/run.go, the gateway handler in jennah-proxy/main.go — and
// nothing connected them. Adding a service to one and not the other produces a
// backend that answers the RPC perfectly and an edge that returns
// `{"code":5,"message":"Not Found"}` to every caller, which reads like a missing
// feature rather than a missing line of wiring.
//
// That is exactly what happened with ApprovalService: the descriptor, the
// implementation, the permission registry, the entitlement classification and the
// unauthenticated allowlist were all in place, every coverage guard passed, and the
// route 404'd in production because one Register…Handler call was absent. Each
// existing guard checked that a served method was GOVERNED; none checked it was
// REACHABLE.
//
// For approvals the cost of that gap is worse than a broken endpoint: two of its
// routes are the public surface an emailed link lands on, reached by a human who
// may have no account at all. A 404 there is an approver who cannot answer, and the
// request then expires fail-closed into a denial nobody chose.
//
// A source scan rather than a runtime assertion, for the usual reason: the defect
// is an ABSENCE, and no request against a correctly-wired proxy can demonstrate the
// line that was never written.
func TestEveryServedServiceHasAGatewayHandler(t *testing.T) {
	src, err := os.ReadFile("../../jennah-proxy/main.go")
	if err != nil {
		t.Fatalf("read jennah-proxy/main.go: %v", err)
	}
	proxy := string(src)

	// A service whose proto carries no google.api.http annotation on ANY method
	// would have no generated handler to register. None exists today; the map is
	// here so that adding one is a deliberate, explained entry rather than a
	// silently skipped check.
	gRPCOnly := map[string]string{}

	for _, d := range ServiceDescs() {
		// "jennahapi.approval.v1.ApprovalService" -> "ApprovalService"
		short := d.ServiceName
		if i := strings.LastIndexByte(short, '.'); i >= 0 {
			short = short[i+1:]
		}
		if why, ok := gRPCOnly[short]; ok {
			t.Logf("%s is gRPC-only by design: %s", short, why)
			continue
		}
		want := "Register" + short + "Handler"
		if !strings.Contains(proxy, want) {
			t.Errorf("%s is served on the gRPC server but jennah-proxy never calls %s(...), "+
				"so every HTTP route for it returns gRPC code 5 (Not Found). Add the registration "+
				"in jennah-proxy/main.go, or add %s to gRPCOnly here with the reason.",
				d.ServiceName, want, short)
		}
	}
}
