package subcmds

import "testing"

// THE INFRASTRUCTURE CARVE-OUT MUST STAY COUNTABLE.
//
// Four guards enumerate ServiceDescs() to prove a served method is governed:
// entitlement classification, permission coverage, agent-selector coverage, and
// gateway-route coverage. InfraServiceDescs is the one list those guards do not
// see, so anything added to it is served and governed by nothing.
//
// That is defensible for exactly one thing — the load balancer's health probe,
// which must answer a caller that holds no credential and carries no tenant data —
// and indefensible for almost anything else. A carve-out nobody counts is how the
// second entry arrives without an argument, so this test makes adding one a
// deliberate edit to an assertion rather than an append to a slice.
func TestInfraServicesAreExactlyTheExpectedSet(t *testing.T) {
	// Named, not counted. Each of these was argued for individually (see
	// InfraServiceDescs); a fourth must be too, and editing this literal is how that
	// argument gets made.
	want := map[string]bool{
		"grpc.health.v1.Health":                    true, // the load balancer's probe
		"grpc.reflection.v1.ServerReflection":      true, // schema for generic clients
		"grpc.reflection.v1alpha.ServerReflection": true, // same, for older ones
	}
	got := map[string]bool{}
	for _, d := range InfraServiceDescs() {
		got[d.ServiceName] = true
	}
	for name := range want {
		if !got[name] {
			t.Errorf("expected infra service %s is not served", name)
		}
	}
	for name := range got {
		if !want[name] {
			t.Errorf("service %s is served outside ServiceDescs and governed by NO coverage guard — "+
				"no entitlement classification, no permission registry entry, no selector check. "+
				"If that is intended, justify it in InfraServiceDescs and add it here deliberately", name)
		}
	}
}

// The quiet set logmw is given must name every infra method and nothing else. Too
// narrow and the probe spams the logs; too wide and a real RPC goes silent.
func TestInfraMethodsCoversTheServedInfraMethods(t *testing.T) {
	quiet := infraMethods()
	var want int
	for _, d := range InfraServiceDescs() {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			if !quiet[full] {
				t.Errorf("infra method %s is served but not quiet; it will log on every probe", full)
			}
			want++
		}
		for _, s := range d.Streams {
			full := "/" + d.ServiceName + "/" + s.StreamName
			if !quiet[full] {
				t.Errorf("infra stream %s is served but not quiet", full)
			}
			want++
		}
	}
	if len(quiet) != want {
		t.Errorf("quiet set has %d entries for %d served infra methods; a method silenced here "+
			"that the server does not serve is a real RPC going quiet by accident", len(quiet), want)
	}
	// The probe the load balancer actually calls, named outright: everything above
	// would still pass if InfraServiceDescs were emptied by mistake.
	if !quiet["/grpc.health.v1.Health/Check"] {
		t.Error("the load balancer's health probe is not in the quiet set")
	}
}

// A service in both lists would be worse than one in neither: the guards would
// report it as governed while it is also served through the ungoverned path, so a
// later removal from ServiceDescs would silently keep it serving.
func TestInfraServicesAreDisjointFromServiceDescs(t *testing.T) {
	tenant := map[string]bool{}
	for _, d := range ServiceDescs() {
		tenant[d.ServiceName] = true
	}
	for _, d := range InfraServiceDescs() {
		if tenant[d.ServiceName] {
			t.Errorf("service %s is in both ServiceDescs and InfraServiceDescs; it must be in exactly one",
				d.ServiceName)
		}
	}
}
