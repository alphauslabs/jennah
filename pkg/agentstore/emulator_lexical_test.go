package agentstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// rareTerm is a token no embedding model places well and no other chunk in these
// tests contains, which is exactly the class of query the lexical channel exists
// for. Using one term throughout keeps "did the index find it" unambiguous.
const rareTerm = "ERR_QUOTA_EXHAUSTED_88213"

// searchChunks runs a lexical query the way the production statement will have to:
// the tenant and scope clamp, the index's null filter, and SEARCH, all in one
// statement. It is written out here rather than built by the statement builder
// because what it verifies is a property of the SCHEMA, that the marker gates the
// index, and that has to hold before there is a builder to trust.
func searchChunks(t *testing.T, s *Store, ctx context.Context, entID, scopeID, query string) []string {
	t.Helper()
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT ChunkId FROM AgentVectorContext
		       WHERE EnterpriseId = @ent
		         AND AgentInstanceId = @scope
		         AND LexicalEnabled IS NOT NULL
		         AND SEARCH(LexicalTokens, @q)
		       ORDER BY ChunkId`,
		Params: map[string]any{"ent": entID, "scope": scopeID, "q": query},
	})
	defer iter.Stop()
	var out []string
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("lexical search: %v", err)
		}
		var id string
		if err := row.Columns(&id); err != nil {
			t.Fatalf("decode lexical row: %v", err)
		}
		out = append(out, id)
	}
	return out
}

// markAdopted stamps the adoption marker on one chunk directly, standing in for the
// enable path until it exists. It writes TRUE and never FALSE, which is the schema's
// rule: FALSE is inside the null filter and therefore costs a full index entry while
// still matching nothing.
func markAdopted(t *testing.T, s *Store, ctx context.Context, entID, scopeID, chunkID string) {
	t.Helper()
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Update("AgentVectorContext",
			[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "LexicalEnabled"},
			[]any{entID, scopeID, chunkID, true}),
	}); err != nil {
		t.Fatalf("mark chunk adopted: %v", err)
	}
}

// adoptEnterprise records lexical-channel adoption AND readiness on the
// control-plane enterprise row, which is the state a completed `jennah
// lexical-enable` leaves behind. A zero time withdraws both.
//
// Both gates are set because that is what "enabled" means to a caller: adoption
// alone marks new chunks but does not serve the channel. Tests needing the interval
// between them use adoptEnterpriseNotReady.
func adoptEnterprise(t *testing.T, s *Store, ctx context.Context, entID string, at time.Time) {
	t.Helper()
	val := spanner.NullTime{Time: at, Valid: !at.IsZero()}
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("Enterprises",
			[]string{"EnterpriseId", "RootUserId", "CreatedAt", "LexicalEnabledAt", "LexicalReadyAt"},
			[]any{entID, "root-user", spanner.CommitTimestamp, val, val}),
	}); err != nil {
		t.Fatalf("set enterprise adoption: %v", err)
	}
}

// adoptEnterpriseNotReady records adoption WITHOUT readiness: the state an enterprise
// is in while its enable backfill is still running.
func adoptEnterpriseNotReady(t *testing.T, s *Store, ctx context.Context, entID string, at time.Time) {
	t.Helper()
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("Enterprises",
			[]string{"EnterpriseId", "RootUserId", "CreatedAt", "LexicalEnabledAt", "LexicalReadyAt"},
			[]any{entID, "root-user", spanner.CommitTimestamp,
				spanner.NullTime{Time: at, Valid: true}, spanner.NullTime{}}),
	}); err != nil {
		t.Fatalf("set enterprise adoption without readiness: %v", err)
	}
}

// A commit stamps the adoption marker from the ENTERPRISE's state, so a chunk
// written by an adopted enterprise is lexically reachable without any backfill, and
// one written by a non-adopted enterprise is not (add-hybrid-retrieval task 2.6).
//
// The two enterprises commit identical content in the same database, so the only
// thing separating the results is the control-plane row. That is the claim: adoption
// is per enterprise, and it reaches the chunk through the marker rather than through
// anything the caller sends.
func TestEmulatorLexicalMarkerStampedFromEnterprise(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entB, "agent-1")

	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	adoptEnterprise(t, s, ctx, entB, time.Time{})

	for _, ent := range []string{entA, entB} {
		if _, err := s.CommitMemory(ctx, dbPath, ent, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "log line with " + rareTerm,
				Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
		}); err != nil {
			t.Fatalf("commit for %s: %v", ent, err)
		}
	}

	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 1 || got[0] != "c1" {
		t.Errorf("adopted enterprise: lexical search returned %v, want [c1]", got)
	}
	if got := searchChunks(t, s, ctx, entB, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("non-adopted enterprise: lexical search returned %v, want none", got)
	}

	// Withdrawal converges on re-commit: the marker is platform state derived from
	// the enterprise, not caller-asserted state that silence preserves.
	adoptEnterprise(t, s, ctx, entA, time.Time{})
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "log line with " + rareTerm,
			Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("re-commit after withdrawal: %v", err)
	}
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("after withdrawal and re-commit the chunk is still indexed: %v", got)
	}
}

// The search index is EMPTY on creation and stays empty for a workspace that has
// not adopted the lexical channel, however much content that workspace commits
// (add-hybrid-retrieval tasks 2.5 and 2.9).
//
// This is the claim the whole opt-in cost story rests on: provisioning the index on
// a database must not levy a write or storage cost on tenants who cannot yet use
// the channel. It is verified through the channel's own read path rather than by
// inspecting index storage, because "unreachable through the lexical channel" is
// the property callers actually have, and Spanner exposes no per-index entry count
// to assert the other one directly.
//
// The second half is what makes the first half meaningful: the same chunk becomes
// reachable the moment its marker is set, so the zero result above is the marker
// working and not the query, the tokenizer, or the index silently being broken.
func TestEmulatorLexicalIndexIsEmptyUntilAdopted(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "the incident report cites " + rareTerm + " twice",
				Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "c2", RawContent: "an unrelated passage about quotas and limits",
				Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// Non-adopted: the content is stored and semantically searchable, and the
	// lexical channel cannot see any of it.
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("a non-adopted workspace's chunks are in the search index: %v", got)
	}
	if n := countRows(t, s, ctx, "AgentVectorContext", entA, "agent-1"); n != 2 {
		t.Fatalf("chunks were not stored (%d rows); the empty search result proves nothing", n)
	}

	// Adopting one chunk makes exactly that chunk reachable.
	markAdopted(t, s, ctx, entA, "agent-1", "c1")
	got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm)
	if len(got) != 1 || got[0] != "c1" {
		t.Errorf("after adoption the lexical channel returned %v, want [c1]", got)
	}

	// c2 is adopted too but does not contain the term: adoption admits a row to the
	// index, it does not make it match.
	markAdopted(t, s, ctx, entA, "agent-1", "c2")
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 1 || got[0] != "c1" {
		t.Errorf("adopting a non-matching chunk changed the result: %v, want [c1]", got)
	}
}

// A row whose marker is FALSE is inside the null filter (it costs an index entry)
// and still matches nothing, because the tokenized column is conditional on the
// marker. Both halves are why the non-adopted value must be NULL and never FALSE
// (verified on live db0001, 2026-08-14; pinned here so the distinction is not lost
// to a later "clean up the nullable bool" change).
func TestEmulatorLexicalFalseMarkerTokenizesToNothing(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "contains " + rareTerm,
			Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Update("AgentVectorContext",
			[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "LexicalEnabled"},
			[]any{entA, "agent-1", "c1", false}),
	}); err != nil {
		t.Fatalf("set marker false: %v", err)
	}

	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("a FALSE-marked chunk is lexically reachable: %v", got)
	}
}

// A lexical query cannot reach another tenant's slice, and cannot reach another
// scope within its own tenant. The partition is what enforces this, the clamp is
// structural rather than a filter applied after ranking, but the statement still
// carries the predicates, and this is the test that says so.
func TestEmulatorLexicalIsClampedToTheSlice(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")
	mustSpawn(t, s, dbPath, entB, "agent-1")

	for _, w := range []struct{ ent, scope string }{
		{entA, "agent-1"}, {entA, "agent-2"}, {entB, "agent-1"},
	} {
		if _, err := s.CommitMemory(ctx, dbPath, w.ent, newScopeSet(w.scope), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "holds " + rareTerm,
				Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
		}); err != nil {
			t.Fatalf("commit %s/%s: %v", w.ent, w.scope, err)
		}
		markAdopted(t, s, ctx, w.ent, w.scope, "c1")
	}

	// Every slice holds an equally good literal match, so anything beyond one result
	// is a leak rather than a ranking difference.
	for _, w := range []struct{ ent, scope string }{
		{entA, "agent-1"}, {entA, "agent-2"}, {entB, "agent-1"},
	} {
		if got := searchChunks(t, s, ctx, w.ent, w.scope, rareTerm); len(got) != 1 {
			t.Errorf("%s/%s: lexical search returned %v, want exactly its own chunk", w.ent, w.scope, got)
		}
	}
}

// Enabling an enterprise makes its EXISTING chunks searchable without the caller
// re-committing them, and the readiness gate reports zero only once that is true
// (add-hybrid-retrieval tasks 2.7 and 2.8).
//
// The order here is the one a real enable takes and the one that matters: content is
// committed BEFORE adoption, so every chunk starts unmarked. If the backfill were
// the thing that merely flipped a flag, the search would still miss them.
func TestEmulatorLexicalBackfillAdmitsExistingChunks(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")
	mustSpawn(t, s, dbPath, entB, "agent-1")

	// Written before anyone adopts anything.
	for _, w := range []struct{ ent, scope string }{
		{entA, "agent-1"}, {entA, "agent-2"}, {entB, "agent-1"},
	} {
		if _, err := s.CommitMemory(ctx, dbPath, w.ent, newScopeSet(w.scope), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "archived note " + rareTerm,
				Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
		}); err != nil {
			t.Fatalf("commit %s/%s: %v", w.ent, w.scope, err)
		}
	}

	// Not ready: two unmarked chunks for entA, and the channel must not be served.
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 2 {
		t.Fatalf("unmarked chunks before backfill = %d (err %v), want 2", n, err)
	}
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 0 {
		t.Fatalf("chunks are searchable before any adoption: %v", got)
	}

	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	marked, err := s.BackfillLexicalMarker(ctx, dbPath, entA)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if marked != 2 {
		t.Errorf("backfill marked %d chunks, want 2 (both of entA's scopes)", marked)
	}

	// Ready, and the pre-existing content is now reachable in every scope.
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 0 {
		t.Errorf("unmarked chunks after backfill = %d (err %v), want 0", n, err)
	}
	for _, scope := range []string{"agent-1", "agent-2"} {
		if got := searchChunks(t, s, ctx, entA, scope, rareTerm); len(got) != 1 {
			t.Errorf("entA/%s: search returned %v, want its backfilled chunk", scope, got)
		}
	}

	// The other enterprise is untouched: adoption is per enterprise, and a backfill
	// is not a database-wide operation wearing a tenant's name.
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entB); err != nil || n != 1 {
		t.Errorf("entB unmarked chunks = %d (err %v), want 1, its rows were swept by entA's backfill", n, err)
	}
	if got := searchChunks(t, s, ctx, entB, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("entB became searchable through entA's backfill: %v", got)
	}
}

// The backfill is idempotent: a second run marks nothing and leaves readiness
// unchanged. This is what makes it safe to re-run after a partial failure, and it is
// also what makes it legal as Partitioned DML, which Spanner may apply more than
// once.
func TestEmulatorLexicalBackfillIsIdempotent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "note " + rareTerm,
			Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

	first, err := s.BackfillLexicalMarker(ctx, dbPath, entA)
	if err != nil || first != 1 {
		t.Fatalf("first backfill marked %d (err %v), want 1", first, err)
	}
	second, err := s.BackfillLexicalMarker(ctx, dbPath, entA)
	if err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if second != 0 {
		t.Errorf("second backfill marked %d chunks, want 0, it is rewriting rows that are "+
			"already marked, and their index entries with them", second)
	}
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 1 {
		t.Errorf("after a repeated backfill the chunk is no longer reachable: %v", got)
	}
}

// A chunk that landed unmarked AFTER adoption, the shape a cold control-plane cache
// produces, makes the enterprise not-ready again, and the backfill covers it.
//
// This is why readiness is a COUNT rather than a flag the enable path sets. A flag
// would still read "ready" here, and the enterprise's lexical channel would rank over
// a subset of its own slice while reporting nothing wrong.
func TestEmulatorLexicalReadinessCatchesAnUnmarkedLatecomer(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "first " + rareTerm,
			Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 0 {
		t.Fatalf("unmarked after an adopted commit = %d (err %v), want 0", n, err)
	}

	// A commit that saw no adoption, however it came to: the marker is simply absent.
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Update("AgentVectorContext",
			[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "LexicalEnabled"},
			[]any{entA, "agent-1", "c1", spanner.NullBool{}}),
	}); err != nil {
		t.Fatalf("clear marker: %v", err)
	}

	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 1 {
		t.Errorf("readiness = %d unmarked (err %v), want 1: an unmarked chunk in an adopted "+
			"enterprise must make it not-ready", n, err)
	}
	if _, err := s.BackfillLexicalMarker(ctx, dbPath, entA); err != nil {
		t.Fatalf("repair backfill: %v", err)
	}
	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 0 {
		t.Errorf("readiness after repair = %d unmarked (err %v), want 0", n, err)
	}
}

// Provisioning must work on a store built the way `jennah migrate` builds one:
// New(sc, admin, nil), with NO data-plane resolver. Applying DDL needs the admin
// client alone, and migrate relies on that, it provisions every configured region
// through one store and never opens a data-plane session.
//
// This exists because an earlier version of ensureLexicalIndex checked for the index
// by querying INFORMATION_SCHEMA, which needs a data client, and dereferenced the nil
// resolver. It panicked a live migration AFTER it had applied the schema to the first
// of two regions, leaving the fleet mid-migration. A unit test could not have caught
// it: the emulator suite's own store has a resolver, so only a store shaped like
// migrate's exposes it.
func TestEmulatorLexicalIndexProvisionsWithoutADataPlaneResolver(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	// Same construction as jennah/subcmds/migrate.go.
	provisioner := New(s.cp, s.admin, nil)

	// Already provisioned by the harness, so this exercises the presence check.
	if err := provisioner.ensureLexicalIndex(ctx, dbPath); err != nil {
		t.Fatalf("ensureLexicalIndex with a nil data-plane resolver: %v", err)
	}
	// And again, to confirm the check is what makes the repeat safe rather than
	// Spanner tolerating a duplicate create.
	if err := provisioner.ensureLexicalIndex(ctx, dbPath); err != nil {
		t.Fatalf("ensureLexicalIndex is not repeatable: %v", err)
	}

	has, err := provisioner.hasLexicalIndex(ctx, dbPath)
	if err != nil {
		t.Fatalf("hasLexicalIndex: %v", err)
	}
	if !has {
		t.Error("hasLexicalIndex reports the index absent on a database that holds it; " +
			"a migration would try to create it again and fail on the duplicate name")
	}
}

// runLexical executes a lexical statement and returns the chunk ids in ranked
// order. It runs the PRODUCTION builder's statement, unlike searchChunks above,
// which hand-writes a minimal query to verify the schema.
func runLexical(t *testing.T, s *Store, ctx context.Context, stmt spanner.Statement, multi bool) []string {
	t.Helper()
	iter := s.cp.Single().Query(ctx, stmt)
	defer iter.Stop()
	var out []string
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatalf("lexical query: %v", err)
		}
		var scope, id, content string
		var score float64
		// The validity pair is decoded and discarded: this helper reports which chunks
		// came back, not their windows. Both are in the column list because BOTH
		// channels select them (fix-date-blind-reconcile for the start,
		// add-superseded-memory-context for the end), so a lexical hit reports the same
		// window a vector hit would and the fields' meaning does not depend on the
		// retrieval mode.
		var validAt, invalidAt spanner.NullTime
		if multi {
			if err := row.Columns(&scope, &id, &content, &score, &validAt, &invalidAt); err != nil {
				t.Fatalf("decode multi row: %v", err)
			}
			out = append(out, scope+"/"+id)
			continue
		}
		if err := row.Columns(&id, &content, &score, &validAt, &invalidAt); err != nil {
			t.Fatalf("decode row: %v", err)
		}
		out = append(out, id)
	}
}

// commitChunk writes one adopted chunk with optional metadata.
func commitChunk(t *testing.T, s *Store, ctx context.Context, dbPath, ent, scope, id, content string, meta map[string]string) {
	t.Helper()
	if _, err := s.CommitMemory(ctx, dbPath, ent, newScopeSet(scope), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: id, RawContent: content, Metadata: meta,
			Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit %s: %v", id, err)
	}
}

// Each predicate the lexical channel carries is tested INDIVIDUALLY, with the
// excluded chunk deliberately made the BEST LITERAL MATCH in every case
// (add-hybrid-retrieval task 3.6).
//
// That construction is the point. These predicates cannot be verified by a chunk
// that the query would have missed anyway, the failure mode is a lexical channel
// that reaches content the vector channel cannot, and the content most likely to be
// reached is the content that literally contains the caller's term. So in each
// subtest the chunk that must NOT come back is the one that would rank first if the
// predicate were absent.
func TestEmulatorLexicalPredicatesExcludeTheBestMatch(t *testing.T) {
	ctx := context.Background()

	t.Run("superseded_chunk", func(t *testing.T) {
		s, dbPath := newEmulatorStore(t)
		mustSpawn(t, s, dbPath, entA, "agent-1")
		adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

		// The superseded chunk mentions the term twice; its replacement once. Absent the
		// validity predicate the retired passage outranks the current one.
		commitChunk(t, s, ctx, dbPath, entA, "agent-1", "old",
			rareTerm+" appears here and again "+rareTerm, nil)
		commitChunk(t, s, ctx, dbPath, entA, "agent-1", "keep", "a passage mentioning "+rareTerm, nil)

		boundary := time.Now().UTC()
		if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "old", VectorUpsert{
			ChunkID: "new", RawContent: "the corrected passage", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.2), ValidAt: &boundary,
		}); err != nil {
			t.Fatalf("supersede: %v", err)
		}

		// The retired chunk is STILL IN THE INDEX, closing it names InvalidAt and
		// CreatedAt and leaves the marker alone, so a query without the validity
		// predicate finds it. Asserting that first is what makes the next assertion
		// mean "the predicate excluded it" rather than "it was never indexed".
		indexed := searchChunks(t, s, ctx, entA, "agent-1", rareTerm)
		var sawOld bool
		for _, id := range indexed {
			if id == "old" {
				sawOld = true
			}
		}
		if !sawOld {
			t.Fatalf("the superseded chunk is not in the search index at all (indexed: %v); this "+
				"test cannot distinguish a working validity predicate from an unindexed row", indexed)
		}

		got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("agent-1"),
			rareTerm, 10, nil, time.Time{}, time.Time{}, false), false)
		for _, id := range got {
			if id == "old" {
				t.Errorf("the superseded chunk is reachable through the lexical channel (got %v); "+
					"supersession must REMOVE content from recall, not merely annotate it", got)
			}
		}
		if len(got) != 1 || got[0] != "keep" {
			t.Errorf("lexical search returned %v, want only the current chunk [keep]", got)
		}
	})

	t.Run("metadata_excluded_chunk", func(t *testing.T) {
		s, dbPath := newEmulatorStore(t)
		mustSpawn(t, s, dbPath, entA, "agent-1")
		adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

		// The excluded chunk is again the stronger literal match.
		commitChunk(t, s, ctx, dbPath, entA, "agent-1", "wrongsource",
			rareTerm+" and "+rareTerm+" again", map[string]string{"source": "scratch"})
		commitChunk(t, s, ctx, dbPath, entA, "agent-1", "rightsource",
			"mentions "+rareTerm, map[string]string{"source": "crm"})

		filters := []MetadataFilter{{Key: "source", Value: "crm", Op: MetaOpEqual}}
		got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("agent-1"),
			rareTerm, 10, filters, time.Time{}, time.Time{}, false), false)
		if len(got) != 1 || got[0] != "rightsource" {
			t.Errorf("lexical search with a metadata filter returned %v, want [rightsource]; "+
				"a filtered-out chunk that is the best literal match must not rank", got)
		}
	})

	t.Run("another_slice", func(t *testing.T) {
		s, dbPath := newEmulatorStore(t)
		mustSpawn(t, s, dbPath, entA, "agent-1")
		mustSpawn(t, s, dbPath, entB, "agent-1")
		adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
		adoptEnterprise(t, s, ctx, entB, time.Now().UTC())

		// The other tenant's chunk is the stronger match, and shares the chunk id.
		commitChunk(t, s, ctx, dbPath, entB, "agent-1", "c1",
			rareTerm+" twice "+rareTerm, nil)
		commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "once "+rareTerm, nil)

		got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("agent-1"),
			rareTerm, 10, nil, time.Time{}, time.Time{}, false), false)
		if len(got) != 1 {
			t.Errorf("lexical search returned %v, want exactly the caller's own chunk", got)
		}
	})
}

// A small workspace inside a database holding much more returns up to the requested
// limit rather than being crowded out (add-hybrid-retrieval task 3.7).
//
// This is the non-truncation guarantee, and it is the reason the index is PARTITIONED
// by tenant and scope rather than filtered afterwards. With an unpartitioned index the
// candidate set would be selected globally and reduced by the clamp, so a workspace
// holding three matches inside a database holding hundreds could return fewer than
// three, silently, and worse the busier the database gets.
func TestEmulatorLexicalSmallWorkspaceIsNotCrowdedOut(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "small")
	mustSpawn(t, s, dbPath, entB, "large")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	adoptEnterprise(t, s, ctx, entB, time.Now().UTC())

	// The large workspace holds many chunks that all match the term strongly.
	for i := 0; i < 60; i++ {
		commitChunk(t, s, ctx, dbPath, entB, "large", fmt.Sprintf("big-%02d", i),
			fmt.Sprintf("%s %s %s occurrence %d", rareTerm, rareTerm, rareTerm, i), nil)
	}
	// The small one holds three weaker matches.
	for i := 0; i < 3; i++ {
		commitChunk(t, s, ctx, dbPath, entA, "small", fmt.Sprintf("small-%d", i),
			fmt.Sprintf("a note mentioning %s once (%d)", rareTerm, i), nil)
	}

	got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("small"),
		rareTerm, 10, nil, time.Time{}, time.Time{}, false), false)
	if len(got) != 3 {
		t.Errorf("the small workspace returned %d of its 3 matching chunks (%v); it is being "+
			"crowded out of a globally-selected candidate set", len(got), got)
	}
	for _, id := range got {
		if !strings.HasPrefix(id, "small-") {
			t.Errorf("the small workspace's result contains %q from another slice: %v", id, got)
		}
	}
}

// A multi-scope lexical query returns results from every named scope and none from an
// unnamed one, in ONE statement (add-hybrid-retrieval task 5.2's first half).
//
// The design originally assumed a partitioned search index required an equality on
// the partition column, so multi-scope would cost N statements. It does not: an IN
// condition satisfies the rule, and this is the test that says so against a real
// index rather than against a diagnostic message.
func TestEmulatorLexicalMultiScopeIsOneStatement(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	for _, scope := range []string{"one", "two", "unnamed"} {
		mustSpawn(t, s, dbPath, entA, scope)
	}
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	for _, scope := range []string{"one", "two", "unnamed"} {
		commitChunk(t, s, ctx, dbPath, entA, scope, "c1", "holds "+rareTerm, nil)
	}

	got := runLexical(t, s, ctx, lexicalQueryMultiStmt(entA, newScopeSet("one", "two"),
		rareTerm, 10, time.Time{}, time.Time{}, false), true)
	sort.Strings(got)
	want := []string{"one/c1", "two/c1"}
	if len(got) != len(want) {
		t.Fatalf("multi-scope lexical query returned %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("multi-scope lexical query returned %v, want %v (per-result scope provenance "+
				"must survive)", got, want)
		}
	}
}

// Hybrid retrieval end to end: the rare-identifier case the whole capability exists
// for. A term that appears verbatim in one chunk is recalled even though several
// other chunks are closer in embedding space.
//
// The embeddings are chosen so the vector channel RANKS THE WRONG CHUNKS FIRST: the
// decoys sit nearest the query vector and the chunk holding the identifier sits
// furthest. So vector-only mode genuinely misses it at limit 3, and hybrid finds it,
// which is the difference this test exists to demonstrate rather than assume.
func TestEmulatorHybridFindsWhatVectorMisses(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

	// Four decoys close to the query vector, none containing the term.
	for i := 0; i < 4; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("decoy-%d", i),
				RawContent: "a passage about quotas, limits and exhausted resources",
				Embedding:  vec(embWidth, 0.90+0.01*float32(i)), ModelVersion: EmbeddingModelName}},
		}); err != nil {
			t.Fatalf("commit decoy: %v", err)
		}
	}
	// The needle: contains the identifier, far from the query vector.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "needle",
			RawContent: "incident " + rareTerm + " closed",
			Embedding:  vec(embWidth, -0.9), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit needle: %v", err)
	}

	query := vec(embWidth, 0.9)
	const limit = 3

	vectorOnly, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: query, QueryText: rareTerm, Limit: limit},
	})
	if err != nil {
		t.Fatalf("vector-only query: %v", err)
	}
	if containsChunk(vectorOnly.Semantic, "needle") {
		t.Fatalf("the vector channel already ranks the needle in its top %d (%v); this test "+
			"cannot show hybrid adding anything", limit, matchIDs(vectorOnly.Semantic))
	}
	// Vector-only must also report vector provenance and no fused score.
	for _, m := range vectorOnly.Semantic {
		if m.Channels != ChannelVector {
			t.Errorf("vector-only result %s reports channels %v, want vector", m.ChunkID, m.Channels)
		}
		if m.FusedScore != 0 {
			t.Errorf("vector-only result %s carries a fused score %v; nothing was fused",
				m.ChunkID, m.FusedScore)
		}
	}

	hybrid, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: query, QueryText: rareTerm, Limit: limit,
			Mode: RetrievalHybrid},
	})
	if err != nil {
		t.Fatalf("hybrid query: %v", err)
	}
	if !containsChunk(hybrid.Semantic, "needle") {
		t.Errorf("hybrid retrieval did not surface the chunk containing %q: %v",
			rareTerm, matchIDs(hybrid.Semantic))
	}
	if len(hybrid.Semantic) > limit {
		t.Errorf("hybrid returned %d results, more than the requested limit of %d",
			len(hybrid.Semantic), limit)
	}
	// The needle is a LEXICAL-only hit: it is the one chunk the term matches, and the
	// vector channel ranked it nowhere near the top.
	for _, m := range hybrid.Semantic {
		if m.ChunkID != "needle" {
			continue
		}
		if !m.Channels.Has(ChannelLexical) {
			t.Errorf("the needle reports channels %v, want the lexical channel", m.Channels)
		}
		if m.FusedScore == 0 {
			t.Error("a fused result carries no fused score, so a caller cannot interpret its rank")
		}
	}
}

// Both channels are evaluated at the SAME read timestamp as one another and as every
// other section (add-hybrid-retrieval task 4.4).
//
// They share one ReadOnlyTransaction, so this holds by construction, which is
// exactly why it is worth a test: the property is invisible in the code and would be
// lost silently by anyone "optimizing" the lexical read onto its own transaction to
// run the two channels concurrently.
func TestEmulatorHybridSharesOneReadTimestamp(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "s1", ThoughtProcess: "thinking"},
	}); err != nil {
		t.Fatalf("commit log: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), QueryText: rareTerm,
			Limit: 10, Mode: RetrievalHybrid},
		Log: &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("hybrid+log query: %v", err)
	}
	if res.ReadTimestamp.IsZero() {
		t.Error("the result carries no read timestamp, so nothing attests that the sections " +
			"shared a snapshot")
	}
	if len(res.Semantic) == 0 || len(res.Log) == 0 {
		t.Fatalf("expected both sections to return (semantic=%d log=%d)", len(res.Semantic), len(res.Log))
	}
}

// A hybrid request that supplies only a precomputed embedding is REFUSED, not
// silently served as vector-only. The lexical channel matches words and a vector
// carries none, so there is nothing to search; answering anyway would hand a plain
// result to a caller who asked for a better one, with no way to tell.
func TestEmulatorHybridWithoutQueryTextIsRefused(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)

	_, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), Limit: 10, Mode: RetrievalHybrid},
	})
	if !errors.Is(err, ErrHybridNeedsQueryText) {
		t.Errorf("hybrid without query text returned %v, want ErrHybridNeedsQueryText", err)
	}
}

// Per-result SCOPE provenance survives fusion (add-hybrid-retrieval task 5.2's
// second half). A fused result set spanning several scopes must still say which scope
// each chunk came from, and it is fusion that could lose it, since fusion is where
// the two channels' rows are merged into new structs.
func TestEmulatorHybridMultiScopeKeepsScopeProvenance(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	for _, scope := range []string{"one", "two", "unnamed"} {
		mustSpawn(t, s, dbPath, entA, scope)
	}
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	// The SAME chunk id in every scope, so a fusion keyed on the id alone would
	// collapse them and lose the provenance this asserts.
	for _, scope := range []string{"one", "two", "unnamed"} {
		commitChunk(t, s, ctx, dbPath, entA, scope, "c1", "holds "+rareTerm, nil)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("one", "two"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), QueryText: rareTerm,
			Limit: 10, Mode: RetrievalHybrid},
	})
	if err != nil {
		t.Fatalf("multi-scope hybrid query: %v", err)
	}
	seen := map[string]bool{}
	for _, m := range res.Semantic {
		if m.ScopeID == "" {
			t.Errorf("fused result %s carries no scope provenance", m.ChunkID)
		}
		seen[m.ScopeID] = true
	}
	if !seen["one"] || !seen["two"] {
		t.Errorf("fused multi-scope result covers %v, want both named scopes", seen)
	}
	if seen["unnamed"] {
		t.Errorf("fused multi-scope result includes the unnamed scope: %v", seen)
	}
	if len(res.Semantic) != 2 {
		t.Errorf("got %d fused results, want 2, one per named scope; a fusion keyed on the "+
			"chunk id alone would return 1", len(res.Semantic))
	}
}

// containsChunk / matchIDs are small readability helpers for the assertions above.
func containsChunk(matches []SemanticMatch, id string) bool {
	for _, m := range matches {
		if m.ChunkID == id {
			return true
		}
	}
	return false
}

func matchIDs(matches []SemanticMatch) []string {
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m.ChunkID)
	}
	return out
}

// Hybrid retrieval is REFUSED while an enterprise's backfill is still running, even
// though adoption is already recorded and new chunks are already being marked.
//
// That interval is real and unavoidable: `jennah lexical-enable` records adoption
// BEFORE it sweeps, because adoption is what makes the commit path mark a new chunk,
// and anything committed between the sweep and the column write would otherwise stay
// unmarked forever. But the index is incomplete for the whole duration of that sweep,
// and serving the lexical channel from it would rank over a subset of the slice and
// silently return fewer results than the slice holds. That is the non-truncation
// failure the index's partitioning exists to prevent, arriving by a different route,
// and it is why adoption and readiness are two separate gates rather than one flag.
//
// The vector channel is unaffected throughout, which this also checks: the refusal
// must apply to the mode the caller asked for, not to the section.
func TestEmulatorHybridRefusedWhileBackfillIncomplete(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Content committed before the enable, so it starts unmarked.
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "old", "archived "+rareTerm, nil)

	// Adoption recorded, sweep not yet run: chunks are marked from now on, but the
	// existing one is not in the index.
	adoptEnterpriseNotReady(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "new", "fresh "+rareTerm, nil)

	if n, err := s.LexicalUnmarkedChunks(ctx, dbPath, entA); err != nil || n != 1 {
		t.Fatalf("unmarked chunks = %d (err %v), want 1; the test needs a partial index", n, err)
	}

	// Hybrid is refused rather than answered from the partial index.
	_, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), QueryText: rareTerm,
			Limit: 10, Mode: RetrievalHybrid},
	})
	if !errors.Is(err, ErrLexicalNotReady) {
		t.Errorf("hybrid during an incomplete backfill returned %v, want ErrLexicalNotReady", err)
	}

	// The vector channel keeps working: the refusal is about the mode, not the section.
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), Limit: 10},
	})
	if err != nil {
		t.Fatalf("vector-only query during an incomplete backfill: %v", err)
	}
	if len(res.Semantic) != 2 {
		t.Errorf("vector-only returned %d chunks, want both; the readiness gate must not "+
			"affect the vector channel", len(res.Semantic))
	}

	// Finishing the sweep and recording readiness opens the channel.
	if _, err := s.BackfillLexicalMarker(ctx, dbPath, entA); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	hybrid, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), QueryText: rareTerm,
			Limit: 10, Mode: RetrievalHybrid},
	})
	if err != nil {
		t.Fatalf("hybrid after readiness: %v", err)
	}
	if len(hybrid.Semantic) != 2 {
		t.Errorf("hybrid returned %v after the backfill, want both chunks", matchIDs(hybrid.Semantic))
	}
}

// A malformed hybrid request is reported BEFORE the enterprise's readiness, so a
// caller who has both problems is told about the one they can fix.
func TestEmulatorHybridValidatesRequestBeforeReadiness(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	// Deliberately NOT adopted, so both failure conditions hold at once.
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)

	_, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), Limit: 10, Mode: RetrievalHybrid},
	})
	if !errors.Is(err, ErrHybridNeedsQueryText) {
		t.Errorf("a hybrid request with no query text against a not-ready enterprise returned %v, "+
			"want ErrHybridNeedsQueryText: the caller's own error comes first", err)
	}
}

// Provisioning the lexical index, and then FILLING it, changes no default caller's
// retrieval (add-hybrid-retrieval task 7.2).
//
// The emulator harness always provisions the index, so the first half is covered by
// every other test in the package passing. What this adds is the second half, which
// is the one worth doubting: the same vector-only query is run before adoption, after
// adoption, and after the backfill has put every chunk in the index, and the returned
// set AND its ordering must be identical all three times.
//
// Ordering is compared, not just membership. A ranking that quietly reordered while
// staying the same set would be the more insidious regression, because a caller
// injecting the top-k into a prompt would silently get different context.
func TestEmulatorIndexFillDoesNotChangeVectorOnlyResults(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Distinct embeddings so the cosine ordering is unambiguous, and content that all
	// matches the lexical term, so the lexical channel would have plenty to say if it
	// were being consulted.
	for i := 0; i < 5; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("c%d", i),
				RawContent: fmt.Sprintf("passage %d about %s", i, rareTerm),
				Embedding:  vec(embWidth, 0.5-0.1*float32(i)), ModelVersion: EmbeddingModelName}},
		}); err != nil {
			t.Fatalf("commit c%d: %v", i, err)
		}
	}

	vectorOnly := func() []string {
		res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
			// No Mode set at all: the zero value, which is what every pre-existing caller
			// sends and what an unset proto field arrives as.
			Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.5), Limit: 3},
		})
		if err != nil {
			t.Fatalf("vector-only query: %v", err)
		}
		return matchIDs(res.Semantic)
	}

	before := vectorOnly()
	if len(before) != 3 {
		t.Fatalf("vector-only returned %v, want 3 results", before)
	}

	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	afterAdopt := vectorOnly()

	if _, err := s.BackfillLexicalMarker(ctx, dbPath, entA); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	// The index is now genuinely populated, which the lexical channel confirms.
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 5 {
		t.Fatalf("the index holds %d of 5 chunks; this test needs a full index to be "+
			"proving anything", len(got))
	}
	afterFill := vectorOnly()

	for name, got := range map[string][]string{"after adoption": afterAdopt, "after backfill": afterFill} {
		if len(got) != len(before) {
			t.Errorf("%s: vector-only returned %d results, want %d", name, len(got), len(before))
			continue
		}
		for i := range before {
			if got[i] != before[i] {
				t.Errorf("%s: vector-only ranking changed: %v vs %v", name, got, before)
				break
			}
		}
	}
}

// A default-mode caller's RESPONSE carries no fusion artifacts: vector provenance,
// and zero for both scores that only the other channel measures. A non-zero here
// would tell a caller something was fused when nothing was.
func TestEmulatorVectorOnlyResponseShape(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	// Adopted and fully indexed, so the lexical channel COULD serve, and does not.
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), QueryText: rareTerm, Limit: 10},
	})
	if err != nil {
		t.Fatalf("vector-only query: %v", err)
	}
	if len(res.Semantic) != 1 {
		t.Fatalf("got %d results, want 1", len(res.Semantic))
	}
	m := res.Semantic[0]
	if m.Channels != ChannelVector {
		t.Errorf("channels = %v, want vector alone", m.Channels)
	}
	if m.LexicalScore != 0 {
		t.Errorf("lexical score = %v on a vector-only result; the lexical channel never ran", m.LexicalScore)
	}
	if m.FusedScore != 0 {
		t.Errorf("fused score = %v on a vector-only result; nothing was fused", m.FusedScore)
	}
	if m.Distance == 0 {
		t.Error("distance is zero on a vector-only result; the cosine ranking is what this mode is")
	}
}

// Purging clears the markers and removes the enterprise's entries from the index,
// which is what reclaims the storage a plain withdrawal leaves behind
// (add-hybrid-retrieval task 12.7).
//
// The order asserted here is the one the CLI uses and it is load-bearing: adoption is
// cleared BEFORE the purge. A purge that ran while adoption still stood would be
// undone chunk by chunk as commits arrived, because the commit path stamps the marker
// from adoption, and nothing would report the storage coming back. The last stanza
// demonstrates exactly that, so the ordering is a tested property rather than a
// comment.
func TestEmulatorLexicalPurgeReclaimsTheIndex(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c2", "also holds "+rareTerm, nil)

	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 2 {
		t.Fatalf("expected both chunks indexed before the purge, got %v", got)
	}

	// Withdraw, then purge: the order the CLI uses.
	adoptEnterprise(t, s, ctx, entA, time.Time{})
	n, err := s.PurgeLexicalMarker(ctx, dbPath, entA)
	if err != nil {
		t.Fatalf("purge: %v", err)
	}
	if n != 2 {
		t.Errorf("purge unmarked %d chunks, want 2", n)
	}
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 0 {
		t.Errorf("chunks are still in the search index after a purge: %v", got)
	}
	// The chunks themselves survive: a purge reclaims INDEX storage, not memory.
	if n := countRows(t, s, ctx, "AgentVectorContext", entA, "agent-1"); n != 2 {
		t.Errorf("purge deleted chunks (%d rows remain, want 2); it must clear markers only", n)
	}

	// Idempotent: a second pass matches nothing.
	again, err := s.PurgeLexicalMarker(ctx, dbPath, entA)
	if err != nil {
		t.Fatalf("second purge: %v", err)
	}
	if again != 0 {
		t.Errorf("second purge unmarked %d chunks, want 0; it is rewriting rows that are "+
			"already clear", again)
	}

	// WHY THE ORDER MATTERS. Re-adopt without re-sweeping, then commit: the marker
	// comes straight back, so a purge run while adoption stood would silently undo
	// itself as traffic arrived.
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())
	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "c1", "holds "+rareTerm, nil)
	if got := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(got) != 1 {
		t.Errorf("after re-adoption a re-committed chunk is not indexed (%v); the marker must "+
			"follow adoption, which is why a purge has to come after the withdrawal", got)
	}
}

// seedSupersededLexical sets up the adversarial pair the two tests below share: a
// retired chunk mentioning the term ONCE and its current replacement mentioning it
// TWICE, so absent the superseded arm the CURRENT chunk outranks the retired one on
// the lexical channel. Both are left in the search index, so a miss in either test
// means a predicate excluded the row rather than that it was never indexed.
func seedSupersededLexical(t *testing.T, s *Store, ctx context.Context, dbPath string) {
	t.Helper()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	adoptEnterprise(t, s, ctx, entA, time.Now().UTC())

	commitChunk(t, s, ctx, dbPath, entA, "agent-1", "old", "a passage mentioning "+rareTerm, nil)
	now := time.Now().UTC()
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "old", VectorUpsert{
		ChunkID: "new", RawContent: rareTerm + " appears here and again " + rareTerm,
		ModelVersion: EmbeddingModelName,
		Embedding:    vec(embWidth, 0.1), ValidAt: &now,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if indexed := searchChunks(t, s, ctx, entA, "agent-1", rareTerm); len(indexed) != 2 {
		t.Fatalf("expected both chunks in the search index, got %v; these tests cannot "+
			"distinguish a working predicate from an unindexed row", indexed)
	}
}

// The superseded arm is carried by the LEXICAL channel too, and the case is the
// adversarial one this file is built around: under the selector, the chunk that must
// not come back is the CURRENT one, and it is the best literal match.
//
// A channel that ignored the arm would not merely leak a current passage into a
// history result, it would rank it first, and a caller rendering "these were later
// replaced" would present a live fact as retired.
func TestEmulatorSupersededArmOnTheLexicalChannel(t *testing.T) {
	ctx := context.Background()
	s, dbPath := newEmulatorStore(t)
	seedSupersededLexical(t, s, ctx, dbPath)

	got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("agent-1"),
		rareTerm, 10, nil, time.Time{}, time.Time{}, true), false)
	if len(got) != 1 || got[0] != "old" {
		t.Errorf("the lexical channel under the superseded selector returned %v, want [old]; "+
			"the current chunk is the best literal match and must not reach a history result", got)
	}

	// The default arm on the same data, as the control: the current chunk is the one
	// that belongs there, and it is the one the selector must have excluded above.
	if got := runLexical(t, s, ctx, lexicalQueryStmt(entA, newScopeSet("agent-1"),
		rareTerm, 10, nil, time.Time{}, time.Time{}, false), false); len(got) != 1 || got[0] != "new" {
		t.Errorf("the lexical default arm returned %v, want [new]", got)
	}
}

// The same property through the FUSED path, which is where a caller would actually
// meet it: no current chunk reaches a hybrid history result through either channel.
//
// SKIPPED ON THE EMULATOR, and the reason is structural rather than incidental. The
// lexical channel requires query TEXT (ErrHybridNeedsQueryText), and a text request
// makes the vector channel resolve its own vector through ML.PREDICT, which the
// emulator has no model for. So the fused path cannot be reached here at all, and the
// channel-level assertion above plus TestEmulatorSupersededArmRanksRetiredChunks are
// what stand in for it on this target. Kept as a real test rather than deleted so it
// runs the moment it is pointed at a Spanner that has the model.
func TestEmulatorSupersededArmOnTheFusedPath(t *testing.T) {
	ctx := context.Background()
	s, dbPath := newEmulatorStore(t)
	seedSupersededLexical(t, s, ctx, dbPath)

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{
			QueryText: rareTerm, Limit: 10, Mode: RetrievalHybrid, Superseded: true,
		},
	})
	if err != nil {
		if strings.Contains(err.Error(), "Model not found") {
			t.Skipf("target Spanner has no managed embedding model, so the fused path is unreachable: %v", err)
		}
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("hybrid superseded search: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "old" {
		t.Fatalf("hybrid superseded search returned %+v, want exactly the retired chunk", res.Semantic)
	}
	if res.Semantic[0].InvalidAt == nil {
		t.Errorf("a fused superseded match carries no valid-time end: %+v", res.Semantic[0])
	}
}
