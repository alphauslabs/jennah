package agentstore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/alphauslabs/jennah/pkg/authstore"
	"github.com/alphauslabs/jennah/pkg/authz"
	"github.com/alphauslabs/jennah/pkg/cpcache"
	"google.golang.org/grpc/codes"
)

// This is the end-to-end verification suite for the agent-platform data plane,
// gated on SPANNER_EMULATOR_HOST. It runs the real Store against a Spanner
// emulator (control plane + data plane collapsed into one database, which is fine
// for a test) to verify the behaviors that unit tests can't: interleave+cascade,
// row-level tenant isolation, atomic multi-section commit + rollback,
// read-your-writes, and snapshot/asOf consistency.
//
//	SPANNER_EMULATOR_HOST=localhost:9010 go test ./internal/agentstore/ -run TestEmulator -v
//
// The shared data-plane schema is provisioned once, statement-by-statement,
// skipping the ANN vector index and property graph the emulator does not support;
// every other object (the tables + interleave/cascade) is real.

const verifyProject = "test-project"
const verifyInstance = "test-instance"
const embWidth = 8 // tiny embedding width for tests

// entA / entB are two distinct enterprises (valid UUIDv4s) used for isolation.
const entA = "11111111-1111-4111-8111-111111111111"
const entB = "22222222-2222-4222-8222-222222222222"

// blanketSelectors is the unrestricted agent reach, used by tests that exercise
// listing mechanics (ordering, pagination, tenancy) rather than the selector
// filter itself. The filter has its own test: TestEmuListAgentsFiltersBySelectors.
func blanketSelectors() authz.SelectorSet {
	return authz.NewSelectorSet(authz.BlanketSelector)
}

// blanketGrants is what root and admin resolve to: the blanket selector in EVERY
// namespace. The listing matches each row against the namespace its kind selects,
// so a grant blanket in one namespace only would hide the other kind's rows, which
// is a different test from the one most callers here mean to write.
func blanketGrants() authz.SelectorGrants {
	return authz.BlanketGrants()
}

func skipIfNoEmulator(t *testing.T) {
	t.Helper()
	if os.Getenv("SPANNER_EMULATOR_HOST") == "" {
		t.Skip("SPANNER_EMULATOR_HOST not set; skipping emulator integration test")
	}
}

func newEmulatorStore(t *testing.T) (*Store, string) {
	t.Helper()
	skipIfNoEmulator(t)
	ctx := context.Background()

	dac, err := database.NewDatabaseAdminClient(ctx)
	if err != nil {
		t.Fatalf("db admin client: %v", err)
	}
	t.Cleanup(func() { dac.Close() })

	dbID := "verify_db"
	parent := "projects/" + verifyProject + "/instances/" + verifyInstance
	dbPath := parent + "/databases/" + dbID
	_ = dac.DropDatabase(ctx, &databasepb.DropDatabaseRequest{Database: dbPath})
	cop, err := dac.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{
		Parent:          parent,
		CreateStatement: "CREATE DATABASE `" + dbID + "`",
	})
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatalf("wait create database: %v", err)
	}

	applyDDLBatch(t, dac, dbPath, ControlPlaneDDL)
	// authstore's control-plane tables, applied from ITS OWN declaration rather than
	// a copy: the lexical-adoption fallback read (lexical.go) names Enterprises, and a
	// hand-maintained duplicate of that table here would drift from the real one
	// exactly when a column this package reads is added to it.
	applyDDLBatch(t, dac, dbPath, authstore.DDL)

	sc, err := spanner.NewClient(ctx, dbPath)
	if err != nil {
		t.Fatalf("spanner client: %v", err)
	}
	t.Cleanup(func() { sc.Close() })

	dp := func(ctx context.Context, _ string) (*spanner.Client, error) { return sc, nil }
	// The store is built BEFORE the data-plane schema so provisioning can go through
	// the store's own conditional path for the search index, which needs a data
	// client to check INFORMATION_SCHEMA.
	s := New(sc, dac, dp)
	provisionDataPlane(t, s, dbPath)
	return s, dbPath
}

func applyDDLBatch(t *testing.T, dac *database.DatabaseAdminClient, dbPath string, stmts []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	op, err := dac.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: stmts})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("apply DDL batch: %v", err)
	}
}

// provisionDataPlane applies the shared data-plane schema DDL one statement at a
// time, skipping the property graph the emulator rejects. (There is no vector index
// to skip — search is exact COSINE KNN.) Any other failure is fatal.
//
// The lexical channel's search index IS provisioned here: the emulator supports the
// whole shape, a conditional TOKENLIST generated column, multi-column PARTITION BY,
// STORING, and the null filter (verified 2026-09-01). That is worth more than it
// looks, because it means the lexical statement's predicates can be tested here
// rather than only against prod, which is where the adversarial cases in this change
// live (a superseded chunk being the best literal match, a metadata-excluded chunk,
// another tenant's slice).
//
// It goes through the store's own ensureLexicalIndex rather than being applied
// directly, because CREATE SEARCH INDEX has no IF NOT EXISTS form and the presence
// check is therefore the only thing making re-provisioning safe. Calling the real one
// is what lets TestEmulatorDataPlaneDDLIsIdempotent cover it.
func provisionDataPlane(t *testing.T, s *Store, dbPath string) {
	t.Helper()
	for _, stmt := range DataPlaneSchemaDDL(embWidth) {
		if strings.Contains(stmt, "PROPERTY GRAPH") {
			t.Logf("skipping unsupported-on-emulator DDL: %s", firstLine(stmt))
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		op, err := s.admin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: dbPath, Statements: []string{stmt}})
		if err == nil {
			err = op.Wait(ctx)
		}
		cancel()
		if err != nil {
			t.Fatalf("provision data-plane stmt %q: %v", firstLine(stmt), err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.ensureLexicalIndex(ctx, dbPath); err != nil {
		t.Fatalf("provision lexical search index: %v", err)
	}
}

func firstLine(s string) string {
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		return s[:nl]
	}
	return s
}

func vec(n int, base float32) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = base + float32(i)*0.01
	}
	return out
}

// mustSpawn inserts an agent (control-plane directory + data-plane AgentInstances)
// into the shared, already-provisioned schema.
func mustSpawn(t *testing.T, s *Store, dbPath, entID, agentID string) {
	t.Helper()
	a := &Agent{EnterpriseID: entID, AgentInstanceID: agentID, AgentName: agentID, Region: "us-east-1", Status: StatusActive}
	if err := s.InsertAgent(context.Background(), dbPath, a); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
}

// A full multi-section commit is atomic and immediately visible to a query
// (read-your-writes across all types), and the receipt reports per-type counts.
func TestEmulatorCommitAndReadYourWrites(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	c := &MemoryCommit{
		Log: &LogStep{StepID: "step-1", ThoughtProcess: "think", ToolUsed: "search", ToolInput: "q", ToolOutput: "r"},
		Vectors: []VectorUpsert{
			{ChunkID: "chunk-1", RawContent: "hello", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "chunk-2", RawContent: "world", Embedding: vec(embWidth, 0.5), ModelVersion: EmbeddingModelName},
		},
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "Entity"}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "SELF"}},
	}
	r, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), c)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if r.ExecutionLogRows != 1 || r.VectorRows != 2 || r.GraphNodeRows != 1 || r.GraphEdgeRows != 1 {
		t.Fatalf("receipt counts wrong: %+v", r)
	}
	if r.CommitTimestamp.IsZero() {
		t.Fatal("receipt has no commit timestamp")
	}

	// Read-your-writes: the log section sees the step immediately.
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("query log: %v", err)
	}
	if len(res.Log) != 1 || res.Log[0].StepID != "step-1" {
		t.Fatalf("log read-your-writes failed: %+v", res.Log)
	}
	if res.ReadTimestamp.IsZero() {
		t.Fatal("query returned no read timestamp")
	}
}

// A commit for an agent that does not exist under the tenant is rejected and
// writes nothing.
func TestEmulatorCommitRejectsUnknownAgent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("ghost"), &MemoryCommit{
		Log: &LogStep{StepID: "x"},
	})
	if err != ErrAgentNotFound {
		t.Fatalf("want ErrAgentNotFound for unknown agent, got %v", err)
	}
	// Nothing was written for the ghost agent.
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("ghost"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Log) != 0 {
		t.Fatalf("ghost agent should have no rows, got %d", len(res.Log))
	}
}

// A commit whose one section fails (duplicate log StepId via Insert) rolls back
// every section — the accompanying vector must not be persisted.
func TestEmulatorCommitIsAtomic(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Seed a log step so a second Insert of the same StepId collides.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Log: &LogStep{StepID: "dup"}}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	// This commit must fail wholesale (duplicate StepId) and NOT write the vector.
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "dup"},
		Vectors: []VectorUpsert{{ChunkID: "orphan", RawContent: "x", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName}},
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("want AlreadyExists on duplicate step, got %v", err)
	}
	// The vector from the failed commit must be absent.
	row, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "orphan"}, []string{"ChunkId"})
	if spanner.ErrCode(err) != codes.NotFound {
		t.Fatalf("orphan vector should not exist (atomic rollback), got row=%v err=%v", row, err)
	}
}

// LogIfAbsent (fix-reform-step-conflict) lets the formation path converge on a step
// an earlier formation already recorded: the commit keeps that step untouched and
// writes the rest. Without the flag the log is exactly as append-only as above.
func TestEmulatorCommitLogIfAbsent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	sc := newScopeSet("agent-1")

	chunk := func(id string) []VectorUpsert {
		return []VectorUpsert{{ChunkID: id, RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}}
	}
	first, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log: &LogStep{
			StepID:    "frm_one",
			ToolUsed:  "memory:form",
			ToolInput: "[0] user: i moved to osaka\n",
			Metadata:  map[string]string{"jennah.turn_offsets": "0"},
		},
		Vectors:     chunk("fct_first"),
		LogIfAbsent: true,
	})
	if err != nil {
		t.Fatalf("first commit: %v", err)
	}
	if first.ExecutionLogRows != 1 {
		t.Fatalf("first commit wrote %d log rows, want 1", first.ExecutionLogRows)
	}
	before, err := s.LogStepsByID(ctx, dbPath, entA, sc, []string{"frm_one"})
	if err != nil {
		t.Fatalf("read step: %v", err)
	}

	// The same step again, rendered differently (as a case or whitespace variant of
	// the conversation would be), with new memory: the memory lands, the step does not
	// change.
	second, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log: &LogStep{
			StepID:    "frm_one",
			ToolUsed:  "memory:form",
			ToolInput: "[0] user: I moved to  Osaka\n",
			Metadata:  map[string]string{"jennah.turn_offsets": "9"},
		},
		Vectors:     chunk("fct_second"),
		LogIfAbsent: true,
	})
	if err != nil {
		t.Fatalf("re-commit with LogIfAbsent should succeed, got: %v", err)
	}
	if second.ExecutionLogRows != 0 || second.VectorRows != 1 {
		t.Fatalf("re-commit receipt = %+v, want 0 log rows and 1 vector row", second)
	}
	after, err := s.LogStepsByID(ctx, dbPath, entA, sc, []string{"frm_one"})
	if err != nil {
		t.Fatalf("read step again: %v", err)
	}
	b, a := before["frm_one"], after["frm_one"]
	if a.ToolInput != b.ToolInput || !a.Timestamp.Equal(b.Timestamp) || a.Metadata["jennah.turn_offsets"] != "0" {
		t.Fatalf("recorded step changed: before %+v, after %+v", b, a)
	}
	if _, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "fct_second"}, []string{"ChunkId"}); err != nil {
		t.Fatalf("second commit's chunk missing: %v", err)
	}

	// Without the flag, the same re-commit is the append-only conflict, and atomic.
	_, err = s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Log:     &LogStep{StepID: "frm_one", ToolUsed: "memory:form"},
		Vectors: chunk("fct_third"),
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("want AlreadyExists without LogIfAbsent, got %v", err)
	}
	if _, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "fct_third"}, []string{"ChunkId"}); spanner.ErrCode(err) != codes.NotFound {
		t.Fatalf("refused commit's chunk should not exist, got %v", err)
	}
}

// Graph node and edge writes are idempotent (InsertOrUpdate): re-committing an
// existing NodeId/EdgeId succeeds and replaces the row's mutable fields rather
// than failing the commit (unlike an append-only log StepId, above). A caller can
// re-assert the same node/edge without tracking what it already wrote.
func TestEmulatorGraphWritesAreIdempotent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	first := &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "First"}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "SELF"}},
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), first); err != nil {
		t.Fatalf("first graph commit: %v", err)
	}

	// Re-commit the SAME ids with a changed label — must succeed (create-or-replace),
	// not fail with AlreadyExists.
	second := &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "Second"}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "SELF"}},
	}
	r, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), second)
	if err != nil {
		t.Fatalf("idempotent re-commit should succeed, got: %v", err)
	}
	if r.GraphNodeRows != 1 || r.GraphEdgeRows != 1 {
		t.Fatalf("receipt counts wrong on re-commit: %+v", r)
	}

	// The node's mutable field reflects the latest write, and there is still exactly
	// one row for the id (PK uniqueness — InsertOrUpdate replaced, did not duplicate).
	row, err := s.cp.Single().ReadRow(ctx, "GraphNodes", spanner.Key{entA, "agent-1", "n1"}, []string{"Label"})
	if err != nil {
		t.Fatalf("read node back: %v", err)
	}
	var label string
	if err := row.Columns(&label); err != nil {
		t.Fatalf("decode label: %v", err)
	}
	if label != "Second" {
		t.Fatalf("re-commit did not replace label: got %q, want %q", label, "Second")
	}
}

// InspectMemory lists stored rows without a query anchor. Commit one row in each
// section, then inspect and verify each comes back (vector content only — the
// ChunkInfo type has no embedding field, so a large vector cannot leak), that a
// single-section request lists only that section, and that the (EnterpriseId,
// AgentInstanceId) clamp still applies.
func TestEmulatorInspectMemory(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	commit := &MemoryCommit{
		Log:     &LogStep{StepID: "s1", ThoughtProcess: "thinking"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "hello world", Embedding: make([]float32, embWidth)}},
		Nodes:   []GraphNodeWrite{{NodeID: "n1", Label: "Person"}},
		Edges:   []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "KNOWS"}},
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), commit); err != nil {
		t.Fatalf("commit: %v", err)
	}

	all := &MemoryInspect{Vectors: &InspectVectorsSpec{}, Graph: &InspectGraphSpec{}, Log: &LogQuerySpec{Limit: 10}}
	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), all)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(res.Chunks) != 1 || res.Chunks[0].ChunkID != "c1" || res.Chunks[0].RawContent != "hello world" {
		t.Fatalf("chunks = %+v, want one c1/\"hello world\"", res.Chunks)
	}
	if res.Chunks[0].UpdatedAt.IsZero() {
		t.Error("chunk UpdatedAt is zero; want the write commit timestamp")
	}
	if len(res.Nodes) != 1 || res.Nodes[0].NodeID != "n1" || res.Nodes[0].Label != "Person" {
		t.Fatalf("nodes = %+v, want one n1/Person", res.Nodes)
	}
	if res.Nodes[0].UpdatedAt.IsZero() {
		t.Error("node UpdatedAt is zero; want the write commit timestamp")
	}
	if len(res.Edges) != 1 || res.Edges[0].EdgeID != "e1" || res.Edges[0].RelationshipType != "KNOWS" {
		t.Fatalf("edges = %+v, want one e1/KNOWS", res.Edges)
	}
	if res.Edges[0].UpdatedAt.IsZero() {
		t.Error("edge UpdatedAt is zero; want the write commit timestamp")
	}
	if len(res.Log) != 1 || res.Log[0].StepID != "s1" {
		t.Fatalf("log = %+v, want one s1", res.Log)
	}

	// A single-section request lists only that section.
	only, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect log-only: %v", err)
	}
	if len(only.Chunks) != 0 || len(only.Nodes) != 0 || len(only.Edges) != 0 {
		t.Fatalf("log-only inspect leaked other sections: %+v", only)
	}

	// Slice clamp: a different enterprise inspecting the same agent id sees nothing.
	other, err := s.InspectMemory(ctx, dbPath, entB, newScopeSet("agent-1"), all)
	if err != nil {
		t.Fatalf("inspect B: %v", err)
	}
	if n := len(other.Chunks) + len(other.Nodes) + len(other.Edges) + len(other.Log); n != 0 {
		t.Fatalf("cross-enterprise leak in inspect: %+v", other)
	}
}

// Two enterprises' data share the tables but are separated by the EnterpriseId key
// clamp; a query in one never sees the other's rows. Within one tenant, a query is
// clamped to the route agent.
func TestEmulatorIsolation(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entB, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")

	// Tenant A / agent-1 gets a log step.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Log: &LogStep{StepID: "a1"}}); err != nil {
		t.Fatalf("commit A: %v", err)
	}

	// Tenant B, same agent id, different EnterpriseId: sees nothing.
	resB, err := s.QueryMemory(ctx, dbPath, entB, newScopeSet("agent-1"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("query B: %v", err)
	}
	if len(resB.Log) != 0 {
		t.Fatalf("cross-enterprise leak: tenant B saw %d steps", len(resB.Log))
	}

	// Same tenant, different agent: clamped out.
	resA2, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-2"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("query A/agent-2: %v", err)
	}
	if len(resA2.Log) != 0 {
		t.Fatalf("cross-agent leak: agent-2 saw %d steps", len(resA2.Log))
	}
}

// asOf applies one read timestamp to every section: a query as of the first
// commit sees only what existed then, not a later commit.
func TestEmulatorAsOfSnapshot(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	r1, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Log: &LogStep{StepID: "first"}})
	if err != nil {
		t.Fatalf("commit 1: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Log: &LogStep{StepID: "second"}}); err != nil {
		t.Fatalf("commit 2: %v", err)
	}

	// Latest: both steps.
	latest, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("query latest: %v", err)
	}
	if len(latest.Log) != 2 {
		t.Fatalf("latest should see 2 steps, got %d", len(latest.Log))
	}

	// As of the first commit: only the first step.
	past, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{Log: &LogQuerySpec{Limit: 10}, AsOf: r1.CommitTimestamp})
	if err != nil {
		t.Fatalf("query asOf: %v", err)
	}
	if len(past.Log) != 1 || past.Log[0].StepID != "first" {
		t.Fatalf("asOf snapshot wrong: %+v", past.Log)
	}
}

// Vector search (exact COSINE_DISTANCE) returns the agent's chunks ranked
// closest-first and stays clamped to the slice. Skipped if the target Spanner
// lacks the COSINE_DISTANCE function.
func TestEmulatorVectorSearch(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// near is closest to the query; far is farther.
	near := vec(embWidth, 0.10)
	far := vec(embWidth, 0.90)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "near", RawContent: "near", Embedding: near, ModelVersion: EmbeddingModelName},
			{ChunkID: "far", RawContent: "far", Embedding: far, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit vectors: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: near, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("semantic query: %v", err)
	}
	if len(res.Semantic) != 2 {
		t.Fatalf("want 2 matches, got %d", len(res.Semantic))
	}
	if res.Semantic[0].ChunkID != "near" {
		t.Fatalf("nearest-first ranking wrong: %+v", res.Semantic)
	}
	if res.Semantic[0].Distance > res.Semantic[1].Distance {
		t.Fatalf("distances not ascending: %+v", res.Semantic)
	}

	// A different agent in the same tenant sees none of these chunks.
	mustSpawn(t, s, dbPath, entA, "agent-2")
	other, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-2"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: near, Limit: 10},
	})
	if err != nil {
		t.Fatalf("semantic query agent-2: %v", err)
	}
	if len(other.Semantic) != 0 {
		t.Fatalf("cross-agent vector leak: agent-2 saw %d chunks", len(other.Semantic))
	}
}

// A semantic match reports the matched chunk's valid-time start, and reports its
// ABSENCE as absence rather than as a zero time (fix-date-blind-reconcile).
//
// The distinction is the whole point of the field. Memory formation compares a
// recalled memory's start against when the conversation it is reconciling took
// place, and refuses a revision that would retire something newer. A chunk with no
// recorded start is valid since the beginning of time and may be revised by
// anything; a chunk reporting a zero timestamp instead would be indistinguishable
// from one valid since year zero, which is the same answer for the wrong reason and
// would silently become the wrong answer the moment the comparison changed.
// A CHUNK AND AN EDGE DEFAULT DIFFERENTLY, and this test pins the chunk half so the
// difference is recorded rather than rediscovered. An edge written with no valid-time
// gets the commit timestamp in the column (see the GraphEdges mutation in
// CommitMemory); a chunk written with no valid-time leaves the column NULL and gets
// its always-current behaviour from every predicate reading NULL as "since the
// beginning of time". Both satisfy their spec's "defaults to its creation timestamp"
// by different means, and only the chunk's is observable as absence here.
func TestEmulatorSemanticMatchReportsValidTimeStart(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	from := time.Date(2023, 5, 20, 12, 17, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "dated", RawContent: "the user lives in Tokyo", Embedding: q, ModelVersion: EmbeddingModelName,
				ValidAt: &from},
			// No validity supplied, which is every chunk written before
			// fix-date-blind-reconcile and every chunk an undated caller still writes.
			// The column stays NULL, and the match must report that as ABSENT.
			{ChunkID: "undated", RawContent: "the user lives in Tokyo too", Embedding: q, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("semantic query: %v", err)
	}
	got := map[string]*time.Time{}
	for _, m := range res.Semantic {
		got[m.ChunkID] = m.ValidAt
	}
	if len(got) != 2 {
		t.Fatalf("want both chunks back, got %d: %+v", len(got), res.Semantic)
	}
	if v := got["dated"]; v == nil || !v.Equal(from) {
		t.Errorf("dated chunk's match ValidAt = %v, want the caller's %v", v, from)
	}
	// THE LOAD-BEARING HALF. Reporting a zero time here would be indistinguishable
	// from a chunk valid since year zero, and memory formation would then compare a
	// conversation's date against a fabricated one. Absent must stay absent.
	if v := got["undated"]; v != nil {
		t.Errorf("a chunk with NULL ValidAt reported %v; absent must stay absent", v)
	}
}

// A valid-time-bounded read returns a chunk retired since the instant read at, and
// the match carries the END of its window (fix-match-validity-end). This is the arm
// the public query reaches without the superseded selector, so it is the one that
// made the end observable to external callers in the first place.
//
// Retirement here is a plain re-commit carrying InvalidAt, not a supersession: a
// retracted fact has no replacement, and this is the shape a caller uses for it.
// Both the single-scope and the multi-scope row shapes are read, since
// scanSemanticRow scans the end from a different column position in each.
func TestEmulatorAsOfValidMatchReportsValidTimeEnd(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")

	q := vec(embWidth, 0.10)
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	retired := time.Date(2026, 10, 7, 8, 7, 30, 0, time.UTC)
	before := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	chunk := VectorUpsert{ChunkID: "cal-1", RawContent: "flagged a nil map write; fine because the constructor initialises it",
		Embedding: q, ModelVersion: EmbeddingModelName, ValidAt: &from}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: []VectorUpsert{chunk}}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	chunk.InvalidAt = &retired
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: []VectorUpsert{chunk}}); err != nil {
		t.Fatalf("retire: %v", err)
	}

	for _, sc := range []ScopeSet{newScopeSet("agent-1"), newScopeSet("agent-1", "agent-2")} {
		res, err := s.QueryMemory(ctx, dbPath, entA, sc, &MemoryQuery{
			Semantic: &SemanticQuery{Embedding: q, Limit: 10, AsOfValid: before},
		})
		if err != nil {
			if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
				t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
			}
			t.Fatalf("as-of-valid query over %v: %v", sc, err)
		}
		if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "cal-1" {
			t.Fatalf("over %v: a read before the retirement should return the chunk, got %+v", sc, res.Semantic)
		}
		m := res.Semantic[0]
		if m.ValidAt == nil || !m.ValidAt.Equal(from) {
			t.Errorf("over %v: valid-time start = %v, want %v", sc, m.ValidAt, from)
		}
		if m.InvalidAt == nil || !m.InvalidAt.Equal(retired) {
			t.Errorf("over %v: valid-time end = %v, want the retirement %v", sc, m.InvalidAt, retired)
		}
	}

	// The default arm no longer ranks it, so no current read can see an end at all.
	cur, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10},
	})
	if err != nil {
		t.Fatalf("default query: %v", err)
	}
	if len(cur.Semantic) != 0 {
		t.Errorf("the default arm returned a retired chunk: %+v", cur.Semantic)
	}
}

// Destroying an agent prunes all of its interleaved memory via ON DELETE CASCADE.
func TestEmulatorDestroyCascades(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
		Nodes:   []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}

	// Every interleaved child row is gone.
	for _, tbl := range []string{"AgentExecutionLogs", "AgentVectorContext", "GraphNodes"} {
		iter := s.cp.Single().Query(ctx, spanner.Statement{
			SQL:    "SELECT COUNT(*) FROM " + tbl + " WHERE EnterpriseId=@e AND AgentInstanceId=@a",
			Params: map[string]any{"e": entA, "a": "agent-1"},
		})
		var n int64
		row, err := iter.Next()
		if err != nil {
			iter.Stop()
			t.Fatalf("count %s: %v", tbl, err)
		}
		_ = row.Columns(&n)
		iter.Stop()
		if n != 0 {
			t.Fatalf("cascade failed: %s still has %d rows for the destroyed agent", tbl, n)
		}
	}
}

// directoryDeletedAt reads a directory row's tombstone strongly, failing the test
// when the row is absent.
func directoryDeletedAt(t *testing.T, s *Store, entID, agentID string) spanner.NullTime {
	t.Helper()
	_, deletedAt, _, found, err := s.readDirectoryRow(context.Background(), readStrong, entID, agentID)
	if err != nil {
		t.Fatalf("read directory row %s: %v", agentID, err)
	}
	if !found {
		t.Fatalf("directory row %s is absent, want a tombstone", agentID)
	}
	return deletedAt
}

// A receipt attests one erasure. Destroying an already-destroyed workspace is
// not found, and it leaves the first destroy's tombstone where it was.
func TestEmulatorDestroyTwiceIsNotFound(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("first destroy: %v", err)
	}
	first := directoryDeletedAt(t, s, entA, "agent-1")
	if !first.Valid {
		t.Fatal("first destroy left the directory row live")
	}

	r, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1")
	if !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("second destroy = (%v, %v), want ErrAgentNotFound", r, err)
	}
	if got := directoryDeletedAt(t, s, entA, "agent-1"); !got.Time.Equal(first.Time) {
		t.Errorf("second destroy re-stamped the tombstone: DeletedAt %v, want %v", got.Time, first.Time)
	}
}

// The repeat that reached prod: an instance whose cache still holds the positive
// entry for a workspace another instance just destroyed. The cache must not
// decide existence for a destroy, and the instance that finds its entry stale
// must evict it.
func TestEmulatorDestroyOnStaleCacheIsNotFound(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// A second instance over the same databases, with its own cache, populated
	// before the destroy and never advanced by a poller.
	stale := New(s.cp, s.admin, s.dp)
	stale.UseCache(cpcache.New())
	if _, err := stale.GetAgent(ctx, entA, "agent-1"); err != nil {
		t.Fatalf("populating the stale instance: %v", err)
	}

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy through the first instance: %v", err)
	}
	first := directoryDeletedAt(t, s, entA, "agent-1")
	if _, ok := stale.cache.LookupAgent(entA, "agent-1"); !ok {
		t.Fatal("precondition: the stale instance's cache no longer holds the entry")
	}

	r, err := stale.DestroyAgent(ctx, dbPath, entA, "agent-1")
	if !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("destroy on a stale cache = (%v, %v), want ErrAgentNotFound", r, err)
	}
	if got := directoryDeletedAt(t, s, entA, "agent-1"); !got.Time.Equal(first.Time) {
		t.Errorf("destroy on a stale cache re-stamped the tombstone: DeletedAt %v, want %v", got.Time, first.Time)
	}
	if _, ok := stale.cache.LookupAgent(entA, "agent-1"); ok {
		t.Error("the stale positive entry survived the destroy that discovered it")
	}
	if _, err := stale.GetAgent(ctx, entA, "agent-1"); !errors.Is(err, ErrAgentNotFound) {
		t.Errorf("GetAgent on the stale instance after the destroy = %v, want ErrAgentNotFound", err)
	}
}

// Two destroys racing on one live scope: exactly one receipt.
func TestEmulatorConcurrentDestroyOneReceipt(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	const n = 4
	start := make(chan struct{})
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1")
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	var receipts, notFound int
	for err := range errs {
		switch {
		case err == nil:
			receipts++
		case errors.Is(err, ErrAgentNotFound):
			notFound++
		default:
			t.Errorf("concurrent destroy: unexpected error %v", err)
		}
	}
	if receipts != 1 || notFound != n-1 {
		t.Errorf("concurrent destroys: %d receipts and %d not-found, want 1 and %d", receipts, notFound, n-1)
	}
}

// Every metadata child cascades away with the workspace (add-uniform-metadata),
// through TWO levels of interleave: the metadata row is a child of its item, and
// its item is a child of AgentInstances.
//
// The rows are written with raw mutations rather than through the commit path, and
// deliberately so: this test asserts a property of the SCHEMA, not of the writer.
// It is the evidence for the claim that erasure needs no per-kind deletion step and
// that the erasure receipt therefore needs no new per-type count — a claim that must
// hold for a kind whose write path has not been built yet as much as for one whose
// has.
func TestEmulatorMetadataChildrenCascade(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1"},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName, Metadata: map[string]string{"session": "s-991"}}},
		Nodes:   []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Edges:   []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R"}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// The three kinds whose write path lands in group 5. Tagged directly so the
	// cascade can be verified now.
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("GraphNodeMeta",
			[]string{"EnterpriseId", "AgentInstanceId", "NodeId", "Key", "Value"},
			[]any{entA, "agent-1", "n1", "session", "s-991"}),
		spanner.InsertOrUpdate("GraphEdgeMeta",
			[]string{"EnterpriseId", "AgentInstanceId", "EdgeId", "Key", "Value"},
			[]any{entA, "agent-1", "e1", "session", "s-991"}),
		spanner.InsertOrUpdate("AgentExecutionLogMeta",
			[]string{"EnterpriseId", "AgentInstanceId", "StepId", "Key", "Value"},
			[]any{entA, "agent-1", "s1", "session", "s-991"}),
	}); err != nil {
		t.Fatalf("tag items: %v", err)
	}

	meta := []string{"AgentVectorMeta", "GraphNodeMeta", "GraphEdgeMeta", "AgentExecutionLogMeta"}
	for _, tbl := range meta {
		if n := countRows(t, s, ctx, tbl, entA, "agent-1"); n != 1 {
			t.Fatalf("%s has %d rows before the destroy, want 1", tbl, n)
		}
	}

	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}

	for _, tbl := range meta {
		if n := countRows(t, s, ctx, tbl, entA, "agent-1"); n != 0 {
			t.Fatalf("cascade failed: %s still has %d rows for the destroyed workspace", tbl, n)
		}
	}
}

// A metadata child also prunes when its own ITEM goes away, not only when the
// workspace does — the inner half of the same interleave chain.
func TestEmulatorMetadataPrunesWithItsItem(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("GraphNodeMeta",
			[]string{"EnterpriseId", "AgentInstanceId", "NodeId", "Key", "Value"},
			[]any{entA, "agent-1", "n1", "session", "s-991"}),
	}); err != nil {
		t.Fatalf("tag node: %v", err)
	}

	if _, err := s.cp.Apply(ctx, []*spanner.Mutation{
		spanner.Delete("GraphNodes", spanner.Key{entA, "agent-1", "n1"}),
	}); err != nil {
		t.Fatalf("delete node: %v", err)
	}
	if n := countRows(t, s, ctx, "GraphNodeMeta", entA, "agent-1"); n != 0 {
		t.Fatalf("node metadata outlived its node: %d rows remain", n)
	}
}

// edgeValidity holds the four bi-temporal columns of a GraphEdges row so a test
// can assert on the valid-time / transaction-time windows directly (the emulator
// skips the property graph, so validity is verified at the row level here and the
// GQL asOf traversal is covered by the builder unit tests + dpsmoke on real
// Spanner).
type edgeValidity struct {
	validAt, invalidAt, createdAt, expiredAt spanner.NullTime
}

func readEdgeValidity(t *testing.T, s *Store, ctx context.Context, entID, agentID, edgeID string) edgeValidity {
	t.Helper()
	row, err := s.cp.Single().ReadRow(ctx, "GraphEdges", spanner.Key{entID, agentID, edgeID},
		[]string{"ValidAt", "InvalidAt", "CreatedAt", "ExpiredAt"})
	if err != nil {
		t.Fatalf("read edge %q: %v", edgeID, err)
	}
	var ev edgeValidity
	if err := row.Columns(&ev.validAt, &ev.invalidAt, &ev.createdAt, &ev.expiredAt); err != nil {
		t.Fatalf("decode edge %q: %v", edgeID, err)
	}
	return ev
}

func countRows(t *testing.T, s *Store, ctx context.Context, table, entID, agentID string) int64 {
	t.Helper()
	iter := s.cp.Single().Query(ctx, spanner.Statement{
		SQL:    "SELECT COUNT(*) FROM " + table + " WHERE EnterpriseId=@e AND AgentInstanceId=@a",
		Params: map[string]any{"e": entID, "a": agentID},
	})
	defer iter.Stop()
	row, err := iter.Next()
	if err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	var n int64
	if err := row.Columns(&n); err != nil {
		t.Fatalf("decode count %s: %v", table, err)
	}
	return n
}

// An edge written with NO temporal fields is an always-current fact
// (add-temporal-graph §6.3, backward-compat): both windows stay open (InvalidAt
// and ExpiredAt NULL) and ValidAt defaults to the creation commit timestamp, so a
// naive/legacy writer gets correct current-fact semantics for free and the
// default current-only query behaves exactly as it did pre-change.
func TestEmulatorEdgeDefaultsToCurrent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "SELF"}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	ev := readEdgeValidity(t, s, ctx, entA, "agent-1", "e1")
	if ev.invalidAt.Valid || ev.expiredAt.Valid {
		t.Errorf("naive edge is not always-current: InvalidAt=%v ExpiredAt=%v", ev.invalidAt, ev.expiredAt)
	}
	if !ev.validAt.Valid || !ev.createdAt.Valid {
		t.Fatalf("naive edge missing ValidAt/CreatedAt: %+v", ev)
	}
	if !ev.validAt.Time.Equal(ev.createdAt.Time) {
		t.Errorf("ValidAt %v != CreatedAt %v; a naive write should default valid-time to creation", ev.validAt.Time, ev.createdAt.Time)
	}
}

// Supersession replaces a currently-held fact WITHOUT destroying it
// (add-temporal-graph §6.2/§6.4): in one transaction it closes the prior edge's
// valid-time window at the boundary (preserving its ValidAt/CreatedAt) and inserts
// the replacement with fresh transaction-time and an open window. The prior edge
// stays as history — proven here at the row level (the GQL asOf traversal that
// reads it back is covered by the builder unit tests + dpsmoke). Finally, both the
// current and the historical edge cascade away when the workspace is destroyed.
func TestEmulatorSupersedeEdgePreservesHistory(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Initial fact valid from t0 (a caller-supplied past valid-time).
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "alice", Label: "Person"}, {NodeID: "acme", Label: "Org"}, {NodeID: "globex", Label: "Org"}},
		Edges: []GraphEdgeWrite{{EdgeID: "job", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT",
			ValidAt: &t0}},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	// Supersede at t1: Alice moves from Acme to Globex. The boundary closes the old fact.
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.SupersedeEdge(ctx, dbPath, entA, newScopeSet("agent-1"), "job", GraphEdgeWrite{
		EdgeID: "job2", SourceNodeID: "alice", TargetNodeID: "globex", RelationshipType: "WORKS_AT",
		ValidAt: &t1,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	// History preserved: the prior edge still exists, closed at the boundary, with
	// its original valid-time start intact and its transaction-time still open.
	prior := readEdgeValidity(t, s, ctx, entA, "agent-1", "job")
	if !prior.invalidAt.Valid || !prior.invalidAt.Time.Equal(t1) {
		t.Errorf("prior edge InvalidAt = %v, want closed at boundary %v", prior.invalidAt, t1)
	}
	if !prior.validAt.Valid || !prior.validAt.Time.Equal(t0) {
		t.Errorf("prior edge ValidAt = %v, want preserved %v", prior.validAt, t0)
	}
	if prior.expiredAt.Valid {
		t.Errorf("prior edge ExpiredAt = %v, want still open (invalidate-not-delete)", prior.expiredAt)
	}

	// The replacement is currently-held: valid from the boundary, both windows open.
	cur := readEdgeValidity(t, s, ctx, entA, "agent-1", "job2")
	if cur.invalidAt.Valid || cur.expiredAt.Valid {
		t.Errorf("replacement edge is not open: InvalidAt=%v ExpiredAt=%v", cur.invalidAt, cur.expiredAt)
	}
	if !cur.validAt.Valid || !cur.validAt.Time.Equal(t1) {
		t.Errorf("replacement ValidAt = %v, want boundary %v", cur.validAt, t1)
	}
	if !cur.createdAt.Valid {
		t.Error("replacement CreatedAt is unset; want a fresh transaction-time start")
	}

	// Both rows are present (current + historical) before destroy.
	if n := countRows(t, s, ctx, "GraphEdges", entA, "agent-1"); n != 2 {
		t.Fatalf("want 2 GraphEdges rows (current + history), got %d", n)
	}

	// Destroy the workspace: BOTH edges cascade away — invalidate-not-delete history
	// is still pruned with the agent, not orphaned.
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	if n := countRows(t, s, ctx, "GraphEdges", entA, "agent-1"); n != 0 {
		t.Fatalf("cascade failed: %d GraphEdges rows survived destroy (history must prune too)", n)
	}
}

// readEdgeStamps returns an edge's two transaction-side timestamps plus its
// relationship type — enough to tell "the row was rewritten" from "the assertion
// start moved", which is the whole distinction fix-edge-assertion-start turns on.
func readEdgeStamps(t *testing.T, s *Store, ctx context.Context, entID, agentID, edgeID string) (createdAt, updatedAt time.Time, relType string) {
	t.Helper()
	row, err := s.cp.Single().ReadRow(ctx, "GraphEdges", spanner.Key{entID, agentID, edgeID},
		[]string{"CreatedAt", "UpdatedAt", "RelationshipType"})
	if err != nil {
		t.Fatalf("read edge %q: %v", edgeID, err)
	}
	var rt spanner.NullString
	if err := row.Columns(&createdAt, &updatedAt, &rt); err != nil {
		t.Fatalf("decode edge %q: %v", edgeID, err)
	}
	return createdAt, updatedAt, rt.StringVal
}

// readChunkStamps reads a chunk's four temporal columns plus its content, so a
// test can assert on both timelines at once. AssertedAt and the validity ends are
// nullable (every chunk written before add-temporal-vectors has NULLs in them),
// so they decode as nullable and the test says which it expects.
func readChunkStamps(t *testing.T, s *Store, ctx context.Context, entID, agentID, chunkID string) (asserted, created spanner.NullTime, invalidAt, expiredAt spanner.NullTime, content string) {
	t.Helper()
	row, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entID, agentID, chunkID},
		[]string{"AssertedAt", "CreatedAt", "InvalidAt", "ExpiredAt", "RawContent"})
	if err != nil {
		t.Fatalf("read chunk %q: %v", chunkID, err)
	}
	var rc spanner.NullString
	if err := row.Columns(&asserted, &created, &invalidAt, &expiredAt, &rc); err != nil {
		t.Fatalf("decode chunk %q: %v", chunkID, err)
	}
	return asserted, created, invalidAt, expiredAt, rc.StringVal
}

// A chunk written by a caller that supplies no temporal fields, which is every
// caller today, must still carry a usable assertion start, and must read as
// currently-held and always-current (add-temporal-vectors tasks 2.4/2.6).
//
// The two halves are the change's central asymmetry, so they are asserted
// together. AssertedAt is stamped UNCONDITIONALLY, because a commit timestamp is
// knowable only at the instant of the write and a gated stamp would leave a
// permanent hole in the transaction-time timeline. The validity columns are left
// NULL, because they describe a fact the caller asserts about the world and a null
// genuinely means "always current".
//
// Bring-your-own-vector only: the managed path needs ML.PREDICT, which the emulator
// does not have. Its stamping is a different mechanism (DML plus a follow-up
// statement, not a keyed mutation) and is dp-smoke's to verify.
func TestEmulatorChunkAssertionStartIsStampedUniversally(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	before := time.Now().Add(-time.Minute)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	asserted, created, invalidAt, expiredAt, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")

	if !asserted.Valid {
		t.Fatal("AssertedAt is NULL for a caller that never supersedes; asOfTx would answer over none of this workspace's history")
	}
	if !asserted.Time.After(before) {
		t.Errorf("AssertedAt %v is not this commit's timestamp (test began %v)", asserted.Time, before)
	}
	// A freshly created chunk was asserted and last written at the same commit.
	if !asserted.Time.Equal(created.Time) {
		t.Errorf("new chunk should have AssertedAt == CreatedAt, got %v != %v", asserted.Time, created.Time)
	}
	// Currently-held: both ENDS absent. ValidAt is deliberately not stamped.
	if invalidAt.Valid || expiredAt.Valid {
		t.Errorf("a chunk written with no temporal fields is not currently-held: InvalidAt=%v ExpiredAt=%v", invalidAt, expiredAt)
	}
}

// AssertedAt is assign-once, by the mechanism fix-edge-assertion-start established
// for edges: re-upserting an existing ChunkId, which the platform explicitly
// invites since a re-upsert is how a caller CORRECTS a chunk, preserves the
// transaction-time start, while CreatedAt (last-written) advances and the content
// is replaced.
//
// As with edges, a single-commit test cannot catch the defect: the first commit
// stamps the right value either way. It appears only on the second commit of the
// same id. And the correction must not close the passage's window: a caller fixing
// a typo has not superseded anything.
func TestEmulatorChunkAssertionStartIsAssignOnce(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "first", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	asserted, created, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "second", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	reAsserted, reCreated, invalidAt, expiredAt, content := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")

	if !reAsserted.Time.Equal(asserted.Time) {
		t.Errorf("re-upsert moved the assertion start: AssertedAt %v -> %v (must be assign-once)", asserted.Time, reAsserted.Time)
	}
	if !reCreated.Time.After(created.Time) {
		t.Errorf("CreatedAt did not advance on re-upsert: %v -> %v (last-written must keep re-stamping)", created.Time, reCreated.Time)
	}
	if content != "second" {
		t.Errorf("re-upsert did not replace the content: RawContent = %q, want second", content)
	}
	// A correction is not a supersession: the window must still be open.
	if invalidAt.Valid || expiredAt.Valid {
		t.Errorf("re-upsert closed the chunk's validity window: InvalidAt=%v ExpiredAt=%v (a correction must not imply supersession)", invalidAt, expiredAt)
	}
}

// A commit carrying both existing and new chunk ids stamps only the new ones. The
// managed-embedding path narrows its stamp statement to exactly this set, so the
// partition the batched read makes is what keeps that path assign-once too.
func TestEmulatorMixedCommitStampsOnlyNewChunks(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "a", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "c2", RawContent: "a", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	old1, _, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	old2, _, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c2")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "b", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "c2", RawContent: "b", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
			{ChunkID: "c3", RawContent: "b", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("mixed commit: %v", err)
	}
	new1, _, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	new2, _, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c2")
	fresh, freshCreated, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c3")

	if !new1.Time.Equal(old1.Time) || !new2.Time.Equal(old2.Time) {
		t.Errorf("mixed commit moved an existing assertion start: c1 %v -> %v, c2 %v -> %v", old1.Time, new1.Time, old2.Time, new2.Time)
	}
	if !fresh.Time.After(old1.Time) {
		t.Errorf("the new chunk was not stamped by this commit: AssertedAt %v, want after the earlier commit at %v", fresh.Time, old1.Time)
	}
	if !fresh.Time.Equal(freshCreated.Time) {
		t.Errorf("a newly created chunk should have AssertedAt == CreatedAt, got %v != %v", fresh.Time, freshCreated.Time)
	}
}

// The default validity predicate is a NO-OP for a workspace that has superseded
// nothing (add-temporal-vectors task 3.3), which is what lets this stage ship and
// soak before any supersession write exists. Every chunk in existence has NULL
// validity, so `InvalidAt IS NULL AND ExpiredAt IS NULL` admits all of them.
//
// Asserted through the real query path rather than by inspecting SQL, because the
// claim is about the RANKED SET and not about the statement: same chunks, same
// order, same distances as a search run before the predicate existed.
func TestEmulatorValidityPredicateIsNoOpWithoutSupersession(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	near := vec(embWidth, 0.10)
	far := vec(embWidth, 0.90)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "near", RawContent: "near", Embedding: near, ModelVersion: EmbeddingModelName},
			{ChunkID: "far", RawContent: "far", Embedding: far, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit vectors: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: near, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("semantic query: %v", err)
	}
	// Both chunks still ranked, still nearest-first: the predicate excluded nothing.
	if len(res.Semantic) != 2 {
		t.Fatalf("validity predicate is not a no-op: want 2 matches, got %d (%+v)", len(res.Semantic), res.Semantic)
	}
	if res.Semantic[0].ChunkID != "near" || res.Semantic[1].ChunkID != "far" {
		t.Fatalf("ranked set changed under the validity predicate: %+v", res.Semantic)
	}
}

// Supersession closes the prior passage and stores the replacement, in one
// transaction, without destroying anything (add-temporal-vectors). The assertions
// that matter are what SURVIVES: the prior chunk keeps its own content, its own
// valid-time start, and its own assign-once assertion start, and only its window
// closes.
func TestEmulatorSupersedeChunkPreservesHistory(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "the office is in Iowa", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	priorAsserted, _, _, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")

	boundary := time.Now().Add(-time.Second).UTC()
	ts, truncated, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID:      "c2",
		RawContent:   "the office is in Tokyo",
		Embedding:    vec(embWidth, 0.2),
		ModelVersion: EmbeddingModelName,
		ValidAt:      &boundary,
	})
	if err != nil {
		t.Fatalf("supersede: %v", err)
	}
	if ts.IsZero() {
		t.Error("supersede returned a zero commit timestamp")
	}
	if truncated {
		t.Error("a caller-supplied embedding reported truncation; the platform embedded nothing")
	}

	// The prior chunk: window closed at the boundary, everything else untouched.
	asserted, _, invalidAt, expiredAt, content := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	if content != "the office is in Iowa" {
		t.Errorf("the superseded passage lost its content: %q", content)
	}
	if !invalidAt.Valid || !invalidAt.Time.Equal(boundary) {
		t.Errorf("prior chunk InvalidAt = %v, want the boundary %v", invalidAt, boundary)
	}
	if expiredAt.Valid {
		t.Errorf("supersession expired the prior assertion (%v); it closes valid-time, not transaction-time", expiredAt)
	}
	if !asserted.Time.Equal(priorAsserted.Time) {
		t.Errorf("supersession moved the prior chunk's assertion start: %v -> %v", priorAsserted.Time, asserted.Time)
	}

	// The replacement: open window, valid from the boundary, fresh assertion start.
	newAsserted, _, newInvalid, newExpired, newContent := readChunkStamps(t, s, ctx, entA, "agent-1", "c2")
	if newContent != "the office is in Tokyo" {
		t.Errorf("replacement content = %q", newContent)
	}
	if newInvalid.Valid || newExpired.Valid {
		t.Errorf("replacement is not currently held: InvalidAt=%v ExpiredAt=%v", newInvalid, newExpired)
	}
	if !newAsserted.Valid || !newAsserted.Time.After(priorAsserted.Time) {
		t.Errorf("replacement assertion start = %v, want a fresh one after %v", newAsserted, priorAsserted.Time)
	}
}

// The superseded passage leaves recall, and the replacement takes its place. This
// is the operation's PURPOSE, not a side effect: a retired passage that stayed
// rankable would go on occupying the slots a caller injects into a prompt.
//
// A plain as-of-valid search before the boundary then returns the ORIGINAL, which
// is the other half of the promise: it left recall without being destroyed.
func TestEmulatorSupersededChunkLeavesRecallButStaysReachable(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "old", Embedding: q, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	// A window the original held BEFORE the supersession boundary, so an as-of
	// search at `before` must still see it.
	before := time.Now().Add(-time.Hour).UTC()
	boundary := time.Now().Add(-time.Minute).UTC()

	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "c2", RawContent: "new", Embedding: q, ModelVersion: EmbeddingModelName,
		ValidAt: &boundary,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("default search: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "c2" {
		t.Fatalf("default search should rank only the replacement, got %+v", res.Semantic)
	}

	// As of an instant the original's window covered, the ORIGINAL is ranked and the
	// replacement (valid only from the boundary) is not.
	past, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10, AsOfValid: before},
	})
	if err != nil {
		t.Fatalf("as-of-valid search: %v", err)
	}
	if len(past.Semantic) != 1 || past.Semantic[0].ChunkID != "c1" {
		t.Fatalf("as-of-valid search should reconstruct the original belief, got %+v", past.Semantic)
	}
	if past.Semantic[0].RawContent != "old" {
		t.Errorf("the superseded passage's content was not preserved: %q", past.Semantic[0].RawContent)
	}
}

// Re-upsert and supersession are DIFFERENT operations and must stay so: a re-upsert
// replaces the row's content (correcting it), while a supersession preserves both
// states. Asserted together in one test because the failure mode is that one
// silently becomes the other.
func TestEmulatorReUpsertIsNotSupersession(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "fix", RawContent: "typo", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "sup", RawContent: "stale fact", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	// A correction: same id, new content.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "fix", RawContent: "corrected", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	// A supersession: new id, prior preserved.
	boundary := time.Now().Add(-time.Second).UTC()
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "sup", VectorUpsert{
		ChunkID: "sup2", RawContent: "current fact", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName,
		ValidAt: &boundary,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	_, _, fixInvalid, _, fixContent := readChunkStamps(t, s, ctx, entA, "agent-1", "fix")
	if fixContent != "corrected" {
		t.Errorf("re-upsert did not replace content: %q", fixContent)
	}
	if fixInvalid.Valid {
		t.Errorf("re-upsert closed the chunk's window (%v); a correction is not a supersession", fixInvalid)
	}
	_, _, supInvalid, _, supContent := readChunkStamps(t, s, ctx, entA, "agent-1", "sup")
	if supContent != "stale fact" {
		t.Errorf("supersession replaced the prior content: %q, want it preserved", supContent)
	}
	if !supInvalid.Valid {
		t.Error("supersession left the prior chunk's window open")
	}
}

// The platform never infers supersession from the SHAPE of a write. Committing a
// chunk whose content contradicts a stored one leaves the stored one untouched, and
// the caller has to ASK for supersession to get it.
func TestEmulatorNoAutomaticSupersessionDetection(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "the office is in Iowa", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c2", RawContent: "the office is NOT in Iowa", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("contradicting commit: %v", err)
	}

	_, _, invalidAt, expiredAt, content := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	if invalidAt.Valid || expiredAt.Valid {
		t.Errorf("a contradicting write closed an existing chunk (InvalidAt=%v ExpiredAt=%v); the platform must never infer supersession", invalidAt, expiredAt)
	}
	if content != "the office is in Iowa" {
		t.Errorf("a contradicting write altered an existing chunk: %q", content)
	}
}

// Supersession rejects the malformed requests it must, and a reused replacement id
// is a conflict rather than a silent overwrite. That last one is the one with
// teeth: an upsert here would destroy the passage the caller is trying to keep.
func TestEmulatorSupersedeChunkErrors(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "taken", RawContent: "two", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	boundary := time.Now().Add(-time.Second).UTC()
	valid := &boundary

	// No boundary.
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "c9", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName,
	}); !errors.Is(err, ErrInvalidSupersede) {
		t.Errorf("missing valid_at: err = %v, want ErrInvalidSupersede", err)
	}
	// Replacement id reuses the prior id.
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "c1", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName, ValidAt: valid,
	}); !errors.Is(err, ErrInvalidSupersede) {
		t.Errorf("replacement reusing the prior id: err = %v, want ErrInvalidSupersede", err)
	}
	// Unknown prior chunk.
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "nope", VectorUpsert{
		ChunkID: "c9", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName, ValidAt: valid,
	}); !errors.Is(err, ErrChunkNotFound) {
		t.Errorf("unknown prior chunk: err = %v, want ErrChunkNotFound", err)
	}
	// Replacement id already exists: refused, and the existing row survives. Typed
	// rather than a bare AlreadyExists so the caller is told which section is at
	// fault; the service maps it back to AlreadyExists on the wire.
	_, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "taken", RawContent: "clobbered", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName, ValidAt: valid,
	})
	if !errors.Is(err, ErrSupersedeReplacementExists) {
		t.Errorf("reused replacement id: err = %v, want ErrSupersedeReplacementExists", err)
	}
	if _, _, _, _, content := readChunkStamps(t, s, ctx, entA, "agent-1", "taken"); content != "two" {
		t.Errorf("the existing chunk was overwritten by a failed supersession: %q", content)
	}
	// And the whole transaction rolled back, so c1's window is still open.
	if _, _, invalidAt, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1"); invalidAt.Valid {
		t.Errorf("a failed supersession still closed the prior chunk (InvalidAt=%v); it must be all-or-nothing", invalidAt)
	}
}

// Caller-supplied valid-time is recorded on an ordinary commit, and an upsert that
// supplies NONE leaves an existing window alone. The second half is what keeps a
// correction from silently retiring a passage, and it is the reason the mutation
// names the validity columns conditionally.
func TestEmulatorCommitValidTimeIsRecordedAndPreserved(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	from := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	until := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName,
				ValidAt:   &from,
				InvalidAt: &until},
		},
	}); err != nil {
		t.Fatalf("commit with validity: %v", err)
	}
	var validAt spanner.NullTime
	row, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "c1"}, []string{"ValidAt"})
	if err != nil {
		t.Fatalf("read ValidAt: %v", err)
	}
	if err := row.Columns(&validAt); err != nil {
		t.Fatalf("decode ValidAt: %v", err)
	}
	if !validAt.Valid || !validAt.Time.Equal(from) {
		t.Errorf("ValidAt = %v, want the caller's %v", validAt, from)
	}
	_, _, invalidAt, _, _ := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	if !invalidAt.Valid || !invalidAt.Time.Equal(until) {
		t.Errorf("InvalidAt = %v, want the caller's %v", invalidAt, until)
	}

	// A re-upsert supplying no validity must leave the window exactly as it was.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "corrected", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	_, _, reInvalid, _, content := readChunkStamps(t, s, ctx, entA, "agent-1", "c1")
	if content != "corrected" {
		t.Errorf("re-upsert did not correct the content: %q", content)
	}
	if !reInvalid.Valid || !reInvalid.Time.Equal(until) {
		t.Errorf("a re-upsert supplying no validity reset the window: InvalidAt %v -> %v", until, reInvalid)
	}
}

// Valid-time travel is a predicate over stored columns, NOT a stale read, so it
// reaches an instant far older than the database's version-retention window. This
// is the property that separates as_of_valid from the query-level as_of, and the
// test asks for an instant no snapshot read could serve.
func TestEmulatorAsOfValidOutlivesRetention(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	ancient := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	heldSince := ancient.AddDate(-1, 0, 0)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "held since 2000", Embedding: q, ModelVersion: EmbeddingModelName,
				ValidAt: &heldSince},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10, AsOfValid: ancient},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("as-of-valid far beyond retention: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "c1" {
		t.Fatalf("as-of-valid at %v returned %+v, want the chunk whose window covers it", ancient, res.Semantic)
	}
}

// Inspect lists what a workspace HOLDS, so a superseded chunk stays listed and
// reports its validity. A chunk predating this capability reports ABSENT starts
// rather than a defaulted zero, which is the distinction a reader needs to tell
// "valid for all time" from a real timestamp.
func TestEmulatorInspectReportsChunkValidity(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "old", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	boundary := time.Now().Add(-time.Second).UTC()
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "c2", RawContent: "new", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName,
		ValidAt: &boundary,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	got := map[string]ChunkInfo{}
	for _, c := range res.Chunks {
		got[c.ChunkID] = c
	}
	if len(got) != 2 {
		t.Fatalf("inspect listed %d chunks, want both the superseded one and its replacement: %+v", len(got), res.Chunks)
	}
	prior, ok := got["c1"]
	if !ok {
		t.Fatal("inspect hid the superseded chunk; it lists what the workspace HOLDS")
	}
	if prior.InvalidAt == nil || !prior.InvalidAt.Equal(boundary) {
		t.Errorf("superseded chunk reports InvalidAt %v, want the boundary %v", prior.InvalidAt, boundary)
	}
	// Written before any valid-time was supplied, so its start is genuinely absent.
	if prior.ValidAt != nil {
		t.Errorf("a chunk written with no valid-time reports ValidAt %v, want absent (valid for all time)", prior.ValidAt)
	}
	// But its assertion start IS recorded, because that one is stamped universally.
	if prior.AssertedAt == nil {
		t.Error("inspect reports no assertion start; it is stamped on every write and is the only field that answers when a chunk was FIRST written")
	}
	if repl := got["c2"]; repl.InvalidAt != nil || repl.ExpiredAt != nil {
		t.Errorf("the replacement is not currently held: InvalidAt=%v ExpiredAt=%v", repl.InvalidAt, repl.ExpiredAt)
	}

	// Validity rides WITH its chunk and does not touch the keyset walk: the listing
	// still orders and exhausts exactly as it did, one page at a time, with each
	// page's chunks carrying their own validity.
	seen := map[string]bool{}
	token := ""
	for pages := 0; pages < 4; pages++ {
		page, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
			Vectors: &InspectVectorsSpec{Limit: 1, PageToken: token},
		})
		if err != nil {
			t.Fatalf("paged inspect: %v", err)
		}
		for _, c := range page.Chunks {
			seen[c.ChunkID] = true
			if c.AssertedAt == nil {
				t.Errorf("chunk %q lost its assertion start when paged", c.ChunkID)
			}
		}
		token = page.NextChunkToken
		if token == "" {
			break
		}
	}
	if len(seen) != 2 {
		t.Errorf("a paged walk saw %d chunk(s), want both: %v", len(seen), seen)
	}
}

// The edge counterpart of TestEmulatorInspectReportsChunkValidity
// (fix-inspect-edge-validity). Before it, the edge listing projected no validity,
// so a superseded relationship and its replacement both read as current and no
// client could tell them apart.
func TestEmulatorInspectReportsEdgeValidity(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "alice", Label: "Person"}, {NodeID: "bob", Label: "Person"},
			{NodeID: "osaka", Label: "City"}, {NodeID: "tokyo", Label: "City"}},
		Edges: []GraphEdgeWrite{
			{EdgeID: "home", SourceNodeID: "alice", TargetNodeID: "osaka", RelationshipType: "LIVES_IN",
				ValidAt: &t0},
			// No valid-time supplied: its start defaults to the commit timestamp.
			{EdgeID: "friend", SourceNodeID: "alice", TargetNodeID: "bob", RelationshipType: "KNOWS"},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.SupersedeEdge(ctx, dbPath, entA, newScopeSet("agent-1"), "home", GraphEdgeWrite{
		EdgeID: "home2", SourceNodeID: "alice", TargetNodeID: "tokyo", RelationshipType: "LIVES_IN",
		ValidAt: &t1,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Graph: &InspectGraphSpec{NodeLimit: 10, EdgeLimit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	got := map[string]GraphEdgeRow{}
	for _, e := range res.Edges {
		got[e.EdgeID] = e
	}
	if len(got) != 3 {
		t.Fatalf("inspect listed %d edges, want the superseded one, its replacement and the untouched one: %+v", len(got), res.Edges)
	}
	prior, ok := got["home"]
	if !ok {
		t.Fatal("inspect hid the superseded edge; it lists what the workspace HOLDS")
	}
	if prior.InvalidAt == nil || !prior.InvalidAt.Equal(t1) {
		t.Errorf("superseded edge reports InvalidAt %v, want the boundary %v", prior.InvalidAt, t1)
	}
	if prior.ValidAt == nil || !prior.ValidAt.Equal(t0) {
		t.Errorf("superseded edge reports ValidAt %v, want its original start %v", prior.ValidAt, t0)
	}
	repl := got["home2"]
	if repl.ValidAt == nil || !repl.ValidAt.Equal(t1) {
		t.Errorf("replacement reports ValidAt %v, want the boundary %v", repl.ValidAt, t1)
	}
	if repl.InvalidAt != nil {
		t.Errorf("replacement reports InvalidAt %v, want an open window", repl.InvalidAt)
	}
	friend := got["friend"]
	if friend.ValidAt == nil {
		t.Error("an edge written with no valid-time reports no start; it defaults to the commit timestamp")
	}
	if friend.InvalidAt != nil {
		t.Errorf("an untouched edge reports InvalidAt %v, want an open window", friend.InvalidAt)
	}

	// Validity rides WITH its edge and does not touch the keyset walk: one edge per
	// page still exhausts the listing, and each page's edge carries its own window.
	seen := map[string]bool{}
	token := ""
	for pages := 0; pages < 5; pages++ {
		page, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
			Graph: &InspectGraphSpec{NodeLimit: 1, EdgeLimit: 1, EdgePageToken: token},
		})
		if err != nil {
			t.Fatalf("paged inspect: %v", err)
		}
		for _, e := range page.Edges {
			seen[e.EdgeID] = true
			if (e.InvalidAt != nil) != (got[e.EdgeID].InvalidAt != nil) || !e.ValidAt.Equal(*got[e.EdgeID].ValidAt) {
				t.Errorf("edge %q reports a different window when paged: %+v vs %+v", e.EdgeID, e, got[e.EdgeID])
			}
		}
		token = page.NextEdgeToken
		if token == "" {
			break
		}
	}
	if len(seen) != 3 {
		t.Errorf("a paged walk saw %d edge(s), want all three: %v", len(seen), seen)
	}
}

// CreatedAt is assign-once (fix-edge-assertion-start): re-committing an existing
// EdgeId — which idempotent commit explicitly invites — must preserve the
// transaction-time start assigned when the row was created, while UpdatedAt
// advances and the content is replaced.
//
// A SINGLE-commit test cannot catch this defect: the first commit stamps the
// correct value either way. It appears only on the second commit of the same id,
// so the shape below (commit, record, re-commit, compare) is the assertion, not an
// incidental detail. The emulator has no property graph, but this is a write-path
// guarantee at the row level, so it runs here as well as in dp-smoke.
func TestEmulatorEdgeAssertionStartIsAssignOnce(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "FIRST"}},
	}); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	created, firstUpdated, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e1")

	// Re-commit the same id with changed content.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "SECOND"}},
	}); err != nil {
		t.Fatalf("re-commit: %v", err)
	}
	reCreated, reUpdated, relType := readEdgeStamps(t, s, ctx, entA, "agent-1", "e1")

	if !reCreated.Equal(created) {
		t.Errorf("re-commit moved the assertion start: CreatedAt %v -> %v (must be assign-once)", created, reCreated)
	}
	if !reUpdated.After(firstUpdated) {
		t.Errorf("UpdatedAt did not advance on re-commit: %v -> %v (last-written must keep re-stamping)", firstUpdated, reUpdated)
	}
	if relType != "SECOND" {
		t.Errorf("re-commit did not replace the content: RelationshipType = %q, want SECOND", relType)
	}
}

// A commit carrying both existing and new edge ids stamps only the new ones: each
// pre-existing edge keeps the CreatedAt it already had, and the newcomer gets this
// commit's timestamp. This is the partition the batched read exists to make.
func TestEmulatorMixedCommitStampsOnlyNewEdges(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Edges: []GraphEdgeWrite{
			{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "A"},
			{EdgeID: "e2", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "A"},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	old1, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e1")
	old2, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e2")

	// Two existing ids plus one that does not exist yet.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Edges: []GraphEdgeWrite{
			{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "B"},
			{EdgeID: "e2", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "B"},
			{EdgeID: "e3", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "B"},
		},
	}); err != nil {
		t.Fatalf("mixed commit: %v", err)
	}
	new1, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e1")
	new2, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e2")
	fresh, freshUpdated, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "e3")

	if !new1.Equal(old1) || !new2.Equal(old2) {
		t.Errorf("mixed commit moved an existing assertion start: e1 %v -> %v, e2 %v -> %v", old1, new1, old2, new2)
	}
	if !fresh.After(old1) {
		t.Errorf("the new edge was not stamped by this commit: CreatedAt %v, want after the earlier commit at %v", fresh, old1)
	}
	if !fresh.Equal(freshUpdated) {
		t.Errorf("a newly created edge should have CreatedAt == UpdatedAt, got %v != %v", fresh, freshUpdated)
	}
}

// Supersession is a genuinely NEW assertion, not a re-commit, so the replacement
// edge gets a fresh assertion start while the superseded edge keeps its own —
// closing a window writes InvalidAt/UpdatedAt and nothing else. Re-committing
// either id afterwards must then preserve both, so history written by supersession
// survives ordinary idempotent writes.
func TestEmulatorSupersedeThenRecommitKeepsAssertionStarts(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "alice", Label: "Person"}, {NodeID: "acme", Label: "Org"}, {NodeID: "globex", Label: "Org"}},
		Edges: []GraphEdgeWrite{{EdgeID: "job", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT",
			ValidAt: &t0}},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	priorCreated, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "job")

	if _, err := s.SupersedeEdge(ctx, dbPath, entA, newScopeSet("agent-1"), "job", GraphEdgeWrite{
		EdgeID: "job2", SourceNodeID: "alice", TargetNodeID: "globex", RelationshipType: "WORKS_AT",
		ValidAt: &t1,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}
	// Closing the prior edge's window left its assertion start alone; the
	// replacement is a new assertion and is stamped now.
	afterPrior, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "job")
	replCreated, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "job2")
	if !afterPrior.Equal(priorCreated) {
		t.Errorf("supersession disturbed the prior edge's assertion start: %v -> %v", priorCreated, afterPrior)
	}
	if !replCreated.After(priorCreated) {
		t.Errorf("replacement CreatedAt %v is not a fresh assertion after %v", replCreated, priorCreated)
	}

	// Re-assert both facts through the ordinary idempotent path.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Edges: []GraphEdgeWrite{
			{EdgeID: "job", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT",
				ValidAt: &t0, InvalidAt: &t1},
			{EdgeID: "job2", SourceNodeID: "alice", TargetNodeID: "globex", RelationshipType: "WORKS_AT",
				ValidAt: &t1},
		},
	}); err != nil {
		t.Fatalf("re-commit both edges: %v", err)
	}
	gotPrior, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "job")
	gotRepl, _, _ := readEdgeStamps(t, s, ctx, entA, "agent-1", "job2")
	if !gotPrior.Equal(priorCreated) {
		t.Errorf("re-commit moved the superseded edge's assertion start: %v -> %v", priorCreated, gotPrior)
	}
	if !gotRepl.Equal(replCreated) {
		t.Errorf("re-commit moved the replacement edge's assertion start: %v -> %v", replCreated, gotRepl)
	}
}

// A supersession whose prior edge does not exist within the slice is a clean
// ErrEdgeNotFound (never a cross-slice touch), and a reused new edge id is
// rejected with AlreadyExists (the replacement is Inserted, not upserted).
func TestEmulatorSupersedeEdgeErrors(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	tbVal := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	tb := &tbVal

	// Unknown prior edge.
	if _, err := s.SupersedeEdge(ctx, dbPath, entA, newScopeSet("agent-1"), "ghost", GraphEdgeWrite{
		EdgeID: "new", SourceNodeID: "a", TargetNodeID: "b", RelationshipType: "R", ValidAt: tb,
	}); err != ErrEdgeNotFound {
		t.Fatalf("want ErrEdgeNotFound for unknown prior edge, got %v", err)
	}

	// Seed two edges, then try to supersede one using the OTHER's id as the new id.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "E"}},
		Edges: []GraphEdgeWrite{
			{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R"},
			{EdgeID: "e2", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R"},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	// A reused replacement id is refused. The error is typed rather than the bare
	// AlreadyExists the Insert raises, because that code is also how the append-only
	// log reports a reused step_id and a caller needs to know which section is at
	// fault; the service maps it back to AlreadyExists, so the wire contract is
	// unchanged (fix-supersession-transport-drift).
	if _, err := s.SupersedeEdge(ctx, dbPath, entA, newScopeSet("agent-1"), "e1", GraphEdgeWrite{
		EdgeID: "e2", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R", ValidAt: tb,
	}); !errors.Is(err, ErrSupersedeReplacementExists) {
		t.Fatalf("want ErrSupersedeReplacementExists for reused new edge id, got %v", err)
	}
}

// ListAgents keyset-paginates in AgentInstanceId order: a full walk with a small
// page size returns every agent exactly once, in order, with no gaps; the tokens
// are opaque URL-safe base64 (no '+', '/', or '=' padding) that decode to the
// last id of the page; the final page yields an empty token; and a malformed
// token is rejected. Listing is also clamped to the tenant.
func TestEmulatorListAgentsPagination(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	// Zero-padded ids so lexicographic (string) order == spawn order.
	const total = 7
	want := make([]string, total)
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("agent-%02d", i)
		want[i] = id
		mustSpawn(t, s, dbPath, entA, id)
	}
	// A second tenant's agents must never appear in tenant A's listing.
	mustSpawn(t, s, dbPath, entB, "agent-99")

	// Walk the whole list a page (size 3) at a time: 3 + 3 + 1.
	const pageSize = 3
	var got []string
	token := ""
	pages := 0
	for {
		page, next, err := s.ListAgents(ctx, entA, pageSize, token, blanketGrants(), ScopeKindAgent)
		if err != nil {
			t.Fatalf("list page %d: %v", pages, err)
		}
		pages++
		if len(page) > pageSize {
			t.Fatalf("page %d returned %d agents, over pageSize %d", pages, len(page), pageSize)
		}
		for _, a := range page {
			got = append(got, a.AgentInstanceID)
		}
		if next == "" {
			break
		}
		// The token is opaque and URL/transport safe, and decodes to the last id.
		if strings.ContainsAny(next, "+/=") {
			t.Fatalf("token %q is not URL-safe RawURLEncoding", next)
		}
		raw, err := base64.RawURLEncoding.DecodeString(next)
		if err != nil {
			t.Fatalf("token %q is not valid RawURLEncoding: %v", next, err)
		}
		if last := page[len(page)-1].AgentInstanceID; string(raw) != last {
			t.Fatalf("token decodes to %q, want last id of page %q", string(raw), last)
		}
		token = next
		if pages > total+2 {
			t.Fatal("pagination did not terminate")
		}
	}

	if pages != 3 {
		t.Fatalf("want 3 pages for %d agents at pageSize %d, got %d", total, pageSize, pages)
	}
	if len(got) != total {
		t.Fatalf("walk returned %d agents, want %d (dup or gap): %v", len(got), total, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order/coverage wrong at %d: got %q want %q (full: %v)", i, got[i], want[i], got)
		}
	}

	// A malformed page token is refused with ErrInvalidPageToken (the handlers map it
	// to InvalidArgument), not treated as a key.
	if _, _, err := s.ListAgents(ctx, entA, pageSize, "not*valid*base64", blanketGrants(), ScopeKindAgent); !errors.Is(err, ErrInvalidPageToken) {
		t.Fatalf("malformed token: want ErrInvalidPageToken, got %v", err)
	}
}

// The managed-embedding follow-up statements (add-vector-chunk-fidelity) run
// against real Spanner semantics here even though ML.PREDICT itself cannot: the
// emulator has no Vertex integration, so the generated-embedding path is
// dp-smoke-only, but createdAtStampStmt and truncatedChunksStmt are plain SQL and
// are exactly the parts whose *syntax* was uncertain — PENDING_COMMIT_TIMESTAMP()
// in an UPDATE SET, and reading a just-written row back inside the same
// read-write transaction. Both are exercised over bring-your-own-vector rows,
// with Truncated forced TRUE by DML to stand in for what the model would report.
func TestEmulatorTruncationFollowUpStatements(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Two BYO chunks. The BYO path records Truncated = FALSE (the platform embedded
	// nothing, so it truncated nothing) rather than leaving it NULL.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName},
			{ChunkID: "c2", RawContent: "two", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit BYO vectors: %v", err)
	}

	dpc, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}

	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(insp.Chunks) != 2 {
		t.Fatalf("want 2 chunks, got %d", len(insp.Chunks))
	}
	for _, c := range insp.Chunks {
		if c.Truncated == nil {
			t.Fatalf("chunk %s: BYO write left Truncated NULL; NULL must mean only 'never measured'", c.ChunkID)
		}
		if *c.Truncated {
			t.Fatalf("chunk %s: BYO write reported as truncated", c.ChunkID)
		}
		if c.TokenCount != nil {
			t.Fatalf("chunk %s: BYO write invented a TokenCount (%d); no count was ever measured", c.ChunkID, *c.TokenCount)
		}
	}

	// Stand in for the model reporting truncation on exactly one chunk.
	if _, err := dpc.ReadWriteTransaction(ctx,
		func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
			_, err := txn.Update(ctx, spanner.Statement{
				SQL: `UPDATE AgentVectorContext SET Truncated = TRUE
					WHERE EnterpriseId = @entId AND AgentInstanceId = @agentId AND ChunkId = @c`,
				Params: map[string]any{"entId": entA, "agentId": "agent-1", "c": "c1"},
			})
			return err
		}); err != nil {
		t.Fatalf("mark c1 truncated: %v", err)
	}

	// The read-back must name only the truncated chunk, and the re-stamp must be
	// accepted on a commit-timestamp column inside an UPDATE.
	var got []string
	if _, err := dpc.ReadWriteTransaction(ctx,
		func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
			if _, err := txn.Update(ctx, createdAtStampStmt(entA, newScopeSet("agent-1"), []string{"c1", "c2"})); err != nil {
				return fmt.Errorf("re-stamp CreatedAt: %w", err)
			}
			ids, err := readTruncatedChunkIDs(ctx, txn, truncatedChunksStmt(entA, newScopeSet("agent-1"), []string{"c1", "c2"}))
			if err != nil {
				return fmt.Errorf("read truncated ids: %w", err)
			}
			got = ids
			return nil
		}); err != nil {
		t.Fatalf("follow-up statements: %v", err)
	}
	if len(got) != 1 || got[0] != "c1" {
		t.Fatalf("truncated ids = %v, want [c1] only", got)
	}

	// The follow-ups are clamped: another agent's identically-named chunks are not
	// touched or reported.
	mustSpawn(t, s, dbPath, entA, "agent-2")
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-2"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "other", Embedding: vec(embWidth, 0.3), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("commit agent-2: %v", err)
	}
	if _, err := dpc.ReadWriteTransaction(ctx,
		func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
			ids, err := readTruncatedChunkIDs(ctx, txn, truncatedChunksStmt(entA, newScopeSet("agent-2"), []string{"c1"}))
			if err != nil {
				return err
			}
			if len(ids) != 0 {
				return fmt.Errorf("cross-agent leak: agent-2 reported truncated ids %v", ids)
			}
			return nil
		}); err != nil {
		t.Fatalf("clamp check: %v", err)
	}
}

// The data-plane schema DDL must be idempotent, because `jennah migrate` runs it
// against databases that already have it — including the new truncation-state
// columns, whose ALTERs must be no-ops on a second pass rather than errors.
//
// This now also covers the lexical search index, whose idempotency is NOT supplied
// by the statement: CREATE SEARCH INDEX has no IF NOT EXISTS form, so a second pass
// is safe only because ensureLexicalIndex checks INFORMATION_SCHEMA first. Without
// that check this test fails with "Duplicate name in schema", which is precisely
// what the second `jennah migrate` against a live region would do.
func TestEmulatorDataPlaneDDLIsIdempotent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	// newEmulatorStore already applied it once; this is the second pass.
	provisionDataPlane(t, s, dbPath)
}

// The SAME tag on all four item kinds round-trips through all four, which is the
// capability's headline claim (add-uniform-metadata): a caller learns one set of
// rules and gets the same answer whichever memory type the question is about.
//
// The graph half is verified here at the LISTING level. Filtering a traversal by
// metadata needs the property graph, which the emulator does not have, so that lives
// in dp-smoke against real Spanner.
func TestEmulatorMetadataOnEveryItemKind(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	tag := map[string]string{"session": "s-991"}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1", ThoughtProcess: "thinking", Metadata: tag},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName, Metadata: tag}},
		Nodes:   []GraphNodeWrite{{NodeID: "n1", Label: "Person", Metadata: tag}},
		Edges:   []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "KNOWS", Metadata: tag}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 10},
		Graph:   &InspectGraphSpec{NodeLimit: 10, EdgeLimit: 10},
		Log:     &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	for _, tc := range []struct {
		kind string
		got  map[string]string
	}{
		{"chunk", firstOr(insp.Chunks, func(c ChunkInfo) map[string]string { return c.Metadata })},
		{"node", firstOr(insp.Nodes, func(n GraphNodeRow) map[string]string { return n.Metadata })},
		{"edge", firstOr(insp.Edges, func(e GraphEdgeRow) map[string]string { return e.Metadata })},
		{"log step", firstOr(insp.Log, func(l LogStep) map[string]string { return l.Metadata })},
	} {
		if len(tc.got) != 1 || tc.got["session"] != "s-991" {
			t.Errorf("%s metadata = %v, want {session: s-991}", tc.kind, tc.got)
		}
	}
}

// firstOr projects the first element of a listing, or nil when it is empty.
func firstOr[T any](xs []T, f func(T) map[string]string) map[string]string {
	if len(xs) == 0 {
		return nil
	}
	return f(xs[0])
}

// A node's and an edge's metadata is REPLACED on re-write, exactly as a chunk's is
// (add-uniform-metadata): both kinds are create-or-replace, so a key omitted from a
// later write is removed rather than left behind.
func TestEmulatorGraphMetadataReplacesOnRewrite(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "P", Metadata: map[string]string{"session": "s-1", "source": "slack", "kind": "person"}}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R",
			Metadata: map[string]string{"session": "s-1", "source": "slack"}}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	// Re-write with a SMALLER set on both: "kind"/"source" must disappear and
	// "session" must take the new value.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "P", Metadata: map[string]string{"session": "s-2"}}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R",
			Metadata: map[string]string{"session": "s-2"}}},
	}); err != nil {
		t.Fatalf("re-commit: %v", err)
	}

	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Graph: &InspectGraphSpec{NodeLimit: 10, EdgeLimit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if m := insp.Nodes[0].Metadata; len(m) != 1 || m["session"] != "s-2" {
		t.Errorf("node metadata merged instead of replaced: %v", m)
	}
	if m := insp.Edges[0].Metadata; len(m) != 1 || m["session"] != "s-2" {
		t.Errorf("edge metadata merged instead of replaced: %v", m)
	}

	// An empty (non-nil) map CLEARS the set; a nil map leaves it alone. That
	// distinction is what makes a key removable at all.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "P", Metadata: map[string]string{}}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", RelationshipType: "R"}},
	}); err != nil {
		t.Fatalf("clearing commit: %v", err)
	}
	insp2, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Graph: &InspectGraphSpec{NodeLimit: 10, EdgeLimit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if m := insp2.Nodes[0].Metadata; len(m) != 0 {
		t.Errorf("an empty map did not clear the node's metadata: %v", m)
	}
	if m := insp2.Edges[0].Metadata; len(m) != 1 || m["session"] != "s-2" {
		t.Errorf("a nil map did not leave the edge's metadata alone: %v", m)
	}
}

// A log step is APPEND-ONLY, so its metadata is written once and is not replaceable
// (add-uniform-metadata). Reusing a StepId is a conflict that rejects the whole
// commit, and the original step's metadata is untouched by the attempt.
//
// This is the one place the four kinds differ, and the difference has to come from
// the STEP's write semantics rather than from a second metadata rule — which is
// exactly what "the commit is rejected as a conflict, same as without metadata"
// demonstrates.
func TestEmulatorStepMetadataIsNotReplaceable(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "s1", ThoughtProcess: "first", Metadata: map[string]string{"session": "s-1"}},
	}); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "s1", ThoughtProcess: "second", Metadata: map[string]string{"session": "s-2"}},
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("re-using a StepId = %v, want AlreadyExists", err)
	}

	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Log: &LogQuerySpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(insp.Log) != 1 {
		t.Fatalf("got %d steps, want 1", len(insp.Log))
	}
	if m := insp.Log[0].Metadata; len(m) != 1 || m["session"] != "s-1" {
		t.Errorf("the rejected write changed the original step's metadata: %v", m)
	}
	if insp.Log[0].ThoughtProcess != "first" {
		t.Errorf("the rejected write changed the original step: %q", insp.Log[0].ThoughtProcess)
	}
}

// A failing section rolls back items AND their metadata together
// (add-uniform-metadata 5.5). Metadata is written in the same transaction as its
// item, so there is no window in which one is visible without the other.
func TestEmulatorMetadataRollsBackWithItsItem(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// One good step already present, so the conflicting log section below aborts a
	// commit whose OTHER sections would have succeeded.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "s1"},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:   &LogStep{StepID: "s1"}, // conflict: aborts the whole commit
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "P", Metadata: map[string]string{"session": "s-991"}}},
		Edges: []GraphEdgeWrite{{EdgeID: "e1", SourceNodeID: "n1", TargetNodeID: "n1", Metadata: map[string]string{"session": "s-991"}}},
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("conflicting commit = %v, want AlreadyExists", err)
	}

	// Neither the items nor their metadata persisted.
	for _, tbl := range []string{"GraphNodes", "GraphNodeMeta", "GraphEdges", "GraphEdgeMeta"} {
		if n := countRows(t, s, ctx, tbl, entA, "agent-1"); n != 0 {
			t.Errorf("%s has %d rows after an aborted commit, want 0", tbl, n)
		}
	}
}

// THE LOG FILTER NARROWS BEFORE THE RECENCY BOUND SELECTS (add-uniform-metadata
// 6.1/6.2), and this is the test the requirement exists for.
//
// The scenario is built so the natural wrong implementation — "take the most recent
// N, then filter" — returns NOTHING while the right one returns everything asked
// for: the filtered session's steps are the OLDEST in the workspace, and a busier
// session wrote more than N steps on top of them. A post-filter would take the last
// N steps (all of them the other session's), discard every one, and hand back an
// empty result that looks like "this session has no trace".
func TestEmulatorLogFilterAppliesBeforeRecencyBound(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Oldest first: 3 steps of the session we will ask about...
	for i := range 3 {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Log: &LogStep{StepID: fmt.Sprintf("want-%d", i), Metadata: map[string]string{"session": "s-991"}},
		}); err != nil {
			t.Fatalf("commit want-%d: %v", i, err)
		}
	}
	// ...then 10 steps of a busier one, all more recent.
	for i := range 10 {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Log: &LogStep{StepID: fmt.Sprintf("noise-%d", i), Metadata: map[string]string{"session": "s-other"}},
		}); err != nil {
			t.Fatalf("commit noise-%d: %v", i, err)
		}
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Log: &LogQuerySpec{Limit: 5, Filters: []MetadataFilter{{Key: "session", Value: "s-991"}}},
	})
	if err != nil {
		t.Fatalf("filtered log query: %v", err)
	}
	if len(res.Log) != 3 {
		t.Fatalf("filtered log returned %d steps, want the session's 3 (a post-filter would return 0)", len(res.Log))
	}
	for _, st := range res.Log {
		if !strings.HasPrefix(st.StepID, "want-") {
			t.Errorf("filtered log returned another session's step %q", st.StepID)
		}
		if st.Metadata["session"] != "s-991" {
			t.Errorf("step %q returned without its tags: %v", st.StepID, st.Metadata)
		}
	}

	// Unfiltered, the same limit returns the most recent 5 — the noise. That is what
	// makes the filtered answer above a narrowing rather than an accident of ordering.
	plain, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Log: &LogQuerySpec{Limit: 5},
	})
	if err != nil {
		t.Fatalf("unfiltered log query: %v", err)
	}
	if len(plain.Log) != 5 {
		t.Fatalf("unfiltered log returned %d steps, want 5", len(plain.Log))
	}
	for _, st := range plain.Log {
		if !strings.HasPrefix(st.StepID, "noise-") {
			t.Fatalf("the most recent 5 steps are not all the busier session's; the scenario no longer proves anything (%q)", st.StepID)
		}
	}
}

// The log filter honours the whole shared grammar, not a subset: the ordered
// comparisons, conjunction, and the rule that an absent key matches NO operator.
// Identical assertions to the semantic section's, which is the point — one grammar,
// same answers.
func TestEmulatorLogFilterGrammar(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for _, st := range []struct {
		id   string
		meta map[string]string
	}{
		{"jun", map[string]string{"date": "2026-06-15", "session": "s-991"}},
		{"jul", map[string]string{"date": "2026-07-15", "session": "s-991"}},
		{"aug", map[string]string{"date": "2026-08-15", "session": "s-other"}},
		{"untagged", nil},
	} {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Log: &LogStep{StepID: st.id, Metadata: st.meta},
		}); err != nil {
			t.Fatalf("commit %s: %v", st.id, err)
		}
	}

	query := func(fs ...MetadataFilter) []string {
		t.Helper()
		res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
			Log: &LogQuerySpec{Limit: 50, Filters: fs},
		})
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		ids := make([]string, 0, len(res.Log))
		for _, st := range res.Log {
			ids = append(ids, st.StepID)
		}
		sort.Strings(ids)
		return ids
	}

	for _, tc := range []struct {
		name    string
		filters []MetadataFilter
		want    []string
	}{
		{"equality", []MetadataFilter{{Key: "session", Value: "s-991"}}, []string{"jul", "jun"}},
		{"bounded range", []MetadataFilter{
			{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
			{Key: "date", Value: "2026-07-31", Op: MetaOpLessOrEqual},
		}, []string{"jul"}},
		{"conjunction across keys", []MetadataFilter{
			{Key: "session", Value: "s-991"},
			{Key: "date", Value: "2026-07-01", Op: MetaOpGreater},
		}, []string{"jul"}},
		{"absent key matches no operator", []MetadataFilter{
			{Key: "nosuchkey", Value: "", Op: MetaOpGreaterOrEqual},
		}, nil},
		{"no filters returns everything", nil, []string{"aug", "jul", "jun", "untagged"}},

		// The three counting cases, which are the ones a change to the predicate's
		// SHAPE could silently break. Both candidate forms count satisfied filters and
		// compare against the filter count, so anything that makes one filter
		// contribute two — or two filters contribute one — changes which steps match
		// without changing anything a reader would notice.
		//
		// They were added while trying the flat-join form on this predicate
		// (add-uniform-metadata group 10). That rewrite was measured and REVERTED, and
		// these stayed: they pass under both forms, which is exactly why they are worth
		// keeping — they pin the SEMANTICS the shape has to preserve, so the next person
		// who tries a rewrite finds out immediately if it does not.
		{"two filters on one key count twice, not once", []MetadataFilter{
			{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
			{Key: "date", Value: "2026-08-01", Op: MetaOpLess},
		}, []string{"jul"}},
		{"duplicate identical filters still match", []MetadataFilter{
			{Key: "session", Value: "s-991"},
			{Key: "session", Value: "s-991"},
		}, []string{"jul", "jun"}},
		{"one satisfied filter out of two excludes", []MetadataFilter{
			{Key: "session", Value: "s-991"},
			{Key: "date", Value: "2026-12-31"},
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := query(tc.filters...)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// A log read carrying NO filters behaves exactly as it did before the filter
// existed (add-uniform-metadata 6.4). The predicate is unconditional in the
// statement — it has to be, to keep the SQL one fixed literal inside the static
// tenancy guard — so what "unchanged" means here is that it reduces to 0 = 0 and the
// metadata table is never touched. This asserts the observable half: the same steps,
// in the same order, tagged or not.
func TestEmulatorLogNoFiltersIsUnchangedBehavior(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for i := range 5 {
		md := map[string]string{"session": "s-991"}
		if i%2 == 0 {
			md = nil // half tagged, half not
		}
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Log: &LogStep{StepID: fmt.Sprintf("s%d", i), Metadata: md},
		}); err != nil {
			t.Fatalf("commit s%d: %v", i, err)
		}
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Log: &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(res.Log) != 5 {
		t.Fatalf("unfiltered log returned %d steps, want all 5", len(res.Log))
	}
	// Newest first, unchanged.
	for i, want := range []string{"s4", "s3", "s2", "s1", "s0"} {
		if res.Log[i].StepID != want {
			t.Fatalf("step %d = %q, want %q (recency order changed)", i, res.Log[i].StepID, want)
		}
	}
	// An untagged step comes back with no metadata rather than an error or an
	// invented empty entry.
	if res.Log[0].Metadata != nil {
		t.Errorf("untagged step returned metadata %v", res.Log[0].Metadata)
	}
	if res.Log[1].Metadata["session"] != "s-991" {
		t.Errorf("tagged step lost its metadata: %v", res.Log[1].Metadata)
	}
}

// Chunk metadata round-trips, REPLACES on re-upsert, and cascades away with the
// workspace (add-vector-chunk-fidelity).
func TestEmulatorChunkMetadata(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName,
				Metadata: map[string]string{"source": "slack", "day": "2026-07-30", "kind": "rollup"}},
			{ChunkID: "c2", RawContent: "two", Embedding: vec(embWidth, 0.2), ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("commit with metadata: %v", err)
	}

	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	got := map[string]map[string]string{}
	for _, c := range insp.Chunks {
		got[c.ChunkID] = c.Metadata
	}
	if len(got["c1"]) != 3 || got["c1"]["source"] != "slack" || got["c1"]["day"] != "2026-07-30" {
		t.Fatalf("c1 metadata = %v, want the 3 committed pairs", got["c1"])
	}
	if got["c2"] != nil {
		t.Fatalf("c2 has no metadata but returned %v", got["c2"])
	}

	// Re-upsert with a SMALLER set: replace, not merge — "kind" must disappear and
	// "source" must take the new value.
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "one", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName,
			Metadata: map[string]string{"source": "github"}}},
	}); err != nil {
		t.Fatalf("re-upsert: %v", err)
	}
	insp2, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect after re-upsert: %v", err)
	}
	for _, c := range insp2.Chunks {
		if c.ChunkID != "c1" {
			continue
		}
		if len(c.Metadata) != 1 || c.Metadata["source"] != "github" {
			t.Fatalf("re-upsert merged instead of replaced: %v", c.Metadata)
		}
	}

	// Destroying the workspace prunes metadata through the interleave cascade.
	if _, err := s.DestroyAgent(ctx, dbPath, entA, "agent-1"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	mustSpawn(t, s, dbPath, entA, "agent-1")
	insp3, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect after destroy: %v", err)
	}
	if len(insp3.Chunks) != 0 {
		t.Fatalf("destroy left %d chunk(s) behind", len(insp3.Chunks))
	}
}

// A metadata filter narrows BEFORE ranking (add-vector-chunk-fidelity): with more
// filter-matching chunks than the limit, the result must be the nearest `limit`
// AMONG MATCHES — not the filter applied to an unfiltered nearest-`limit` set. The
// fixture is built so those two readings give different answers: the three nearest
// chunks overall do NOT match the filter.
func TestEmulatorMetadataFilterAppliesBeforeRanking(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// near-0/1/2 are closest to the probe but are source=github; far-0/1 are more
	// distant and are source=slack. A post-filter with limit=2 would take {near-0,
	// near-1}, find neither matches, and return NOTHING. Pre-filtering returns the
	// two slack chunks.
	var vectors []VectorUpsert
	for i := 0; i < 3; i++ {
		vectors = append(vectors, VectorUpsert{
			ChunkID: fmt.Sprintf("near-%d", i), RawContent: "near", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.10+float32(i)*0.01),
			Metadata:  map[string]string{"source": "github"},
		})
	}
	for i := 0; i < 2; i++ {
		vectors = append(vectors, VectorUpsert{
			ChunkID: fmt.Sprintf("far-%d", i), RawContent: "far", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.80+float32(i)*0.01),
			Metadata:  map[string]string{"source": "slack", "kind": "rollup"},
		})
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: vectors}); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}

	probe := vec(embWidth, 0.10)

	// Unfiltered sanity: the github chunks are genuinely nearest.
	un, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 2},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("unfiltered query: %v", err)
	}
	if len(un.Semantic) != 2 || !strings.HasPrefix(un.Semantic[0].ChunkID, "near-") {
		t.Fatalf("fixture invalid: unfiltered nearest are %+v, want near-* first", un.Semantic)
	}

	// Filtered: limit 2, and only the slack chunks may come back.
	f, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 2, Filters: []MetadataFilter{{Key: "source", Value: "slack"}}},
	})
	if err != nil {
		t.Fatalf("filtered query: %v", err)
	}
	if len(f.Semantic) != 2 {
		t.Fatalf("filter applied AFTER ranking: got %d hit(s) %+v, want the 2 nearest slack chunks", len(f.Semantic), f.Semantic)
	}
	for _, m := range f.Semantic {
		if !strings.HasPrefix(m.ChunkID, "far-") {
			t.Fatalf("filter admitted a non-matching chunk: %s", m.ChunkID)
		}
		if m.Metadata["source"] != "slack" {
			t.Fatalf("hit %s did not carry its metadata: %v", m.ChunkID, m.Metadata)
		}
	}
	if f.Semantic[0].Distance > f.Semantic[1].Distance {
		t.Fatalf("filtered hits are not distance-ordered: %+v", f.Semantic)
	}

	// Conjunctive: all filters must match.
	both, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 10, Filters: []MetadataFilter{
			{Key: "source", Value: "slack"}, {Key: "kind", Value: "rollup"},
		}},
	})
	if err != nil {
		t.Fatalf("conjunctive query: %v", err)
	}
	if len(both.Semantic) != 2 {
		t.Fatalf("conjunctive filter returned %d, want 2", len(both.Semantic))
	}
	mixed, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 10, Filters: []MetadataFilter{
			{Key: "source", Value: "slack"}, {Key: "kind", Value: "nope"},
		}},
	})
	if err != nil {
		t.Fatalf("mixed query: %v", err)
	}
	if len(mixed.Semantic) != 0 {
		t.Fatalf("filters are OR-ed, not AND-ed: got %+v", mixed.Semantic)
	}

	// A filter matching fewer chunks than the limit returns just the matches, and
	// that short result is NOT an error (spec: caller-requested narrowing).
	few, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 50, Filters: []MetadataFilter{{Key: "source", Value: "slack"}}},
	})
	if err != nil {
		t.Fatalf("under-limit filtered query: %v", err)
	}
	if len(few.Semantic) != 2 {
		t.Fatalf("under-limit filter returned %d, want exactly the 2 matches", len(few.Semantic))
	}

	// A filter nothing matches returns empty, not everything.
	none, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 10, Filters: []MetadataFilter{{Key: "source", Value: "absent"}}},
	})
	if err != nil {
		t.Fatalf("no-match query: %v", err)
	}
	if len(none.Semantic) != 0 {
		t.Fatalf("non-matching filter returned %d hit(s); the predicate is not being applied", len(none.Semantic))
	}
}

// BACKWARD COMPATIBILITY (add-vector-chunk-fidelity task 8.3): a caller that sends
// no metadata and no filters must observe exactly the pre-change behavior. The
// metadata columns/table and the filter predicate are all additive, so this asserts
// the additions are inert when unused — including that the filter predicate reduces
// to a tautology rather than quietly excluding chunks that have no metadata at all.
func TestEmulatorNoMetadataIsUnchangedBehavior(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	near, far := vec(embWidth, 0.10), vec(embWidth, 0.90)
	rcpt, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "s1", ThoughtProcess: "t"},
		Vectors: []VectorUpsert{
			{ChunkID: "near", RawContent: "near", Embedding: near, ModelVersion: EmbeddingModelName},
			{ChunkID: "far", RawContent: "far", Embedding: far, ModelVersion: EmbeddingModelName},
		},
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "N"}},
	})
	if err != nil {
		t.Fatalf("commit without metadata: %v", err)
	}
	if rcpt.VectorRows != 2 || rcpt.ExecutionLogRows != 1 || rcpt.GraphNodeRows != 1 {
		t.Fatalf("receipt counts changed: %+v", rcpt)
	}
	// No metadata was sent, so no truncation was possible on a BYO write either.
	if len(rcpt.TruncatedChunkIDs) != 0 {
		t.Fatalf("BYO commit reported truncated chunks: %v", rcpt.TruncatedChunkIDs)
	}

	// An unfiltered search must return every chunk despite NONE of them having
	// metadata rows — the tautology case of the filter predicate.
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: near, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("unfiltered query: %v", err)
	}
	if len(res.Semantic) != 2 {
		t.Fatalf("unfiltered search returned %d of 2 chunks; the filter predicate is not inert when unused", len(res.Semantic))
	}
	if res.Semantic[0].ChunkID != "near" {
		t.Fatalf("ranking changed: %+v", res.Semantic)
	}
	for _, m := range res.Semantic {
		if m.Metadata != nil {
			t.Fatalf("chunk %s has no metadata but returned %v (want nil, so the field is omitted on the wire)", m.ChunkID, m.Metadata)
		}
	}

	// Inspect likewise: nil metadata, not an empty map, so proto3 omits the field.
	insp, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{Vectors: &InspectVectorsSpec{Limit: 10}})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	for _, c := range insp.Chunks {
		if c.Metadata != nil {
			t.Fatalf("chunk %s: inspect returned %v, want nil", c.ChunkID, c.Metadata)
		}
	}
}

// chunkIDSet collects the chunk ids from a semantic result, for set comparisons
// where distance ordering is not what is under test.
func chunkIDSet(matches []SemanticMatch) map[string]bool {
	out := make(map[string]bool, len(matches))
	for _, m := range matches {
		out[m.ChunkID] = true
	}
	return out
}

// Ordered comparison operators, end to end against real Spanner
// (add-metadata-filter-operators). Covers the four things the change asserts and
// that a statement-shape unit test cannot: that a bounded range actually selects an
// interval, that comparison is lexicographic rather than numeric, that a chunk
// missing the filtered key is excluded by every operator, and that mixed operators
// still combine conjunctively.
func TestEmulatorMetadataFilterOperators(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Five dated chunks spanning a month boundary on each side, plus two carrying a
	// `count` but NO `date` — those double as the absent-key fixture. Embeddings are
	// clustered so every chunk is a live candidate and the filter, not the ranking,
	// decides what comes back.
	var vectors []VectorUpsert
	for i, date := range []string{"2026-06-30", "2026-07-01", "2026-07-15", "2026-07-31", "2026-08-01"} {
		vectors = append(vectors, VectorUpsert{
			ChunkID: "d-" + date, RawContent: "dated", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.10+float32(i)*0.001),
			Metadata:  map[string]string{"date": date, "source": "daily"},
		})
	}
	for _, count := range []string{"9", "10"} {
		vectors = append(vectors, VectorUpsert{
			ChunkID: "c-" + count, RawContent: "counted", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.11),
			Metadata:  map[string]string{"count": count},
		})
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: vectors}); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}

	probe := vec(embWidth, 0.10)
	query := func(t *testing.T, filters ...MetadataFilter) map[string]bool {
		t.Helper()
		res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
			Semantic: &SemanticQuery{Embedding: probe, Limit: 50, Filters: filters},
		})
		if err != nil {
			if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
				t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
			}
			t.Fatalf("query %+v: %v", filters, err)
		}
		return chunkIDSet(res.Semantic)
	}

	// Sanity: everything is a candidate before any filter.
	if got := query(t); len(got) != 7 {
		t.Fatalf("fixture invalid: unfiltered returned %d chunks, want 7: %v", len(got), got)
	}

	t.Run("bounded range selects the interval", func(t *testing.T) {
		got := query(t,
			MetadataFilter{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
			MetadataFilter{Key: "date", Value: "2026-07-31", Op: MetaOpLessOrEqual},
		)
		want := []string{"d-2026-07-01", "d-2026-07-15", "d-2026-07-31"}
		if len(got) != len(want) {
			t.Fatalf("July range returned %d chunks, want %d: %v", len(got), len(want), got)
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("July range missed %s: %v", id, got)
			}
		}
	})

	t.Run("exclusive bounds exclude the endpoints", func(t *testing.T) {
		got := query(t,
			MetadataFilter{Key: "date", Value: "2026-07-01", Op: MetaOpGreater},
			MetadataFilter{Key: "date", Value: "2026-07-31", Op: MetaOpLess},
		)
		if len(got) != 1 || !got["d-2026-07-15"] {
			t.Fatalf("exclusive July range returned %v, want only d-2026-07-15", got)
		}
	})

	t.Run("comparison is lexicographic not numeric", func(t *testing.T) {
		// "9" > "10" lexicographically. This pins the documented behavior as
		// INTENDED: a future reader must not "fix" it by adding numeric coercion,
		// which would make a filter's meaning depend on the data it happens to match.
		got := query(t, MetadataFilter{Key: "count", Value: "10", Op: MetaOpGreater})
		if len(got) != 1 || !got["c-9"] {
			t.Fatalf(`count > "10" returned %v, want only c-9 (lexicographic order)`, got)
		}
	})

	t.Run("absent key is excluded by every operator", func(t *testing.T) {
		// The `c-*` chunks carry no `date` at all, so no date filter may admit them.
		for _, op := range []MetadataOp{
			MetaOpEqual, MetaOpLess, MetaOpLessOrEqual, MetaOpGreater, MetaOpGreaterOrEqual,
		} {
			got := query(t, MetadataFilter{Key: "date", Value: "2026-07-15", Op: op})
			for _, id := range []string{"c-9", "c-10"} {
				if got[id] {
					t.Errorf("operator %v admitted %s, which carries no `date` key: %v", op, id, got)
				}
			}
		}
	})

	t.Run("mixed operators combine conjunctively", func(t *testing.T) {
		got := query(t,
			MetadataFilter{Key: "source", Value: "daily"}, // implicit equality
			MetadataFilter{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
			MetadataFilter{Key: "date", Value: "2026-07-15", Op: MetaOpLessOrEqual},
		)
		want := []string{"d-2026-07-01", "d-2026-07-15"}
		if len(got) != len(want) {
			t.Fatalf("mixed filters returned %d chunks, want %d: %v", len(got), len(want), got)
		}
		for _, id := range want {
			if !got[id] {
				t.Errorf("mixed filters missed %s: %v", id, got)
			}
		}

		// A conjunct that nothing satisfies empties the set, rather than being
		// ignored because the other conjuncts matched.
		if none := query(t,
			MetadataFilter{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
			MetadataFilter{Key: "source", Value: "nonexistent"},
		); len(none) != 0 {
			t.Fatalf("unsatisfiable conjunct still returned %v", none)
		}
	})
}

// Equality must behave exactly as it did before operators existed
// (add-metadata-filter-operators). The zero value of MetadataOp is equality, so a
// filter built the old way — key and value only, no operator named — must return
// the identical result set to one that names equality explicitly. If these ever
// diverge, every caller written against the pre-change API silently changed
// meaning on upgrade.
func TestEmulatorEqualityIsUnchangedByOperators(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	var vectors []VectorUpsert
	for i, src := range []string{"github", "slack", "github"} {
		vectors = append(vectors, VectorUpsert{
			ChunkID: fmt.Sprintf("chunk-%d", i), RawContent: "body", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.10+float32(i)*0.01),
			Metadata:  map[string]string{"source": src},
		})
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{Vectors: vectors}); err != nil {
		t.Fatalf("commit fixture: %v", err)
	}

	probe := vec(embWidth, 0.10)
	run := func(f MetadataFilter) []SemanticMatch {
		res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
			Semantic: &SemanticQuery{Embedding: probe, Limit: 10, Filters: []MetadataFilter{f}},
		})
		if err != nil {
			if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
				t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
			}
			t.Fatalf("query: %v", err)
		}
		return res.Semantic
	}

	implicit := run(MetadataFilter{Key: "source", Value: "github"})
	explicit := run(MetadataFilter{Key: "source", Value: "github", Op: MetaOpEqual})

	if len(implicit) != 2 {
		t.Fatalf("equality filter returned %d chunks, want 2: %+v", len(implicit), implicit)
	}
	if len(implicit) != len(explicit) {
		t.Fatalf("implicit equality returned %d chunks, explicit returned %d", len(implicit), len(explicit))
	}
	for i := range implicit {
		if implicit[i].ChunkID != explicit[i].ChunkID || implicit[i].Distance != explicit[i].Distance {
			t.Fatalf("position %d differs: implicit %+v, explicit %+v", i, implicit[i], explicit[i])
		}
	}
}

// walkChunks pages a workspace's chunk listing to exhaustion, returning the ids in
// the order seen. It fails the test if the walk does not terminate, which is the
// failure mode a broken keyset predicate produces (a cursor that never advances
// re-serves the same page forever).
func walkChunks(t *testing.T, s *Store, dbPath, entID, agentID string, pageSize int32) []string {
	t.Helper()
	ctx := context.Background()
	var ids []string
	token := ""
	for page := 0; ; page++ {
		if page > 100 {
			t.Fatalf("chunk walk did not terminate after %d pages (%d ids so far)", page, len(ids))
		}
		res, err := s.InspectMemory(ctx, dbPath, entID, newScopeSet(agentID), &MemoryInspect{
			Vectors: &InspectVectorsSpec{Limit: pageSize, PageToken: token},
		})
		if err != nil {
			t.Fatalf("inspect page %d: %v", page, err)
		}
		for _, c := range res.Chunks {
			ids = append(ids, c.ChunkID)
		}
		if res.NextChunkToken == "" {
			return ids
		}
		token = res.NextChunkToken
	}
}

// Paging a listing larger than one page must yield EVERY row EXACTLY ONCE, and the
// final page must report exhaustion (add-inspect-pagination). Before this, a
// workspace larger than the server maximum had rows that were simply unreachable.
func TestEmulatorInspectPaginationWalksToExhaustion(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// 25 chunks committed one commit at a time, so CreatedAt genuinely varies and
	// the walk exercises the timestamp arm of the keyset predicate.
	const total = 25
	want := map[string]bool{}
	for i := 0; i < total; i++ {
		id := fmt.Sprintf("chunk-%02d", i)
		want[id] = true
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{
				ChunkID: id, RawContent: "body " + id, ModelVersion: EmbeddingModelName,
				Embedding: vec(embWidth, 0.1+float32(i)*0.001),
				Metadata:  map[string]string{"seq": id},
			}},
		}); err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
	}

	got := walkChunks(t, s, dbPath, entA, "agent-1", 4)
	if len(got) != total {
		t.Fatalf("walk returned %d ids, want %d: %v", len(got), total, got)
	}
	seen := map[string]int{}
	for _, id := range got {
		seen[id]++
	}
	for id := range want {
		switch seen[id] {
		case 1: // exactly once, as required
		case 0:
			t.Errorf("walk SKIPPED %s", id)
		default:
			t.Errorf("walk returned %s %d times", id, seen[id])
		}
	}

	// Metadata still arrives with each page, batched — paging must not have
	// silently dropped the per-page metadata read.
	first, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 4},
	})
	if err != nil {
		t.Fatalf("first page: %v", err)
	}
	for _, c := range first.Chunks {
		if c.Metadata["seq"] != c.ChunkID {
			t.Fatalf("chunk %s lost its metadata on a paged read: %v", c.ChunkID, c.Metadata)
		}
	}
}

// A listing that fits in one page must report exhaustion immediately — a caller
// must not have to issue a second request to discover there is nothing more.
func TestEmulatorInspectPaginationSinglePageIsExhausted(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "only-1", RawContent: "a", ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1)},
			{ChunkID: "only-2", RawContent: "b", ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.2)},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(res.Chunks) != 2 {
		t.Fatalf("got %d chunks, want 2", len(res.Chunks))
	}
	if res.NextChunkToken != "" {
		t.Fatalf("a listing that fits in one page must report exhaustion, got token %q", res.NextChunkToken)
	}

	// Exactly-full page: 2 rows with limit 2. There is nothing beyond, so this must
	// ALSO report exhaustion — the over-fetch probe is what distinguishes "the page
	// happened to fill" from "more remain", and getting it wrong here would make
	// every exact-multiple walk request one pointless empty page.
	exact, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 2},
	})
	if err != nil {
		t.Fatalf("exact-fit inspect: %v", err)
	}
	if exact.NextChunkToken != "" {
		t.Fatalf("an exactly-full final page must report exhaustion, got token %q", exact.NextChunkToken)
	}
}

// Sections exhaust INDEPENDENTLY: a workspace holds far more chunks than log
// steps, so the log must report done while chunks still have more, and continuing
// to page chunks must not re-deliver log steps.
func TestEmulatorInspectPaginationSectionsAreIndependent(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for i := 0; i < 6; i++ {
		commit := &MemoryCommit{Vectors: []VectorUpsert{{
			ChunkID: fmt.Sprintf("c-%d", i), RawContent: "x", ModelVersion: EmbeddingModelName,
			Embedding: vec(embWidth, 0.1+float32(i)*0.01),
		}}}
		if i < 2 { // only two log steps, against six chunks
			commit.Log = &LogStep{StepID: fmt.Sprintf("s-%d", i), ThoughtProcess: "t"}
		}
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), commit); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 2},
		Log:     &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if res.NextChunkToken == "" {
		t.Fatal("chunks should have more pages (6 rows, limit 2)")
	}
	if res.NextLogToken != "" {
		t.Fatalf("log holds 2 steps under a limit of 10 and must report exhaustion, got %q", res.NextLogToken)
	}

	// Paging chunks onward must not resurrect the log section.
	next, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 2, PageToken: res.NextChunkToken},
	})
	if err != nil {
		t.Fatalf("second chunk page: %v", err)
	}
	if len(next.Log) != 0 {
		t.Fatalf("paging chunks re-delivered %d log steps", len(next.Log))
	}
}

// ADVERSARIAL: a page token is caller-supplied input that reaches a WHERE clause.
// It must only ever NARROW within the slice the tenant/agent clamp defines. A token
// lifted from another agent's — or another tenant's — walk must never surface their
// rows. This is the one genuinely new attack surface in add-inspect-pagination, so
// it gets a behavioral test against real Spanner rather than a statement assertion.
func TestEmulatorInspectPaginationTokenCannotCrossSlices(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-a")
	mustSpawn(t, s, dbPath, entB, "agent-b")

	for i := 0; i < 6; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-a"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("a-%d", i), RawContent: "A",
				ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1+float32(i)*0.01)}},
		}); err != nil {
			t.Fatalf("commit A%d: %v", i, err)
		}
		if _, err := s.CommitMemory(ctx, dbPath, entB, newScopeSet("agent-b"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("b-%d", i), RawContent: "B",
				ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1+float32(i)*0.01)}},
		}); err != nil {
			t.Fatalf("commit B%d: %v", i, err)
		}
	}

	// A token minted while walking B's slice...
	bFirst, err := s.InspectMemory(ctx, dbPath, entB, newScopeSet("agent-b"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 2},
	})
	if err != nil {
		t.Fatalf("B first page: %v", err)
	}
	if bFirst.NextChunkToken == "" {
		t.Fatal("fixture invalid: B should have more than one page")
	}

	// ...presented against A's slice returns only A's rows, never B's.
	crossed, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-a"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 50, PageToken: bFirst.NextChunkToken},
	})
	if err != nil {
		t.Fatalf("cross-slice paged read: %v", err)
	}
	for _, c := range crossed.Chunks {
		if strings.HasPrefix(c.ChunkID, "b-") {
			t.Fatalf("a token from another tenant's walk surfaced their chunk %s", c.ChunkID)
		}
	}

	// Same across agents inside ONE enterprise, which is the weaker boundary of the
	// two and therefore the one worth proving separately.
	mustSpawn(t, s, dbPath, entA, "agent-a2")
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-a2"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "a2-secret", RawContent: "S",
			ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.5)}},
	}); err != nil {
		t.Fatalf("commit a2: %v", err)
	}
	a2, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-a2"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 50},
	})
	if err != nil {
		t.Fatalf("a2 inspect: %v", err)
	}
	if len(a2.Chunks) != 1 {
		t.Fatalf("fixture invalid: a2 should hold exactly 1 chunk, got %d", len(a2.Chunks))
	}
	sameEnt, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-a"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 50, PageToken: encodePageCursor(time.Now().Add(time.Hour), "")},
	})
	if err != nil {
		t.Fatalf("same-enterprise paged read: %v", err)
	}
	for _, c := range sameEnt.Chunks {
		if c.ChunkID == "a2-secret" {
			t.Fatal("a token widened the read into a sibling agent's slice")
		}
	}
}

// A token the store cannot decode is REFUSED, not silently served as a first page.
// A caller walking to exhaustion would otherwise receive a partial enumeration
// indistinguishable from a complete one.
func TestEmulatorInspectPaginationMalformedTokenIsRefused(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	_, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 10, PageToken: "!!!not-a-token!!!"},
	})
	if !errors.Is(err, ErrInvalidPageToken) {
		t.Fatalf("got %v, want ErrInvalidPageToken", err)
	}
}

// Keyset pagination's headline guarantee over offset pagination: rows written
// mid-walk neither displace nor duplicate the rows already being enumerated. With
// `OFFSET n` an insert ahead of the cursor shifts everything and the walk silently
// re-serves or skips; a keyset cursor is anchored to a position, not a count.
//
// These workspaces are written nightly while an operator may be paging one, so
// this is the realistic case rather than a contrived one.
func TestEmulatorInspectPaginationSurvivesConcurrentWrites(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	const original = 10
	for i := 0; i < original; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("orig-%02d", i), RawContent: "o",
				ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1+float32(i)*0.01)}},
		}); err != nil {
			t.Fatalf("commit orig-%02d: %v", i, err)
		}
	}

	seen := map[string]int{}
	token := ""
	for page := 0; page < 20; page++ {
		res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
			Vectors: &InspectVectorsSpec{Limit: 3, PageToken: token},
		})
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for _, c := range res.Chunks {
			seen[c.ChunkID]++
		}
		// Write a NEW chunk after the first page. It sorts newest-first, i.e. ahead
		// of the cursor, which is exactly where an offset-based walk would break.
		if page == 0 {
			if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
				Vectors: []VectorUpsert{{ChunkID: "interloper", RawContent: "i",
					ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.9)}},
			}); err != nil {
				t.Fatalf("mid-walk commit: %v", err)
			}
		}
		if res.NextChunkToken == "" {
			break
		}
		token = res.NextChunkToken
	}

	for i := 0; i < original; i++ {
		id := fmt.Sprintf("orig-%02d", i)
		switch seen[id] {
		case 1: // as required
		case 0:
			t.Errorf("pre-existing chunk %s was SKIPPED by a concurrent write", id)
		default:
			t.Errorf("pre-existing chunk %s was returned %d times", id, seen[id])
		}
	}
	// The interloper sorts ahead of the cursor, so it is legitimately not observed
	// by this walk. Asserting that pins the semantics: a walk enumerates what
	// existed when it started, not a moving target.
	if seen["interloper"] > 1 {
		t.Errorf("mid-walk insertion appeared %d times", seen["interloper"])
	}
}

// A request carrying no token must behave exactly as it did before pagination
// existed — same rows, same order, same clamps. This is what makes the change
// additive for every existing caller.
func TestEmulatorInspectPaginationNoTokenIsUnchangedBehavior(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for i := 0; i < 3; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("c-%d", i), RawContent: "x",
				ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1+float32(i)*0.01)}},
			Log: &LogStep{StepID: fmt.Sprintf("s-%d", i), ThoughtProcess: "t"},
		}); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 50},
		Log:     &LogQuerySpec{Limit: 50},
	})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if len(res.Chunks) != 3 || len(res.Log) != 3 {
		t.Fatalf("got %d chunks / %d steps, want 3 / 3", len(res.Chunks), len(res.Log))
	}
	// Newest-first, as before.
	if res.Chunks[0].ChunkID != "c-2" {
		t.Fatalf("ordering changed: first chunk is %s, want c-2", res.Chunks[0].ChunkID)
	}
	if res.NextChunkToken != "" || res.NextLogToken != "" {
		t.Fatalf("everything fit; both sections must report exhaustion, got %q / %q",
			res.NextChunkToken, res.NextLogToken)
	}
}

// With `as_of` set, a walk sees the workspace as it was at that instant, so rows
// committed mid-walk cannot appear. Callers who need a stable enumeration have
// this; callers who omit it are paging a live workspace and get live results
// (design Decision 3).
func TestEmulatorInspectPaginationAsOfIsStableAcrossPages(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for i := 0; i < 6; i++ {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{ChunkID: fmt.Sprintf("before-%d", i), RawContent: "b",
				ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.1+float32(i)*0.01)}},
		}); err != nil {
			t.Fatalf("commit before-%d: %v", i, err)
		}
	}

	// Pin the snapshot at a read timestamp that observes exactly those six.
	pin, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
		Vectors: &InspectVectorsSpec{Limit: 2},
	})
	if err != nil {
		t.Fatalf("pin read: %v", err)
	}
	asOf := pin.ReadTimestamp

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "after", RawContent: "a",
			ModelVersion: EmbeddingModelName, Embedding: vec(embWidth, 0.9)}},
	}); err != nil {
		t.Fatalf("post-snapshot commit: %v", err)
	}

	token, n := "", 0
	for page := 0; page < 20; page++ {
		res, err := s.InspectMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryInspect{
			Vectors: &InspectVectorsSpec{Limit: 2, PageToken: token},
			AsOf:    asOf,
		})
		if err != nil {
			t.Fatalf("as-of page %d: %v", page, err)
		}
		for _, c := range res.Chunks {
			if c.ChunkID == "after" {
				t.Fatal("a chunk committed after the pinned snapshot appeared in an as-of walk")
			}
			n++
		}
		if res.NextChunkToken == "" {
			break
		}
		token = res.NextChunkToken
	}
	if n != 6 {
		t.Fatalf("as-of walk saw %d chunks, want the 6 that existed at the snapshot", n)
	}
}

// The selector FILTER on ListAgents, against real Spanner semantics — the parts a
// unit test cannot reach: that the fixed-literal statement with bound arrays
// actually parses and evaluates, that the coarse [@lo,@hi) bound never clips a
// matched agent, and that keyset pagination stays exhaustive over the filtered set.
//
// The adversarial cases are the raw-prefix traps: "support.*" must not open
// "supportive-bot" or "acme.support.bot". Those are the ids a raw STARTS_WITH or an
// unanchored REGEXP_CONTAINS would wrongly return.
func TestEmulatorListAgentsFiltersBySelectors(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()

	all := []string{
		"acme.support.bot",     // decoy: support appears, but not at the root
		"finance.ledger",       // decoy: another subtree
		"finance.ledger2",      // decoy: longer sibling of an exact selector
		"support",              // the prefix itself is inside "support.*"
		"support.tier1.bot-01", //
		"support.tier1.bot-02", //
		"support.tier2.bot-01", //
		"supportive-bot",       // decoy: raw-prefix trap
		"supportive.bot",       // decoy: raw-prefix trap with a later separator
	}
	for _, id := range all {
		mustSpawn(t, s, dbPath, entA, id)
	}
	// A second tenant holding a name the selector would match: the tenancy clamp
	// must still win, blanket selector or not.
	mustSpawn(t, s, dbPath, entB, "support.tier1.bot-01")

	list := func(t *testing.T, sels authz.SelectorSet) []string {
		t.Helper()
		var got []string
		token := ""
		for i := 0; ; i++ {
			// Page size 2 so the walk crosses page boundaries inside the filter.
			page, next, err := s.ListAgents(ctx, entA, 2, token, authz.AgentGrants(sels), ScopeKindAgent)
			if err != nil {
				t.Fatalf("ListAgents(%v): %v", sels.Strings(), err)
			}
			for _, a := range page {
				got = append(got, a.AgentInstanceID)
			}
			if next == "" {
				return got
			}
			token = next
			if i > len(all)+2 {
				t.Fatal("pagination did not terminate")
			}
		}
	}
	set := func(t *testing.T, ss ...string) authz.SelectorSet {
		t.Helper()
		out, err := authz.ParseSelectorSet(authz.NamespaceAgent, ss)
		if err != nil {
			t.Fatalf("test setup %v: %v", ss, err)
		}
		return out
	}
	eq := func(t *testing.T, got, want []string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
	}

	// A subtree selector: the prefix itself plus its descendants, and none of the
	// three decoys that merely share a character prefix.
	eq(t, list(t, set(t, "support.*")), []string{
		"support", "support.tier1.bot-01", "support.tier1.bot-02", "support.tier2.bot-01",
	})

	// A narrower subtree.
	eq(t, list(t, set(t, "support.tier1.*")), []string{
		"support.tier1.bot-01", "support.tier1.bot-02",
	})

	// An exact selector matches only itself, not its longer sibling.
	eq(t, list(t, set(t, "finance.ledger")), []string{"finance.ledger"})

	// A union of two disjoint subtrees exercises the multi-range disjunction, which
	// the coarse bound cannot narrow to one range.
	eq(t, list(t, set(t, "support.tier2.*", "finance.ledger")), []string{
		"finance.ledger", "support.tier2.bot-01",
	})

	// The blanket selector returns everything in the tenant — and only this tenant,
	// even though entB holds a matching id.
	eq(t, list(t, blanketSelectors()), all)

	// The empty set is default-deny: an empty, exhausted page and no query.
	page, next, err := s.ListAgents(ctx, entA, 50, "", authz.SelectorGrants{}, ScopeKindAgent)
	if err != nil || len(page) != 0 || next != "" {
		t.Fatalf("empty selector set: page=%d next=%q err=%v, want an empty exhausted page", len(page), next, err)
	}

	// A page token pointing INSIDE another subtree must not widen the filter: the
	// token only advances the keyset cursor, it never replaces the selector terms.
	forged := base64.RawURLEncoding.EncodeToString([]byte("acme"))
	page, _, err = s.ListAgents(ctx, entA, 50, forged, authz.AgentGrants(set(t, "support.tier2.*")), ScopeKindAgent)
	if err != nil {
		t.Fatalf("forged token: %v", err)
	}
	if len(page) != 1 || page[0].AgentInstanceID != "support.tier2.bot-01" {
		t.Fatalf("forged token returned %d agent(s) %v; the token must not widen the selector filter", len(page), page)
	}
}

// --- Supersession as a commit section (fix-supersession-transport-drift) ---

// The composed case this change exists for: retiring a fact and recording
// everything that follows from it in ONE transaction, at one commit timestamp.
// Before the supersession section this needed two calls and had a window between
// them in which the fact was retired and its consequences were not yet recorded.
func TestEmulatorSupersessionSectionComposesWithOtherSections(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "alice", Label: "Person"}, {NodeID: "acme", Label: "Org"}, {NodeID: "globex", Label: "Org"}},
		Edges: []GraphEdgeWrite{{EdgeID: "job", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT",
			ValidAt: &t0}},
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "alice works at acme", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	// One commit: supersede the edge, supersede the chunk, add a log step and a
	// fresh chunk. All of it lands together or none of it does.
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	r, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:     &LogStep{StepID: "s1", ThoughtProcess: "alice changed jobs"},
		Vectors: []VectorUpsert{{ChunkID: "note", RawContent: "job change noted", Embedding: vec(embWidth, 0.4), ModelVersion: EmbeddingModelName}},
		EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: "job", NewEdge: GraphEdgeWrite{
			EdgeID: "job2", SourceNodeID: "alice", TargetNodeID: "globex", RelationshipType: "WORKS_AT",
			ValidAt: &t1}}},
		ChunkSupersessions: []ChunkSupersession{{PriorChunkID: "c1", NewChunk: VectorUpsert{
			ChunkID: "c2", RawContent: "alice works at globex", Embedding: vec(embWidth, 0.2),
			ModelVersion: EmbeddingModelName, ValidAt: &t1}}},
	})
	if err != nil {
		t.Fatalf("composed commit: %v", err)
	}
	if r.EdgeSupersessions != 1 || r.ChunkSupersessions != 1 {
		t.Errorf("receipt supersession counts = edge %d chunk %d, want 1 and 1", r.EdgeSupersessions, r.ChunkSupersessions)
	}
	// Supersessions are counted as operations and stay OUT of the write-section
	// row counts, so those keep meaning exactly what they meant before.
	if r.VectorRows != 1 {
		t.Errorf("VectorRows = %d, want 1 (the fresh chunk only, not the replacement)", r.VectorRows)
	}
	if r.GraphEdgeRows != 0 {
		t.Errorf("GraphEdgeRows = %d, want 0 (no edge write section in this commit)", r.GraphEdgeRows)
	}
	if r.ExecutionLogRows != 1 {
		t.Errorf("ExecutionLogRows = %d, want 1", r.ExecutionLogRows)
	}

	// Both priors closed at the boundary, both replacements present, and the log
	// step landed, all at the one commit timestamp.
	prior := readEdgeValidity(t, s, ctx, entA, "agent-1", "job")
	if !prior.invalidAt.Valid || !prior.invalidAt.Time.Equal(t1) {
		t.Errorf("prior edge InvalidAt = %v, want closed at %v", prior.invalidAt, t1)
	}
	if row, err := s.cp.Single().ReadRow(ctx, "GraphEdges", spanner.Key{entA, "agent-1", "job2"}, []string{"EdgeId"}); err != nil {
		t.Errorf("replacement edge missing: row=%v err=%v", row, err)
	}
	var priorChunkInvalid spanner.NullTime
	row, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "c1"}, []string{"InvalidAt"})
	if err != nil {
		t.Fatalf("read prior chunk: %v", err)
	}
	if err := row.Columns(&priorChunkInvalid); err != nil {
		t.Fatalf("scan prior chunk: %v", err)
	}
	if !priorChunkInvalid.Valid || !priorChunkInvalid.Time.Equal(t1) {
		t.Errorf("prior chunk InvalidAt = %v, want closed at %v", priorChunkInvalid, t1)
	}
	if row, err := s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "c2"}, []string{"ChunkId"}); err != nil {
		t.Errorf("replacement chunk missing: row=%v err=%v", row, err)
	}
	// The prior chunk's CONTENT is intact: a supersession retires a fact, it does
	// not overwrite the passage that asserted it.
	var priorContent string
	row, err = s.cp.Single().ReadRow(ctx, "AgentVectorContext", spanner.Key{entA, "agent-1", "c1"}, []string{"RawContent"})
	if err != nil {
		t.Fatalf("read prior chunk content: %v", err)
	}
	if err := row.Columns(&priorContent); err != nil {
		t.Fatalf("scan prior content: %v", err)
	}
	if priorContent != "alice works at acme" {
		t.Errorf("prior chunk RawContent = %q, want it untouched", priorContent)
	}
}

// A commit carrying a supersession alongside a section that fails must leave the
// prior assertion's window OPEN. This is the state the standalone RPCs could not
// rule out: with supersession in its own transaction, the close could commit and
// the rest of the caller's work could then fail.
func TestEmulatorSupersessionRollsBackWithTheCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log:   &LogStep{StepID: "dup"},
		Nodes: []GraphNodeWrite{{NodeID: "alice", Label: "Person"}, {NodeID: "acme", Label: "Org"}},
		Edges: []GraphEdgeWrite{{EdgeID: "job", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "WORKS_AT",
			ValidAt: &t0}},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}

	// The duplicate StepId fails the whole commit; the supersession must not land.
	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "dup"},
		EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: "job", NewEdge: GraphEdgeWrite{
			EdgeID: "job2", SourceNodeID: "alice", TargetNodeID: "acme", RelationshipType: "CONSULTS_FOR",
			ValidAt: &t1}}},
	})
	if spanner.ErrCode(err) != codes.AlreadyExists {
		t.Fatalf("want AlreadyExists on duplicate step, got %v", err)
	}
	// The prior fact is still open: nothing was retired.
	prior := readEdgeValidity(t, s, ctx, entA, "agent-1", "job")
	if prior.invalidAt.Valid {
		t.Errorf("prior edge InvalidAt = %v, want still open after a failed commit", prior.invalidAt)
	}
	// And the replacement was never inserted.
	if row, err := s.cp.Single().ReadRow(ctx, "GraphEdges", spanner.Key{entA, "agent-1", "job2"}, []string{"EdgeId"}); spanner.ErrCode(err) != codes.NotFound {
		t.Errorf("replacement edge should not exist after rollback, got row=%v err=%v", row, err)
	}
}

// An unknown prior aborts the WHOLE commit rather than being skipped: the caller's
// premise about the workspace is wrong, so landing the rest would record a
// correction to something that was never closed.
func TestEmulatorSupersessionUnknownPriorAbortsCommit(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{StepID: "orphan-step"},
		EdgeSupersessions: []EdgeSupersession{{PriorEdgeID: "ghost", NewEdge: GraphEdgeWrite{
			EdgeID: "job2", SourceNodeID: "a", TargetNodeID: "b", RelationshipType: "X",
			ValidAt: &t1}}},
	})
	if !errors.Is(err, ErrEdgeNotFound) {
		t.Fatalf("want ErrEdgeNotFound, got %v", err)
	}
	// The accompanying log step must not have landed.
	if row, err := s.cp.Single().ReadRow(ctx, "AgentExecutionLogs", spanner.Key{entA, "agent-1", "orphan-step"}, []string{"StepId"}); spanner.ErrCode(err) != codes.NotFound {
		t.Errorf("log step should not exist after an aborted commit, got row=%v err=%v", row, err)
	}

	_, err = s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		ChunkSupersessions: []ChunkSupersession{{PriorChunkID: "ghost", NewChunk: VectorUpsert{
			ChunkID: "c2", RawContent: "x", Embedding: vec(embWidth, 0.2),
			ModelVersion: EmbeddingModelName, ValidAt: &t1}}},
	})
	if !errors.Is(err, ErrChunkNotFound) {
		t.Fatalf("want ErrChunkNotFound, got %v", err)
	}
}

// Naming one id in both a write section and the supersession section is refused
// rather than resolved by precedence: the request has asked to both replace an
// item's content and retire that item, and has not said which it means.
func TestEmulatorSupersessionIDConflictIsRefused(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	t1 := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	// The prior id also named in the write section.
	_, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c1", RawContent: "x", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
		ChunkSupersessions: []ChunkSupersession{{PriorChunkID: "c1", NewChunk: VectorUpsert{
			ChunkID: "c2", RawContent: "y", Embedding: vec(embWidth, 0.2),
			ModelVersion: EmbeddingModelName, ValidAt: &t1}}},
	})
	if !errors.Is(err, ErrSupersedeIDConflict) {
		t.Fatalf("want ErrSupersedeIDConflict for a prior id also written, got %v", err)
	}
	// The REPLACEMENT id also named in the write section: it would pre-create the
	// row the supersession must insert.
	_, err = s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{{ChunkID: "c2", RawContent: "x", Embedding: vec(embWidth, 0.1), ModelVersion: EmbeddingModelName}},
		ChunkSupersessions: []ChunkSupersession{{PriorChunkID: "c1", NewChunk: VectorUpsert{
			ChunkID: "c2", RawContent: "y", Embedding: vec(embWidth, 0.2),
			ModelVersion: EmbeddingModelName, ValidAt: &t1}}},
	})
	if !errors.Is(err, ErrSupersedeIDConflict) {
		t.Fatalf("want ErrSupersedeIDConflict for a replacement id also written, got %v", err)
	}
	// Same edge superseded twice in one commit: one window, closed twice.
	_, err = s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		EdgeSupersessions: []EdgeSupersession{
			{PriorEdgeID: "job", NewEdge: GraphEdgeWrite{EdgeID: "j1", SourceNodeID: "a", TargetNodeID: "b", RelationshipType: "X",
				ValidAt: &t1}},
			{PriorEdgeID: "job", NewEdge: GraphEdgeWrite{EdgeID: "j2", SourceNodeID: "a", TargetNodeID: "c", RelationshipType: "X",
				ValidAt: &t1}},
		},
	})
	if !errors.Is(err, ErrSupersedeDuplicate) || errors.Is(err, ErrSupersedeIDConflict) {
		t.Fatalf("want ErrSupersedeDuplicate (not ErrSupersedeIDConflict) for an edge superseded twice, got %v", err)
	}
	// Same replacement inserted twice by two supersessions of different priors.
	_, err = s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		ChunkSupersessions: []ChunkSupersession{
			{PriorChunkID: "c1", NewChunk: VectorUpsert{ChunkID: "c9", RawContent: "y", Embedding: vec(embWidth, 0.2),
				ModelVersion: EmbeddingModelName, ValidAt: &t1}},
			{PriorChunkID: "c3", NewChunk: VectorUpsert{ChunkID: "c9", RawContent: "y", Embedding: vec(embWidth, 0.2),
				ModelVersion: EmbeddingModelName, ValidAt: &t1}},
		},
	})
	if !errors.Is(err, ErrSupersedeDuplicate) || errors.Is(err, ErrSupersedeIDConflict) {
		t.Fatalf("want ErrSupersedeDuplicate (not ErrSupersedeIDConflict) for a chunk inserted twice, got %v", err)
	}
}

// The superseded arm: the history a supersession leaves behind is reachable by
// RELEVANCE, which is the whole difference between this and the inspect listing.
//
// Supersession leaves NO LINK between the retired passage and its replacement (see
// SupersedeChunk), so "what did this workspace used to hold" cannot be answered from
// a default-arm result at any limit. This is the read that answers it.
func TestEmulatorSupersededArmRanksRetiredChunks(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "c1", RawContent: "the user leads a team of 4 engineers", Embedding: q, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	boundary := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)
	if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), "c1", VectorUpsert{
		ChunkID: "c2", RawContent: "the user leads five engineers", Embedding: q, ModelVersion: EmbeddingModelName,
		ValidAt: &boundary,
	}); err != nil {
		t.Fatalf("supersede: %v", err)
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10, Superseded: true},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("superseded search: %v", err)
	}
	if len(res.Semantic) != 1 || res.Semantic[0].ChunkID != "c1" {
		t.Fatalf("the superseded arm should rank exactly the retired chunk, got %+v", res.Semantic)
	}
	m := res.Semantic[0]
	if m.RawContent != "the user leads a team of 4 engineers" {
		t.Errorf("the retired passage's content was not preserved: %q", m.RawContent)
	}
	// The window END is what makes the match renderable as history: without it a
	// caller knows the passage is not current but not when it stopped being so.
	if m.InvalidAt == nil {
		t.Fatalf("a superseded match carries no valid-time end: %+v", m)
	}
	if !m.InvalidAt.Equal(boundary) {
		t.Errorf("valid-time end = %v, want the supersession boundary %v", *m.InvalidAt, boundary)
	}

	// The DEFAULT arm on the same workspace is untouched: only the replacement, and
	// its window is open.
	cur, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10},
	})
	if err != nil {
		t.Fatalf("default search: %v", err)
	}
	if len(cur.Semantic) != 1 || cur.Semantic[0].ChunkID != "c2" {
		t.Fatalf("the default arm should rank only the replacement, got %+v", cur.Semantic)
	}
	if cur.Semantic[0].InvalidAt != nil {
		t.Errorf("a current match reports a valid-time end: %+v", cur.Semantic[0].InvalidAt)
	}
}

// A RETRACTED chunk is not history. Both arms require ExpiredAt IS NULL, so a
// passage whose assertion was ended is unreachable from either: the platform says it
// was never held, and returning it under "what did we used to hold" would contradict
// that.
//
// ExpiredAt has no caller-facing writer, so the retraction is applied directly. That
// is the point: the column exists in the schema and the predicate must handle it
// whether or not an operation writes it today.
func TestEmulatorSupersededArmExcludesRetracted(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Vectors: []VectorUpsert{
			{ChunkID: "retracted", RawContent: "withdrawn", Embedding: q, ModelVersion: EmbeddingModelName},
		},
	}); err != nil {
		t.Fatalf("seed commit: %v", err)
	}
	// Window closed AND assertion ended: retracted, not superseded.
	past := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		t.Fatalf("data-plane client: %v", err)
	}
	if _, err := dp.Apply(ctx, []*spanner.Mutation{spanner.Update("AgentVectorContext",
		[]string{"EnterpriseId", "AgentInstanceId", "ChunkId", "InvalidAt", "ExpiredAt"},
		[]any{entA, "agent-1", "retracted",
			spanner.NullTime{Time: past, Valid: true},
			spanner.NullTime{Time: past, Valid: true}},
	)}); err != nil {
		t.Fatalf("retract: %v", err)
	}

	for name, sq := range map[string]*SemanticQuery{
		"superseded arm": {Embedding: q, Limit: 10, Superseded: true},
		"default arm":    {Embedding: q, Limit: 10},
	} {
		res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{Semantic: sq})
		if err != nil {
			if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
				t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
			}
			t.Fatalf("%s: %v", name, err)
		}
		if len(res.Semantic) != 0 {
			t.Errorf("%s returned a retracted chunk: %+v", name, res.Semantic)
		}
	}
}

// The superseded arm RANKS rather than enumerates, which is what a caller assembling
// a bounded prompt context needs and what the inspect listing cannot give them: with
// more retired chunks than the limit, the ones returned are the nearest to the query.
func TestEmulatorSupersededArmRanksAndBounds(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	// Three chunks at increasing distance from the probe, each superseded by a
	// replacement so all three are history.
	probe := vec(embWidth, 0.10)
	seeds := []struct {
		id   string
		base float32
	}{{"near", 0.10}, {"mid", 0.40}, {"far", 0.90}}
	for _, sd := range seeds {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{
				{ChunkID: sd.id, RawContent: "old " + sd.id, Embedding: vec(embWidth, sd.base), ModelVersion: EmbeddingModelName},
			},
		}); err != nil {
			t.Fatalf("seed %s: %v", sd.id, err)
		}
		boundary := time.Date(2023, 8, 5, 14, 3, 0, 0, time.UTC)
		if _, _, err := s.SupersedeChunk(ctx, dbPath, entA, newScopeSet("agent-1"), sd.id, VectorUpsert{
			ChunkID: sd.id + "-new", RawContent: "new " + sd.id, Embedding: vec(embWidth, sd.base),
			ModelVersion: EmbeddingModelName,
			ValidAt:      &boundary,
		}); err != nil {
			t.Fatalf("supersede %s: %v", sd.id, err)
		}
	}

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: probe, Limit: 2, Superseded: true},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("superseded search: %v", err)
	}
	if len(res.Semantic) != 2 {
		t.Fatalf("limit not honoured on the superseded arm: got %d matches, want 2 (%+v)", len(res.Semantic), res.Semantic)
	}
	if res.Semantic[0].ChunkID != "near" || res.Semantic[1].ChunkID != "mid" {
		t.Errorf("the superseded arm did not rank by distance: got %q then %q, want near then mid",
			res.Semantic[0].ChunkID, res.Semantic[1].ChunkID)
	}
	if res.Semantic[0].Distance > res.Semantic[1].Distance {
		t.Errorf("results are not in ascending distance order: %v then %v",
			res.Semantic[0].Distance, res.Semantic[1].Distance)
	}
}

// The provenance a formation stamps has to survive the substrate, and this is the
// store-level half of that: the keys go in with the commit and come back on an
// ordinary read, with no special handling anywhere.
//
// It commits the shape formation produces rather than running formation, because
// this package cannot import cognition (cognition imports it, and the layering test
// there keeps that one-way). What it proves is the part cognition depends on.
func TestEmulatorFormationProvenanceRoundTrips(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	const stepID = "frm_conversation_one"
	q := vec(embWidth, 0.10)
	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
		Log: &LogStep{
			StepID:    stepID,
			ToolUsed:  "memory:form",
			ToolInput: "[0] user: i prefer oat milk\n[1] assistant: noted\n",
			Metadata:  map[string]string{"jennah.turn_offsets": "0,32"},
		},
		Vectors: []VectorUpsert{{
			ChunkID: "fct_oat", RawContent: "The user prefers oat milk.",
			Embedding: q, ModelVersion: EmbeddingModelName,
			Metadata: map[string]string{
				"jennah.source_step":  stepID,
				"jennah.source_turns": "0",
				"topic":               "diet",
			},
		}},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// The step's own turn boundaries come back on an ordinary log read.
	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Log: &LogQuerySpec{Limit: 10},
	})
	if err != nil {
		t.Fatalf("log query: %v", err)
	}
	if len(res.Log) != 1 {
		t.Fatalf("read %d steps, want 1", len(res.Log))
	}
	if got := res.Log[0].Metadata["jennah.turn_offsets"]; got != "0,32" {
		t.Errorf("turn offsets = %q, want %q (metadata: %v)", got, "0,32", res.Log[0].Metadata)
	}

	// The fact's reference comes back on an ordinary semantic match, beside the
	// extracted attribute, so a caller reads provenance from the row it describes.
	sem, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{Embedding: q, Limit: 10},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("semantic query: %v", err)
	}
	if len(sem.Semantic) != 1 {
		t.Fatalf("got %d matches, want 1", len(sem.Semantic))
	}
	md := sem.Semantic[0].Metadata
	if md["jennah.source_step"] != stepID || md["jennah.source_turns"] != "0" || md["topic"] != "diet" {
		t.Errorf("match metadata = %v, want the two provenance keys and the extracted attribute", md)
	}
}

// "Every fact this conversation produced" is an ordinary metadata filter, which is
// the whole reason provenance is metadata rather than a column.
func TestEmulatorFactsOfOneConversationAreFindable(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	q := vec(embWidth, 0.10)
	commit := func(chunkID, step string) {
		t.Helper()
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Vectors: []VectorUpsert{{
				ChunkID: chunkID, RawContent: "a fact from " + step,
				Embedding: q, ModelVersion: EmbeddingModelName,
				Metadata: map[string]string{"jennah.source_step": step},
			}},
		}); err != nil {
			t.Fatalf("commit %s: %v", chunkID, err)
		}
	}
	commit("fct_a1", "frm_one")
	commit("fct_a2", "frm_one")
	commit("fct_b1", "frm_two")

	res, err := s.QueryMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryQuery{
		Semantic: &SemanticQuery{
			Embedding: q, Limit: 10,
			Filters: []MetadataFilter{{Key: "jennah.source_step", Value: "frm_one", Op: MetaOpEqual}},
		},
	})
	if err != nil {
		if strings.Contains(strings.ToUpper(err.Error()), "COSINE_DISTANCE") || strings.Contains(err.Error(), "Unsupported") {
			t.Skipf("target Spanner lacks COSINE_DISTANCE: %v", err)
		}
		t.Fatalf("filtered query: %v", err)
	}
	got := map[string]bool{}
	for _, m := range res.Semantic {
		got[m.ChunkID] = true
	}
	if len(got) != 2 || !got["fct_a1"] || !got["fct_a2"] {
		t.Errorf("filtered to %v, want exactly the two facts of frm_one", got)
	}
}

// Following a reference: the by-id read returns the steps that exist and says
// nothing about the ones that do not.
func TestEmulatorLogStepsByID(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")

	for _, id := range []string{"frm_one", "frm_two"} {
		if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-1"), &MemoryCommit{
			Log: &LogStep{
				StepID: id, ToolUsed: "memory:form", ToolInput: "turns of " + id,
				Metadata: map[string]string{"jennah.turn_offsets": "0,10"},
			},
		}); err != nil {
			t.Fatalf("commit %s: %v", id, err)
		}
	}

	got, err := s.LogStepsByID(ctx, dbPath, entA, newScopeSet("agent-1"),
		[]string{"frm_one", "frm_two", "frm_never_written"})
	if err != nil {
		t.Fatalf("LogStepsByID: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d steps, want 2 (the third names nothing)", len(got))
	}
	one, ok := got["frm_one"]
	if !ok {
		t.Fatalf("frm_one absent from %v", got)
	}
	if one.ToolInput != "turns of frm_one" {
		t.Errorf("step content = %q", one.ToolInput)
	}
	// Metadata rides along, which is what makes the step self-describing.
	if one.Metadata["jennah.turn_offsets"] != "0,10" {
		t.Errorf("step metadata = %v, want the turn offsets", one.Metadata)
	}
	if one.ScopeID != "agent-1" {
		t.Errorf("step scope = %q, want agent-1", one.ScopeID)
	}
	if _, ok := got["frm_never_written"]; ok {
		t.Error("an id naming no step came back")
	}
}

// A step in ANOTHER scope of the same enterprise is unreachable by id. The clamp is
// the boundary, and an id is not a capability.
func TestEmulatorLogStepsByIDIsClamped(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "agent-1")
	mustSpawn(t, s, dbPath, entA, "agent-2")

	if _, err := s.CommitMemory(ctx, dbPath, entA, newScopeSet("agent-2"), &MemoryCommit{
		Log: &LogStep{StepID: "frm_neighbour", ToolInput: "another workspace's conversation"},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	got, err := s.LogStepsByID(ctx, dbPath, entA, newScopeSet("agent-1"), []string{"frm_neighbour"})
	if err != nil {
		t.Fatalf("LogStepsByID: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("a step from another scope was returned: %v", got)
	}

	// A multi-scope set is refused rather than served: step ids are unique within a
	// scope, so a set-valued answer could not say which scope a step came from
	// without a second clamp shape.
	if _, err := s.LogStepsByID(ctx, dbPath, entA, newScopeSet("agent-1", "agent-2"), []string{"frm_neighbour"}); err == nil {
		t.Error("a multi-scope set was accepted")
	}

	// An empty id list is a no-op, not a scan.
	empty, err := s.LogStepsByID(ctx, dbPath, entA, newScopeSet("agent-1"), nil)
	if err != nil || len(empty) != 0 {
		t.Errorf("empty read returned %v, %v", empty, err)
	}
}
