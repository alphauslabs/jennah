package aclmw

import (
	"context"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	platformpb "github.com/alphauslabs/jennah-sdk-go/jennah/platform/v1"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// invoke runs the interceptor with the given identity, attached grant, and request,
// reporting whether the handler ran and the returned error. attach mirrors what
// authorizemw does before this interceptor sees the call.
func invoke(t *testing.T, id *authctx.Identity, grant *authz.Grant, method string, req any) (ran bool, err error) {
	t.Helper()
	return invokeKinds(t, nil, id, grant, method, req)
}

// invokeKinds is invoke with an explicit scope-kind resolver, for the tests that
// exercise the namespace decision. A nil resolver is the pre-subject behavior:
// every scope is governed by the agent namespace.
func invokeKinds(t *testing.T, resolve ScopeKindResolver, id *authctx.Identity, grant *authz.Grant, method string, req any) (ran bool, err error) {
	t.Helper()
	ctx := context.Background()
	if id != nil {
		ctx = authctx.With(ctx, id)
	}
	if grant != nil {
		ctx = authz.WithPermissions(ctx, grant.Permissions)
		ctx = authz.WithSelectors(ctx, grant.Selectors)
	}
	_, err = UnaryInterceptor(resolve)(ctx, req, &grpc.UnaryServerInfo{FullMethod: method}, func(context.Context, any) (any, error) {
		ran = true
		return nil, nil
	})
	return ran, err
}

func grantWith(perms authz.PermissionSet, sels ...string) *authz.Grant {
	set, err := authz.ParseSelectorSet(authz.NamespaceAgent, sels)
	if err != nil {
		panic(err)
	}
	return &authz.Grant{Permissions: perms, Selectors: authz.AgentGrants(set)}
}

func member() *authctx.Identity { return &authctx.Identity{UserID: "u", EnterpriseID: "e"} }

// A matching selector lets the call through.
func TestMatchingSelectorAllows(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")
	ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "support.tier1.bot-01"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run", ran, err)
	}
}

// The whole point of the change: a caller holding the permission but no covering
// selector is refused, and the handler never runs.
func TestNonMatchingSelectorDenies(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryWrite), "support.*")
	ran, err := invoke(t, member(), g, agentpb.MemoryService_CommitMemory_FullMethodName,
		&agentpb.CommitMemoryRequest{AgentInstanceId: "finance.ledger"})
	if ran {
		t.Error("the handler ran despite no matching selector; nothing may be written")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound: a reach refusal must read as the resource's own not-found", err)
	}
}

// An empty selector set — what a freshly accepted member holds — reaches no agent.
func TestEmptySelectorSetDeniesEverything(t *testing.T) {
	g := &authz.Grant{Permissions: authz.NewSet(authz.AgentMemoryRead, authz.AgentAgentsRead)}
	for _, tc := range []struct {
		method string
		req    any
	}{
		{agentpb.AgentService_GetAgent_FullMethodName, &agentpb.GetAgentRequest{AgentInstanceId: "any.agent"}},
		{agentpb.AgentService_DeleteAgent_FullMethodName, &agentpb.DeleteAgentRequest{AgentInstanceId: "any.agent"}},
		{agentpb.MemoryService_InspectMemory_FullMethodName, &agentpb.InspectMemoryRequest{AgentInstanceId: "any.agent"}},
		{agentpb.MemoryService_SupersedeEdge_FullMethodName, &agentpb.SupersedeEdgeRequest{AgentInstanceId: "any.agent"}},
	} {
		ran, err := invoke(t, member(), g, tc.method, tc.req)
		if ran || status.Code(err) != codes.NotFound {
			t.Errorf("%s: ran=%v err=%v, want NotFound", tc.method, ran, err)
		}
	}
}

// The raw-prefix trap, at the interceptor level: "support.*" must not open
// "supportive-bot".
func TestSelectorMatchIsAnchoredAtTheInterceptor(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")
	for id, want := range map[string]codes.Code{
		"support":              codes.OK,
		"support.bot":          codes.OK,
		"support.tier1.bot-01": codes.OK,
		"supportive-bot":       codes.NotFound,
		"supportive.bot":       codes.NotFound,
		"acme.support.bot":     codes.NotFound,
	} {
		_, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
			&agentpb.QueryMemoryRequest{AgentInstanceId: id})
		if status.Code(err) != want {
			t.Errorf("agent %q: code = %v, want %v", id, status.Code(err), want)
		}
	}
}

// No permission exempts a caller from the selector check. root and admin reach every
// agent because their built-in selector set is the BLANKET selector, not because
// agent.access:manage waives the check — and that distinction is load-bearing: a
// delegate holding access:manage scoped to one subtree must not thereby reach the
// whole enterprise.
func TestNoPermissionBypassesTheSelectorCheck(t *testing.T) {
	// access:manage without reach: refused.
	scoped := grantWith(authz.NewSet(authz.AgentMemoryRead, authz.AgentAccessManage), "support.*")
	ran, err := invoke(t, member(), scoped, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "finance.ledger"})
	if ran || status.Code(err) != codes.NotFound {
		t.Fatalf("scoped access:manage holder: ran=%v err=%v, want NotFound outside their subtree", ran, err)
	}

	// The blanket set — what root and admin resolve to — reaches everything.
	blanket := grantWith(authz.NewSet(authz.AgentMemoryRead), string(authz.BlanketSelector))
	ran, err = invoke(t, member(), blanket, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "finance.ledger"})
	if err != nil || !ran {
		t.Fatalf("blanket selector: ran=%v err=%v, want the call to proceed", ran, err)
	}
}

// An API key can never hold a management-class permission, so it can never take the
// bypass — even one minted by a root. Its reach is exactly its own selectors.
func TestAPIKeyNeverBypasses(t *testing.T) {
	keyID := &authctx.Identity{UserID: "creator", EnterpriseID: "e", ViaAPIKey: true}
	// A key's scopes are its permissions, and the management-class permission is
	// barred from them at creation; simulate the resolved grant of such a key.
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.tier1.bot-01")
	ran, err := invoke(t, keyID, g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "finance.ledger"})
	if ran || status.Code(err) != codes.NotFound {
		t.Fatalf("ran=%v err=%v, want NotFound for a key outside its selectors", ran, err)
	}
}

// A call with no identity is an authmw-allowlisted public method; it passes through
// exactly as it does in authorizemw.
func TestNoIdentityPassesThrough(t *testing.T) {
	ran, err := invoke(t, nil, nil, platformpb.PlatformService_ListLocations_FullMethodName, &platformpb.ListLocationsRequest{})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want pass-through", ran, err)
	}
}

// An authenticated call whose grant was never attached must be DENIED, not allowed:
// that state means authorizemw did not run, so nothing about the caller's agent
// reach has been established. A misconfigured chain must take the data plane down
// rather than open every agent to everyone.
func TestMissingResolvedSelectorsFailsClosed(t *testing.T) {
	ran, err := invoke(t, member(), nil, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "support.bot"})
	if ran {
		t.Error("the handler ran with no resolved selectors; enforcement is not fail-closed")
	}
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
}

// A request that names no agent has nothing to match; its own handler validation
// produces the error, so the interceptor must not swallow it as a denial.
func TestEmptyAgentIDDefersToTheHandler(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")
	ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to produce its own InvalidArgument", ran, err)
	}
}

// A method with no agent id at all (a listing) is not gated here — it filters in the
// query instead, which is what FilteredListings records.
func TestListingIsNotGatedHere(t *testing.T) {
	g := &authz.Grant{Permissions: authz.NewSet(authz.AgentAgentsRead)} // no selectors
	ran, err := invoke(t, member(), g, agentpb.AgentService_ListAgents_FullMethodName, &agentpb.ListAgentsRequest{})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want pass-through so the handler can filter", ran, err)
	}
}

// CreateAgent carries an agent id but checks coverage in its handler, because the
// agent does not exist yet.
func TestCreateAgentIsHandlerEnforced(t *testing.T) {
	g := &authz.Grant{Permissions: authz.NewSet(authz.AgentAgentsCreate)} // no selectors
	ran, err := invoke(t, member(), g, agentpb.AgentService_CreateAgent_FullMethodName,
		&agentpb.CreateAgentRequest{AgentInstanceId: "support.tier1.bot-09"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want pass-through to the handler's coverage check", ran, err)
	}
}

// --- Dataset namespace (add-app-datastore) ---
//
// The interceptor triggers on request SHAPE, so these use local stubs rather than
// generated messages: the datastore protos land with a later SDK bump, and the
// enforcement contract is the getter, not the concrete type. Wiring the real
// messages changes nothing here, which is the point of the shape trigger.

type datasetReq struct{ id string }

func (r *datasetReq) GetDatasetId() string { return r.id }

// A request naming resources in BOTH namespaces, to prove the checks compose.
type bothReq struct {
	agentID, datasetID string
}

func (r *bothReq) GetAgentInstanceId() string { return r.agentID }
func (r *bothReq) GetDatasetId() string       { return r.datasetID }

func grantIn(perms authz.PermissionSet, byNS map[authz.Namespace][]string) *authz.Grant {
	sets := map[authz.Namespace]authz.SelectorSet{}
	for ns, ss := range byNS {
		set, err := authz.ParseSelectorSet(ns, ss)
		if err != nil {
			panic(err)
		}
		sets[ns] = set
	}
	return &authz.Grant{Permissions: perms, Selectors: authz.NewSelectorGrants(sets)}
}

// The core namespace-isolation guarantee at the enforcement point: BLANKET agent
// reach opens no dataset. Without this, adding the dataset namespace would have
// silently handed the whole application datastore to every root-minted role and
// every pre-existing key.
func TestBlanketAgentReachDeniesDataset(t *testing.T) {
	g := grantIn(authz.NewSet(authz.DatastoreDataRead), map[authz.Namespace][]string{
		authz.NamespaceAgent: {string(authz.BlanketSelector)},
	})
	ran, err := invoke(t, member(), g, "/jennah.datastore.v1.DataService/QueryData", &datasetReq{id: "acme.prod"})
	if ran {
		t.Error("handler ran: blanket AGENT reach let a dataset call through")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}

// ...and the converse, so neither namespace is privileged over the other.
func TestBlanketDatasetReachDeniesAgent(t *testing.T) {
	g := grantIn(authz.NewSet(authz.AgentMemoryRead), map[authz.Namespace][]string{
		authz.NamespaceDataset: {string(authz.BlanketSelector)},
	})
	ran, err := invoke(t, member(), g, agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{AgentInstanceId: "support.bot"})
	if ran {
		t.Error("handler ran: blanket DATASET reach let an agent call through")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}

// A matching dataset selector allows, with the same grammar as the agent one
// (exact, subtree, blanket; segment-anchored).
func TestDatasetSelectorMatching(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selector string
		dataset  string
		want     bool
	}{
		{"exact hit", "acme.prod", "acme.prod", true},
		{"exact miss", "acme.prod", "acme.staging", false},
		{"subtree hit", "acme.*", "acme.prod", true},
		{"subtree covers its own prefix", "acme.*", "acme", true},
		{"subtree is segment-anchored", "acme.*", "acmecorp", false},
		{"blanket", "*", "anything.at.all", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := grantIn(authz.NewSet(authz.DatastoreDataRead), map[authz.Namespace][]string{
				authz.NamespaceDataset: {tc.selector},
			})
			ran, err := invoke(t, member(), g, "/jennah.datastore.v1.DataService/QueryData", &datasetReq{id: tc.dataset})
			if ran != tc.want {
				t.Fatalf("selector %q vs dataset %q: ran=%v want=%v (err=%v)", tc.selector, tc.dataset, ran, tc.want, err)
			}
			if !tc.want && status.Code(err) != codes.NotFound {
				t.Fatalf("got %v, want NotFound", err)
			}
		})
	}
}

// A request naming resources in both namespaces must satisfy BOTH checks. Reach in
// one never excuses a miss in the other.
func TestBothNamespacesMustPass(t *testing.T) {
	perms := authz.NewSet(authz.AgentMemoryRead, authz.DatastoreDataRead)
	for _, tc := range []struct {
		name             string
		agentSel, dsSel  string
		agentID, dataset string
		want             bool
	}{
		{"both match", "support.*", "acme.*", "support.bot", "acme.prod", true},
		{"agent misses", "finance.*", "acme.*", "support.bot", "acme.prod", false},
		{"dataset misses", "support.*", "other.*", "support.bot", "acme.prod", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := grantIn(perms, map[authz.Namespace][]string{
				authz.NamespaceAgent:   {tc.agentSel},
				authz.NamespaceDataset: {tc.dsSel},
			})
			ran, _ := invoke(t, member(), g, "/jennah.datastore.v1.DataService/QueryData",
				&bothReq{agentID: tc.agentID, datasetID: tc.dataset})
			if ran != tc.want {
				t.Fatalf("ran=%v want=%v", ran, tc.want)
			}
		})
	}
}

// An empty dataset selector set reaches no dataset even when the caller holds every
// datastore data-plane permission — the default-deny rule that lets the member
// bundle carry those permissions without widening anyone's reach.
func TestDatastorePermissionsWithoutSelectorReachNothing(t *testing.T) {
	g := grantIn(authz.NewSet(authz.DatastoreDataRead, authz.DatastoreDataWrite, authz.DatastoreSchemaManage), nil)
	ran, err := invoke(t, member(), g, "/jennah.datastore.v1.DataService/QueryData", &datasetReq{id: "acme.prod"})
	if ran {
		t.Error("handler ran for a caller with datastore permissions and no dataset selector")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want NotFound", err)
	}
}
