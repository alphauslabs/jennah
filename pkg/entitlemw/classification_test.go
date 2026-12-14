package entitlemw_test

// This file holds the completeness guarantee for capability gating. Because a
// capability binds to an explicit set of method names (service-prefix matching is
// impossible — custom-role management shares AuthService with login), nothing in
// the matching rule notices a newly added RPC. These tests are what notices: they
// enumerate the descriptors the server actually registers and fail on any method
// that is neither capability-gated nor explicitly declared ungated. Same
// static-guarantee discipline as agentstore's TestGraphStmtAlwaysClamped.

import (
	"strings"
	"testing"

	authpb "github.com/alphauslabs/jennah-sdk-go/jennah/auth/v1"
	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/entitlemw"
	"google.golang.org/grpc"
)

// Every method of every registered service must be classified. A new RPC fails
// here until someone decides whether it needs a capability.
func TestEveryRegisteredMethodIsClassified(t *testing.T) {
	descs := subcmds.ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; the classification test would pass vacuously")
	}
	var checked int
	for _, d := range descs {
		for _, m := range d.Methods {
			full := "/" + d.ServiceName + "/" + m.MethodName
			if _, _, classified := entitlemw.Classification(full); !classified {
				t.Errorf("method %s is neither capability-gated nor explicitly ungated", full)
			}
			checked++
		}
		// The interceptor chain is unary-only, so a streaming method would bypass
		// entitlement enforcement entirely rather than be gated by it.
		for _, s := range d.Streams {
			t.Errorf("service %s declares streaming method %s, which the unary-only interceptor chain cannot gate",
				d.ServiceName, s.StreamName)
		}
	}
	if checked == 0 {
		t.Fatal("registered services declare no methods; the guarantee is vacuous")
	}
	t.Logf("classified %d method(s) across %d service(s)", checked, len(descs))
}

// A registered service that the classification does not cover must fail too, not
// just an individual method: an entire service escaping the check is the worse
// version of the same drift.
func TestUnclassifiedServiceFails(t *testing.T) {
	// A service shaped like a real registration, with none of its methods listed.
	rogue := &grpc.ServiceDesc{
		ServiceName: "jennah.rogue.v1.RogueService",
		Methods: []grpc.MethodDesc{
			{MethodName: "DoSomething"},
			{MethodName: "DoSomethingElse"},
		},
	}
	var unclassified int
	for _, m := range rogue.Methods {
		full := "/" + rogue.ServiceName + "/" + m.MethodName
		if _, _, classified := entitlemw.Classification(full); !classified {
			unclassified++
		}
	}
	if unclassified != len(rogue.Methods) {
		t.Fatalf("an unlisted service should leave every method unclassified; %d of %d were classified",
			len(rogue.Methods)-unclassified, len(rogue.Methods))
	}
}

// The classification must not be trivially satisfied by declaring everything
// ungated: at least one method is actually gated, so the mechanism under guard is
// live rather than dormant.
func TestSomeMethodIsActuallyGated(t *testing.T) {
	var gatedCount int
	for _, d := range subcmds.ServiceDescs() {
		for _, m := range d.Methods {
			if _, gated, _ := entitlemw.Classification("/" + d.ServiceName + "/" + m.MethodName); gated {
				gatedCount++
			}
		}
	}
	if gatedCount == 0 {
		t.Fatal("no registered method is capability-gated; the gate is dormant")
	}
}

// Gating a subset of a shared service must leave the rest of that service
// reachable — the case that ruled out service-prefix matching.
func TestSharedServiceIsGatedBySubset(t *testing.T) {
	roleMethod := authpb.AuthService_CreateRole_FullMethodName
	loginMethod := authpb.AuthService_StartLogin_FullMethodName
	if svc := authpb.AuthService_ServiceDesc.ServiceName; !strings.HasPrefix(roleMethod, "/"+svc+"/") ||
		!strings.HasPrefix(loginMethod, "/"+svc+"/") {
		t.Fatalf("both methods must live on %s for this test to mean anything", svc)
	}

	if _, gated, classified := entitlemw.Classification(roleMethod); !classified || !gated {
		t.Fatalf("%s should be capability-gated (classified=%v gated=%v)", roleMethod, classified, gated)
	}
	if _, gated, classified := entitlemw.Classification(loginMethod); !classified || gated {
		t.Fatalf("%s must stay ungated on the same service (classified=%v gated=%v)", loginMethod, classified, gated)
	}
}
