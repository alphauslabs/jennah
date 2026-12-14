package agentstore

import (
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/schemachk"
)

// findStmt returns the first statement in stmts whose text contains needle.
func findStmt(t *testing.T, stmts []string, needle string) string {
	t.Helper()
	for _, s := range stmts {
		if strings.Contains(s, needle) {
			return s
		}
	}
	t.Fatalf("no DDL statement containing %q", needle)
	return ""
}

// The data-plane schema must provision AgentInstances plus every interleaved
// memory child and the property graph — all in the default schema (no named-schema
// prefix), since tenancy is row-level. There is no vector index: semantic search is
// exact COSINE_DISTANCE clamped to one agent slice (see ddl.go).
func TestDataPlaneSchemaDDL_Objects(t *testing.T) {
	stmts := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)

	// AgentInstances is created first so the interleaved children have a parent.
	if got := stmts[0]; !strings.Contains(got, "CREATE TABLE IF NOT EXISTS AgentInstances") {
		t.Fatalf("first statement is not the AgentInstances create: %q", got)
	}

	for _, obj := range []string{
		"AgentInstances",
		"AgentExecutionLogs",
		"AgentVectorContext",
		"GraphNodes",
		"GraphEdges",
		"AgentKnowledgeGraph",
	} {
		findStmt(t, stmts, obj) // presence
	}

	// No vector index is provisioned (KNN over the clamped slice needs none).
	for _, s := range stmts {
		if strings.Contains(s, "VECTOR INDEX") {
			t.Errorf("unexpected vector index (search is exact COSINE KNN): %q", s)
		}
	}

	// No CREATE SCHEMA and no named-schema ("s_...") prefix anywhere: everything
	// lives in the default schema.
	for _, s := range stmts {
		if strings.Contains(s, "CREATE SCHEMA") {
			t.Errorf("unexpected CREATE SCHEMA (tenancy is row-level): %q", s)
		}
		if strings.Contains(s, "s_") && strings.Contains(s, ".") {
			t.Errorf("unexpected named-schema-qualified object: %q", s)
		}
	}

	// Every memory table must interleave under AgentInstances and cascade, so a
	// workspace destroy prunes its whole memory tree atomically.
	for _, child := range []string{"AgentExecutionLogs", "AgentVectorContext", "GraphNodes", "GraphEdges"} {
		s := findStmt(t, stmts, child)
		if !strings.Contains(s, "INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE") {
			t.Errorf("%s is not interleaved+cascade under AgentInstances: %q", child, s)
		}
	}
}

// Metadata is one mechanism applied to four item kinds (add-uniform-metadata), and
// the storage rule is the load-bearing half of that: each kind's metadata is a child
// interleaved in THAT KIND'S OWN table, keyed by the item's full primary key plus
// Key, cascading. This test is what keeps a later kind from being added as a shared
// side table — which cannot be interleaved under four parents and would therefore
// forfeit both the co-location and the cascade the erasure story rests on.
func TestDataPlaneSchemaDDL_MetadataChildren(t *testing.T) {
	stmts := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)

	for _, tc := range []struct{ table, parent, key string }{
		{"AgentVectorMeta", "AgentVectorContext", "ChunkId"},
		{"GraphNodeMeta", "GraphNodes", "NodeId"},
		{"GraphEdgeMeta", "GraphEdges", "EdgeId"},
		{"AgentExecutionLogMeta", "AgentExecutionLogs", "StepId"},
	} {
		s := findStmt(t, stmts, "CREATE TABLE IF NOT EXISTS "+tc.table)

		wantPK := "PRIMARY KEY (EnterpriseId, AgentInstanceId, " + tc.key + ", Key)"
		if !strings.Contains(s, wantPK) {
			t.Errorf("%s is not keyed by its item's full key plus Key (want %q): %q", tc.table, wantPK, s)
		}
		wantIL := "INTERLEAVE IN PARENT " + tc.parent + " ON DELETE CASCADE"
		if !strings.Contains(s, wantIL) {
			t.Errorf("%s is not interleaved+cascade under %s: %q", tc.table, tc.parent, s)
		}
		// One charset, one key width, one value type on every kind. A kind that drifted
		// here would be a second dialect of the same mechanism.
		for _, col := range []string{"Key             STRING(128) NOT NULL", "Value           STRING(MAX)"} {
			if !strings.Contains(s, col) {
				t.Errorf("%s does not carry the shared column %q: %q", tc.table, col, s)
			}
		}
		// Each child must be created AFTER its parent, or the interleave has nothing
		// to attach to on a fresh database.
		if idx, pidx := stmtIndex(t, stmts, tc.table), stmtIndex(t, stmts, "CREATE TABLE IF NOT EXISTS "+tc.parent); idx < pidx {
			t.Errorf("%s (stmt %d) is created before its parent %s (stmt %d)", tc.table, idx, tc.parent, pidx)
		}
	}

	// The metadata children stay OUT of the property graph: a metadata predicate is
	// an ordinary correlated SQL subquery, not a traversal hop, so registering them
	// would put index data into callers' own traversals.
	pg := findStmt(t, stmts, "AgentKnowledgeGraph")
	for _, tbl := range []string{"GraphNodeMeta", "GraphEdgeMeta"} {
		if strings.Contains(pg, tbl) {
			t.Errorf("%s is registered in the property graph; it must not be: %q", tbl, pg)
		}
	}
}

// The lexical channel's index shape is pinned here because every part of it was
// established by probing live Spanner (add-hybrid-retrieval group 1) and every
// part of it is expensive to change afterwards: the tokenizer, the partition
// columns and the null filter all mean rebuilding the index over every adopted
// tenant's chunks. A test is cheaper than rediscovering the constraints.
func TestDataPlaneSchemaDDL_LexicalIndex(t *testing.T) {
	stmts := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)
	idxStmts := LexicalIndexDDL()
	if len(idxStmts) != 1 {
		t.Fatalf("want one lexical index statement, got %d", len(idxStmts))
	}
	idx := idxStmts[0]

	for _, want := range []string{
		"CREATE SEARCH INDEX " + LexicalIndexName,
		// Partitioned by tenant AND scope, so the clamp is structural rather than a
		// residual filter over a global candidate set. Dropping AgentInstanceId here
		// would rank a small workspace against its whole enterprise's corpus, the
		// exact failure that keeps the vector channel free of an ANN index.
		"PARTITION BY EnterpriseId, AgentInstanceId",
		// The marker must be IN the index or Spanner rejects the null filter.
		"STORING (LexicalEnabled)",
		// The null filter is what makes a non-adopted row cost nothing.
		"WHERE LexicalEnabled IS NOT NULL",
	} {
		if !strings.Contains(idx, want) {
			t.Errorf("lexical search index missing %q: %q", want, idx)
		}
	}

	// CREATE SEARCH INDEX has no IF NOT EXISTS form (rejected as a parse error by
	// both the emulator and live Spanner), which is why this statement is not in the
	// idempotent batch. If someone adds the clause back, the statement stops parsing
	// at all, and if someone moves it INTO DataPlaneSchemaDDL, the second migrate
	// against a provisioned database fails.
	if strings.Contains(idx, "IF NOT EXISTS") {
		t.Errorf("CREATE SEARCH INDEX has no IF NOT EXISTS form; Spanner rejects it: %q", idx)
	}
	for _, s := range stmts {
		if strings.Contains(s, "CREATE SEARCH INDEX") {
			t.Errorf("the search index is in the idempotent batch, where a re-run would fail on "+
				"the duplicate name: %q", s)
		}
	}

	// Whole-word tokenization, conditional on the marker. TOKENIZE_SUBSTRING would
	// be a different index (n-gram per word) serving a different problem, and
	// dropping the IF() would tokenize every non-adopted chunk and throw the result
	// away.
	tok := findStmt(t, stmts, "TOKENLIST")
	for _, want := range []string{
		"TOKENIZE_FULLTEXT(IF(LexicalEnabled, RawContent, NULL))",
		"HIDDEN",
	} {
		if !strings.Contains(tok, want) {
			t.Errorf("tokenized column missing %q: %q", want, tok)
		}
	}
	if strings.Contains(tok, "TOKENIZE_SUBSTRING") {
		t.Errorf("tokenized column uses substring tokenization: %q", tok)
	}

	// The index reads two columns the batch adds, so both must be in the batch or
	// the conditional create that follows it has nothing to index.
	for _, col := range []string{"LexicalEnabled BOOL", "LexicalTokens TOKENLIST"} {
		findStmt(t, stmts, col)
	}
}

// stmtIndex returns the position of the first statement containing needle.
func stmtIndex(t *testing.T, stmts []string, needle string) int {
	t.Helper()
	for i, s := range stmts {
		if strings.Contains(s, needle) {
			return i
		}
	}
	t.Fatalf("no DDL statement containing %q", needle)
	return -1
}

// The vector column width must be the configured N: it types AgentVectorContext.
// Embedding so every stored vector is dimension-checked against the model output.
func TestDataPlaneSchemaDDL_VectorWidth(t *testing.T) {
	stmts := DataPlaneSchemaDDL(1536)
	vec := findStmt(t, stmts, "AgentVectorContext")
	if !strings.Contains(vec, "ARRAY<FLOAT32>(vector_length=>1536) NOT NULL") {
		t.Errorf("Embedding column does not carry the configured vector_length: %q", vec)
	}
}

// The graph edge endpoints must reference GraphNodes on the full tenant+agent key
// so an edge can only ever resolve within one agent slice. Element/reference names
// are unqualified (they resolve in the default schema; a schema-qualified name is
// rejected by Spanner's property-graph parser).
func TestDataPlaneSchemaDDL_GraphSliceClamp(t *testing.T) {
	pg := findStmt(t, DataPlaneSchemaDDL(DefaultEmbeddingDimensions), "AgentKnowledgeGraph")
	for _, want := range []string{
		"SOURCE KEY (EnterpriseId, AgentInstanceId, SourceNodeId)",
		"DESTINATION KEY (EnterpriseId, AgentInstanceId, TargetNodeId)",
		"REFERENCES GraphNodes (EnterpriseId, AgentInstanceId, NodeId)",
	} {
		if !strings.Contains(pg, want) {
			t.Errorf("property graph missing slice-clamped key %q: %q", want, pg)
		}
	}
}

// TestGraphDDLIsReplaced guards the two invariants that make a column added to a
// graph table actually reachable from GQL (add-memory-ontology D17).
//
// A property graph captures its element type from the columns its tables have when
// it is created, and Spanner has no ALTER PROPERTY GRAPH. So:
//
//   - the statement must be CREATE OR REPLACE, never IF NOT EXISTS. The IF NOT
//     EXISTS form skips on every database that already has the graph, leaving a
//     later-added column present in INFORMATION_SCHEMA and invisible to GQL.
//   - every ALTER adding a column to a graph table must come BEFORE it, so a fresh
//     database builds the graph over the final column set.
//
// This is a regression guard rather than a check on today's behavior, and it is
// worth the lines because the failure it prevents is silent and lands far from the
// edit: a fresh database, the emulator, and every newly provisioned region would all
// still pass, while the established regions served "Property <name> is not exposed
// by element type" for a column the drift check reports as present.
func TestGraphDDLIsReplaced(t *testing.T) {
	stmts := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)

	pg := findStmt(t, stmts, "AgentKnowledgeGraph")
	if !strings.Contains(pg, "CREATE OR REPLACE PROPERTY GRAPH") {
		t.Errorf("property graph must be CREATE OR REPLACE so a later-added column is exposed; got: %q", pg)
	}
	if strings.Contains(pg, "IF NOT EXISTS") {
		t.Errorf("property graph uses IF NOT EXISTS, which silently skips on every existing "+
			"database and hides later-added columns from GQL: %q", pg)
	}

	graphPos := -1
	for i, s := range stmts {
		if strings.Contains(s, "AgentKnowledgeGraph") {
			graphPos = i
			break
		}
	}
	if graphPos < 0 {
		t.Fatal("no property graph statement found")
	}
	for i, s := range stmts {
		if !strings.HasPrefix(strings.TrimSpace(s), "ALTER TABLE Graph") {
			continue
		}
		if i > graphPos {
			t.Errorf("statement %d alters a graph table AFTER the property graph is built, so a "+
				"fresh database would not expose the column: %q", i, s)
		}
	}
}

// The shared embedding model lives in the default schema, embeds the configured
// endpoint, and is idempotent.
func TestDataPlaneBaseDDL(t *testing.T) {
	const endpoint = "//aiplatform.googleapis.com/projects/p/locations/us-central1/publishers/google/models/text-embedding-005"
	stmts := DataPlaneBaseDDL(endpoint)
	if len(stmts) != 1 {
		t.Fatalf("want one base statement, got %d", len(stmts))
	}
	s := stmts[0]
	if !strings.Contains(s, "CREATE MODEL IF NOT EXISTS "+EmbeddingModelName) {
		t.Errorf("base DDL is not an idempotent CREATE MODEL: %q", s)
	}
	if !strings.Contains(s, endpoint) {
		t.Errorf("base DDL does not reference the configured endpoint: %q", s)
	}
}

// TestInventoryMatchesDDL is what keeps the required set's SINGLE declaration
// single (fix-region-schema-drift D1). DataPlaneInventory is the declaration the
// currency check reads; DataPlaneSchemaDDL is what actually provisions a database.
// They have to agree, and nothing in the type system makes them.
//
// It fails in BOTH directions on purpose. An object in the statements and not the
// inventory is the dangerous one: the check would report a region CURRENT while a
// read against it failed to compile, which is exactly the outage this change exists
// to end, only now with a green light on top of it. An object in the inventory and
// not the statements is the other half: it would mark every region BEHIND for an
// object `jennah migrate` never creates, taking a healthy fleet out of service.
//
// The parse is TEST-ONLY (schemachk.ParseCreateStatements): the runtime check never
// parses DDL text, because a parser that can misparse its own input is not a check.
// This moves the drift risk from two databases in production to two declarations in
// one file with a test between them.
func TestInventoryMatchesDDL(t *testing.T) {
	parsed, err := schemachk.ParseCreateStatements(AgentPlatformCapability,
		DataPlaneSchemaDDL(DefaultEmbeddingDimensions))
	if err != nil {
		t.Fatalf("parse data-plane DDL: %v", err)
	}
	assertInventoriesAgree(t, DataPlaneInventory, parsed)
}

// assertInventoriesAgree compares a declared inventory against one parsed out of
// the DDL, reporting every difference rather than the first.
func assertInventoriesAgree(t *testing.T, declared, parsed schemachk.Inventory) {
	t.Helper()
	dec := columnsByTable(declared)
	par := columnsByTable(parsed)

	for table, cols := range par {
		dcols, ok := dec[table]
		if !ok {
			t.Errorf("DataPlaneSchemaDDL creates table %s, which is NOT in DataPlaneInventory: "+
				"a region missing it would be reported CURRENT while every statement naming it failed to compile", table)
			continue
		}
		for c := range cols {
			if !dcols[c] {
				t.Errorf("DataPlaneSchemaDDL creates %s.%s, which is NOT in DataPlaneInventory", table, c)
			}
		}
	}
	for table, cols := range dec {
		pcols, ok := par[table]
		if !ok {
			t.Errorf("DataPlaneInventory requires table %s, which DataPlaneSchemaDDL does NOT create: "+
				"every region would be reported BEHIND for an object no migration provisions", table)
			continue
		}
		for c := range cols {
			if !pcols[c] {
				t.Errorf("DataPlaneInventory requires %s.%s, which DataPlaneSchemaDDL does NOT create", table, c)
			}
		}
	}
}

// columnsByTable indexes an inventory for comparison.
func columnsByTable(inv schemachk.Inventory) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for _, t := range inv.Tables {
		cols := map[string]bool{}
		for _, c := range t.Columns {
			cols[c] = true
		}
		out[t.Name] = cols
	}
	return out
}

// TestInventoryCoversTheObservedDrift pins the inventory against the condition that
// produced this change (task 2.4): us-central-1 held every agent-platform object
// EXCEPT the three metadata sidecar tables, and answered HTTP 500 on every
// execution-log read because logQueryStmt names AgentExecutionLogMeta whether or not
// the request filters on metadata.
//
// TestInventoryMatchesDDL would catch their removal from either declaration, but only
// as a generic disagreement. This says the three names out loud, so the tables whose
// absence took a region's read surface down cannot quietly leave the required set.
func TestInventoryCoversTheObservedDrift(t *testing.T) {
	have := columnsByTable(DataPlaneInventory)
	for _, table := range []string{"AgentExecutionLogMeta", "GraphNodeMeta", "GraphEdgeMeta"} {
		cols, ok := have[table]
		if !ok {
			t.Errorf("%s is absent from DataPlaneInventory; it is one of the three tables whose absence "+
				"in us-central-1 failed every log read", table)
			continue
		}
		// Its identity is its item key plus Key/Value: a metadata table that lost either
		// column would be reported current while a metadata write to it failed.
		for _, c := range []string{"EnterpriseId", "AgentInstanceId", "Key", "Value"} {
			if !cols[c] {
				t.Errorf("DataPlaneInventory %s does not require column %s", table, c)
			}
		}
	}
}

// TestInventoryDisagreementIsDetected is the other half of task 2.4: it is not
// enough that the inventory and the statements agree today, the test between them
// has to FAIL when they stop agreeing. This drops one statement from the DDL list and
// asserts the comparison notices.
//
// It runs the comparison against a synthetic pair rather than by mutating package
// state, so it verifies the mechanism without being able to break the real one.
func TestInventoryDisagreementIsDetected(t *testing.T) {
	full := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)
	var without []string
	for _, s := range full {
		if strings.Contains(s, "CREATE TABLE IF NOT EXISTS AgentExecutionLogMeta") {
			continue
		}
		without = append(without, s)
	}
	if len(without) == len(full) {
		t.Fatal("the AgentExecutionLogMeta create statement was not found; this test verifies nothing")
	}
	parsed, err := schemachk.ParseCreateStatements(AgentPlatformCapability, without)
	if err != nil {
		t.Fatalf("parse trimmed DDL: %v", err)
	}
	// Compared the way TestInventoryMatchesDDL compares, on a recording reporter, so a
	// disagreement is observed rather than failing this test.
	if diffs := inventoryDiff(DataPlaneInventory, parsed); len(diffs) == 0 {
		t.Fatal("removing AgentExecutionLogMeta from the DDL produced no disagreement with the inventory; " +
			"the agreement test would not catch a table dropped from provisioning")
	}
}

// inventoryDiff returns a description of every disagreement between two
// inventories, in both directions. It is the assertion in assertInventoriesAgree
// with the reporting removed, so a test can check that a disagreement EXISTS.
func inventoryDiff(declared, parsed schemachk.Inventory) []string {
	var diffs []string
	dec, par := columnsByTable(declared), columnsByTable(parsed)
	for table, cols := range par {
		dcols, ok := dec[table]
		if !ok {
			diffs = append(diffs, "statements have table "+table)
			continue
		}
		for c := range cols {
			if !dcols[c] {
				diffs = append(diffs, "statements have "+table+"."+c)
			}
		}
	}
	for table, cols := range dec {
		pcols, ok := par[table]
		if !ok {
			diffs = append(diffs, "inventory requires table "+table)
			continue
		}
		for c := range cols {
			if !pcols[c] {
				diffs = append(diffs, "inventory requires "+table+"."+c)
			}
		}
	}
	return diffs
}

// AgentFormations is the submitted-formation record (add-remote-mcp). Three
// properties of its declaration carry the design, and each fails silently if lost:
// the cascade (scope destruction must take a held conversation with it), the TTL on
// FinishedAt (a status record for a documented window, never collecting a formation
// still running), and the unique keyed index (two submissions under one key must
// resolve to one formation rather than two extractions).
func TestDataPlaneSchemaDDL_SubmittedFormations(t *testing.T) {
	stmts := DataPlaneSchemaDDL(DefaultEmbeddingDimensions)

	table := findStmt(t, stmts, "CREATE TABLE IF NOT EXISTS AgentFormations (")
	if !strings.Contains(table, "INTERLEAVE IN PARENT AgentInstances ON DELETE CASCADE") {
		t.Errorf("AgentFormations is not interleaved+cascade under AgentInstances: %q", table)
	}
	if !strings.Contains(table, "ROW DELETION POLICY (OLDER_THAN(FinishedAt, INTERVAL 7 DAY))") {
		t.Errorf("AgentFormations does not expire on FinishedAt after 7 days: %q", table)
	}
	if !strings.Contains(table, "FinishedAt      TIMESTAMP   OPTIONS") {
		t.Errorf("FinishedAt must be nullable, or the TTL would collect running formations: %q", table)
	}

	byKey := findStmt(t, stmts, "INDEX IF NOT EXISTS AgentFormationsByKey")
	if !strings.Contains(byKey, "CREATE UNIQUE NULL_FILTERED INDEX") {
		t.Errorf("AgentFormationsByKey must be UNIQUE and NULL_FILTERED: %q", byKey)
	}
	if !strings.Contains(byKey, "(EnterpriseId, AgentInstanceId, FormationKey)") {
		t.Errorf("AgentFormationsByKey must key on the workspace and the formation key: %q", byKey)
	}

	owed := findStmt(t, stmts, "INDEX IF NOT EXISTS AgentFormationsOwed")
	if !strings.Contains(owed, "NULL_FILTERED") {
		t.Errorf("AgentFormationsOwed must be NULL_FILTERED so it holds only owed work: %q", owed)
	}
}
