package agentstore

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"google.golang.org/grpc/codes"
)

// Emulator verification for the scope volume counter (add-scope-volume-bounds,
// Phase 1). Every test asserts against the stored row AND, where it matters, a real
// COUNT(*), since the counter is only useful if the two agree.

// readVolume returns a scope's stored count and whether it has a row at all.
func readVolume(t *testing.T, s *Store, ctx context.Context, entID, agentID string) (int64, bool) {
	t.Helper()
	row, err := s.cp.Single().ReadRow(ctx, volumeTable, spanner.Key{entID, agentID}, []string{"ChunkCount"})
	if spanner.ErrCode(err) == codes.NotFound {
		return 0, false
	}
	if err != nil {
		t.Fatalf("read volume %s/%s: %v", entID, agentID, err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatalf("decode volume: %v", err)
	}
	return n, true
}

func mustVolume(t *testing.T, s *Store, ctx context.Context, entID, agentID string, want int64) {
	t.Helper()
	got, ok := readVolume(t, s, ctx, entID, agentID)
	if !ok {
		t.Fatalf("scope %s has no volume row, want count %d", agentID, want)
	}
	if got != want {
		t.Fatalf("scope %s volume = %d, want %d", agentID, got, want)
	}
	if actual := countRows(t, s, ctx, "AgentVectorContext", entID, agentID); actual != got {
		t.Fatalf("scope %s volume %d disagrees with the real row count %d", agentID, got, actual)
	}
}

// mustSpawnLegacy creates a scope the way one looked BEFORE the counter existed:
// spawned, then stripped of the zero volume row InsertAgent now writes at birth.
func mustSpawnLegacy(t *testing.T, s *Store, dbPath, entID, agentID string) {
	t.Helper()
	mustSpawn(t, s, dbPath, entID, agentID)
	if _, err := s.cp.Apply(context.Background(), []*spanner.Mutation{spanner.Delete(volumeTable, spanner.Key{entID, agentID})}); err != nil {
		t.Fatalf("strip volume row: %v", err)
	}
}

func chunk(id string, base float32) VectorUpsert {
	return VectorUpsert{ChunkID: id, RawContent: id, Embedding: vec(embWidth, base), ModelVersion: EmbeddingModelName}
}

// seedRawChunks writes chunk rows DIRECTLY, bypassing the commit path, the way every
// chunk written before the counter existed arrived: no volume row, and no
// AssertedAt (pre-temporal chunks have NULL there, which is the case the counter's
// existence set must not confuse with "new").
func seedRawChunks(t *testing.T, s *Store, ctx context.Context, entID, agentID string, ids ...string) {
	t.Helper()
	var muts []*spanner.Mutation
	for i, id := range ids {
		muts = append(muts, spanner.Insert("AgentVectorContext",
			[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "RawContent", "Embedding", "ModelVersion", "CreatedAt"},
			[]any{entID, agentID, id, id, vec(embWidth, 0.1+float32(i)*0.01), EmbeddingModelName, spanner.CommitTimestamp}))
	}
	if _, err := s.cp.Apply(ctx, muts); err != nil {
		t.Fatalf("seed raw chunks: %v", err)
	}
}

// Task 1.4: only ids the scope did not hold add to the count, and one id named twice
// in a commit counts once.
func TestEmulatorVolumeCountsNewIdsOnly(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	commit := func(vs ...VectorUpsert) {
		t.Helper()
		if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{Vectors: vs}); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	commit(chunk("c1", 0.1), chunk("c2", 0.2))
	mustVolume(t, s, ctx, entA, "agent-1", 2)

	// The trap: an unchanged re-commit must not climb.
	commit(chunk("c1", 0.1), chunk("c2", 0.2))
	mustVolume(t, s, ctx, entA, "agent-1", 2)

	// A mixed commit adds exactly its new id.
	commit(chunk("c2", 0.25), chunk("c3", 0.3))
	mustVolume(t, s, ctx, entA, "agent-1", 3)

	// The same new id twice in one commit is one row.
	commit(chunk("c4", 0.4), chunk("c4", 0.4))
	mustVolume(t, s, ctx, entA, "agent-1", 4)
}

// A new scope is born COUNTED at zero, so it never reads as unknown and the sweep
// is only ever needed for scopes that predate the counter.
func TestEmulatorVolumeNewScopeIsCountedAtZero(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustVolume(t, s, ctx, entA, "agent-1", 0)
}

// A commit that carries no chunk neither creates nor touches the row: a legacy
// scope that has only ever held graph or log memory stays uncounted until the sweep
// or its first chunk, which costs such commits nothing.
func TestEmulatorVolumeIgnoresChunklessCommits(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnLegacy(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:   &LogStep{StepID: "s1"},
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if _, ok := readVolume(t, s, ctx, entA, "agent-1"); ok {
		t.Fatal("a commit carrying no chunk created a volume row")
	}
}

// Task 1.4, the pre-temporal half of the trap: a chunk whose AssertedAt is NULL has
// no assertion start, but it exists, and re-committing it must not count it again.
func TestEmulatorVolumeRecommitOfPreTemporalChunkDoesNotInflate(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnLegacy(t, s, dbPath, entA, "agent-1")
	seedRawChunks(t, s, ctx, entA, "agent-1", "legacy")

	// First commit to the uncounted scope: establishes 1 from the real count, adds 0.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{chunk("legacy", 0.1)},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 1)
}

// Task 1.5: a supersession adds its replacement, and the retired chunk still counts.
func TestEmulatorVolumeSupersessionIncreasesCount(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{Vectors: []VectorUpsert{chunk("c1", 0.1)}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	next := chunk("c2", 0.2)
	nextValid := time.Now().Add(-time.Second).UTC()
	next.ValidAt = &nextValid
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, sc, "c1", next); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 2)
}

// Task 1.6: the count is written in the commit's own transaction, so a commit that
// fails leaves it exactly where it was.
func TestEmulatorVolumeRollsBackWithTheCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "dup"},
		Vectors: []VectorUpsert{chunk("c1", 0.1)},
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 1)

	// Fails wholesale on the reused StepId, after the vector section has run.
	_, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "dup"},
		Vectors: []VectorUpsert{chunk("c2", 0.2), chunk("c3", 0.3)},
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("want AlreadyExists on the reused step, got %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 1)
}

// Task 1.7: destroying a scope removes its count by the same cascade that removes
// its memory, with no cleanup step of its own.
func TestEmulatorVolumeCascadesWithTheScope(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: []VectorUpsert{chunk("c1", 0.1)}}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 1)
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	if n := countRows(t, s, ctx, volumeTable, entA, "agent-1"); n != 0 {
		t.Fatalf("volume row outlived its scope: %d rows", n)
	}
}

// Task 1.8: a scope populated before the counter existed is established from its
// REAL count on its first commit, not from the number of ids that commit added.
func TestEmulatorVolumeEstablishedFromRealCount(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnLegacy(t, s, dbPath, entA, "agent-1")
	seedRawChunks(t, s, ctx, entA, "agent-1", "old-1", "old-2", "old-3")
	if _, ok := readVolume(t, s, ctx, entA, "agent-1"); ok {
		t.Fatal("precondition: a raw-seeded scope must start uncounted")
	}

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{chunk("old-2", 0.2), chunk("new-1", 0.5)},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 4)
}

// Task 1.9: the sweep establishes an uncounted scope from its real count, leaves a
// counted one alone, and can run any number of times.
func TestEmulatorVolumeSweepIsIdempotent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnLegacy(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")
	seedRawChunks(t, s, ctx, entA, "agent-1", "a", "b")
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-2"), &MemoryCommit{Vectors: []VectorUpsert{chunk("x", 0.1)}}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	established, n, err := s.EstablishScopeVolume(ctx, dbPath, entA, "agent-1")
	if err != nil || !established || n != 2 {
		t.Fatalf("establish uncounted scope: established=%v n=%d err=%v, want true 2 nil", established, n, err)
	}
	mustVolume(t, s, ctx, entA, "agent-1", 2)

	// Already counted, by the sweep and by a commit respectively: both left alone.
	for _, id := range []string{"agent-1", "agent-2"} {
		established, _, err := s.EstablishScopeVolume(ctx, dbPath, entA, id)
		if err != nil || established {
			t.Fatalf("re-establish %s: established=%v err=%v, want false nil", id, established, err)
		}
	}
	if _, _, err := s.EstablishScopeVolume(ctx, dbPath, entA, "ghost"); err != ErrAgentNotFound {
		t.Fatalf("establish a missing scope: got %v, want ErrAgentNotFound", err)
	}
}

// Task 1.9, the race: a sweep establishing a scope while commits keep adding to it
// must still land on the true count. Whichever of the two establishes first, the
// other either sees the row or retries against it.
func TestEmulatorVolumeSweepRacesCommits(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawnLegacy(t, s, dbPath, entA, "agent-1")
	seedRawChunks(t, s, ctx, entA, "agent-1", "seed-1", "seed-2", "seed-3")

	const commits = 6
	var wg sync.WaitGroup
	errs := make(chan error, commits+1)
	for i := 0; i < commits; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
				Vectors: []VectorUpsert{chunk(fmt.Sprintf("race-%d", i), 0.5+float32(i)*0.01)},
			})
			errs <- err
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, err := s.EstablishScopeVolume(ctx, dbPath, entA, "agent-1")
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent write: %v", err)
		}
	}
	mustVolume(t, s, ctx, entA, "agent-1", 3+commits)
}

// Task 1.10: the verification pass reports an uncounted scope as uncounted and a
// drifting one as drift, and nothing else.
func TestEmulatorVolumeVerificationReportsGapsAndDrift(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	for _, id := range []string{"clean", "drift"} {
		mustSpawn(t, s, dbPath, entA, id)
	}
	mustSpawnLegacy(t, s, dbPath, entA, "uncounted")
	mustSpawn(t, s, dbPath, entB, "other-tenant")
	for _, id := range []string{"clean", "drift"} {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet(id), &MemoryCommit{Vectors: []VectorUpsert{chunk("c1", 0.1), chunk("c2", 0.2)}}); err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
	}
	seedRawChunks(t, s, ctx, entA, "uncounted", "u1")
	// A writer that forgot the counter, simulated by moving the stored figure.
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{volumeMutation(entA, "drift", 7)}); err != nil {
		t.Fatalf("simulate drift: %v", err)
	}

	checks, err := s.VerifyScopeVolumes(ctx, dbPath, entA)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	got := map[string]VolumeCheck{}
	for _, c := range checks {
		got[c.AgentInstanceID] = c
	}
	if len(got) != 3 {
		t.Fatalf("verified %d scopes, want exactly entA's 3 (another tenant's scope must not appear): %+v", len(got), checks)
	}
	if c := got["clean"]; !c.Counted || c.Drift() || c.Actual != 2 {
		t.Errorf("clean scope misreported: %+v", c)
	}
	if c := got["drift"]; !c.Drift() || c.Count != 7 || c.Actual != 2 {
		t.Errorf("drifting scope not reported as drift: %+v", c)
	}
	if c := got["uncounted"]; c.Counted || c.Drift() || c.Actual != 1 {
		t.Errorf("uncounted scope misreported: %+v", c)
	}
}
