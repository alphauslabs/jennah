package agentstore

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

const (
	testEnt   = "ent-under-test"
	testAgent = "agent-under-test"
)

// testScope is the resolved scope set every builder under test is clamped to:
// one scope, which is what a ScopeSet carries until the multi-scope query lands.
// testScopes is its set-valued sibling, built through the package-internal
// constructor because no exported one admits more than one scope yet. It exists
// so the guards below can prove BOTH clamp forms are emitted and bound.
var (
	testScope  = newScopeSet(testAgent)
	testScopes = newScopeSet(testAgent, "second-scope-under-test")
)

// paramRe finds every @param reference in generated query text.
var paramRe = regexp.MustCompile(`@(\w+)`)

// aliasesOf returns the node and edge aliases the builder assigns to q, so a
// test can assert the clamp is present on EACH of them.
func aliasesOf(q *GraphQuery) (nodes, edges []string) {
	nodes = append(nodes, "n0")
	for i := range q.Steps {
		edges = append(edges, fmt.Sprintf("e%d", i))
		nodes = append(nodes, fmt.Sprintf("n%d", i+1))
	}
	return nodes, edges
}

// callerValues collects every caller-supplied string in q. None of them may
// appear in the generated SQL text — they must all be bound as parameters.
//
// Metadata filter keys AND values are included (add-uniform-metadata). Keys
// especially: a metadata key is caller-chosen text that names something, which is
// the shape of value most likely to be reasoned into query text by a later change,
// and the whole reason metadata lives in a normalized child rather than a JSON
// column is that a key must never get there.
func callerValues(q *GraphQuery) []string {
	var vs []string
	meta := func(fs []MetadataFilter) {
		for _, f := range fs {
			vs = append(vs, f.Key, f.Value)
		}
	}
	collect := func(np GraphNodePattern) {
		if np.Label != "" {
			vs = append(vs, np.Label)
		}
		for _, f := range np.Filters {
			if s, ok := f.Value.(string); ok {
				vs = append(vs, s)
			}
		}
		meta(np.Metadata)
	}
	collect(q.Start)
	for _, st := range q.Steps {
		if st.RelationshipType != "" {
			vs = append(vs, st.RelationshipType)
		}
		meta(st.Metadata)
		collect(st.Node)
	}
	return vs
}

// taggedElements counts the elements of q that carry a metadata filter. Each such
// element emits a correlated subquery carrying its OWN (EnterpriseId,
// AgentInstanceId) clamp, so it contributes an extra scope clamp beyond the one
// clamp per element — see the count check in TestGraphStmtAlwaysClamped.
func taggedElements(q *GraphQuery) int {
	n := 0
	if len(q.Start.Metadata) > 0 {
		n++
	}
	for _, st := range q.Steps {
		if len(st.Metadata) > 0 {
			n++
		}
		if len(st.Node.Metadata) > 0 {
			n++
		}
	}
	return n
}

// TestGraphStmtAlwaysClamped is the security source of truth for graphquery.go
// (see the EXEMPTION note in tenancy_guard_test.go). For a battery of queries —
// including hostile inputs designed to escape the slice or inject text — it
// asserts the builder's tenancy invariants hold for EVERY emitted element.
func TestGraphStmtAlwaysClamped(t *testing.T) {
	// Adversarial values: injection attempts, cross-tenant ids, param aliasing.
	inj := "x') OR (1=1"
	crossTenant := "other-tenants-node"
	fakeParam := "@entId"
	escape := "KNOWS]->(:GraphNodes) MATCH (z"

	// A metadata filter is caller data twice over — a key AND a value — reaching a
	// predicate that lives inside another predicate. These cases exist so the checks
	// below run against a statement whose tenancy has a SECOND place to be lost.
	hostileMeta := []MetadataFilter{{Key: "session", Value: "s') OR (1=1"}}
	rangeMeta := []MetadataFilter{
		{Key: "date", Value: "2026-07-01", Op: MetaOpGreaterOrEqual},
		{Key: "date", Value: "2026-07-31", Op: MetaOpLessOrEqual},
	}

	cases := []struct {
		name string
		q    *GraphQuery
	}{
		{"anchor only", &GraphQuery{Start: GraphNodePattern{}}},
		{"anchor with label", &GraphQuery{Start: GraphNodePattern{Label: "Person"}}},
		{"injection in label", &GraphQuery{Start: GraphNodePattern{Label: inj}}},
		{"filter cross-tenant id", &GraphQuery{Start: GraphNodePattern{
			Filters: []GraphPropFilter{{Key: "NodeId", Value: crossTenant}}}}},
		{"filter param aliasing", &GraphQuery{Start: GraphNodePattern{
			Filters: []GraphPropFilter{{Key: "Label", Value: fakeParam}}}}},
		{"one hop outgoing", &GraphQuery{
			Start: GraphNodePattern{Label: "Person"},
			Steps: []GraphStepPattern{{RelationshipType: "KNOWS", Direction: GraphDirOutgoing, Node: GraphNodePattern{Label: "Person"}}},
		}},
		{"one hop incoming", &GraphQuery{
			Start: GraphNodePattern{},
			Steps: []GraphStepPattern{{RelationshipType: "OWNS", Direction: GraphDirIncoming, Node: GraphNodePattern{}}},
		}},
		{"one hop any + injection rel", &GraphQuery{
			Start: GraphNodePattern{},
			Steps: []GraphStepPattern{{RelationshipType: escape, Direction: GraphDirAny, Node: GraphNodePattern{}}},
		}},
		{"deep chain", &GraphQuery{
			Start: GraphNodePattern{Label: "A"},
			Steps: []GraphStepPattern{
				{RelationshipType: "R1", Direction: GraphDirOutgoing, Node: GraphNodePattern{Label: "B", Filters: []GraphPropFilter{{Key: "NodeId", Value: crossTenant}}}},
				{RelationshipType: "R2", Direction: GraphDirIncoming, Node: GraphNodePattern{Label: inj}},
				{RelationshipType: "R3", Direction: GraphDirAny, Node: GraphNodePattern{}},
				{RelationshipType: "R4", Direction: GraphDirOutgoing, Node: GraphNodePattern{Label: "E"}},
			},
		}},

		// add-uniform-metadata. Each of these puts a predicate INSIDE an element
		// predicate, which is the second place a statement's tenancy can now be lost.
		{"anchor with metadata", &GraphQuery{Start: GraphNodePattern{Metadata: hostileMeta}}},
		{"anchor with a metadata range", &GraphQuery{Start: GraphNodePattern{Metadata: rangeMeta}}},
		{"metadata alongside a column filter", &GraphQuery{Start: GraphNodePattern{
			Label:    "Person",
			Filters:  []GraphPropFilter{{Key: "NodeId", Value: crossTenant}},
			Metadata: hostileMeta,
		}}},
		// A metadata key that spells a clamp column. It must be treated as an ordinary
		// tag name, so it reaches the subquery as a bound key and cannot touch the
		// column the clamp owns.
		{"metadata key naming a clamp column", &GraphQuery{Start: GraphNodePattern{
			Metadata: []MetadataFilter{{Key: "AgentInstanceId", Value: "other-scope"}},
		}}},
		{"edge metadata", &GraphQuery{
			Start: GraphNodePattern{},
			Steps: []GraphStepPattern{{RelationshipType: "KNOWS", Direction: GraphDirOutgoing, Metadata: hostileMeta, Node: GraphNodePattern{}}},
		}},
		{"metadata on every element of a chain", &GraphQuery{
			Start: GraphNodePattern{Metadata: hostileMeta},
			Steps: []GraphStepPattern{
				{RelationshipType: "R1", Direction: GraphDirOutgoing, Metadata: rangeMeta, Node: GraphNodePattern{Metadata: hostileMeta}},
				{RelationshipType: "R2", Direction: GraphDirAny, Metadata: hostileMeta, Node: GraphNodePattern{Metadata: rangeMeta}},
			},
		}},

		// add-memory-ontology. A class filter is a NEW first-class-column key, so
		// every element generated for it has to carry the clamp on the same terms as
		// one generated for NodeId or Label. This file is exempt from the static
		// literal scan, so this test is the only thing asserting that.
		{"anchor filtered on class", &GraphQuery{Start: GraphNodePattern{
			Filters: []GraphPropFilter{{Key: "NodeType", Value: "Person"}}}}},
		// A class value shaped like an injection and one shaped like a bound
		// parameter, since the value is caller data reaching a generated element.
		{"injection in class", &GraphQuery{Start: GraphNodePattern{
			Filters: []GraphPropFilter{{Key: "NodeType", Value: inj}}}}},
		{"class param aliasing", &GraphQuery{Start: GraphNodePattern{
			Filters: []GraphPropFilter{{Key: "NodeType", Value: fakeParam}}}}},
		// Class beside the other two admitted keys and beside a metadata filter, so
		// the element has every kind of predicate it can carry at once.
		{"class with label, id and metadata", &GraphQuery{Start: GraphNodePattern{
			Label: "Person",
			Filters: []GraphPropFilter{
				{Key: "NodeType", Value: "Person"},
				{Key: "NodeId", Value: crossTenant},
			},
			Metadata: hostileMeta,
		}}},
		// A class filter on EVERY node of a chain, including hop targets, because the
		// anchor and the hop targets are generated by different code paths.
		{"class on every node of a chain", &GraphQuery{
			Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: "NodeType", Value: "Person"}}},
			Steps: []GraphStepPattern{
				{RelationshipType: "WORKS_AT", Direction: GraphDirOutgoing, Node: GraphNodePattern{
					Filters: []GraphPropFilter{{Key: "NodeType", Value: "Organization"}}}},
				{RelationshipType: "LOCATED_IN", Direction: GraphDirAny, Node: GraphNodePattern{
					Filters: []GraphPropFilter{{Key: "NodeType", Value: inj}}}},
			},
		}},
	}

	// The scope clamp takes EXACTLY TWO forms, chosen by the cardinality of the
	// resolved scope set, and every case below runs against both: a single scope
	// emits the byte-identical equality this builder has always emitted, and a
	// resolved set emits the bound array. Anything else is a third form, which
	// check 2b fails on, the same rule the static scan enforces over the
	// literal statements in memory.go (see scopeClampParams).
	forms := []struct {
		name string
		sc   ScopeSet
	}{
		{"single scope", testScope},
		{"resolved scope set", testScopes},
	}

	for _, form := range forms {
		for _, tc := range cases {
			t.Run(form.name+"/"+tc.name, func(t *testing.T) {
				tagged := taggedElements(tc.q)
				stmt, err := buildGraphQuery(testEnt, form.sc, tc.q)
				// A metadata filter over a resolved SET is REFUSED, not answered. The
				// predicate correlates a metadata child to its element and ids are unique
				// within a scope, not across them, so clamping the child to the same set
				// would let one scope's tag admit another scope's identically-named node.
				// The correlated clamp that would be right is a third clamp form, and the
				// checks below exist to make a third form impossible.
				if form.sc.Len() > 1 && tagged > 0 {
					if !errors.Is(err, ErrMultiScopeFilters) {
						t.Fatalf("multi-scope metadata filter = %v, want ErrMultiScopeFilters", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("buildGraphQuery: %v", err)
				}
				sql := stmt.SQL

				// 1) The graph reference is our fixed, gateway-owned graph.
				if !strings.HasPrefix(sql, "GRAPH "+graphName+"\n") {
					t.Fatalf("statement does not target GRAPH %s:\n%s", graphName, sql)
				}

				// 2) EVERY node and edge element carries its clamp — and there is no
				// element WITHOUT a WHERE (an unclamped element would be a bare label).
				nodes, edges := aliasesOf(tc.q)
				for _, a := range append(append([]string{}, nodes...), edges...) {
					if !strings.Contains(sql, clampPredicate(a, form.sc)) {
						t.Errorf("element %q missing clamp %q in:\n%s", a, clampPredicate(a, form.sc), sql)
					}
				}
				if got, want := strings.Count(sql, nodeLabel+" WHERE "), len(nodes); got != want {
					t.Errorf("%d clamped node elements, want %d (an unclamped element leaks the slice):\n%s", got, want, sql)
				}
				if got, want := strings.Count(sql, edgeLabel+" WHERE "), len(edges); got != want {
					t.Errorf("%d clamped edge elements, want %d:\n%s", got, want, sql)
				}

				// 2b) Every mention of the scope column is one of the two permitted
				// clamp forms, bound to the same parameter, so a hop can never be
				// reached by a third form that the element clamp above would not catch.
				//
				// The expected COUNT is one clamp per element PLUS ONE PER TAGGED ELEMENT
				// (add-uniform-metadata). A metadata predicate is a correlated subquery,
				// and the element's clamp does not extend into it: measured on live
				// db0001, a subquery missing its own (EnterpriseId, AgentInstanceId)
				// matches ANOTHER WORKSPACE'S metadata rows and returns a node this
				// workspace never tagged. Dropping the inner clamp leaves the element's
				// own clamp intact, so check 2 above still passes and only this count
				// catches it — which is exactly the regression this arithmetic is here
				// for. See TestGraphMetadataSubqueryMustCarryItsOwnClamp.
				scopeParams, bad := scopeClampParams(sql)
				if bad != "" {
					t.Errorf("element clamped by an unrecognized form (only `= @param` and `IN UNNEST(@param)` are permitted): %q\n%s", bad, sql)
				}
				if got, want := len(scopeParams), len(nodes)+len(edges)+tagged; got != want {
					t.Errorf("%d scope clamps, want %d (one per emitted element, plus one inside each of the %d metadata subqueries):\n%s", got, want, tagged, sql)
				}
				for _, p := range scopeParams {
					if p != "agentId" {
						t.Errorf("scope clamp bound to @%s, want the single gateway-owned @agentId:\n%s", p, sql)
					}
				}

				// add-temporal-graph (§3.4): EVERY edge is also validity-filtered. With no
				// asOf on these cases the default current-only predicate must be present on
				// each edge, so a traversal can never silently include superseded/expired
				// facts — the validity clamp is as mandatory as the tenant/agent clamp.
				for _, a := range edges {
					if !strings.Contains(sql, a+".InvalidAt IS NULL") || !strings.Contains(sql, a+".ExpiredAt IS NULL") {
						t.Errorf("edge %q missing default validity predicate in:\n%s", a, sql)
					}
				}

				// 3) The clamp params are bound.
				for _, p := range []string{"entId", "agentId", "lim"} {
					if _, ok := stmt.Params[p]; !ok {
						t.Errorf("Params missing @%s", p)
					}
				}
				if stmt.Params["entId"] != testEnt {
					t.Errorf("clamp bound to the wrong tenant: %v", stmt.Params["entId"])
				}
				// The scope clamp binds by cardinality: a string for the equality form,
				// an array for the set form. Binding the wrong shape for the emitted
				// text is the failure this catches. Spanner would reject it, but only
				// at execution, and only for whichever caller hit it first.
				switch want := form.sc.IDs(); len(want) {
				case 1:
					if got, ok := stmt.Params["agentId"].(string); !ok || got != want[0] {
						t.Errorf("single-scope clamp bound as %T (%v), want the string %q", stmt.Params["agentId"], stmt.Params["agentId"], want[0])
					}
				default:
					got, ok := stmt.Params["agentId"].([]string)
					if !ok || len(got) != len(want) {
						t.Fatalf("multi-scope clamp bound as %T (%v), want an array of %d scope ids", stmt.Params["agentId"], stmt.Params["agentId"], len(want))
					}
					for i := range want {
						if got[i] != want[i] {
							t.Errorf("clamp array[%d] = %q, want %q", i, got[i], want[i])
						}
					}
				}

				// 4) Every @param referenced in the text is actually bound (no dangling
				// reference that Spanner would reject, and — more importantly — no
				// value smuggled in as bare text pretending to be a param).
				for _, m := range paramRe.FindAllStringSubmatch(sql, -1) {
					if _, ok := stmt.Params[m[1]]; !ok {
						t.Errorf("SQL references @%s but it is not bound:\n%s", m[1], sql)
					}
				}

				// 5) Every caller value is BOUND as a parameter value — proving it went
				// through Params, not into query text. (A substring check on the SQL is
				// unreliable for short/structural values like "A" or "@entId"; binding
				// is the real guarantee, and TestGraphQueryNeverInterpolates covers text
				// absence with distinctive sentinels.)
				boundVals := map[string]bool{}
				for k, v := range stmt.Params {
					if k == "entId" || k == "agentId" || k == "lim" {
						continue
					}
					if sv, ok := v.(string); ok {
						boundVals[sv] = true
					}
					// A metadata filter list travels as ONE bound ARRAY<STRUCT>, so its keys
					// and values are inside a parameter rather than being parameters. They
					// still have to be counted as bound, and their KEYS especially: a key is
					// caller text that names something, which makes it the value most likely
					// to be reasoned into query text by a later change.
					if fs, ok := v.([]metaFilterParam); ok {
						for _, f := range fs {
							boundVals[f.Key] = true
							boundVals[f.Value] = true
						}
					}
				}
				for _, v := range callerValues(tc.q) {
					if !boundVals[v] {
						t.Errorf("caller value %q was not bound as a parameter (interpolation risk):\n%s", v, sql)
					}
				}
			})
		}
	}
}

// TestGraphQueryNeverInterpolates proves caller values are never spliced into
// query TEXT: it fills every caller-controlled field with a distinctive sentinel
// (guaranteed not to collide with structural tokens) and asserts none appear in
// the generated SQL — they must all live in Params.
func TestGraphQueryNeverInterpolates(t *testing.T) {
	const (
		sLabel = "ZZLABELZZ') OR (1=1"
		sRel   = "ZZRELZZ]->(:GraphNodes)"
		sVal   = "ZZVALZZ@entId; DROP"
	)
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Label: sLabel, Filters: []GraphPropFilter{{Key: "NodeId", Value: sVal}}},
		Steps: []GraphStepPattern{{RelationshipType: sRel, Direction: GraphDirAny, Node: GraphNodePattern{Label: sLabel}}},
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	for _, sentinel := range []string{"ZZLABELZZ", "ZZRELZZ", "ZZVALZZ"} {
		if strings.Contains(stmt.SQL, sentinel) {
			t.Errorf("sentinel %q leaked into query text (must bind as a param):\n%s", sentinel, stmt.SQL)
		}
	}
}

// TestGraphQueryRejectsUnsafeKeys proves the builder rejects any filter key that
// is not in the first-class allowlist — including the clamp columns themselves
// (a caller must never filter EnterpriseId/AgentInstanceId) and malformed
// identifiers — rather than emitting an interpolated or slice-widening query.
func TestGraphQueryRejectsUnsafeKeys(t *testing.T) {
	bad := []string{
		"EnterpriseId",    // clamp column — off limits
		"AgentInstanceId", // clamp column — off limits
		"Properties",      // JSON filtering not supported in v1
		"NodeId; DROP",    // not an identifier
		"n0.NodeId",       // qualified — not an identifier
		"1abc",            // does not start with a letter/underscore
		"",                // empty
	}
	for _, key := range bad {
		t.Run(key, func(t *testing.T) {
			_, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
				Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: key, Value: "v"}}},
			})
			if err == nil {
				t.Fatalf("expected rejection for filter key %q, got nil", key)
			}
		})
	}
}

// TestGraphQueryValidityPredicate pins the add-temporal-graph edge validity
// filter: default = currently-held only; AsOfValid = valid-time interval
// containment; AsOfTx additionally = transaction-time containment. All bounds
// bind as @asOfValid/@asOfTx and never appear as raw text.
func TestGraphQueryValidityPredicate(t *testing.T) {
	oneHop := func() *GraphQuery {
		return &GraphQuery{
			Start: GraphNodePattern{},
			Steps: []GraphStepPattern{{Direction: GraphDirOutgoing, Node: GraphNodePattern{}}},
		}
	}
	tValid := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	tTx := time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)

	// Default: currently-held only, no asOf params.
	def, err := buildGraphQuery(testEnt, testScope, oneHop())
	if err != nil {
		t.Fatalf("default: %v", err)
	}
	if !strings.Contains(def.SQL, "e0.InvalidAt IS NULL AND e0.ExpiredAt IS NULL") {
		t.Errorf("default missing current-only predicate:\n%s", def.SQL)
	}
	if _, ok := def.Params["asOfValid"]; ok {
		t.Errorf("default must not bind @asOfValid: %#v", def.Params)
	}

	// Valid-time asOf: interval containment, @asOfValid bound, no @asOfTx.
	q := oneHop()
	q.AsOfValid = tValid
	st, err := buildGraphQuery(testEnt, testScope, q)
	if err != nil {
		t.Fatalf("asOfValid: %v", err)
	}
	if !strings.Contains(st.SQL, "e0.ValidAt <= @asOfValid AND (e0.InvalidAt IS NULL OR e0.InvalidAt > @asOfValid)") {
		t.Errorf("missing valid-time containment predicate:\n%s", st.SQL)
	}
	if st.Params["asOfValid"] != tValid {
		t.Errorf("@asOfValid not bound to %v: %#v", tValid, st.Params["asOfValid"])
	}
	if _, ok := st.Params["asOfTx"]; ok {
		t.Errorf("@asOfTx must be absent without AsOfTx: %#v", st.Params)
	}
	if strings.Contains(st.SQL, "IS NULL AND e0.ExpiredAt IS NULL") {
		t.Errorf("asOf query must not fall back to the current-only predicate:\n%s", st.SQL)
	}

	// Valid-time + transaction-time asOf: both containment predicates, both bound.
	q2 := oneHop()
	q2.AsOfValid, q2.AsOfTx = tValid, tTx
	st2, err := buildGraphQuery(testEnt, testScope, q2)
	if err != nil {
		t.Fatalf("asOfTx: %v", err)
	}
	if !strings.Contains(st2.SQL, "e0.CreatedAt <= @asOfTx AND (e0.ExpiredAt IS NULL OR e0.ExpiredAt > @asOfTx)") {
		t.Errorf("missing transaction-time containment predicate:\n%s", st2.SQL)
	}
	if st2.Params["asOfValid"] != tValid || st2.Params["asOfTx"] != tTx {
		t.Errorf("asOf bounds not bound: %#v", st2.Params)
	}
}

// TestGraphValidityClampNeverOmitted is the time-window analogue of the tenant
// clamp guarantee (add-temporal-graph §6.1): for every query shape, in BOTH the
// default (current-only) and asOf (time-travel) modes, every edge element carries
// a validity predicate — the count matches the number of edges, and no edge in
// asOf mode silently falls back to the current-only predicate. An edge emitted
// without its validity clamp would admit superseded/expired facts, escaping the
// time window exactly as an unclamped element would escape the slice.
func TestGraphValidityClampNeverOmitted(t *testing.T) {
	shapes := []struct {
		name string
		q    *GraphQuery
	}{
		{"anchor only (no edges)", &GraphQuery{Start: GraphNodePattern{}}},
		{"one hop", &GraphQuery{Start: GraphNodePattern{}, Steps: []GraphStepPattern{
			{Direction: GraphDirOutgoing, Node: GraphNodePattern{}}}}},
		{"deep chain", &GraphQuery{Start: GraphNodePattern{Label: "A"}, Steps: []GraphStepPattern{
			{RelationshipType: "R1", Direction: GraphDirOutgoing, Node: GraphNodePattern{Label: "B"}},
			{RelationshipType: "R2", Direction: GraphDirIncoming, Node: GraphNodePattern{}},
			{RelationshipType: "R3", Direction: GraphDirAny, Node: GraphNodePattern{Label: "D"}},
		}}},
	}
	asOf := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, sh := range shapes {
		t.Run(sh.name, func(t *testing.T) {
			_, edges := aliasesOf(sh.q)

			// Default mode: one current-only predicate per edge, on the right alias.
			def, err := buildGraphQuery(testEnt, testScope, sh.q)
			if err != nil {
				t.Fatalf("default: %v", err)
			}
			if got := strings.Count(def.SQL, ".InvalidAt IS NULL AND "); got != len(edges) {
				t.Errorf("default: %d current-only predicates, want one per edge (%d):\n%s", got, len(edges), def.SQL)
			}
			for _, e := range edges {
				if !strings.Contains(def.SQL, e+".InvalidAt IS NULL") || !strings.Contains(def.SQL, e+".ExpiredAt IS NULL") {
					t.Errorf("default: edge %q missing current-only predicate:\n%s", e, def.SQL)
				}
			}

			// asOf mode: every edge switches to valid-time containment; NONE falls
			// back to the current-only predicate (which would ignore the instant).
			sh.q.AsOfValid = asOf
			st, err := buildGraphQuery(testEnt, testScope, sh.q)
			if err != nil {
				t.Fatalf("asOf: %v", err)
			}
			if got := strings.Count(st.SQL, ".ValidAt <= @asOfValid"); got != len(edges) {
				t.Errorf("asOf: %d valid-time predicates, want one per edge (%d):\n%s", got, len(edges), st.SQL)
			}
			if len(edges) > 0 && strings.Contains(st.SQL, ".InvalidAt IS NULL AND ") {
				t.Errorf("asOf: an edge fell back to the current-only predicate, escaping the requested window:\n%s", st.SQL)
			}
		})
	}
}

// TestGraphQueryShape pins the generated GQL for a representative one-hop query
// so the emitted structure is readable and regressions are visible.
func TestGraphQueryShape(t *testing.T) {
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Label: "Person"},
		Steps: []GraphStepPattern{{RelationshipType: "KNOWS", Direction: GraphDirOutgoing, Node: GraphNodePattern{}}},
		Limit: 10,
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	for _, want := range []string{
		"GRAPH AgentKnowledgeGraph",
		"(n0:GraphNodes WHERE n0.EnterpriseId = @entId AND n0.AgentInstanceId = @agentId AND n0.Label = @p0)",
		"-[e0:GraphEdges WHERE e0.EnterpriseId = @entId AND e0.AgentInstanceId = @agentId AND e0.RelationshipType = @p1 AND e0.InvalidAt IS NULL AND e0.ExpiredAt IS NULL]->",
		"(n1:GraphNodes WHERE n1.EnterpriseId = @entId AND n1.AgentInstanceId = @agentId)",
		// The edge's own id joined the projection with add-uniform-metadata: it is
		// what an edge's tags are keyed on when they are attached to the row. Its
		// valid-time start joined with fix-date-blind-reconcile, so a caller can tell
		// when a returned relationship became true without a second query.
		//
		// The node's CLASS joined with add-memory-ontology, on every node and
		// unconditionally, so a caller learns what an entity is a KIND of without a
		// second query. Note the alias is `_node_type` and not `_type`: `_type` is how
		// the row consumer recognizes an EDGE binding, so a class under that name
		// would make every classified node decode as an edge.
		"RETURN n0.NodeId AS n0_id, n0.Label AS n0_label, n0.NodeType AS n0_node_type, e0.EdgeId AS e0_id, e0.RelationshipType AS e0_type, e0.ValidAt AS e0_valid_at, n1.NodeId AS n1_id, n1.Label AS n1_label, n1.NodeType AS n1_node_type",
		"LIMIT @lim",
	} {
		if !strings.Contains(stmt.SQL, want) {
			t.Errorf("generated SQL missing %q:\n%s", want, stmt.SQL)
		}
	}
	if stmt.Params["p0"] != "Person" || stmt.Params["p1"] != "KNOWS" || stmt.Params["lim"] != int64(10) {
		t.Errorf("unexpected params: %#v", stmt.Params)
	}
}

// add-memory-scopes 5.8: a multi-scope traversal names each element's scope, and a
// single-scope one is unchanged.
//
// The no-path-crosses-scopes property is enforced by the SCHEMA, not by this
// statement: GraphEdges keys its source and target on (EnterpriseId,
// AgentInstanceId, NodeId) referencing GraphNodes, so an edge whose endpoints lie in
// different scopes cannot resolve. What the projection adds is the ability to SEE
// that from a response rather than take it on trust, which is why the scope rides on
// every element rather than once per row.
func TestGraphQueryProjectsScopePerElementWhenMultiScope(t *testing.T) {
	q := &GraphQuery{
		Start: GraphNodePattern{Label: "Person"},
		Steps: []GraphStepPattern{{RelationshipType: "KNOWS", Node: GraphNodePattern{}}},
	}

	single, err := buildGraphQuery(testEnt, TrustedScope("bot.solo"), q)
	if err != nil {
		t.Fatalf("single-scope buildGraphQuery: %v", err)
	}
	if strings.Contains(single.SQL, "_scope") {
		t.Errorf("single-scope traversal projects a scope column; its GQL must be unchanged:\n%s", single.SQL)
	}
	if !strings.Contains(single.SQL, "AgentInstanceId = @") {
		t.Errorf("single-scope traversal lost the equality clamp:\n%s", single.SQL)
	}

	multi, err := buildGraphQuery(testEnt, multiScopeSetForTest(t, "bot.a", "subj.b"), q)
	if err != nil {
		t.Fatalf("multi-scope buildGraphQuery: %v", err)
	}
	if !strings.Contains(multi.SQL, "AgentInstanceId IN UNNEST(@") {
		t.Errorf("multi-scope traversal did not emit the array clamp:\n%s", multi.SQL)
	}
	// Both nodes of the two-element pattern carry their own scope.
	for _, alias := range []string{"n0", "n1"} {
		want := alias + ".AgentInstanceId AS " + alias + "_scope"
		if !strings.Contains(multi.SQL, want) {
			t.Errorf("multi-scope traversal does not project %s:\n%s", want, multi.SQL)
		}
	}
}

// multiScopeSetForTest builds a two-scope set through the admission path.
func multiScopeSetForTest(t *testing.T, ids ...string) ScopeSet {
	t.Helper()
	return admitted(t, ids...)
}

// add-uniform-metadata 7.2/7.3: the generated shape of a metadata predicate, pinned
// so a later edit cannot quietly change where the filter is evaluated.
//
// The predicate sits INSIDE the element's own WHERE, which is what "filter before
// traversal" means mechanically: a non-matching anchor is never expanded, rather
// than expanded and its paths discarded. Moving it to a post-MATCH FILTER would
// still return the right rows and would build every path first, so the difference
// is invisible in results and visible only here.
func TestGraphMetadataPredicateShape(t *testing.T) {
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Metadata: []MetadataFilter{{Key: "session", Value: "s-991"}}},
		Steps: []GraphStepPattern{{
			RelationshipType: "KNOWS",
			Direction:        GraphDirOutgoing,
			Metadata:         []MetadataFilter{{Key: "source", Value: "slack"}},
			Node:             GraphNodePattern{},
		}},
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}

	// The node predicate, correlated to n0 and carrying its own clamp, inside the
	// element's WHERE rather than after the MATCH.
	for _, want := range []string{
		"(n0:GraphNodes WHERE n0.EnterpriseId = @entId AND n0.AgentInstanceId = @agentId AND (SELECT COUNT(1) FROM GraphNodeMeta AS m_n0, UNNEST(@p0) AS f_n0",
		"m_n0.EnterpriseId = @entId AND m_n0.AgentInstanceId = @agentId",
		"m_n0.NodeId = n0.NodeId",
		"e0:GraphEdges WHERE e0.EnterpriseId = @entId AND e0.AgentInstanceId = @agentId AND e0.RelationshipType = @p2",
		"FROM GraphEdgeMeta AS m_e0, UNNEST(@p3) AS f_e0",
		"m_e0.EnterpriseId = @entId AND m_e0.AgentInstanceId = @agentId",
		"m_e0.EdgeId = e0.EdgeId",
	} {
		if !strings.Contains(stmt.SQL, want) {
			t.Errorf("generated GQL missing %q:\n%s", want, stmt.SQL)
		}
	}
	// There is no post-MATCH FILTER: everything narrows in the pattern.
	if strings.Contains(stmt.SQL, "FILTER") {
		t.Errorf("metadata narrowed after the MATCH rather than on the element:\n%s", stmt.SQL)
	}

	// The array and its length come from one place and must agree. A count that
	// exceeded the array admits nothing; a count that fell short admits items
	// matching only SOME of the filters, and that failure is the silent one.
	filters, ok := stmt.Params["p0"].([]metaFilterParam)
	if !ok || len(filters) != 1 || filters[0].Key != "session" || filters[0].Value != "s-991" || filters[0].Op != "EQ" {
		t.Fatalf("node filter array bound wrong: %#v", stmt.Params["p0"])
	}
	if stmt.Params["p1"] != int64(1) {
		t.Errorf("node filter count = %v, want the array's length 1", stmt.Params["p1"])
	}
	if n, ok := stmt.Params["p3"].([]metaFilterParam); !ok || len(n) != 1 || stmt.Params["p4"] != int64(1) {
		t.Errorf("edge filter array/count bound wrong: %#v / %v", stmt.Params["p3"], stmt.Params["p4"])
	}
}

// add-uniform-metadata 9.4: a metadata subquery MUST carry its own clamp, and this
// is the test that proves the guard would notice if it did not.
//
// The finding it encodes was measured on live db0001, not theorized: with a node id
// present in two workspaces and tagged in only one, a subquery that omits
// m.EnterpriseId / m.AgentInstanceId returns the UNTAGGED workspace's node — one
// workspace's metadata selecting another's node. Both candidate predicate forms leak
// identically, so this is a property of the generator.
//
// The element's own clamp survives that mutation, so check 2 of
// TestGraphStmtAlwaysClamped still passes on the damaged statement and only the
// clamp COUNT falls short. That is what is asserted here.
func TestGraphMetadataSubqueryMustCarryItsOwnClamp(t *testing.T) {
	q := &GraphQuery{Start: GraphNodePattern{Metadata: []MetadataFilter{{Key: "session", Value: "s-991"}}}}
	stmt, err := buildGraphQuery(testEnt, testScope, q)
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}

	// As generated: one clamp for the element, one inside its subquery.
	params, bad := scopeClampParams(stmt.SQL)
	if bad != "" {
		t.Fatalf("generated statement has an unrecognized clamp form: %q", bad)
	}
	if len(params) != 2 {
		t.Fatalf("generated statement has %d scope clamps, want 2 (element + subquery):\n%s", len(params), stmt.SQL)
	}

	// Now strip the subquery's clamp, the way a well-meaning simplification would
	// ("the element is already clamped"), and confirm the guard notices.
	damaged := strings.Replace(stmt.SQL,
		"m_n0.EnterpriseId = @entId AND m_n0.AgentInstanceId = @agentId AND ", "", 1)
	if damaged == stmt.SQL {
		t.Fatal("could not strip the subquery clamp; this test no longer matches the generated shape")
	}
	if !strings.Contains(damaged, clampPredicate("n0", testScope)) {
		t.Fatal("stripping the subquery clamp also removed the element clamp; the test proves nothing")
	}
	damagedParams, _ := scopeClampParams(damaged)
	if len(damagedParams) != 1 {
		t.Fatalf("damaged statement has %d scope clamps, want 1 — the count check is what catches this", len(damagedParams))
	}
	if len(damagedParams) >= len(params) {
		t.Error("removing the subquery clamp did not reduce the clamp count, so TestGraphStmtAlwaysClamped's arithmetic would not catch it")
	}
}

// add-uniform-metadata 7.5: a metadata key that spells a clamp column is an ORDINARY
// metadata key. It reaches the subquery as a bound key, matches only nodes carrying
// that literal tag, and does not filter the column — which is the property the two
// separate filter lists exist to guarantee.
func TestGraphMetadataKeyCannotReachAClampColumn(t *testing.T) {
	for _, key := range []string{"AgentInstanceId", "EnterpriseId", "NodeId", "Label"} {
		stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
			Start: GraphNodePattern{Metadata: []MetadataFilter{{Key: key, Value: "hostile"}}},
		})
		if err != nil {
			t.Fatalf("key %q: buildGraphQuery: %v", key, err)
		}
		// The key is DATA: it is bound inside the filter array, never emitted as an
		// identifier. `m_n0.Key = f_n0.Key` is the only place it is compared.
		if strings.Contains(stmt.SQL, "n0."+key+" = @p") {
			t.Errorf("metadata key %q became a column predicate on the element:\n%s", key, stmt.SQL)
		}
		fs, ok := stmt.Params["p0"].([]metaFilterParam)
		if !ok || len(fs) != 1 || fs[0].Key != key {
			t.Fatalf("key %q was not bound into the filter array: %#v", key, stmt.Params["p0"])
		}
		// The clamp is untouched and still bound to the gateway's own parameter.
		if !strings.Contains(stmt.SQL, clampPredicate("n0", testScope)) {
			t.Errorf("key %q disturbed the element clamp:\n%s", key, stmt.SQL)
		}
	}
}

// add-uniform-metadata 7.6: the two filter lists stay separate and each is validated
// by its OWN rule — the column list against its allowlist, the metadata list against
// the key charset. Neither can express the other.
func TestGraphFilterListsAreValidatedSeparately(t *testing.T) {
	// A metadata-style key in the COLUMN list is refused: it is not an allowlisted
	// column, and the allowlist does not fall through to metadata.
	if _, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: "session", Value: "s-991"}}},
	}); err == nil {
		t.Error("a metadata key in the column-filter list was accepted; the allowlist must not fall through to metadata")
	}

	// A column name in the METADATA list is accepted — as a tag name, per
	// TestGraphMetadataKeyCannotReachAClampColumn — but a key violating the metadata
	// charset is refused by the metadata rule, not by the column allowlist.
	for _, bad := range []string{"", "has space", "quote'", "a$b", strings.Repeat("k", 129)} {
		if _, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
			Start: GraphNodePattern{Metadata: []MetadataFilter{{Key: bad, Value: "v"}}},
		}); err == nil {
			t.Errorf("metadata filter key %q was accepted", bad)
		}
	}

	// Both lists on one match, each doing its own job.
	stmt, err := buildGraphQuery(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{
			Filters:  []GraphPropFilter{{Key: "Label", Value: "Person"}},
			Metadata: []MetadataFilter{{Key: "session", Value: "s-991"}},
		},
	})
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	if !strings.Contains(stmt.SQL, "n0.Label = @p0") {
		t.Errorf("the column filter did not become a column predicate:\n%s", stmt.SQL)
	}
	if !strings.Contains(stmt.SQL, "FROM GraphNodeMeta AS m_n0") {
		t.Errorf("the metadata filter did not become a metadata predicate:\n%s", stmt.SQL)
	}
}

// add-uniform-metadata 7.7: a traversal carrying NO metadata filters generates the
// statement it generated before, with ONE deviation, pinned here in full so the
// deviation stays exactly one thing.
//
// THE MATCH PATTERN IS BYTE-IDENTICAL. That is the half 7.7 is really about, and it
// is achievable here in a way it is NOT for the semantic and log sections: those are
// fixed string literals that must carry their filter predicate unconditionally to
// stay inside the static tenancy guard, whereas this statement is generated, so an
// untagged element simply emits no predicate at all.
//
// THE RETURN GAINED `eN_id` PER EDGE, and that comes from task 7.1 rather than from
// filters. "Metadata is returned wherever its item is" cannot hold for edges without
// it: a row can hold several edges and there is nothing else to key an edge's tags
// on. The two tasks conflict for this section and the requirement wins over the
// design's byte-identity goal — the response is a schemaless row map, so a new key
// is additive for every existing caller, whereas an edge whose tags cannot be
// returned would be a requirement not met.
//
// IT LATER GAINED `eN_valid_at` PER EDGE (fix-date-blind-reconcile), on exactly the
// same reasoning and with the same trade accepted: the projection is additive on a
// schemaless row, and the MATCH pattern below is still byte-identical. The deviation
// this test pins is therefore "the RETURN carries more per edge", and the assertions
// that follow are what keep it from becoming anything else.
func TestGraphUntaggedTraversalShape(t *testing.T) {
	q := &GraphQuery{
		Start: GraphNodePattern{Label: "Person", Filters: []GraphPropFilter{{Key: "NodeId", Value: "n-1"}}},
		Steps: []GraphStepPattern{
			{RelationshipType: "KNOWS", Direction: GraphDirOutgoing, Node: GraphNodePattern{Label: "Person"}},
			{RelationshipType: "OWNS", Direction: GraphDirIncoming, Node: GraphNodePattern{}},
		},
		Limit: 10,
	}
	stmt, err := buildGraphQuery(testEnt, testScope, q)
	if err != nil {
		t.Fatalf("buildGraphQuery: %v", err)
	}
	const want = "GRAPH AgentKnowledgeGraph\n" +
		"MATCH (n0:GraphNodes WHERE n0.EnterpriseId = @entId AND n0.AgentInstanceId = @agentId AND n0.Label = @p0 AND n0.NodeId = @p1)" +
		"-[e0:GraphEdges WHERE e0.EnterpriseId = @entId AND e0.AgentInstanceId = @agentId AND e0.RelationshipType = @p2 AND e0.InvalidAt IS NULL AND e0.ExpiredAt IS NULL]->" +
		"(n1:GraphNodes WHERE n1.EnterpriseId = @entId AND n1.AgentInstanceId = @agentId AND n1.Label = @p3)" +
		"<-[e1:GraphEdges WHERE e1.EnterpriseId = @entId AND e1.AgentInstanceId = @agentId AND e1.RelationshipType = @p4 AND e1.InvalidAt IS NULL AND e1.ExpiredAt IS NULL]-" +
		"(n2:GraphNodes WHERE n2.EnterpriseId = @entId AND n2.AgentInstanceId = @agentId)\n" +
		"RETURN n0.NodeId AS n0_id, n0.Label AS n0_label, n0.NodeType AS n0_node_type, e0.EdgeId AS e0_id, e0.RelationshipType AS e0_type, e0.ValidAt AS e0_valid_at, " +
		"n1.NodeId AS n1_id, n1.Label AS n1_label, n1.NodeType AS n1_node_type, e1.EdgeId AS e1_id, e1.RelationshipType AS e1_type, e1.ValidAt AS e1_valid_at, " +
		"n2.NodeId AS n2_id, n2.Label AS n2_label, n2.NodeType AS n2_node_type\n" +
		"LIMIT @lim"
	if stmt.SQL != want {
		t.Errorf("untagged traversal changed shape.\n got: %s\nwant: %s", stmt.SQL, want)
	}
	// The MATCH pattern specifically must be untouched: no element of an untagged
	// traversal may gain a predicate. This is the assertion that would fail if a
	// later change started emitting a metadata subquery unconditionally.
	gotMatch, _, _ := strings.Cut(strings.SplitN(stmt.SQL, "\n", 2)[1], "\nRETURN")
	if strings.Contains(gotMatch, "GraphNodeMeta") || strings.Contains(gotMatch, "GraphEdgeMeta") {
		t.Errorf("untagged traversal emitted a metadata predicate:\n%s", gotMatch)
	}
	// No metadata parameter was allocated either, so the parameter NUMBERING an
	// existing caller's query produces is unchanged too.
	for name, v := range stmt.Params {
		if _, isFilters := v.([]metaFilterParam); isFilters {
			t.Errorf("untagged traversal bound a filter array as @%s", name)
		}
	}
}

// An edge's valid-time start survives the trip from a Spanner row into the
// schemaless GraphRow, and a NULL one omits the key rather than carrying a null
// (fix-date-blind-reconcile).
//
// TESTED AT ROW LEVEL RATHER THAN END TO END, because the emulator has no property
// graph and no traversal can run against it. What is being pinned is the one place
// this projection is unlike every other: it is a TIMESTAMP, and a GraphRow reaches
// the caller through structpb, which carries no time type. A raw decode would fail
// and a wrong rendering would reach the wire unnoticed.
func TestGraphRowRendersEdgeValidTime(t *testing.T) {
	at := time.Date(2023, 5, 20, 12, 17, 30, 500000000, time.UTC)
	row, err := spanner.NewRow(
		[]string{"n0_id", "n0_label", "e0_id", "e0_type", "e0_valid_at", "n1_id", "n1_label"},
		[]any{"n-1", "Person", "e-1", "LIVES_IN", spanner.NullTime{Time: at, Valid: true}, "n-2", "City"},
	)
	if err != nil {
		t.Fatalf("build a row: %v", err)
	}
	got, err := decodeGraphRow(row)
	if err != nil {
		t.Fatalf("decodeGraphRow: %v", err)
	}
	// RFC 3339 in UTC, sub-second precision preserved: the value is compared against
	// a conversation's date, so a rendering that truncated to the second would make
	// two assertions within one second indistinguishable.
	if want := "2023-05-20T12:17:30.5Z"; got["e0_valid_at"] != want {
		t.Errorf("e0_valid_at = %v, want %q", got["e0_valid_at"], want)
	}
	// The string columns beside it are untouched.
	if got["e0_id"] != "e-1" || got["e0_type"] != "LIVES_IN" || got["n1_label"] != "City" {
		t.Errorf("a string column decoded wrong: %#v", got)
	}

	// A NULL start OMITS the key. Absent is how "no valid-time start recorded" is
	// reported, matching an element with no metadata, and it is what a reader turns
	// back into "valid since the beginning of time".
	nullRow, err := spanner.NewRow(
		[]string{"e0_id", "e0_type", "e0_valid_at"},
		[]any{"e-1", "LIVES_IN", spanner.NullTime{}},
	)
	if err != nil {
		t.Fatalf("build a null row: %v", err)
	}
	got, err = decodeGraphRow(nullRow)
	if err != nil {
		t.Fatalf("decodeGraphRow (null): %v", err)
	}
	if _, present := got["e0_valid_at"]; present {
		t.Errorf("a NULL valid-time start carried a key: %#v", got)
	}
	if got["e0_id"] != "e-1" {
		t.Errorf("the edge id did not survive beside a NULL timestamp: %#v", got)
	}
}

// TestGraphStmtRejectionKeepsItsReason verifies a rejected graph query still
// classifies as ErrInvalidGraphQuery AND carries the builder's reason, which a
// "%w: %v" wrap lost: the service could only say "invalid graph query", not which
// key was refused or which keys are allowed.
func TestGraphStmtRejectionKeepsItsReason(t *testing.T) {
	_, err := graphStmtFor(testEnt, testScope, &GraphQuery{
		Start: GraphNodePattern{Filters: []GraphPropFilter{{Key: "Foo", Value: "v"}}},
	}, queryClamp{})
	if !errors.Is(err, ErrInvalidGraphQuery) {
		t.Fatalf("error = %v, want it to classify as ErrInvalidGraphQuery", err)
	}
	var gqe *GraphQueryError
	if !errors.As(err, &gqe) || gqe.Reason == nil {
		t.Fatalf("error = %v, want a GraphQueryError carrying the reason", err)
	}
	// The allowlist is spelled from the map, so every admitted key is named.
	for _, want := range []string{`"Foo"`, "Label", "NodeId", "NodeType"} {
		if !strings.Contains(gqe.Reason.Error(), want) {
			t.Errorf("reason = %q, want it to mention %s", gqe.Reason, want)
		}
	}
}
