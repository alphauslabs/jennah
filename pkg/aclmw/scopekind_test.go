package aclmw

import (
	"context"
	"errors"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/authz"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes task 4.6: the governing namespace comes from the scope's KIND.
//
// An agent workspace and a subject scope share one identifier space and arrive in
// the same request field, so neither the request's shape nor the route can say
// which namespace applies. Only the kind can, which is why it is resolved rather
// than inferred, and why an unresolvable kind is never defaulted.

// kinds builds a resolver from a fixed map of scope id to namespace. An id absent
// from the map does not resolve.
func kinds(m map[string]authz.Namespace) ScopeKindResolver {
	return func(_ context.Context, _, scopeID string) (authz.Namespace, error) {
		ns, ok := m[scopeID]
		if !ok {
			return "", ErrScopeNotFound
		}
		return ns, nil
	}
}

// subjectGrant is a principal with reach ONLY in the subject namespace.
func subjectGrant(sels ...string) *authz.Grant {
	set, err := authz.ParseSelectorSet(authz.NamespaceSubject, sels)
	if err != nil {
		panic(err)
	}
	return &authz.Grant{
		Permissions: authz.NewSet(authz.AgentMemoryRead, authz.AgentMemoryWrite),
		Selectors:   authz.NewSelectorGrants(map[authz.Namespace]authz.SelectorSet{authz.NamespaceSubject: set}),
	}
}

// A subject scope is authorized through the SUBJECT namespace, so a caller holding
// only subject reach may touch it.
func TestSubjectScopeIsGovernedBySubjectReach(t *testing.T) {
	r := kinds(map[string]authz.Namespace{"subj.alice": authz.NamespaceSubject})
	ran, err := invokeKinds(t, r, member(), subjectGrant("subj.*"),
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "subj.alice"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run for a caller with subject reach", ran, err)
	}
}

// THE CENTRAL ONE. Blanket agent reach must not open a subject scope. Before the
// kind decided the namespace, an id in this field was matched against agent
// selectors, so every existing role holding "*" would have reached every person's
// memory the moment subject scopes existed.
func TestBlanketAgentReachCannotTouchASubjectScope(t *testing.T) {
	r := kinds(map[string]authz.Namespace{"subj.alice": authz.NamespaceSubject})
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), string(authz.BlanketSelector))
	ran, err := invokeKinds(t, r, member(), g,
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "subj.alice"})
	if ran {
		t.Fatal("blanket AGENT reach opened a subject scope")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

// And the reverse: subject reach confers nothing over an agent workspace, so a
// namespace cannot be widened by pointing it at the other kind.
func TestSubjectReachCannotTouchAnAgentWorkspace(t *testing.T) {
	r := kinds(map[string]authz.Namespace{"bot-09": authz.NamespaceAgent})
	ran, err := invokeKinds(t, r, member(), subjectGrant(string(authz.BlanketSelector)),
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "bot-09"})
	if ran {
		t.Fatal("blanket SUBJECT reach opened an agent workspace")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

// A FAILURE to resolve the kind is not an absence. Defaulting to the agent
// namespace here would authorize a subject scope through the caller's agent
// selectors, which is exactly what independent namespaces exist to prevent, so the
// request is refused instead.
func TestUnresolvableKindIsRefusedNotDefaulted(t *testing.T) {
	boom := errors.New("control plane unavailable")
	r := func(context.Context, string, string) (authz.Namespace, error) { return "", boom }
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), string(authz.BlanketSelector))
	ran, err := invokeKinds(t, r, member(), g,
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "subj.alice"})
	if ran {
		t.Fatal("the handler ran although the governing namespace was unknown")
	}
	if status.Code(err) != codes.Internal {
		t.Fatalf("err = %v, want Internal", err)
	}
}

// A scope that does not EXIST is a different case from one whose kind could not be
// read, and gets different treatment: it passes through so the handler reports NOT
// FOUND, which is what an unknown id has always returned. Turning it into a
// permission error would tell a caller their own just-created scope was forbidden
// rather than absent, and the handler resolves the scope itself before touching
// anything, so nothing is reachable this way.
func TestUnknownScopeDefersToTheHandlersNotFound(t *testing.T) {
	r := kinds(map[string]authz.Namespace{}) // nothing resolves
	g := grantWith(authz.NewSet(authz.AgentMemoryRead), "support.*")
	ran, err := invokeKinds(t, r, member(), g,
		agentpb.MemoryService_QueryMemory_FullMethodName,
		&agentpb.QueryMemoryRequest{ScopeId: "no-such-scope"})
	if err != nil || !ran {
		t.Fatalf("ran=%v err=%v, want the handler to run and report not-found itself", ran, err)
	}
}

// The dataset namespace is unaffected by any of this: it is shape-triggered, it is
// checked independently, and a request naming both must satisfy both.
func TestDatasetReachIsStillCheckedIndependently(t *testing.T) {
	r := kinds(map[string]authz.Namespace{"subj.alice": authz.NamespaceSubject})
	// Subject reach only, against a request that names a dataset.
	ran, err := invokeKinds(t, r, member(), subjectGrant(string(authz.BlanketSelector)),
		datastoreQueryMethod, &datasetOnlyRequest{datasetID: "ds-1"})
	if ran {
		t.Fatal("a caller with only subject reach touched a dataset")
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("err = %v, want NotFound", err)
	}
}

// datasetOnlyRequest is a request naming a dataset and no scope, so the two
// branches of the interceptor can be exercised apart from one another.
type datasetOnlyRequest struct{ datasetID string }

func (r *datasetOnlyRequest) GetDatasetId() string { return r.datasetID }

const datastoreQueryMethod = "/jennahapi.datastore.v1.DataService/QueryData"

// The CREATE carve-out, which is what lets every refusal the selector check builds
// collapse to a not-found without first establishing whether the resource exists.
//
// The carve-out is by METHOD (HandlerEnforced), so the interceptor never reaches its
// check for a creation, and existence cannot influence the answer. This asserts that
// directly, because the safety of the whole collapse rests on it: were creates exempted
// by "the identifier did not resolve" instead, a create naming an id already in use
// would fall through to the check and be answered "not found", which is incoherent for a
// creation and would take away the refusal a caller acts on to learn a grant is missing.
//
// It is also what makes exempting creates disclose NOTHING: a create refused for reach
// answers the same whether the identifier is taken or free, so there is nothing to
// compare, and the create verb cannot be used as a probe.
func TestCreateIsExemptWhetherOrNotTheIDResolves(t *testing.T) {
	g := grantWith(authz.NewSet(authz.AgentAgentsCreate)) // holds the permission, NO selectors
	for _, tc := range []struct {
		name    string
		resolve ScopeKindResolver
	}{
		{
			name:    "the id is already in use",
			resolve: kinds(map[string]authz.Namespace{"taken.id": authz.NamespaceSubject}),
		},
		{
			name:    "the id is free",
			resolve: kinds(map[string]authz.Namespace{}),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ran, err := invokeKinds(t, tc.resolve, member(), g,
				agentpb.ScopeService_CreateScope_FullMethodName,
				&agentpb.CreateScopeRequest{ScopeId: "taken.id"})
			// Identical treatment in both: through to the handler, which owns the create's
			// own reach check and answers PermissionDenied naming the namespace.
			if !ran {
				t.Fatalf("the interceptor gated CreateScope (err=%v); its check belongs in the "+
					"handler, and gating it here would answer a creation with a not-found", err)
			}
			if err != nil {
				t.Fatalf("err = %v, want the request passed through untouched", err)
			}
		})
	}
}
