package services

import (
	"context"
	"strings"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fix-scope-namespace-admission: every admission of a named scope resolves the
// namespace from that scope's KIND, on every path, including the single-scope path
// each memory RPC takes when it names one scope and no other.
//
// The defect these were written against: the single-scope admission named the AGENT
// namespace unconditionally, so a caller holding only subject reach was refused on
// the very subject scope they were granted. The gateway admitted it by kind and the
// handler then denied it, which is a false denial no grant could fix.
//
// The property is tested over ALL FIVE RPCs and BOTH kinds, rather than over the
// call sites that were wrong when it was found: the original defect was one path out
// of five, and a sixth path added later must fail here too.

// probeEmbedding is a vector of the fixture's width, supplied so a supersession
// carries no managed-embedding request: the emulator cannot run ML.PREDICT, and the
// admission decision under test happens before either would matter.
func probeEmbedding() []float32 {
	v := make([]float32, 8)
	v[0] = 1
	return v
}

// probeInstant is the supersession boundary these probes need. The value is
// irrelevant to what they assert; only its presence is, since a missing boundary is
// refused before admission is reached.
func probeInstant() *timestamppb.Timestamp {
	return timestamppb.New(time.Date(2026, 8, 19, 0, 0, 0, 0, time.UTC))
}

// singleScopeCall is one memory RPC invoked with one scope and nothing else, so
// every one of them takes its single-scope admission path.
type singleScopeCall struct {
	name string
	call func(f *twoRegionFixture, caller context.Context, scopeID string) error
}

func singleScopeCalls() []singleScopeCall {
	return []singleScopeCall{
		{"QueryMemory", func(f *twoRegionFixture, c context.Context, id string) error {
			_, err := f.memory.QueryMemory(c, &agentpb.QueryMemoryRequest{
				ScopeId: id, Log: &agentpb.LogQuery{Limit: 5},
			})
			return err
		}},
		{"CommitMemory", func(f *twoRegionFixture, c context.Context, id string) error {
			_, err := f.memory.CommitMemory(c, &agentpb.CommitMemoryRequest{
				ScopeId: id, Log: &agentpb.ExecutionLogStep{StepId: "step-" + uuid.NewString(), ThoughtProcess: "x"},
			})
			return err
		}},
		{"InspectMemory", func(f *twoRegionFixture, c context.Context, id string) error {
			_, err := f.memory.InspectMemory(c, &agentpb.InspectMemoryRequest{
				ScopeId: id, Log: &agentpb.InspectLog{Limit: 5},
			})
			return err
		}},
		{"SupersedeChunk", func(f *twoRegionFixture, c context.Context, id string) error {
			_, err := f.memory.SupersedeChunk(c, &agentpb.SupersedeChunkRequest{
				ScopeId: id, PriorChunkId: "absent", NewChunk: &agentpb.VectorChunk{
					ChunkId: "replacement", RawContent: "x", Embedding: probeEmbedding(),
					ValidAt: probeInstant(),
				},
			})
			return err
		}},
		{"SupersedeEdge", func(f *twoRegionFixture, c context.Context, id string) error {
			_, err := f.memory.SupersedeEdge(c, &agentpb.SupersedeEdgeRequest{
				ScopeId: id, PriorEdgeId: "absent", NewEdge: &agentpb.GraphEdge{
					EdgeId: "replacement", SourceNodeId: "n1", TargetNodeId: "n2",
					RelationshipType: "KNOWS", ValidAt: probeInstant(),
				},
			})
			return err
		}},
	}
}

// TestSingleScopeAdmissionFollowsKind is the regression test proper: for each RPC,
// reach in the namespace the scope's kind selects admits the call, and reach in the
// other namespace does not.
//
// "Admits" is asserted as "not PermissionDenied" rather than as success, because
// three of these five fail afterwards for reasons that have nothing to do with
// authorization (superseding a row that is not there, on an emulator with no
// property graph). What is under test is the admission decision, and a permission
// error is the only outcome that can come from it.
func TestSingleScopeAdmissionFollowsKind(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()

	blanket := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent:   {string(authz.BlanketSelector)},
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})
	if _, err := f.agents.CreateAgent(blanket, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.one"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
		ScopeId: "subj.dana", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}

	// One namespace each, and blanket within it: the widest authority that namespace
	// can confer, so a refusal can only be the namespace boundary.
	subjectOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})
	agentOnly := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent: {string(authz.BlanketSelector)},
	})

	for _, rpc := range singleScopeCalls() {
		t.Run(rpc.name, func(t *testing.T) {
			// THE DEFECT. Subject reach reaches the subject scope it covers.
			if err := rpc.call(f, subjectOnly, "subj.dana"); status.Code(err) == codes.PermissionDenied {
				t.Errorf("subject reach on a subject scope = %v, want it admitted", err)
			}
			// The agent path is unchanged.
			if err := rpc.call(f, agentOnly, "bot.one"); status.Code(err) == codes.PermissionDenied {
				t.Errorf("agent reach on an agent workspace = %v, want it admitted", err)
			}
			// Independence, in both directions. Neither namespace's blanket reach
			// touches the other's scope.
			//
			// The refusal is NOT FOUND rather than PermissionDenied, and both
			// directions return the identical message, because a reach refusal must
			// be indistinguishable from an absence (agent-access-selectors, "An
			// existing resource no selector matches reads as absent"). Holding
			// blanket reach in one namespace must not become a way to enumerate the
			// other's scopes by reading which refusal comes back.
			if err := rpc.call(f, agentOnly, "subj.dana"); status.Code(err) != codes.NotFound {
				t.Errorf("agent reach on a subject scope = %v, want NotFound", err)
			}
			if err := rpc.call(f, subjectOnly, "bot.one"); status.Code(err) != codes.NotFound {
				t.Errorf("subject reach on an agent workspace = %v, want NotFound", err)
			}
		})
	}
}

// TestAdmissionRefusalNamesTheNamespace pins WHERE the namespace diagnostic
// survives and where it is withheld. Both halves are here on purpose: they are one
// rule with a boundary, and a test holding only one half reads as the whole rule.
//
// The diagnostic is genuinely useful — a subject-reach holder refused with the word
// "agent" goes and checks a selector set that could not have helped — so it survives
// on the refusals that disclose nothing about what exists: a CREATION, whose
// identifier names nothing yet, and a permission-class denial. It is withheld on a
// refusal that names an EXISTING resource, where "no SUBJECT selector matches" would
// announce that a subject scope by that id is there (agent-access-selectors, "A
// reach refusal SHALL NOT be distinguishable from an absence by the shape of the
// response").
//
// This test used to assert the naming on the withheld side. It was written before
// `fix-scope-existence-disclosure` and kept passing nowhere, because it is
// emulator-gated; re-pointing it rather than deleting it keeps the surviving half
// guarded, which is the half a developer acts on.
func TestAdmissionRefusalNamesTheNamespace(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()

	blanket := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent:   {string(authz.BlanketSelector)},
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})
	if _, err := f.agents.CreateAgent(blanket, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.two"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}
	if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
		ScopeId: "subj.erin", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}

	nothing := scopedCallerCtx(t, entID, map[authz.Namespace][]string{})

	// THE SURVIVING HALF. A creation refused for reach keeps PermissionDenied and
	// names the namespace, because the identifier named nothing that existed and
	// the caller needs to learn which grant is missing.
	t.Run("a creation refused for reach names the namespace", func(t *testing.T) {
		_, err := f.agents.CreateAgent(nothing, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.unreachable"})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("CreateAgent with no reach = %v, want PermissionDenied", err)
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, string(authz.NamespaceAgent)) {
			t.Errorf("CreateAgent refusal = %q, want it to name the %s namespace", msg, authz.NamespaceAgent)
		}

		_, err = f.scopes.CreateScope(nothing, &agentpb.CreateScopeRequest{
			ScopeId: "subj.unreachable", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
		})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("CreateScope with no reach = %v, want PermissionDenied", err)
		}
		if msg := status.Convert(err).Message(); !strings.Contains(msg, string(authz.NamespaceSubject)) {
			t.Errorf("CreateScope refusal = %q, want it to name the %s namespace", msg, authz.NamespaceSubject)
		}
	})

	// THE WITHHELD HALF. A reach refusal naming an EXISTING scope must not let the
	// caller tell which namespace decided, and the assertion is EQUALITY rather than
	// the absence of a word: `ResourceFamily` is not the selector namespace
	// (`internal/authz/refusal.go`), and this path words both kinds as "agent", so
	// looking for the absence of "agent" would fail on wording that discloses
	// nothing. Two different scopes in two different namespaces producing the
	// byte-identical refusal is the property that actually matters.
	//
	// The complementary unit test is `authz.TestReachRefusalCarriesNoNamespace`,
	// which checks the message mentions no "subject"/"selector"/"reach". This is the
	// half it cannot reach: two real scopes through the real handler.
	t.Run("a reach refusal on an existing scope discloses no namespace", func(t *testing.T) {
		refusals := map[string]string{}
		for _, scope := range []string{"subj.erin", "bot.two"} {
			_, err := f.memory.QueryMemory(nothing, &agentpb.QueryMemoryRequest{
				ScopeId: scope, Log: &agentpb.LogQuery{Limit: 5},
			})
			if status.Code(err) != codes.NotFound {
				t.Fatalf("QueryMemory(%s) with no reach = %v, want NotFound", scope, err)
			}
			refusals[scope] = status.Convert(err).Message()
		}
		if refusals["subj.erin"] != refusals["bot.two"] {
			t.Errorf("the refusals differ by namespace: subject=%q agent=%q — a caller could tell a "+
				"subject scope they cannot see from an agent one",
				refusals["subj.erin"], refusals["bot.two"])
		}
		// And neither names the namespace that decided.
		if msg := refusals["subj.erin"]; strings.Contains(msg, string(authz.NamespaceSubject)) {
			t.Errorf("the refusal for an out-of-reach SUBJECT scope says %q, which announces that a "+
				"subject scope by that id exists", msg)
		}
	})
}

// TestHandlerAdmissionAgreesWithTheGateway verifies the handler's re-check refuses
// only what the gateway would refuse.
//
// The handler admits a second time on purpose: the scope set the store clamps to is
// constructible only from an admission, so the value carries its own authorization
// rather than being trusted to have had some. That is worth having only while the
// second decision is the SAME decision: one made in another namespace does not
// double-check the first, it overrules it.
func TestHandlerAdmissionAgreesWithTheGateway(t *testing.T) {
	ctx := context.Background()
	f := newTwoRegionFixture(t, ctx)
	entID := uuid.NewString()

	blanket := scopedCallerCtx(t, entID, map[authz.Namespace][]string{
		authz.NamespaceAgent:   {string(authz.BlanketSelector)},
		authz.NamespaceSubject: {string(authz.BlanketSelector)},
	})
	if _, err := f.scopes.CreateScope(blanket, &agentpb.CreateScopeRequest{
		ScopeId: "subj.frank", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}); err != nil {
		t.Fatalf("CreateScope: %v", err)
	}
	if _, err := f.agents.CreateAgent(blanket, &agentpb.CreateAgentRequest{AgentInstanceId: "bot.three"}); err != nil {
		t.Fatalf("CreateAgent: %v", err)
	}

	// The gateway's decision, made the way aclmw makes it: resolve the kind through
	// the store's own mapping, then match the caller's set for that namespace. The
	// handler must reach the same verdict for the same caller.
	for _, scope := range []string{"subj.frank", "bot.three"} {
		ns, err := f.memory.appdata.AgentStore.ScopeNamespace(ctx, entID, scope)
		if err != nil {
			t.Fatalf("ScopeNamespace(%s): %v", scope, err)
		}
		caller := scopedCallerCtx(t, entID, map[authz.Namespace][]string{ns: {string(authz.BlanketSelector)}})
		if _, err := f.memory.QueryMemory(caller, &agentpb.QueryMemoryRequest{
			ScopeId: scope, Log: &agentpb.LogQuery{Limit: 5},
		}); status.Code(err) == codes.PermissionDenied {
			t.Errorf("%s: gateway admits in %s but the handler refused: %v", scope, ns, err)
		}
	}
}

// TestScopeNamespaceOfAgreesWithTheStore verifies the handler's row-level mapping and
// the store's id-level one answer the same thing, including for a row written before
// the kind column existed.
//
// Two mappings exist because they take different inputs: the store resolves an id
// (what aclmw has), the handler maps a row it already read (what a handler has, so it
// need not read again). They are only safe as two if they cannot disagree, and an
// unset kind is where a disagreement would hide: it reads as `agent`, because nothing
// but a workspace could have been created before the kind existed.
func TestScopeNamespaceOfAgreesWithTheStore(t *testing.T) {
	for _, tc := range []struct {
		kind string
		want authz.Namespace
	}{
		{agentstore.ScopeKindSubject, authz.NamespaceSubject},
		{agentstore.ScopeKindAgent, authz.NamespaceAgent},
		{"", authz.NamespaceAgent}, // predates the column
	} {
		if got := scopeNamespaceOf(&agentstore.Agent{Kind: tc.kind}); got != tc.want {
			t.Errorf("scopeNamespaceOf(kind=%q) = %s, want %s", tc.kind, got, tc.want)
		}
	}
}
