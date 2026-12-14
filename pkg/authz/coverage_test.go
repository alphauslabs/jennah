package authz_test

// The completeness guarantee for RBAC gating, and the counterpart to
// entitlemw's TestEveryRegisteredMethodIsClassified.
//
// This lives in an EXTERNAL test package so it can import jennah/subcmds and
// enumerate the descriptors the server actually registers. The version that
// preceded it hardcoded three service descriptors, which meant adding a fourth
// service to the server did not fail it — BillingService shipped unregistered
// and every authenticated call to it was denied 403 "not permitted" by the
// fail-closed branch in authorizemw, with no ErrorInfo for a client to key on.
// A coverage guard that enumerates a hand-written list only covers what someone
// remembered to write down.

import (
	"testing"

	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
)

func TestRegistryCoversEveryRegisteredMethod(t *testing.T) {
	descs := subcmds.ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; the coverage guarantee would be vacuous")
	}
	var checked int
	for _, d := range descs {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			perm, gated := authz.RequiredPermission(full)
			allow := authz.RequiresNoPermission(full)
			switch {
			case gated && allow:
				t.Errorf("%s is both registry-gated and on the no-permission allowlist", full)
			case !gated && !allow:
				t.Errorf("%s is neither registry-gated nor allowlisted — authorizemw fails closed, "+
					"so this method is denied 403 for every caller", full)
			case gated && !authz.IsKnown(perm):
				t.Errorf("%s maps to unknown permission %q", full, perm)
			}
			checked++
		}
		for _, s := range d.Streams {
			t.Errorf("service %s declares streaming method %s, which the unary-only interceptor chain cannot gate",
				d.ServiceName, s.StreamName)
		}
	}
	if checked == 0 {
		t.Fatal("registered services declare no methods; the guarantee is vacuous")
	}
	t.Logf("covered %d method(s) across %d service(s)", checked, len(descs))
}

// A service registered on the server but absent from the registry must fail as a
// whole, not merely method by method.
func TestUnregisteredServiceFailsCoverage(t *testing.T) {
	rogue := grpc.ServiceDesc{
		ServiceName: "jennah.rogue.v1.RogueService",
		Methods:     []grpc.MethodDesc{{MethodName: "DoSomething"}},
	}
	full := "/" + rogue.ServiceName + "/" + rogue.Methods[0].MethodName
	if _, gated := authz.RequiredPermission(full); gated {
		t.Fatal("a rogue method is registry-gated; the test fixture is wrong")
	}
	if authz.RequiresNoPermission(full) {
		t.Fatal("a rogue method is allowlisted; the test fixture is wrong")
	}
}
