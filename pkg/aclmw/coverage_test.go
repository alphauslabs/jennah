package aclmw_test

// The completeness guarantee for the agent-selector layer, and the counterpart to
// authz's TestRegistryCoversEveryRegisteredMethod.
//
// The interceptor triggers on the SHAPE of the request (an agent_instance_id
// field), which means a new agent-scoped RPC is enforced the day it is added and
// there is no per-method table to forget. That closes the common hole but not all
// of it: a method that returns agent-scoped data WITHOUT naming one agent — a
// listing — cannot be gated with a yes/no and must filter instead. This guard is
// what forces every such method to be classified deliberately.
//
// It lives in an EXTERNAL test package so it can import jennah/subcmds and
// enumerate the descriptors the server actually registers, rather than a list
// someone remembered to write down.

import (
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/jennah/subcmds"
	"github.com/alphauslabs/jennah/pkg/aclmw"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestEveryScopedMethodIsEnforcedOrClassified(t *testing.T) {
	descs := subcmds.ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; the coverage guarantee would be vacuous")
	}
	// Run the whole guarantee once per namespace. A dataset-scoped listing is
	// refused for exactly the same reason an agent-scoped one is, and adding a
	// namespace to authz.Namespaces() extends the guard without touching this test.
	scopedByNS := map[authz.Namespace]int{}
	for _, ns := range authz.Namespaces() {
		idFields, ok := aclmw.ResourceIDFields[ns]
		if !ok || len(idFields) == 0 {
			t.Errorf("namespace %q has no request-shape trigger in ResourceIDFields, so nothing in it can be enforced", ns)
			continue
		}
		// NON-VACUITY. The classification case below only fires for a method on a
		// service this namespace declares, so a namespace declaring NO service asks
		// nothing of anything and passes. That pass is indistinguishable, in a green
		// run, from every candidate having been classified, and the second is the
		// guarantee. The subject namespace shipped in exactly that state: its
		// listing filtered by the wrong namespace's selectors and no guard objected,
		// because the guard had no candidates to object about.
		//
		// So a namespace that declares no service is an error, not a pass. Declaring
		// one is what makes its unscoped methods answerable, and the answer is a
		// deliberate FilteredListings or NoScopedData entry per method.
		if len(aclmw.ScopedAPIServices[ns]) == 0 {
			t.Errorf("namespace %q declares no service in ScopedAPIServices, so the guard has no candidate to "+
				"classify and passes vacuously; declare the services that can return %q data", ns, ns)
			continue
		}
		var classified int
		for _, d := range descs {
			sd, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(d.ServiceName))
			if err != nil {
				t.Errorf("service %s has no registered proto descriptor: %v", d.ServiceName, err)
				continue
			}
			svc, ok := sd.(protoreflect.ServiceDescriptor)
			if !ok {
				t.Errorf("%s resolved to a %T, not a service descriptor", d.ServiceName, sd)
				continue
			}
			methods := svc.Methods()
			for i := 0; i < methods.Len(); i++ {
				m := methods.Get(i)
				full := "/" + d.ServiceName + "/" + string(m.Name())
				// ANY of the namespace's id fields makes the method scoped: the agent
				// namespace carries one id under two field names (scope_id and its
				// deprecated alias), and a method using either is gated by the
				// interceptor.
				hasID := false
				for _, f := range idFields {
					if m.Input().Fields().ByName(protoreflect.Name(f)) != nil {
						hasID = true
						break
					}
				}
				filtered := aclmw.FilteredListings[ns][full]
				noData := aclmw.NoScopedData[ns][full]

				switch {
				case hasID:
					scopedByNS[ns]++
					// Enforced by the interceptor via the interface assertion, unless it is
					// deliberately handler-enforced (CreateAgent).
					if filtered {
						t.Errorf("%s names a %s AND is listed as a filtered listing; it should be gated, not filtered", full, ns)
					}
					if noData {
						t.Errorf("%s names a %s yet is listed as returning no %s data", full, ns, ns)
					}
				case aclmw.ScopedAPIServices[ns][d.ServiceName]:
					// No resource id, but on a service that can return this namespace's
					// data: it MUST be classified, or it could ship returning every
					// resource in the enterprise to a caller with no selectors.
					if !filtered && !noData {
						t.Errorf("%s carries none of %v and is neither a declared filtered listing nor declared "+
							"free of %s data; classify it, or it ships unfiltered", full, idFields, ns)
					}
					if filtered && noData {
						t.Errorf("%s is classified both as a filtered listing and as free of %s data", full, ns)
					}
					classified++
				}
				if aclmw.HandlerEnforced[full] && !hasID && aclmw.ScopedAPIServices[ns][d.ServiceName] {
					t.Errorf("%s is marked handler-enforced but carries none of %v, so there is nothing to enforce",
						full, idFields)
				}
			}
		}
		t.Logf("namespace %q: %d scoped method(s) enforced, %d method(s) classified", ns, scopedByNS[ns], classified)
	}
	// At least one namespace must actually be exercised, or the whole guarantee is
	// vacuous. Per-namespace emptiness is legitimate: the dataset namespace has no
	// served method until the datastore proto lands.
	total := 0
	for _, n := range scopedByNS {
		total += n
	}
	if total == 0 {
		t.Fatal("no scoped method found in any namespace; the guarantee is vacuous")
	}
}

// The classification maps must not name methods that no longer exist: a stale
// entry silently exempts nothing today but would exempt a future method that
// reuses the name.
func TestClassificationEntriesExist(t *testing.T) {
	served := map[string]bool{}
	for _, d := range subcmds.ServiceDescs() {
		for _, m := range d.Methods {
			served["/"+d.ServiceName+"/"+m.MethodName] = true
		}
	}
	check := func(name string, m map[string]bool) {
		for method := range m {
			if !served[method] {
				t.Errorf("%s names %q, which the server does not serve", name, method)
			}
		}
	}
	check("HandlerEnforced", aclmw.HandlerEnforced)
	for _, ns := range authz.Namespaces() {
		check("FilteredListings["+string(ns)+"]", aclmw.FilteredListings[ns])
		check("NoScopedData["+string(ns)+"]", aclmw.NoScopedData[ns])
	}
}

// A reach refusal has to be indistinguishable from the not-found for the same
// identifier, and that is a property of the WORDING as much as of the status: a generic
// message from the interceptor beside a specific one from the handler distinguishes
// exactly what the status stopped distinguishing. So every service that can return a
// namespace's data must say which resource family words its not-found.
//
// The runtime fallback is safe without this guard (an unclassified service still gets a
// not-found, just a generic one), which is precisely why the guard is needed: nothing
// would fail, and the leak would come back as a message mismatch nobody looked at.
func TestEveryScopedServiceHasAResourceFamily(t *testing.T) {
	checked := 0
	for _, ns := range authz.Namespaces() {
		for svc := range aclmw.ScopedAPIServices[ns] {
			fam, ok := aclmw.ResourceFamilyByService[svc]
			if !ok {
				t.Errorf("service %s can return %s data but has no entry in ResourceFamilyByService, so a reach "+
					"refusal on it would be worded generically while its handler's own not-found is specific", svc, ns)
				continue
			}
			if authz.NotFoundMessage(fam) == authz.NotFoundMessage(authz.ResourceFamily("")) {
				t.Errorf("service %s is classified as family %q, which has no wording of its own", svc, fam)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no scoped service classified; the guarantee is vacuous")
	}
	t.Logf("%d service/namespace pairing(s) have a resource family", checked)
}

// The creation carve-out is what lets every refusal the selector check produces collapse
// to a not-found without asking whether the resource exists. It rests on creation verbs
// never reaching that check, which is true because HandlerEnforced exempts them by
// METHOD.
//
// A new creation verb that nobody adds to that map would therefore be selector-enforced
// and would answer "not found" to a request to bring something into being: incoherent,
// and it would take away the refusal callers act on to learn a grant is missing. Nothing
// else fails in that case, so this is the guard that has to.
func TestEveryCreationVerbIsHandlerEnforced(t *testing.T) {
	descs := subcmds.ServiceDescs()
	if len(descs) == 0 {
		t.Fatal("no registered services to enumerate; the guarantee would be vacuous")
	}
	scoped := false
	for _, ns := range authz.Namespaces() {
		idFields := aclmw.ResourceIDFields[ns]
		for _, d := range descs {
			if !aclmw.ScopedAPIServices[ns][d.ServiceName] {
				continue
			}
			sd, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(d.ServiceName))
			if err != nil {
				continue // already reported by the coverage guard above
			}
			svc, ok := sd.(protoreflect.ServiceDescriptor)
			if !ok {
				continue
			}
			methods := svc.Methods()
			for i := 0; i < methods.Len(); i++ {
				m := methods.Get(i)
				name := string(m.Name())
				// A creation verb is recognized by name here ON PURPOSE, even though the
				// interceptor never infers it: this test's job is to catch the method whose
				// classification someone forgot, and it cannot ask the classification it is
				// checking. Naming is the only independent signal available.
				if !strings.HasPrefix(name, "Create") {
					continue
				}
				full := "/" + d.ServiceName + "/" + name
				namesResource := false
				for _, f := range idFields {
					if m.Input().Fields().ByName(protoreflect.Name(f)) != nil {
						namesResource = true
						break
					}
				}
				if !namesResource {
					continue // nothing for the selector check to trigger on
				}
				scoped = true
				if !aclmw.HandlerEnforced[full] {
					t.Errorf("%s creates a resource and names one, but is not in HandlerEnforced: the selector "+
						"check would refuse it as a not-found, which is incoherent for a creation and hides the "+
						"missing grant the caller needs to see", full)
				}
			}
		}
	}
	if !scoped {
		t.Fatal("no resource-naming creation verb found; the guarantee is vacuous")
	}
}
