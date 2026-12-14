package agentstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"github.com/alphauslabs/jennah/pkg/authz"
)

// add-memory-scopes phase 4: the set-valued clamp, in the store.
//
// Phase 1 built the machinery and proved it a no-op by never admitting more than
// one scope. This is where the array form is emitted for real, so what these pin is
// that widening the clamp widens exactly what it should: the union of the named
// scopes, ranked together, at one instant, with every row naming its origin, and
// nothing from a scope nobody named.

// seedScopeMemory writes one chunk and one log step into a scope.
func seedScopeMemory(t *testing.T, s *Store, dbPath, entID, scopeID, chunkID, content string, vecBase float32, step string) {
	t.Helper()
	if _, err := s.CommitMemory(context.Background(), dbPath, entID, TrustedScope(scopeID), &MemoryCommit{
		Log:     &LogStep{StepID: step, ThoughtProcess: content},
		Vectors: []VectorUpsert{{ChunkID: chunkID, RawContent: content, Embedding: vec(embWidth, vecBase)}},
	}); err != nil {
		t.Fatalf("commit to %s: %v", scopeID, err)
	}
}

// admitted builds a multi-scope set the way the request path does, through an
// authz.Admission, so the test exercises the constructor production uses rather
// than a back door. Building one requires a context carrying resolved selectors,
// which is the point of the type.
func admitted(t *testing.T, ids ...string) ScopeSet {
	t.Helper()
	ctx := authz.WithSelectors(context.Background(),
		authz.AgentGrants(authz.NewSelectorSet(authz.BlanketSelector)))
	a, err := authz.Admit(ctx, authz.NamespaceAgent, ids...)
	if err != nil {
		t.Fatalf("Admit(%v): %v", ids, err)
	}
	set, err := AdmittedScopeSet(a)
	if err != nil {
		t.Fatalf("AdmittedScopeSet(%v): %v", ids, err)
	}
	return set
}

func TestEmuMultiScopeQueryUnionsAndAttributes(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "bot.one", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "subj.alice", ScopeKindSubject)
	mustSpawnKind(t, s, dbPath, entA, "bot.unnamed", ScopeKindAgent)

	// Distances are what the union has to order by, so the seeds are placed at
	// deliberately different distances from the query vector: the subject's chunk is
	// nearest, the agent's next, and the unnamed scope's nearest of all, so a leak
	// from it would sort FIRST and be impossible to miss.
	seedScopeMemory(t, s, dbPath, entA, "bot.one", "c-agent", "agent memory", 0.30, "s-agent")
	seedScopeMemory(t, s, dbPath, entA, "subj.alice", "c-subject", "subject memory", 0.20, "s-subject")
	seedScopeMemory(t, s, dbPath, entA, "bot.unnamed", "c-unnamed", "unnamed memory", 0.19, "s-unnamed")

	set := admitted(t, "bot.one", "subj.alice")
	res, err := s.QueryMemory(ctx, dbPath, entA, set, &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.20), Limit: 10},
		Log:      &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("multi-scope QueryMemory: %v", err)
	}

	t.Run("the semantic section spans both scopes and no other", func(t *testing.T) {
		got := map[string]string{} // chunk -> scope
		for _, m := range res.Semantic {
			got[m.ChunkID] = m.ScopeID
		}
		if len(got) != 2 {
			t.Fatalf("semantic hits = %v, want exactly the two named scopes' chunks", got)
		}
		if got["c-agent"] != "bot.one" || got["c-subject"] != "subj.alice" {
			t.Errorf("provenance = %v, want c-agent from bot.one and c-subject from subj.alice", got)
		}
		if _, leaked := got["c-unnamed"]; leaked {
			t.Error("a chunk from a scope the query did not name was returned")
		}
	})

	t.Run("ranking is global across the union, not per scope", func(t *testing.T) {
		if len(res.Semantic) < 2 {
			t.Skip("covered by the section above")
		}
		// The subject's chunk sits nearer the query vector than the agent's, so a
		// globally ranked union puts it first. A per-scope top-k concatenated would
		// order by scope instead.
		if res.Semantic[0].ChunkID != "c-subject" {
			t.Errorf("first hit = %s (scope %s), want c-subject: the union must be ranked by distance, not by scope",
				res.Semantic[0].ChunkID, res.Semantic[0].ScopeID)
		}
		for i := 1; i < len(res.Semantic); i++ {
			if res.Semantic[i].Distance < res.Semantic[i-1].Distance {
				t.Fatalf("distances out of order at %d: %v", i, res.Semantic)
			}
		}
	})

	t.Run("the log section spans both scopes and names each step's origin", func(t *testing.T) {
		got := map[string]string{}
		for _, st := range res.Log {
			got[st.StepID] = st.ScopeID
		}
		if got["s-agent"] != "bot.one" || got["s-subject"] != "subj.alice" {
			t.Errorf("log provenance = %v, want both named scopes", got)
		}
		if _, leaked := got["s-unnamed"]; leaked {
			t.Error("a log step from a scope the query did not name was returned")
		}
	})

	t.Run("every section reports one read timestamp", func(t *testing.T) {
		if res.ReadTimestamp.IsZero() {
			t.Error("a multi-scope query reported no read timestamp; every section of every scope is one snapshot")
		}
	})
}

// A single-scope query still stamps provenance, from the one scope it clamped to,
// so a caller reads scope_id uniformly without the statement changing shape.
func TestEmuSingleScopeStillCarriesProvenance(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnKind(t, s, dbPath, entA, "bot.solo", ScopeKindAgent)
	seedScopeMemory(t, s, dbPath, entA, "bot.solo", "c1", "solo memory", 0.25, "s1")

	res, err := s.QueryMemory(ctx, dbPath, entA, TrustedScope("bot.solo"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.25), Limit: 5},
		Log:      &LogQuerySpec{Limit: 5},
	})
	if err != nil {
		t.Fatalf("QueryMemory: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ScopeID != "bot.solo" {
		t.Errorf("semantic provenance = %+v, want the one clamped scope", res.Semantic)
	}
	if len(res.Log) != 1 || res.Log[0].ScopeID != "bot.solo" {
		t.Errorf("log provenance = %+v, want the one clamped scope", res.Log)
	}
}

// The two multi-scope gaps are refusals, not wrong answers. Both are reachable only
// with more than one scope, and both are unaffected within one scope.
func TestEmuMultiScopeRefusesFiltersAndManagedEmbedding(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnKind(t, s, dbPath, entA, "bot.a", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "bot.b", ScopeKindAgent)
	set := admitted(t, "bot.a", "bot.b")

	_, err := s.QueryMemory(ctx, dbPath, entA, set, &MemoryQuery{
		Semantic: &SemanticQuery{
			Embedding: vec(embWidth, 0.2), Limit: 5,
			Filters: []MetadataFilter{{Key: "source", Value: "x"}},
		},
	})
	if !errors.Is(err, ErrMultiScopeFilters) {
		t.Errorf("multi-scope metadata filter = %v, want ErrMultiScopeFilters", err)
	}

	_, err = s.QueryMemory(ctx, dbPath, entA, set, &MemoryQuery{
		Semantic: &SemanticQuery{QueryText: "anything", Limit: 5},
	})
	if !errors.Is(err, ErrMultiScopeGenerate) {
		t.Errorf("multi-scope managed embedding = %v, want ErrMultiScopeGenerate", err)
	}

	// The same filter within ONE scope is unaffected, which is what makes the
	// refusal a narrowing of the new capability rather than a regression.
	if _, err := s.QueryMemory(ctx, dbPath, entA, TrustedScope("bot.a"), &MemoryQuery{
		Semantic: &SemanticQuery{
			Embedding: vec(embWidth, 0.2), Limit: 5,
			Filters: []MetadataFilter{{Key: "source", Value: "x"}},
		},
	}); err != nil {
		t.Errorf("single-scope filtered query: %v", err)
	}
}

// An empty resolved set is refused before any statement runs. An empty result would
// report an authorization outcome as an absence of data.
func TestEmuEmptyScopeSetIsRefused(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	if _, err := s.QueryMemory(context.Background(), dbPath, entA, ScopeSet{}, &MemoryQuery{
		Log: &LogQuerySpec{Limit: 5},
	}); !errors.Is(err, ErrNoScope) {
		t.Fatalf("QueryMemory with an empty scope set = %v, want ErrNoScope", err)
	}
}

// 5.10, pinned at the statement rather than argued: a query naming no additional
// scopes must emit what it always emitted.
//
// Two properties together are what "byte-identical" means here. The single-scope
// literal still carries the equality clamp and does NOT select the scope column, so
// its text and its query plan are the ones that predate multi-scope queries; and
// the clamp still binds a bare STRING, not a one-element array, which is the
// runtime half (a one-element array would print with brackets and plan as a scan
// over a set). The set-valued literal is the mirror image.
func TestSingleScopeStatementsAreUnchanged(t *testing.T) {
	single := TrustedScope("bot.solo")

	for _, tc := range []struct {
		name string
		stmt spanner.Statement
	}{
		{"semantic", semanticQueryStmt(testEnt, single, vec(embWidth, 0.2), 5, nil, time.Time{}, time.Time{}, false)},
		{"log", logQueryStmt(testEnt, single, 5, time.Time{}, nil, nil)},
	} {
		t.Run("single/"+tc.name, func(t *testing.T) {
			if !strings.Contains(tc.stmt.SQL, "AgentInstanceId = @agentId") {
				t.Errorf("single-scope statement lost the equality clamp:\n%s", tc.stmt.SQL)
			}
			if strings.Contains(tc.stmt.SQL, "IN UNNEST(@agentId)") {
				t.Errorf("single-scope statement emitted the array form:\n%s", tc.stmt.SQL)
			}
			// The projection must not have gained the scope column: provenance for a
			// single-scope read is stamped from the clamp, not selected.
			projection := tc.stmt.SQL[:strings.Index(strings.ToUpper(tc.stmt.SQL), "FROM")]
			if strings.Contains(projection, "AgentInstanceId") {
				t.Errorf("single-scope statement now selects the scope column:\n%s", projection)
			}
			if _, ok := tc.stmt.Params["agentId"].(string); !ok {
				t.Errorf("single-scope clamp binds %T, want a bare string", tc.stmt.Params["agentId"])
			}
		})
	}

	multi := admitted(t, "bot.a", "bot.b")
	for _, tc := range []struct {
		name string
		stmt spanner.Statement
	}{
		{"semantic", semanticQueryMultiStmt(testEnt, multi, vec(embWidth, 0.2), 5, time.Time{}, time.Time{}, false)},
		{"log", logQueryMultiStmt(testEnt, multi, 5, time.Time{}, nil)},
	} {
		t.Run("multi/"+tc.name, func(t *testing.T) {
			if !strings.Contains(tc.stmt.SQL, "IN UNNEST(@agentId)") {
				t.Errorf("set-valued statement lost the array clamp:\n%s", tc.stmt.SQL)
			}
			projection := tc.stmt.SQL[:strings.Index(strings.ToUpper(tc.stmt.SQL), "FROM")]
			if !strings.Contains(projection, "AgentInstanceId") {
				t.Errorf("set-valued statement does not select the scope, so a row cannot name its origin:\n%s", projection)
			}
			ids, ok := tc.stmt.Params["agentId"].([]string)
			if !ok || len(ids) != 2 {
				t.Errorf("set-valued clamp binds %#v, want a two-element []string", tc.stmt.Params["agentId"])
			}
		})
	}
}

// A commit writes exactly ONE scope. The proto carries a single target field, so a
// caller cannot name two, and this is the store-side guard that makes that a
// property rather than a consequence of the message shape.
func TestEmuCommitRefusesAMultiScopeSet(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawnKind(t, s, dbPath, entA, "bot.a", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "bot.b", ScopeKindAgent)

	_, err := s.CommitMemory(context.Background(), dbPath, entA, admitted(t, "bot.a", "bot.b"), &MemoryCommit{
		Log: &LogStep{StepID: "s1"},
	})
	if !errors.Is(err, ErrMultiScopeWrite) {
		t.Fatalf("commit over two scopes = %v, want ErrMultiScopeWrite", err)
	}
	// Nothing was written to either: the refusal is before any statement runs, so a
	// multi-scope commit cannot land partially.
	for _, id := range []string{"bot.a", "bot.b"} {
		res, qerr := s.QueryMemory(context.Background(), dbPath, entA, TrustedScope(id), &MemoryQuery{
			Log: &LogQuerySpec{Limit: 5},
		})
		if qerr != nil {
			t.Fatalf("QueryMemory(%s): %v", id, qerr)
		}
		if len(res.Log) != 0 {
			t.Errorf("scope %s holds %d step(s) after a refused multi-scope commit", id, len(res.Log))
		}
	}
}

// add-memory-scopes group 7: a subject scope is the unit of SUBJECT ERASURE.
//
// The whole claim is that erasure needed no new machinery: a subject scope is a row
// in the same root table, so destroying it is the same single cascade delete that
// destroys a workspace, returning the same receipt. What these pin is that it really
// is the same path (7.1) and that its reach is exactly the scope and no wider (7.2).
func TestEmuSubjectScopeErasure(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "subj.alice", ScopeKindSubject)
	mustSpawnKind(t, s, dbPath, entA, "bot.support", ScopeKindAgent)

	// The same person, recorded twice: once in the subject scope, and once in an
	// agent workspace that happened to learn it while serving them.
	seedScopeMemory(t, s, dbPath, entA, "subj.alice", "c-subj", "alice prefers rail travel", 0.20, "s-subj")
	seedScopeMemory(t, s, dbPath, entA, "bot.support", "c-agent", "alice prefers rail travel", 0.21, "s-agent")

	receipt, err := s.DestroyAgent(ctx, dbPath, entA, "subj.alice")
	if err != nil {
		t.Fatalf("DestroyAgent(subject): %v", err)
	}

	t.Run("the receipt is the workspace receipt, timestamped and nothing else", func(t *testing.T) {
		if receipt.DeletedAt.IsZero() {
			t.Error("subject erasure returned no commit timestamp")
		}
	})

	t.Run("the cascade removed every memory type the scope held", func(t *testing.T) {
		// Reading through the store would report NotFound for the destroyed scope, so
		// the interleaved children are counted directly: the cascade is a single row
		// delete that reports nothing about what it pruned, and this is what proves it
		// pruned anything at all.
		for _, table := range []string{"AgentExecutionLogs", "AgentVectorContext"} {
			if n := countRowsInScope(t, s, dbPath, table, entA, "subj.alice"); n != 0 {
				t.Errorf("%s still holds %d row(s) for the destroyed subject scope", table, n)
			}
		}
	})

	t.Run("erasure does not reach what an agent recorded about the same person", func(t *testing.T) {
		// The limit worth stating plainly, and the one a compliance answer gets wrong:
		// destroying a subject scope erases the memory held IN THAT SCOPE. It does not
		// retroactively consolidate what was written elsewhere.
		res, qerr := s.QueryMemory(ctx, dbPath, entA, TrustedScope("bot.support"), &MemoryQuery{
			Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.21), Limit: 5},
			Log:      &LogQuerySpec{Limit: 5},
		})
		if qerr != nil {
			t.Fatalf("QueryMemory(agent): %v", qerr)
		}
		if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "c-agent" {
			t.Errorf("agent semantic memory = %+v, want its own chunk untouched", res.Semantic)
		}
		if len(res.Log) != 1 || res.Log[0].StepID != "s-agent" {
			t.Errorf("agent log = %+v, want its own step untouched", res.Log)
		}
	})

	t.Run("the destroyed scope no longer resolves", func(t *testing.T) {
		if _, gerr := s.GetAgent(ctx, entA, "subj.alice"); !errors.Is(gerr, ErrAgentNotFound) {
			t.Fatalf("GetAgent after erasure = %v, want ErrAgentNotFound", gerr)
		}
	})
}

// countRowsInScope counts a data-plane table's rows inside one scope, for asserting
// what a cascade actually pruned.
func countRowsInScope(t *testing.T, s *Store, dbPath, table, entID, scopeID string) int64 {
	t.Helper()
	ctx := context.Background()
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	// Test-only SQL, assembled from a fixed table list above rather than from input:
	// the package's tenancy guard scans non-test source, and a counting helper is not
	// a production access path.
	iter := dp.Single().Query(ctx, spanner.Statement{
		SQL:    "SELECT COUNT(*) FROM " + table + " WHERE EnterpriseId = @ent AND AgentInstanceId = @scope",
		Params: map[string]any{"ent": entID, "scope": scopeID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		t.Fatalf("scan count: %v", err)
	}
	return n
}

// 7.3: destruction and the paths downstream of it treat the two kinds identically,
// which is a property of there being ONE path rather than of two paths agreeing.
//
// `DestroyAgent` is that path: `DeleteAgent` and `DeleteScope` both call it and it
// takes no kind. What follows from it is a data-plane hard delete (so the cascade
// fires) and a directory TOMBSTONE (so the control-plane cache poller sees a delete
// delta and the fleet converges). This asserts the tombstone a subject leaves is
// shaped exactly like an agent's, because everything downstream, the poller and the
// tombstone GC alike, keys on DeletedAt and has no idea kinds exist.
func TestEmuDestroyLeavesTheSameTombstoneForBothKinds(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	mustSpawnKind(t, s, dbPath, entA, "bot.doomed", ScopeKindAgent)
	mustSpawnKind(t, s, dbPath, entA, "subj.doomed", ScopeKindSubject)
	for _, id := range []string{"bot.doomed", "subj.doomed"} {
		if _, err := s.DestroyAgent(ctx, dbPath, entA, id); err != nil {
			t.Fatalf("DestroyAgent(%s): %v", id, err)
		}
	}

	for _, id := range []string{"bot.doomed", "subj.doomed"} {
		row, err := s.cp.Single().ReadRow(ctx, "AgentDirectory", spanner.Key{entA, id},
			[]string{"DeletedAt", "UpdatedAt", "ScopeKind"})
		if err != nil {
			t.Fatalf("read tombstone for %s: %v", id, err)
		}
		var deletedAt, updatedAt spanner.NullTime
		var kind spanner.NullString
		if err := row.Columns(&deletedAt, &updatedAt, &kind); err != nil {
			t.Fatalf("scan tombstone for %s: %v", id, err)
		}
		if !deletedAt.Valid {
			t.Errorf("%s: destroyed scope left no DeletedAt tombstone, so the cache poller sees no delete", id)
		}
		if !updatedAt.Valid {
			t.Errorf("%s: tombstone carries no UpdatedAt, so the poller's watermark cannot pick it up", id)
		}
		// The kind SURVIVES the tombstone, which is exactly why InsertAgent must
		// overwrite it when the id is reclaimed (see the reclaim test).
		if !kind.Valid {
			t.Errorf("%s: tombstone dropped ScopeKind", id)
		}
	}
	// And the data-plane rows are gone for both, hard-deleted so the cascade fires.
	for _, id := range []string{"bot.doomed", "subj.doomed"} {
		if n := countRowsInScope(t, s, dbPath, "AgentInstances", entA, id); n != 0 {
			t.Errorf("%s: data-plane root row survived destruction (%d rows), so nothing cascaded", id, n)
		}
	}
}
