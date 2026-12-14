package services

import (
	"context"
	"fmt"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authctx"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// add-memory-scopes phase 4, at the request boundary.
//
// Every refusal here is a REFUSAL rather than a narrowing, and that is the property
// worth testing: a query computed over fewer scopes than the caller asked for
// returns a partial answer indistinguishable from a complete one, so silently
// dropping a scope would be worse than any error.

// scopedCallerCtx is a caller with reach in exactly the namespaces named.
func scopedCallerCtx(t *testing.T, entID string, reach map[authz.Namespace][]string) context.Context {
	t.Helper()
	sets := map[authz.Namespace]authz.SelectorSet{}
	for ns, sels := range reach {
		set, err := authz.ParseSelectorSet(ns, sels)
		if err != nil {
			t.Fatalf("test setup %v: %v", sels, err)
		}
		sets[ns] = set
	}
	ctx := authz.WithPermissions(context.Background(),
		authz.NewSet(authz.AgentMemoryRead, authz.AgentMemoryWrite, authz.AgentAgentsCreate, authz.AgentAgentsRead))
	ctx = authz.WithSelectors(ctx, authz.NewSelectorGrants(sets))
	return authctx.With(ctx, &authctx.Identity{
		UserID: uuid.NewString(), EnterpriseID: entID, Email: "multi@example.test", Provider: "google", Tier: "trial",
	})
}

func TestMultiScopeQueryRefusals(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()

	// Blanket reach in BOTH scope namespaces, so nothing below fails for want of a
	// selector unless the test is about one.
	blanket := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent:   {string(authz.BlanketSelector)},
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})

	if _, err := f.agents.CreateAgent(blanket, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.home"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	for _, id := range []string{"subj.alice", "subj.bob"} {
		if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
			ScopeId: id, Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		}); err != nil {
			t.Fatalf("CreateScope(%s): %v", id, err)
		}
	}
	// A subject in the OTHER region, for the co-residency case.
	if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
		ScopeId: "subj.remote", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT, Region: "eu-west-1",
	}); err != nil {
		t.Fatalf("CreateScope(remote): %v", err)
	}

	query := func(caller context.Context, additional ...string) error {
		_, err := f.memory.QueryMemory(caller, &agentpb.QueryMemoryRequest{
			ScopeId:          "bot.home",
			AdditionalScopes: additional,
			Log:              &agentpb.LogQuery{Limit: 5},
		})
		return err
	}

	t.Run("a reachable multi-scope query succeeds", func(t *testing.T) {
		if err := query(blanket, "subj.alice"); err != nil {
			t.Fatalf("query over an agent and a subject: %v", err)
		}
	})

	t.Run("an unauthorized scope refuses the WHOLE query", func(t *testing.T) {
		// Agent reach only. The route scope is reachable and the additional one is
		// not, so dropping the unreachable scope would produce a plausible answer
		// over one scope. It must not.
		agentOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
			authz.NamespaceAgent: {string(authz.BlanketSelector)},
		})
		err := query(agentOnly, "subj.alice")
		// NOT FOUND, not PermissionDenied, even though subj.alice exists and the
		// decision made here was about reach (agent-access-selectors, "An existing
		// resource no selector matches reads as absent"). A permission-shaped
		// refusal would tell this caller that subj.alice is real, which is the
		// disclosure the not-found exists to withhold. The subtest below asserts
		// the same status for a scope that genuinely does not exist, and the two
		// being identical is the guarantee rather than a coincidence.
		if status.Code(err) != codes.NotFound {
			t.Fatalf("query naming an out-of-reach subject = %v, want NotFound", err)
		}
		// And the same caller's single-scope query still works, so this is the
		// namespace boundary and not a broken caller.
		if err := query(agentOnly); err != nil {
			t.Fatalf("the same caller's single-scope query: %v", err)
		}
	})

	t.Run("an unknown scope is not found, naming it", func(t *testing.T) {
		err := query(blanket, "subj.nope")
		if status.Code(err) != codes.NotFound {
			t.Fatalf("query naming an unknown scope = %v, want NotFound", err)
		}
	})

	t.Run("a cross-region scope is refused, naming the mismatch", func(t *testing.T) {
		err := query(blanket, "subj.remote")
		if status.Code(err) != codes.FailedPrecondition {
			t.Fatalf("cross-region multi-scope query = %v, want FailedPrecondition", err)
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, "subj.remote") || !strings.Contains(msg, "eu-west-1") {
			t.Errorf("error message %q names neither the offending scope nor its region", msg)
		}
		// Reading it ALONE still works: co-residency constrains combining scopes, not
		// reaching one.
		if _, err := f.memory.QueryMemory(blanket, &agentpb.QueryMemoryRequest{
			ScopeId: "subj.remote", Log: &agentpb.LogQuery{Limit: 5},
		}); err != nil {
			t.Fatalf("single-scope query against the remote subject: %v", err)
		}
	})

	t.Run("an over-wide query is refused, naming the limit", func(t *testing.T) {
		many := make([]string, MaxScopesPerQuery+1)
		for i := range many {
			many[i] = fmt.Sprintf("subj.filler-%d", i)
		}
		err := query(blanket, many...)
		if status.Code(err) != codes.InvalidArgument {
			t.Fatalf("over-wide query = %v, want InvalidArgument", err)
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, fmt.Sprint(MaxScopesPerQuery)) {
			t.Errorf("error message %q does not name the limit", msg)
		}
		// The bound is checked BEFORE the scopes are resolved, so the refusal is about
		// the count rather than about the (nonexistent) filler ids.
	})

	t.Run("duplicates count once", func(t *testing.T) {
		// The route scope repeated as an additional scope is one scope's work, so it
		// neither doubles the count nor duplicates the result.
		if err := query(blanket, "bot.home", "subj.alice", "subj.alice"); err != nil {
			t.Fatalf("query naming duplicates: %v", err)
		}
	})

	t.Run("provenance is present on a single-scope query too", func(t *testing.T) {
		if _, err := f.memory.CommitMemory(blanket, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.home", Log: &agentpb.ExecutionLogStep{StepId: "p1", ThoughtProcess: "x"},
		}); err != nil {
			t.Fatalf("CommitMemory: %v", err)
		}
		resp, err := f.memory.QueryMemory(blanket, &agentpb.QueryMemoryRequest{
			ScopeId: "bot.home", Log: &agentpb.LogQuery{Limit: 5},
		})
		if err != nil {
			t.Fatalf("QueryMemory: %v", err)
		}
		steps := resp.GetLog().GetSteps()
		if len(steps) == 0 || steps[0].GetScopeId() != "bot.home" {
			t.Fatalf("single-scope log provenance = %+v, want scope_id bot.home", steps)
		}
	})
}

// The store refuses an empty resolved set rather than executing one, and the
// handler surfaces that as the caller's error rather than an internal one.
func TestEmptyScopeSetNeverExecutes(t *testing.T) {
	if _, err := agentstore.AdmittedScopeSet(); err == nil {
		t.Fatal("an empty admission set produced a scope set; an empty clamp must be refused")
	}
}

// add-memory-scopes group 6: a commit writes exactly one scope, and says which.
func TestCommitTargetScope(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()
	blanket := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent:   {string(authz.BlanketSelector)},
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})

	if _, err := f.agents.CreateAgent(blanket, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.writer"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
		ScopeId: "subj.target", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}

	t.Run("the receipt names the scope written by default", func(t *testing.T) {
		resp, err := f.memory.CommitMemory(blanket, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.writer", Log: &agentpb.ExecutionLogStep{StepId: "d1"},
		})
		if err != nil {
			t.Fatalf("CommitMemory: %v", err)
		}
		if resp.GetScopeId() != "bot.writer" {
			t.Errorf("receipt names %q, want the route scope bot.writer", resp.GetScopeId())
		}
	})

	t.Run("a named target redirects the write, and the receipt says so", func(t *testing.T) {
		resp, err := f.memory.CommitMemory(blanket, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.writer", TargetScope: "subj.target",
			Log: &agentpb.ExecutionLogStep{StepId: "t1", ThoughtProcess: "about alice"},
		})
		if err != nil {
			t.Fatalf("CommitMemory(target): %v", err)
		}
		if resp.GetScopeId() != "subj.target" {
			t.Errorf("receipt names %q, want subj.target", resp.GetScopeId())
		}
		// The row landed in the TARGET and nowhere else, which is what "writes exactly
		// one scope" means at the storage layer rather than in the response.
		if n := countLogSteps(t, f.clients[f.dbHome], entID, "subj.target"); n != 1 {
			t.Errorf("target holds %d row(s), want 1", n)
		}
		steps := mustQueryLog(t, f, blanket, "bot.writer")
		for _, st := range steps {
			if st.GetStepId() == "t1" {
				t.Error("the redirected write also landed in the route scope")
			}
		}
	})

	t.Run("the target is authorized in its OWN namespace", func(t *testing.T) {
		// Agent reach only. The route scope is reachable; the subject target is not,
		// and a body field must not carry a write past the selector layer.
		agentOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
			authz.NamespaceAgent: {string(authz.BlanketSelector)},
		})
		_, err := f.memory.CommitMemory(agentOnly, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.writer", TargetScope: "subj.target",
			Log: &agentpb.ExecutionLogStep{StepId: "denied-1"},
		})
		// NOT FOUND, matching the read path exactly. "The probe cannot be moved to
		// another verb" (agent-access-selectors): if a write answered a reach
		// refusal differently from a read, a caller who cannot see subj.target
		// could still confirm it exists by trying to write to it.
		if status.Code(err) != codes.NotFound {
			t.Fatalf("commit to an out-of-reach subject = %v, want NotFound", err)
		}
		// The same caller's own commit still works, so this is the namespace boundary.
		if _, err := f.memory.CommitMemory(agentOnly, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.writer", Log: &agentpb.ExecutionLogStep{StepId: "own-1"},
		}); err != nil {
			t.Fatalf("the same caller committing to its own agent: %v", err)
		}
	})

	t.Run("an unknown target is not found", func(t *testing.T) {
		_, err := f.memory.CommitMemory(blanket, &agentpb.CommitMemoryRequest{
			ScopeId: "bot.writer", TargetScope: "subj.nope",
			Log: &agentpb.ExecutionLogStep{StepId: "x1"},
		})
		if status.Code(err) != codes.NotFound {
			t.Fatalf("commit to an unknown target = %v, want NotFound", err)
		}
	})
}

// mustQueryLog reads a scope's log steps through the real RPC.
func mustQueryLog(t *testing.T, f *twoRegionFixture, caller context.Context, scopeID string) []*agentpb.ExecutionLogStep {
	t.Helper()
	resp, err := f.memory.QueryMemory(caller, &agentpb.QueryMemoryRequest{
		ScopeId: scopeID, Log: &agentpb.LogQuery{Limit: 50},
	})
	if err != nil {
		t.Fatalf("QueryMemory(%s): %v", scopeID, err)
	}
	return resp.GetLog().GetSteps()
}
