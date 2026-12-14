package agentstore

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Submitted formations (add-remote-mcp) against a real Spanner schema. These pin
// the store's half of the contract: one formation per key, the fence that keeps a
// stale attempt from overwriting a newer one, and a recovery listing that holds
// owed work and nothing else.

func submission(key, fp string) FormationSubmission {
	return FormationSubmission{
		Key: key, Fingerprint: fp, Request: []byte("request-" + fp),
		Principal: FormationPrincipal{Kind: "api_key", ID: "user-1", APIKeyID: "key-1"},
	}
}

func TestEmulatorFormationAcceptAndResubmit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	f, created, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k1", "fp1"))
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if !created || f.State != FormationAccepted || f.Attempts != 0 || f.LeaseUntil.IsZero() {
		t.Fatalf("new formation = created %v, %+v; want a created ACCEPTED row with a lease", created, f)
	}
	if string(f.Request) != "request-fp1" || f.Principal.APIKeyID != "key-1" {
		t.Errorf("stored request/principal = %q/%+v", f.Request, f.Principal)
	}

	// Resubmitted while it is running: the same formation, nothing new.
	claimed, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	again, created, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k1", "fp1"))
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if created || again.Ref != f.Ref || again.State != FormationRunning {
		t.Fatalf("resubmit while running = created %v, %+v; want the running formation %v", created, again, f.Ref)
	}

	// Resubmitted after it finished: still the same formation.
	if err := s.FinishFormationWithoutCommit(ctx, dbPath, f.Ref, claimed.Attempts, []byte("receipt")); err != nil {
		t.Fatalf("finish: %v", err)
	}
	done, created, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k1", "fp1"))
	if err != nil {
		t.Fatalf("resubmit after finish: %v", err)
	}
	if created || done.Ref != f.Ref || done.State != FormationFinished || string(done.Receipt) != "receipt" {
		t.Fatalf("resubmit after finish = created %v, %+v", created, done)
	}
	// Terminal: the conversation and the lease are gone, and nothing was committed.
	if done.Request != nil || !done.LeaseUntil.IsZero() || done.FinishedAt.IsZero() || !done.CommittedAt.IsZero() {
		t.Errorf("finished row = %+v; want Request and LeaseUntil cleared, FinishedAt set, CommittedAt unset", done)
	}

	// The key reused with different content is refused.
	if _, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k1", "other")); !errors.Is(err, ErrFormationKeyReused) {
		t.Fatalf("reused key = %v, want ErrFormationKeyReused", err)
	}

	// Keyless submissions never collide with each other.
	a, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("", "fp2"))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("", "fp2"))
	if err != nil {
		t.Fatal(err)
	}
	if a.Ref == b.Ref {
		t.Error("two keyless submissions resolved to one formation")
	}
}

// A key FormMemory already completed is adopted: the submission answers from that
// receipt without running anything, and the key's fingerprint still applies.
func TestEmulatorFormationAdoptsAFormMemoryReceipt(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	r, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
		FormationKey: &FormationKeyWrite{Key: "fk", Fingerprint: "fp",
			Render: func(*CommitReceipt) ([]byte, error) { return []byte("sync-receipt"), nil }},
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}

	f, created, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("fk", "fp"))
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if created || f.State != FormationFinished || string(f.Receipt) != "sync-receipt" {
		t.Fatalf("adopted = created %v, %+v", created, f)
	}
	if !f.CommittedAt.Equal(r.CommitTimestamp) {
		t.Errorf("adopted CommittedAt %v != the memory's commit %v", f.CommittedAt, r.CommitTimestamp)
	}
	if !f.LeaseUntil.IsZero() {
		t.Error("an adopted formation is owed no work, but carries a lease")
	}
	if _, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("fk", "different")); !errors.Is(err, ErrFormationKeyReused) {
		t.Errorf("reused synchronous key = %v, want ErrFormationKeyReused", err)
	}
}

// A FAILED formation wrote nothing, so resubmitting its content starts over.
func TestEmulatorFormationResubmitReplacesAFailure(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	f, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k", "fp"))
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FailFormation(ctx, dbPath, f.Ref, c.Attempts, "MODEL_UNREACHABLE", "the model did not answer"); err != nil {
		t.Fatal(err)
	}
	failed, err := s.GetFormation(ctx, dbPath, entA, sc, f.Ref.FormationID())
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != FormationFailed || failed.FailureReason != "MODEL_UNREACHABLE" || failed.Request != nil {
		t.Fatalf("failed row = %+v", failed)
	}

	again, created, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k", "fp"))
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if !created || again.Ref == f.Ref || again.State != FormationAccepted {
		t.Fatalf("resubmit after failure = created %v, %+v; want a new ACCEPTED formation", created, again)
	}
	if _, err := s.GetFormation(ctx, dbPath, entA, sc, f.Ref.FormationID()); !errors.Is(err, ErrFormationNotFound) {
		t.Errorf("the replaced failure is still readable: %v", err)
	}
}

// A claim is exclusive while its lease holds, and every later transition of an
// attempt whose lease lapsed and was reclaimed is refused.
func TestEmulatorFormationFenceRefusesAStaleAttempt(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	f, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k", "fp"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Second)
	if err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if _, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Second); !errors.Is(err, ErrFormationNotClaimable) {
		t.Fatalf("claim under a live lease = %v, want ErrFormationNotClaimable", err)
	}

	time.Sleep(1500 * time.Millisecond) // the first attempt's lease lapses
	second, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Minute)
	if err != nil {
		t.Fatalf("reclaim after the lease lapsed: %v", err)
	}
	if second.Attempts != first.Attempts+1 {
		t.Fatalf("reclaim attempts = %d, want %d", second.Attempts, first.Attempts+1)
	}

	for name, err := range map[string]error{
		"finish":  s.FinishFormationWithoutCommit(ctx, dbPath, f.Ref, first.Attempts, []byte("stale")),
		"fail":    s.FailFormation(ctx, dbPath, f.Ref, first.Attempts, "X", "stale"),
		"requeue": s.RequeueFormation(ctx, dbPath, f.Ref, first.Attempts, 0),
	} {
		if !errors.Is(err, ErrFormationFenced) {
			t.Errorf("stale %s = %v, want ErrFormationFenced", name, err)
		}
	}
	now, err := s.GetFormation(ctx, dbPath, entA, sc, f.Ref.FormationID())
	if err != nil {
		t.Fatal(err)
	}
	if now.State != FormationRunning || now.Attempts != second.Attempts {
		t.Fatalf("after stale transitions = %+v; the newer attempt must still own it", now)
	}
	if err := s.FinishFormationWithoutCommit(ctx, dbPath, f.Ref, second.Attempts, []byte("ok")); err != nil {
		t.Fatalf("current attempt finish: %v", err)
	}
	if _, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Minute); !errors.Is(err, ErrFormationNotClaimable) {
		t.Errorf("claim of a finished formation = %v, want ErrFormationNotClaimable", err)
	}
}

// The recovery listing holds due work only: not a formation under a live lease,
// not one requeued into the future, and not a terminal one.
func TestEmulatorFormationOwedListing(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entB, "agent-2")
	scA, scB := newScopeSet("agent-1"), newScopeSet("agent-2")

	due, _, _ := s.AcceptFormation(ctx, dbPath, entA, scA, submission("due", "1"))
	dueOther, _, _ := s.AcceptFormation(ctx, dbPath, entB, scB, submission("due-b", "1"))
	held, _, _ := s.AcceptFormation(ctx, dbPath, entA, scA, submission("held", "1"))
	later, _, _ := s.AcceptFormation(ctx, dbPath, entA, scA, submission("later", "1"))
	done, _, _ := s.AcceptFormation(ctx, dbPath, entA, scA, submission("done", "1"))

	if _, err := s.ClaimFormation(ctx, dbPath, held.Ref, time.Hour); err != nil {
		t.Fatal(err)
	}
	lc, err := s.ClaimFormation(ctx, dbPath, later.Ref, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RequeueFormation(ctx, dbPath, later.Ref, lc.Attempts, time.Hour); err != nil {
		t.Fatal(err)
	}
	dc, err := s.ClaimFormation(ctx, dbPath, done.Ref, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishFormationWithoutCommit(ctx, dbPath, done.Ref, dc.Attempts, nil); err != nil {
		t.Fatal(err)
	}

	owed, err := s.ListOwedFormations(ctx, dbPath, 100)
	if err != nil {
		t.Fatalf("list owed: %v", err)
	}
	got := map[FormationRef]bool{}
	for _, r := range owed {
		got[r] = true
	}
	// Across enterprises: recovery serves the region.
	for _, want := range []FormationRef{due.Ref, dueOther.Ref} {
		if !got[want] {
			t.Errorf("owed listing is missing due formation %v", want)
		}
	}
	for name, ref := range map[string]FormationRef{"held": held.Ref, "requeued": later.Ref, "finished": done.Ref} {
		if got[ref] {
			t.Errorf("owed listing includes the %s formation %v", name, ref)
		}
	}
	if n, _ := s.ListOwedFormations(ctx, dbPath, 1); len(n) != 1 {
		t.Errorf("limit 1 returned %d refs", len(n))
	}
}

// A formation from another scope reads as not found, and the record goes with
// its workspace.
func TestEmulatorFormationScopeAndCascade(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")

	f, _, err := s.AcceptFormation(ctx, dbPath, entA, newScopeSet("agent-1"), submission("k", "fp"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetFormation(ctx, dbPath, entA, newScopeSet("agent-2"), f.Ref.FormationID()); !errors.Is(err, ErrFormationNotFound) {
		t.Errorf("read from another scope = %v, want ErrFormationNotFound", err)
	}
	if _, err := s.GetFormation(ctx, dbPath, entB, newScopeSet("agent-1"), f.Ref.FormationID()); !errors.Is(err, ErrFormationNotFound) {
		t.Errorf("read from another enterprise = %v, want ErrFormationNotFound", err)
	}

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	if n := countRows(t, s, ctx, "AgentFormations", entA, "agent-1"); n != 0 {
		t.Fatalf("cascade failed: AgentFormations still has %d rows for the destroyed workspace", n)
	}
}

// A formation that writes memory finishes IN the commit that writes it, so the
// finished status and the memory are one fact; and an attempt that lost its
// formation to a newer one writes no memory at all.
func TestEmulatorFormationFinishesWithItsMemory(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	f, _, err := s.AcceptFormation(ctx, dbPath, entA, sc, submission("k", "fp"))
	if err != nil {
		t.Fatal(err)
	}
	stale, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	current, err := s.ClaimFormation(ctx, dbPath, f.Ref, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	commit := func(attempt int64, chunk string) (*CommitReceipt, error) {
		return s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: chunk, RawContent: chunk, Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
			FormationFinish: &FormationFinishWrite{Ref: f.Ref, Attempt: attempt,
				Render: func(rc *CommitReceipt) ([]byte, error) {
					if !rc.CommitTimestamp.IsZero() {
						t.Error("render saw a commit timestamp; it cannot exist before the transaction commits")
					}
					return []byte("receipt-" + chunk), nil
				}},
		})
	}

	// The stale attempt is fenced, and its memory never lands.
	if _, err := commit(stale.Attempts, "stale-chunk"); !errors.Is(err, ErrFormationFenced) {
		t.Fatalf("stale attempt's commit = %v, want ErrFormationFenced", err)
	}
	if n := countRows(t, s, ctx, "AgentVectorContext", entA, "agent-1"); n != 0 {
		t.Fatalf("a fenced commit wrote %d chunks", n)
	}

	r, err := commit(current.Attempts, "chunk")
	if err != nil {
		t.Fatalf("current attempt's commit: %v", err)
	}
	done, err := s.GetFormation(ctx, dbPath, entA, sc, f.Ref.FormationID())
	if err != nil {
		t.Fatal(err)
	}
	if done.State != FormationFinished || string(done.Receipt) != "receipt-chunk" {
		t.Fatalf("after commit = %+v", done)
	}
	if !done.CommittedAt.Equal(r.CommitTimestamp) || !done.FinishedAt.Equal(r.CommitTimestamp) {
		t.Errorf("CommittedAt %v / FinishedAt %v, want the memory's commit %v", done.CommittedAt, done.FinishedAt, r.CommitTimestamp)
	}
	if done.Request != nil || !done.LeaseUntil.IsZero() {
		t.Error("a finished formation still holds its conversation or a lease")
	}

	// Finished: a second commit under the same attempt is fenced too.
	if _, err := commit(current.Attempts, "again"); !errors.Is(err, ErrFormationFenced) {
		t.Errorf("commit after finish = %v, want ErrFormationFenced", err)
	}
}
