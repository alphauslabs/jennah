package agentstore

import (
	"context"
	"errors"
	"testing"
	"time"
)

// QueryMemory's read-only transaction inlines its begin into the first statement
// (fix-query-begin-round-trip). These tests pin the two things that move with it:
// the failure path of a first statement, after which the transaction can no longer
// serve a statement, and
// the read timestamp, which now comes from the first statement's metadata rather
// than from a BeginTransaction RPC.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/agentstore/ -run TestEmulatorInlinedBegin -v

// A text query's first statement is the embedding statement, and ML.PREDICT always
// fails on the emulator (it has no model), so every such query here runs the
// failed-inlined-begin path. It must come back with an error promptly rather than
// hang waiting for a transaction id that never arrives, and the failure must not
// leak into the next query on the same scope, which gets a transaction of its own.
func TestEmulatorInlinedBeginFirstStatementFailure(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")
	if _, err := s.CommitMemory(context.Background(), dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "step-1"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "hello", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// The bound is generous for an emulator round trip and far short of anything a
	// caller would wait on. A hang would surface as the deadline instead.
	const bound = 10 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	start := time.Now()
	// The log section rides along so there IS a later statement that would block
	// until the deadline, had QueryMemory continued past the first error: a failed
	// inlined begin leaves the transaction waiting for an id that never arrives.
	_, err := s.QueryMemory(ctx, dbPath, entA, sc, &MemoryQuery{
		Semantic: &SemanticQuery{QueryText: "hello", Limit: 5},
		Log:      &LogQuerySpec{Limit: 5},
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a text query on the emulator must fail at its ML.PREDICT statement, got no error")
	}
	if errors.Is(err, context.DeadlineExceeded) || elapsed >= bound {
		t.Fatalf("the failed first statement hung for %v: %v", elapsed, err)
	}
	t.Logf("first-statement failure returned in %v: %v", elapsed, err)

	// The next query on the same scope is unaffected.
	res, err := s.QueryMemory(context.Background(), dbPath, entA, sc, &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), Limit: 5},
		Log:      &LogQuerySpec{Limit: 5},
	})
	if err != nil {
		t.Fatalf("the query after a failed first statement: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "c1" {
		t.Fatalf("semantic after a failed first statement: %+v", res.Semantic)
	}
	if len(res.Log) != 1 || res.Log[0].StepID != "step-1" {
		t.Fatalf("log after a failed first statement: %+v", res.Log)
	}
}

// ReadTimestamp now comes from the first statement's result metadata. It must be set
// whichever section issues that statement, and an AsOf query must report exactly the
// timestamp it asked for, which is what shows the bound travelled with the inlined
// begin.
func TestEmulatorInlinedBeginReadTimestamp(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")
	r1, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "first"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "first", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	})
	if err != nil {
		t.Fatalf("commit 1: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "second"},
		Vectors: []VectorUpsert{{ChunkID: "c2", RawContent: "second", Embedding: vec(embWidth, 0.5), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit 2: %v", err)
	}

	shapes := []struct {
		name string
		q    MemoryQuery
	}{
		{"vector-only", MemoryQuery{Semantic: &SemanticQuery{Embedding: vec(embWidth, 0.1), Limit: 10}}},
		{"log-only", MemoryQuery{Log: &LogQuerySpec{Limit: 10}}},
	}
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			// Strong: a timestamp is reported, and it is no earlier than the last
			// commit, whose rows the query saw.
			q := sh.q
			res, err := s.QueryMemory(ctx, dbPath, entA, sc, &q)
			if err != nil {
				t.Fatalf("strong query: %v", err)
			}
			if res.ReadTimestamp.IsZero() {
				t.Fatal("strong query reported no read timestamp")
			}
			if n := len(res.Semantic) + len(res.Log); n != 2 {
				t.Fatalf("strong query should see both commits, saw %d rows", n)
			}

			// AsOf: exactly the requested timestamp, and only the first commit's rows.
			q = sh.q
			q.AsOf = r1.CommitTimestamp
			past, err := s.QueryMemory(ctx, dbPath, entA, sc, &q)
			if err != nil {
				t.Fatalf("asOf query: %v", err)
			}
			if !past.ReadTimestamp.Equal(r1.CommitTimestamp) {
				t.Fatalf("asOf query read at %v, asked for %v", past.ReadTimestamp, r1.CommitTimestamp)
			}
			if n := len(past.Semantic) + len(past.Log); n != 1 {
				t.Fatalf("asOf query should see only the first commit, saw %d rows", n)
			}
		})
	}
}
