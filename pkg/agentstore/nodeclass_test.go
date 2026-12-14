package agentstore

// Assign-once entity classes on GraphNodes (add-memory-ontology).
//
// These are in the INTERNAL test package because the properties worth pinning are
// the statement and the column list, not the rows that come out. A commit's
// observable effect could be right while the statements it issued had changed, and
// the no-vocabulary path's whole claim is about the statements.

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
)

// The no-class column list must be EXACTLY what it was before classes existed.
// This is the provable half of design D7: the no-vocabulary path is byte-identical
// rather than merely equivalent.
func TestGraphNodeColumnsUnclassifiedIsUnchanged(t *testing.T) {
	// Spelled out as a literal on purpose. Deriving it from the production slice
	// would make the test agree with whatever the code does, which is the one thing
	// a regression guard must not do.
	want := []string{"EnterpriseId", "AgentInstanceId", "NodeId", "Label", "Properties", "UpdatedAt"}

	for _, tc := range []struct {
		name        string
		node        GraphNodeWrite
		storedClass string
	}{
		{"no class supplied, node is new", GraphNodeWrite{NodeID: "n1", Label: "Admon"}, ""},
		{"no class supplied, node already classified", GraphNodeWrite{NodeID: "n1", Label: "Admon"}, "Person"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cols, vals := graphNodeColumns("ent", "scope", tc.node, tc.storedClass)
			if !reflect.DeepEqual(cols, want) {
				t.Errorf("column list = %v, want %v: a commit carrying no class must issue exactly the "+
					"mutation it issued before classes existed", cols, want)
			}
			if len(vals) != len(want) {
				t.Errorf("values = %d, want %d", len(vals), len(want))
			}
			for _, c := range cols {
				if c == "NodeType" {
					t.Fatal("NodeType was named despite no class being supplied; InsertOrUpdate would " +
						"then write NULL over an existing class")
				}
			}
		})
	}
}

// A class is written only on the FIRST classified write. A second write carrying a
// different class omits the column, so the stored class survives.
func TestGraphNodeColumnsAssignOnce(t *testing.T) {
	t.Run("first classified write names the column", func(t *testing.T) {
		cols, vals := graphNodeColumns("ent", "scope",
			GraphNodeWrite{NodeID: "n1", Label: "Admon", NodeType: "Person"}, "")
		if len(cols) != 7 || cols[6] != "NodeType" {
			t.Fatalf("column list = %v, want NodeType appended", cols)
		}
		if vals[6] != "Person" {
			t.Errorf("NodeType value = %v, want Person", vals[6])
		}
	})

	t.Run("a later different class is omitted, not written", func(t *testing.T) {
		cols, _ := graphNodeColumns("ent", "scope",
			GraphNodeWrite{NodeID: "n1", Label: "Admon", NodeType: "Organization"}, "Person")
		for _, c := range cols {
			if c == "NodeType" {
				t.Error("a second write supplying a DIFFERENT class named NodeType; the stored class " +
					"would be replaced, and assign-once means the first classified write wins")
			}
		}
	})

	t.Run("the same class again is also omitted", func(t *testing.T) {
		// Equivalent either way today. Omitting it keeps ONE rule ("named only when
		// the stored class is empty") rather than two that happen to agree.
		cols, _ := graphNodeColumns("ent", "scope",
			GraphNodeWrite{NodeID: "n1", NodeType: "Person"}, "Person")
		for _, c := range cols {
			if c == "NodeType" {
				t.Error("re-committing the same class named NodeType; the rule is about the stored " +
					"class being empty, not about the values differing")
			}
		}
	})

	// An UNCLASSIFIED node is still classifiable: assign-once blocks
	// value-to-different-value and permits NULL-to-value.
	t.Run("an unclassified node can be classified later", func(t *testing.T) {
		cols, vals := graphNodeColumns("ent", "scope",
			GraphNodeWrite{NodeID: "n1", NodeType: "Person"}, "")
		if len(cols) != 7 || cols[6] != "NodeType" || vals[6] != "Person" {
			t.Errorf("classifying a node that held no class did not write it: cols=%v", cols)
		}
	})
}

// The pre-read is paid ONLY by commits that carry a class, which is what makes
// the no-vocabulary path cost nothing (design D6).
func TestNodesWithClassSelectsOnlyClassifiedNodes(t *testing.T) {
	if got := nodesWithClass(nil); got != nil {
		t.Errorf("nodesWithClass(nil) = %v, want nil", got)
	}
	// A commit whose nodes carry no class asks about nothing, so nodeClassStmt is
	// never issued and the statement count is unchanged.
	none := []GraphNodeWrite{{NodeID: "a", Label: "A"}, {NodeID: "b", Label: "B"}}
	if got := nodesWithClass(none); got != nil {
		t.Errorf("a class-free commit would issue the pre-read for %v; it must issue none", got)
	}
	// Whitespace is not a class. It is trimmed at the service boundary, but the
	// store must not treat a stray value as a classification either, because that
	// would spend the node's one write on nothing.
	mixed := []GraphNodeWrite{
		{NodeID: "a", NodeType: "Person"},
		{NodeID: "b"},
		{NodeID: "c", NodeType: "Organization"},
	}
	want := []string{"a", "c"}
	if got := nodesWithClass(mixed); !reflect.DeepEqual(got, want) {
		t.Errorf("nodesWithClass = %v, want %v", got, want)
	}
}

// The pre-read's statement is clamped and binds its ids, like every other
// statement on this path.
func TestNodeClassStmtIsClampedAndBound(t *testing.T) {
	stmt := nodeClassStmt("ent-1", newScopeSet("scope-1"), []string{"n1", "n2"})
	for _, want := range []string{
		"EnterpriseId = @entId",
		"AgentInstanceId = @agentId",
		"NodeId IN UNNEST(@nodeIds)",
		"SELECT NodeId, NodeType",
	} {
		if !strings.Contains(stmt.SQL, want) {
			t.Errorf("nodeClassStmt is missing %q:\n%s", want, stmt.SQL)
		}
	}
	if stmt.Params["entId"] != "ent-1" {
		t.Errorf("entId = %v, want ent-1", stmt.Params["entId"])
	}
	ids, ok := stmt.Params["nodeIds"].([]string)
	if !ok || len(ids) != 2 {
		t.Errorf("nodeIds = %v, want two bound ids", stmt.Params["nodeIds"])
	}
	// The class itself never appears in the statement: this read asks what IS
	// stored, and the comparison happens in Go.
	if strings.Contains(stmt.SQL, "NodeType =") {
		t.Error("nodeClassStmt filters on NodeType; it must read the stored value, not match one")
	}
}

// --- Emulator-backed: the whole assign-once rule through a real commit ---

// nodeClassOf reads one node's stored class directly, so the assertions below
// check the ROW rather than the mutation that produced it.
func nodeClassOf(t *testing.T, s *Store, dbPath, entID, scopeID, nodeID string) (string, bool) {
	t.Helper()
	ctx := context.Background()
	row, err := s.cp.Single().ReadRow(ctx, "GraphNodes",
		spanner.Key{entID, scopeID, nodeID}, []string{"NodeType"})
	if err != nil {
		t.Fatalf("read node %s: %v", nodeID, err)
	}
	var class spanner.NullString
	if err := row.Columns(&class); err != nil {
		t.Fatalf("decode node %s: %v", nodeID, err)
	}
	return class.StringVal, class.Valid
}

// The full rule end to end: first classified write fixes the class, a later
// different class does not replace it, and an unclassified node stays
// classifiable. This is what exercises readNodeClasses for real, including its
// NULL-reads-as-absent branch.
func TestEmulatorNodeClassIsAssignOnce(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "class-1")
	sc := newScopeSet("class-1")

	// An UNCLASSIFIED node first.
	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n-late", Label: "Admon"}},
	}); err != nil {
		t.Fatalf("commit unclassified: %v", err)
	}
	if _, valid := nodeClassOf(t, s, dbPath, entA, "class-1", "n-late"); valid {
		t.Error("a node committed with no class carries one; it must read as untyped")
	}

	// It can be classified later: assign-once permits NULL-to-value.
	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n-late", Label: "Admon", NodeType: "Person"}},
	}); err != nil {
		t.Fatalf("classify later: %v", err)
	}
	if got, _ := nodeClassOf(t, s, dbPath, entA, "class-1", "n-late"); got != "Person" {
		t.Errorf("stored class = %q, want Person: a node holding no class must still be classifiable", got)
	}

	// A later DIFFERENT class succeeds and changes nothing.
	r, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n-late", Label: "Admon Renamed", NodeType: "Organization"}},
	})
	if err != nil {
		t.Fatalf("re-commit with a different class must SUCCEED, not error: %v", err)
	}
	if r.GraphNodeRows != 1 {
		t.Errorf("receipt reported %d node rows, want 1", r.GraphNodeRows)
	}
	if got, _ := nodeClassOf(t, s, dbPath, entA, "class-1", "n-late"); got != "Person" {
		t.Errorf("stored class = %q, want Person: the FIRST classified write wins", got)
	}

	// The other mutable fields were still replaced, so assign-once is scoped to
	// the class and did not freeze the row.
	row, err := s.cp.Single().ReadRow(ctx, "GraphNodes",
		spanner.Key{entA, "class-1", "n-late"}, []string{"Label"})
	if err != nil {
		t.Fatalf("read label: %v", err)
	}
	var label spanner.NullString
	if err := row.Columns(&label); err != nil {
		t.Fatal(err)
	}
	if label.StringVal != "Admon Renamed" {
		t.Errorf("label = %q, want the replaced value: assign-once must apply to the class only", label.StringVal)
	}
}

// A commit carrying NO class leaves an existing class intact, which is the case
// that would break if NodeType were named unconditionally: InsertOrUpdate would
// write NULL over it.
func TestEmulatorClasslessCommitPreservesClass(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "class-2")
	sc := newScopeSet("class-2")

	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "Acme", NodeType: "Organization"}},
	}); err != nil {
		t.Fatalf("classify: %v", err)
	}
	// A plain re-assertion, exactly as a caller that knows nothing about classes
	// would write it.
	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: "n1", Label: "Acme Corp"}},
	}); err != nil {
		t.Fatalf("re-assert without a class: %v", err)
	}
	if got, valid := nodeClassOf(t, s, dbPath, entA, "class-2", "n1"); !valid || got != "Organization" {
		t.Errorf("stored class = %q (valid=%v), want Organization: a commit carrying no class must "+
			"leave the existing one alone", got, valid)
	}
}

// Two concurrent FIRST writes of the same node id, each carrying a class, both
// succeed and converge on exactly one class. The pre-read runs inside the
// commit's own read-write transaction, so the loser aborts on the lock that read
// took, retries, sees the winner's row, and preserves it.
func TestEmulatorConcurrentFirstClassesConverge(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "class-3")
	sc := newScopeSet("class-3")

	const nodeID = "n-race"
	type result struct {
		class string
		err   error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, class := range []string{"Person", "Organization"} {
		go func(class string) {
			<-start
			_, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
				Nodes: []GraphNodeWrite{{NodeID: nodeID, Label: "Contested", NodeType: class}},
			})
			results <- result{class: class, err: err}
		}(class)
	}
	close(start)

	for i := 0; i < 2; i++ {
		if r := <-results; r.err != nil {
			t.Fatalf("concurrent commit carrying %q failed; both must succeed: %v", r.class, r.err)
		}
	}

	got, valid := nodeClassOf(t, s, dbPath, entA, "class-3", nodeID)
	if !valid {
		t.Fatal("after two classified concurrent writes the node carries NO class")
	}
	if got != "Person" && got != "Organization" {
		t.Fatalf("stored class = %q, want one of the two written", got)
	}

	// And it is STABLE: a third write of the other class does not dislodge it.
	// This is the assertion that separates assign-once from last-write-wins, which
	// the race alone cannot distinguish.
	other := "Organization"
	if got == "Organization" {
		other = "Person"
	}
	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{{NodeID: nodeID, Label: "Contested", NodeType: other}},
	}); err != nil {
		t.Fatalf("follow-up commit: %v", err)
	}
	if after, _ := nodeClassOf(t, s, dbPath, entA, "class-3", nodeID); after != got {
		t.Errorf("the class moved from %q to %q; the race winner must not be replaceable", got, after)
	}
}

// The inspect listing reports a node's class where it has one, and reports an
// unclassified node exactly as it did before classes existed.
//
// This runs on the emulator, unlike the traversal read path, because the listing is
// ordinary SQL over GraphNodes rather than a GQL traversal: the emulator has no
// property graph, but it has the table.
func TestEmulatorInspectReturnsNodeClass(t *testing.T) {
	s, dbPath := newEmulatorStore(t)
	ctx := context.Background()
	mustSpawn(t, s, dbPath, entA, "class-4")
	sc := newScopeSet("class-4")

	if _, err := s.CommitMemory(ctx, dbPath, entA, sc, &MemoryCommit{
		Nodes: []GraphNodeWrite{
			{NodeID: "n-typed", Label: "Admon", NodeType: "Person"},
			{NodeID: "n-untyped", Label: "Unclassified Thing"},
		},
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}

	res, err := s.InspectMemory(ctx, dbPath, entA, sc, &MemoryInspect{
		Graph: &InspectGraphSpec{NodeLimit: 10},
	})
	if err != nil {
		t.Fatalf("InspectMemory: %v", err)
	}
	byID := map[string]GraphNodeRow{}
	for _, n := range res.Nodes {
		byID[n.NodeID] = n
	}
	if len(byID) != 2 {
		t.Fatalf("listed %d node(s), want 2: %+v", len(byID), res.Nodes)
	}
	if got := byID["n-typed"].NodeType; got != "Person" {
		t.Errorf("the classified node listed NodeType %q, want Person", got)
	}
	if got := byID["n-untyped"].NodeType; got != "" {
		t.Errorf("the unclassified node listed NodeType %q, want empty: a node with no class must be "+
			"listed as it was before classes existed, not with a placeholder", got)
	}
	// The listing's other fields are untouched by the added column, so widening the
	// SELECT did not shift a decode.
	if byID["n-typed"].Label != "Admon" || byID["n-untyped"].Label != "Unclassified Thing" {
		t.Errorf("a label decoded wrong after the class joined the SELECT: %+v", res.Nodes)
	}
	if byID["n-typed"].UpdatedAt.IsZero() {
		t.Error("UpdatedAt decoded as zero; the column order in readNodes may not match the SELECT")
	}
}
