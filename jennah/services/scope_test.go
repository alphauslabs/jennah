package services

import (
	"context"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes task 2.5: the general scope lifecycle surface.
//
// What these pin is the pair of properties that make the two surfaces coherent
// together: the scope surface reaches BOTH kinds, and creating a scope through it
// is the same spawn the agent surface performs, sharing one identifier space and
// one set of validations rather than a parallel implementation.

func TestScopeSurfaceCreatesBothKinds(t *testing.T) {
	ctx := context.Background()
	svc, agentSvc, _ := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	subj, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "subj-alice", ScopeName: "Alice", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	})
	if err != nil {
		t.Fatalf("CreateScope(subject): %v", err)
	}
	if got := subj.GetScope().GetKind(); got != agentpb.ScopeKind_SCOPE_KIND_SUBJECT {
		t.Errorf("created kind = %v, want SUBJECT", got)
	}
	if subj.GetScope().GetRegion() == "" {
		t.Error("a subject scope came back with no region; the pin is chosen at creation like an agent's")
	}

	if _, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "bot-one", Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT,
	}); err != nil {
		t.Fatalf("CreateScope(agent): %v", err)
	}

	t.Run("get reaches either kind", func(t *testing.T) {
		for _, id := range []string{"subj-alice", "bot-one"} {
			resp, err := svc.GetScope(caller, &agentpb.GetScopeRequest{ScopeId: id})
			if err != nil {
				t.Fatalf("GetScope(%s): %v", id, err)
			}
			if resp.GetScope().GetScopeId() != id {
				t.Fatalf("resolved %q, want %q", resp.GetScope().GetScopeId(), id)
			}
		}
	})

	t.Run("an agent-kind scope is reachable through the agent surface too", func(t *testing.T) {
		// The two surfaces are one store: a scope created as agent-kind here is the
		// same row CreateAgent would have written, so the agent view resolves it.
		if _, err := agentSvc.GetAgent(caller, &agentpb.GetAgentRequest{AgentInstanceId: "bot-one"}); err != nil {
			t.Fatalf("GetAgent on an agent-kind scope created via ScopeService: %v", err)
		}
		// And the subject scope is still invisible there.
		if _, err := agentSvc.GetAgent(caller, &agentpb.GetAgentRequest{AgentInstanceId: "subj-alice"}); status.Code(err) != codes.NotFound {
			t.Fatalf("GetAgent(subject) = %v, want NotFound", err)
		}
	})

	t.Run("listing filters by kind and reports it", func(t *testing.T) {
		all, err := svc.ListScopes(caller, &agentpb.ListScopesRequest{PageSize: 50})
		if err != nil {
			t.Fatalf("ListScopes(unfiltered): %v", err)
		}
		if len(all.GetScopes()) != 2 {
			t.Fatalf("unfiltered listing returned %d, want both kinds", len(all.GetScopes()))
		}
		subjects, err := svc.ListScopes(caller, &agentpb.ListScopesRequest{
			PageSize: 50, Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		})
		if err != nil {
			t.Fatalf("ListScopes(subject): %v", err)
		}
		if len(subjects.GetScopes()) != 1 || subjects.GetScopes()[0].GetScopeId() != "subj-alice" {
			t.Fatalf("subject listing = %v, want exactly subj-alice", subjects.GetScopes())
		}
		if subjects.GetScopes()[0].GetKind() != agentpb.ScopeKind_SCOPE_KIND_SUBJECT {
			t.Error("a listed scope did not report its kind; a client must not infer it from the id")
		}
	})

	t.Run("delete erases either kind and returns a receipt", func(t *testing.T) {
		resp, err := svc.DeleteScope(caller, &agentpb.DeleteScopeRequest{ScopeId: "subj-alice"})
		if err != nil {
			t.Fatalf("DeleteScope(subject): %v", err)
		}
		if resp.GetDeletedAt() == nil {
			t.Error("the erasure receipt carried no commit timestamp")
		}
		if _, err := svc.GetScope(caller, &agentpb.GetScopeRequest{ScopeId: "subj-alice"}); status.Code(err) != codes.NotFound {
			t.Fatalf("GetScope after delete = %v, want NotFound", err)
		}
	})
}

// The kind is an explicit input, never inferred. Unspecified is refused rather than
// defaulted to agent, because kind selects the authorization regime the scope lives
// under for the rest of its life.
func TestCreateScopeRequiresAnExplicitKind(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newScopeServiceForKind(t, ctx)
	caller := callerCtx(t, uuid.NewString())

	_, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{ScopeId: "no-kind"})
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateScope with no kind = %v, want InvalidArgument", err)
	}
}

// One identifier space across both kinds and across both surfaces: the conflict is
// decided by the data-plane primary key, so it does not matter which surface or
// which kind got there first.
func TestScopeAndAgentShareOneIdentifierSpace(t *testing.T) {
	ctx := context.Background()
	svc, agentSvc, _ := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	if _, err := agentSvc.CreateAgent(caller, &agentpb.CreateAgentRequest{AgentInstanceId: "contested"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	_, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "contested", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	})
	if status.Code(err) != codes.AlreadyExists {
		t.Fatalf("creating a subject over a live agent id = %v, want AlreadyExists", err)
	}

	// And the reverse, so the refusal is not an artifact of which surface ran first.
	if _, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{
		ScopeId: "spoken-for", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}); err != nil {
		t.Fatalf("CreateScope(subject): %v", err)
	}
	if _, err := agentSvc.CreateAgent(caller, &agentpb.CreateAgentRequest{
		AgentInstanceId: "spoken-for",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("creating an agent over a live subject id = %v, want AlreadyExists", err)
	}
}

// The id charset is the selector grammar's, enforced by one validator for both
// surfaces: an id able to carry a selector metacharacter could be crafted to
// collide with a pattern and widen access.
func TestCreateScopeValidatesTheIdentifierCharset(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newScopeServiceForKind(t, ctx)
	caller := callerCtx(t, uuid.NewString())

	for _, bad := range []string{"support.*", "UPPER", "trailing.", "has/slash", ""} {
		_, err := svc.CreateScope(caller, &agentpb.CreateScopeRequest{
			ScopeId: bad, Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("CreateScope(%q) = %v, want InvalidArgument", bad, err)
		}
	}
}

// A scope row written before the kind existed reads as agent-kind through this
// surface too, so the general view describes a pre-kind workspace exactly as the
// agent view does.
func TestScopeSurfaceReportsPreKindRowsAsAgents(t *testing.T) {
	ctx := context.Background()
	svc, agentSvc, db := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()
	caller := callerCtx(t, entID)

	// Kind unset on the way in is an agent, which is the same value a row predating
	// the column resolves to.
	if err := agentSvc.appdata.AgentStore.InsertAgent(ctx, db, &agentstore.Agent{
		EnterpriseID: entID, AgentInstanceID: "legacy", AgentName: "legacy",
		Region: "us-east-1", Status: agentstore.StatusActive,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	resp, err := svc.GetScope(caller, &agentpb.GetScopeRequest{ScopeId: "legacy"})
	if err != nil {
		t.Fatalf("GetScope: %v", err)
	}
	if got := resp.GetScope().GetKind(); got != agentpb.ScopeKind_SCOPE_KIND_AGENT {
		t.Errorf("kind = %v, want AGENT", got)
	}
}

// Creating a scope checks reach in the namespace the REQUESTED KIND belongs to.
// This is the one place a request may decide the namespace: there is no stored kind
// to resolve yet, and the caller has just declared which regime the scope enters.
//
// It is also the last piece of phase 3's independence claim. Without it, blanket
// AGENT reach would create subject scopes, and the namespace separation would begin
// only after the scope existed.
func TestSubjectCreationNeedsSubjectReach(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newScopeServiceForKind(t, ctx)
	entID := uuid.NewString()

	agentOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent: {string(authz.BlanketSelector)},
	})
	_, err := svc.CreateScope(agentOnly, &agentpb.CreateScopeRequest{
		ScopeId: "subj.denied", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("blanket agent reach creating a subject = %v, want PermissionDenied", err)
	}
	// The same caller creates an AGENT-kind scope freely, so this is the namespace
	// boundary rather than a caller with no reach at all.
	if _, err := svc.CreateScope(agentOnly, &agentpb.CreateScopeRequest{
		ScopeId: "bot.allowed", Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT,
	}); err != nil {
		t.Fatalf("the same caller creating an agent scope: %v", err)
	}

	// And the mirror: subject reach alone does not create an agent workspace.
	subjectOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})
	if _, err := svc.CreateScope(subjectOnly, &agentpb.CreateScopeRequest{
		ScopeId: "bot.denied", Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("blanket subject reach creating an agent = %v, want PermissionDenied", err)
	}
}
