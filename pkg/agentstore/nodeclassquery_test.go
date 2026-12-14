package agentstore

// The READ half of entity classes (add-memory-ontology): filtering a traversal on a
// class, and getting the class back with the node.
//
// The clamp half is not here. TestGraphStmtAlwaysClamped carries class-filtered
// cases directly, because this file is exempt from the static literal scan and that
// test is the source of truth for every element the builder generates.

import (
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
)

// A class filter reaches the generated element as a predicate on the node, with the
// value BOUND rather than interpolated, exactly like the other two admitted keys.
func TestGraphClassFilterIsEmittedAndBound(t *testing.T) {
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: "NodeType", Value: "Person"}}},
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	if !strings.Contains(stmt.SQL, "n0.NodeType = @p0") {
		t.Errorf("the class predicate is not on the node element:\n%s", stmt.SQL)
	}
	if stmt.Params["p0"] != "Person" {
		t.Errorf("p0 = %v, want the class bound as a parameter", stmt.Params["p0"])
	}
	// The value never appears as query text. A class is caller data on a path that
	// generates GQL server-side, so this is the same guarantee Label carries.
	if strings.Contains(stmt.SQL, "Person") {
		t.Errorf("the class value was interpolated into the statement:\n%s", stmt.SQL)
	}
}

// The class rides on every returned node, so a caller learns what an entity is a
// kind of without a second query.
func TestGraphClassIsProjectedOnEveryNode(t *testing.T) {
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{},
		Steps: []GraphStepPattern{
			{RelationshipType: "KNOWS", Direction: GraphDirOutgoing, Node: GraphNodePattern{}},
			{RelationshipType: "WORKS_AT", Direction: GraphDirOutgoing, Node: GraphNodePattern{}},
		},
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	for _, alias := range []string{"n0", "n1", "n2"} {
		want := alias + ".NodeType AS " + alias + graphNodeTypeSuffix
		if !strings.Contains(stmt.SQL, want) {
			t.Errorf("node %s does not project its class (%q):\n%s", alias, want, stmt.SQL)
		}
	}
	// The class alias must NOT be `<alias>_type`: that is how the row consumer
	// recognizes an EDGE binding, so a class under that name would make every
	// classified node decode as an edge. This asserts the suffix is distinct rather
	// than trusting the constant.
	for _, alias := range []string{"n0", "n1", "n2"} {
		if strings.Contains(stmt.SQL, "AS "+alias+"_type") {
			t.Errorf("node %s projects its class as %s_type, which the row consumer reads as an EDGE "+
				"binding:\n%s", alias, alias, stmt.SQL)
		}
	}
}

// A class filter is NOT validated against any declared vocabulary. Because a class
// is assign-once and a vocabulary is replaceable, a scope legitimately holds classes
// its current vocabulary no longer declares, and those nodes have to stay reachable.
//
// The builder takes no vocabulary at all, which is the structural form of that
// guarantee: there is nothing here to validate against, so no future edit can add a
// check without changing the signature. This test states it so the absence is a
// decision rather than an oversight.
func TestGraphClassFilterIsNotValidatedAgainstAVocabulary(t *testing.T) {
	// Classes no vocabulary would ever declare: one that looks retired, one that is
	// not a plausible class name at all, one empty-ish.
	for _, class := range []string{"RetiredClassFromAnOldOntology", "not a declared class", "   "} {
		stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
			Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: "NodeType", Value: class}}},
		})
		if err != nil {
			t.Errorf("filtering on %q was REFUSED (%v); a tenant who edits an ontology must not lose "+
				"the ability to query their own history", class, err)
			continue
		}
		if !strings.Contains(stmt.SQL, "n0.NodeType = @p0") {
			t.Errorf("filtering on %q produced no class predicate:\n%s", class, stmt.SQL)
		}
		if stmt.Params["p0"] != class {
			t.Errorf("p0 = %v, want %q bound unchanged", stmt.Params["p0"], class)
		}
	}
}

// A node's class comes back where present and is ABSENT where the node carries
// none, so an unclassified node's row is what it was before classes existed.
//
// Tested at row level for the reason TestGraphRowRendersEdgeValidTime is: the
// emulator has no property graph, so no traversal runs against it. What is pinned
// here is the branch that decides between "no class" and "a null class", which is
// the difference between a scope seeing its old response and every row of every
// traversal growing a null member.
func TestGraphRowRendersNodeClass(t *testing.T) {
	row, err := spanner.NewRow(
		[]string{"n0_id", "n0_label", "n0_node_type", "n1_id", "n1_label", "n1_node_type"},
		[]any{
			"n-1", "Admon", spanner.NullString{StringVal: "Person", Valid: true},
			"n-2", "Unclassified Thing", spanner.NullString{},
		},
	)
	if err != nil {
		t.Fatalf("build a row: %v", err)
	}
	got, err := decodeGraphRow(row)
	if err != nil {
		t.Fatalf("decodeGraphRow: %v", err)
	}
	if got["n0_node_type"] != "Person" {
		t.Errorf("n0_node_type = %v, want Person", got["n0_node_type"])
	}
	if _, present := got["n1_node_type"]; present {
		t.Errorf("an unclassified node carried a class key (%#v); the row must be what it was before "+
			"classes existed, not one with a null member on it", got["n1_node_type"])
	}
	// Both nodes are otherwise intact, so the class branch did not swallow a column.
	if got["n0_label"] != "Admon" || got["n1_label"] != "Unclassified Thing" || got["n1_id"] != "n-2" {
		t.Errorf("a column beside the class decoded wrong: %#v", got)
	}

	// An EMPTY-STRING class is treated as absent too. Nothing writes one (the commit
	// path omits the column when the class is empty), so a row carrying one is a
	// hand-edited value, and reporting it as a class would put an empty string where
	// a reader expects a name.
	emptyRow, err := spanner.NewRow(
		[]string{"n0_id", "n0_node_type"},
		[]any{"n-1", spanner.NullString{StringVal: "", Valid: true}},
	)
	if err != nil {
		t.Fatalf("build an empty-class row: %v", err)
	}
	got, err = decodeGraphRow(emptyRow)
	if err != nil {
		t.Fatalf("decodeGraphRow (empty): %v", err)
	}
	if _, present := got["n0_node_type"]; present {
		t.Errorf("an empty-string class carried a key: %#v", got)
	}
}
