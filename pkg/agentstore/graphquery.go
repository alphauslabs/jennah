package agentstore

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/spanner"
)

// ErrInvalidGraphQuery wraps a rejected structured graph query (unknown filter
// key, malformed identifier). The service maps it to InvalidArgument. Rejecting
// is mandatory: the builder never emits an unclamped or interpolated query.
var ErrInvalidGraphQuery = errors.New("invalid graph query")

// GraphQueryError is a rejected graph query that keeps the builder's reason.
// errors.Is(err, ErrInvalidGraphQuery) holds for it, so a caller that only needs
// the classification is unchanged; a caller reporting the rejection reads Reason.
//
// It exists because a "%w: %v" wrap keeps the reason only as TEXT behind the
// sentinel: errors.Unwrap of it is the bare sentinel, so the service reported
// "invalid graph query" and a caller who named a disallowed filter key was not
// told which key, or which ones are allowed.
type GraphQueryError struct {
	Reason error
}

func (e *GraphQueryError) Error() string {
	return ErrInvalidGraphQuery.Error() + ": " + e.Reason.Error()
}

func (e *GraphQueryError) Unwrap() []error { return []error{ErrInvalidGraphQuery, e.Reason} }

// This file is the STRUCTURED graph-query builder — the tenant-clamped GQL
// section of the unified memory transport (add-agent-platform task 7.3). It is
// security-critical: the (EnterpriseId, AgentInstanceId) clamp it emits is the
// sole boundary that keeps one agent's graph traversal from reading another
// tenant's or scope's nodes and edges. The scope half is bound from the resolved
// scope set (scope.go) in one of exactly two forms.
//
// The design is "structural injection, not trust": callers NEVER supply GQL
// text. They describe a traversal with the typed GraphQuery below, and this
// builder generates the entire GQL statement, splicing the clamp onto EVERY
// node and edge element it emits. Because the clamp is per-element (inside each
// element's own WHERE), it holds regardless of how many hops the pattern has —
// there is no clause-scope reasoning to get wrong. All caller VALUES bind as
// query parameters; the only caller-supplied IDENTIFIERS (property-filter keys)
// are validated against a strict allowlist, and the graph name, element labels,
// and element aliases are gateway-owned constants/derived — never caller data.
//
// GUARD EXEMPTION: buildGraphQuery assembles SQL text (a builder cannot be a
// single string literal), so this whole file is deliberately SKIPPED by the
// static literal scan in tenancy_guard_test.go (by filename, explicitly). Its
// equivalent guarantee is enforced dynamically and adversarially by
// TestGraphStmtAlwaysClamped instead. Keep that test the source of truth for
// this file's tenancy safety.

// --- Input types (service maps proto -> these) ---

// GraphDirection is a hop's direction relative to the current node.
type GraphDirection uint8

const (
	GraphDirOutgoing GraphDirection = iota // (current)-[edge]->(next)
	GraphDirIncoming                       // (current)<-[edge]-(next)
	GraphDirAny                            // (current)-[edge]-(next), either way
)

// GraphPropFilter is one property equality predicate on a node. Key is a
// property name (validated against nodeFilterKeys); Value binds as a parameter.
type GraphPropFilter struct {
	Key   string
	Value any
}

// GraphNodePattern constrains a node in the traversal. Label (when non-empty)
// filters the node's semantic Label; Filters are additional equality
// predicates. The (EnterpriseId, AgentInstanceId) clamp is always added by the
// builder and is not expressible here.
type GraphNodePattern struct {
	Label   string
	Filters []GraphPropFilter
	// Metadata narrows the node by its caller-supplied tags (add-uniform-metadata),
	// using the same filter grammar and the same operator semantics the semantic and
	// log sections use.
	//
	// IT IS A SECOND LIST, SEPARATE FROM Filters, AND THE TWO NEVER MERGE. Filters
	// names first-class COLUMNS and is allowlisted (nodeFilterKeys) precisely so a
	// caller cannot filter on a clamp column. If one list served both, resolving a
	// key would mean asking "is this a column name?" — which hands a caller-chosen
	// string the power to decide which branch it takes, and makes a metadata key
	// named AgentInstanceId a question rather than an answer. Worse ergonomics, and
	// the right trade: which list a key is in is decided by the caller's structure,
	// never by a name collision.
	Metadata []MetadataFilter
}

// GraphStepPattern is a single hop to an adjacent node.
type GraphStepPattern struct {
	RelationshipType string // optional equality filter on the edge's RelationshipType
	Direction        GraphDirection
	Node             GraphNodePattern // the node reached by this hop
	// Metadata narrows the EDGE this hop traverses by its tags, on the same terms as
	// GraphNodePattern.Metadata. Tags on the node this hop REACHES are Node.Metadata.
	Metadata []MetadataFilter
}

// GraphQuery is a structured traversal: an anchor node set plus zero or more
// single-hop steps. Limit <= 0 uses graphDefaultLimit.
type GraphQuery struct {
	Start GraphNodePattern
	Steps []GraphStepPattern
	Limit int32
	// Bi-temporal validity filter (add-temporal-graph), injected onto EVERY edge
	// element. Zero AsOfValid => default "currently-held edges only"
	// (InvalidAt IS NULL AND ExpiredAt IS NULL). A non-zero AsOfValid switches to
	// valid-time interval containment (edges whose valid-time window contains it);
	// a non-zero AsOfTx additionally constrains transaction-time ("as known at").
	// Bound as @asOfValid/@asOfTx, never interpolated. Deliberately decoupled from
	// MemoryQuery.AsOf (the physical Spanner read timestamp) so valid-time
	// time-travel is not capped by Spanner's version-retention window.
	AsOfValid time.Time
	AsOfTx    time.Time
}

// GraphRow is one result row, keyed by the builder-assigned binding names
// (e.g. "n0_id", "n0_label", "e0_type").
type GraphRow = map[string]any

// graphValidAtSuffix names the row key carrying an edge's valid-time start, under
// the edge's own binding alias ("e0_valid_at" beside "e0_id"). Shared by the
// builder that projects it and the reader that decodes it, so the two cannot
// drift into disagreeing about the name.
const graphValidAtSuffix = "_valid_at"

// graphNodeTypeSuffix names the row key carrying a node's entity CLASS, under the
// node's own binding alias ("n0_node_type" beside "n0_id") (add-memory-ontology).
//
// IT IS NOT "_type", and that is not a stylistic choice. The row consumer tells a
// node binding from an edge binding by whether `<alias>_type` is present (see
// memory.go): an edge carries `<alias>_id` and `<alias>_type`, a node carries
// `<alias>_id` and `<alias>_label`. Naming the class "_type" would make every
// classified node decode as an edge, which is a silent, total corruption of a
// traversal response rather than an error anyone would see.
const graphNodeTypeSuffix = "_node_type"

const (
	graphName         = "AgentKnowledgeGraph"
	nodeLabel         = "GraphNodes"
	edgeLabel         = "GraphEdges"
	graphDefaultLimit = 50
	// graphMaxLimit is a backstop, not the operative ceiling: the caller's limit is
	// already bounded by their tier's MaxQueryResults before it reaches this builder
	// (see queryClamp.limit in memory.go). It is pinned to the same absolute
	// backstop every query section uses so a traversal can never be built unbounded.
	graphMaxLimit = queryHardMaxLimit
)

// nodeFilterKeys is the allowlist of node properties a caller may filter on. It
// is deliberately limited to first-class columns so no JSON path or arbitrary
// identifier is ever interpolated; EnterpriseId/AgentInstanceId are excluded on
// purpose — the clamp owns them and a caller must not touch them. (Arbitrary
// JSON-property filtering is a documented future extension.)
// NodeType joined with add-memory-ontology, and it is admitted on the same terms as
// the other two: a first-class column, matched by a bound parameter. It is what
// makes "every node of this class" expressible without enumerating nodes by name.
//
// It is NOT validated against the scope's declared vocabulary, deliberately. A class
// is assign-once and a vocabulary is replaceable, so a scope legitimately holds
// classes its current vocabulary no longer declares (written before it existed, or
// left behind when it was edited). Validating the filter would mean a tenant who
// edits an ontology loses the ability to query their own history.
var nodeFilterKeys = map[string]bool{"NodeId": true, "Label": true, "NodeType": true}

// allowedNodeFilterKeys spells the allowlist for a refusal, derived from the map
// so the message cannot drift from it (it once listed two keys after NodeType was
// admitted). Sorted, so the message is stable.
func allowedNodeFilterKeys() string {
	keys := make([]string, 0, len(nodeFilterKeys))
	for k := range nodeFilterKeys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ", ")
}

// safeIdentRe additionally defends the allowlist lookup: even an allowlisted key
// must be a bare identifier before it is placed in query text.
var safeIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// clampPredicate is the mandatory per-element tenant+scope clamp for the element
// bound to alias. entId/agentId are bound parameters; alias is a gateway-
// generated identifier (nN/eN), never caller data.
//
// The scope half takes one of EXACTLY TWO forms, chosen by the cardinality of the
// resolved scope set: equality against a single bound parameter, or membership in
// a single bound array. There is no third form, and TestGraphStmtAlwaysClamped
// fails any element that carries one. A single-scope traversal (every traversal
// until the multi-scope query lands) emits the byte-identical equality it always
// has. (AgentInstanceId holds a SCOPE id; see scope.go for the naming debt.)
func clampPredicate(alias string, sc ScopeSet) string {
	scope := alias + ".AgentInstanceId = @agentId"
	if sc.Len() > 1 {
		scope = alias + ".AgentInstanceId IN UNNEST(@agentId)"
	}
	return alias + ".EnterpriseId = @entId AND " + scope
}

// metadataPredicate returns the element predicate that admits only items carrying
// EVERY supplied tag, for the element bound to alias against its own metadata child
// (table/idCol). filtersParam and countParam are the bound-parameter names of the
// filter array and its length.
//
// SHAPE, AND WHY THIS ONE. The metadata child is not in the property graph, so GQL's
// braced `EXISTS { ... }` cannot reach it — that form takes a GRAPH PATTERN, and
// `EXISTS { SELECT ... }` is a syntax error in an element WHERE, in a post-MATCH
// FILTER, and on a traversal's start element alike. The predicate has to be an
// ordinary correlated SQL subquery, and this is the shape verified on live db0001
// (see the change's tasks.md group 1). Plain `EXISTS(SELECT ...)` is also accepted
// but expresses only ONE filter, so the count-equals-filter-count form is the
// general one.
//
// It reads slightly differently from the semantic and log sections' predicate — a
// join against UNNEST rather than a COUNT over UNNEST with a nested EXISTS — and
// deliberately so: THIS is the text the spike ran against real Spanner Graph, and
// the two forms are equivalent because `Key` is in the metadata table's primary key,
// so an (item, key) pair has at most one row and the join cannot double-count. The
// operator CASE is character-identical to the other sections', which is where drift
// would actually hurt.
//
// THE SUBQUERY CARRIES ITS OWN CLAMP, AND THAT IS NOT BELT-AND-BRACES. The element's
// (EnterpriseId, AgentInstanceId) predicate does NOT extend into it: measured on live
// db0001, a subquery missing those two predicates matches on ANOTHER WORKSPACE'S
// metadata rows and returns a node its own workspace never tagged. Both candidate
// predicate forms leak identically, so this is a property of the generator, not of
// the shape. Do not remove either line.
func metadataPredicate(alias, table, idCol, filtersParam, countParam string) string {
	// Per-element subquery aliases so several tagged elements in one statement can
	// never shadow each other's correlation names.
	m, f := "m_"+alias, "f_"+alias
	return "(SELECT COUNT(1) FROM " + table + " AS " + m + ", UNNEST(@" + filtersParam + ") AS " + f +
		" WHERE " + m + ".EnterpriseId = @entId AND " + m + ".AgentInstanceId = @agentId" +
		" AND " + m + "." + idCol + " = " + alias + "." + idCol +
		" AND " + m + ".Key = " + f + ".Key" +
		" AND CASE " + f + ".Op" +
		" WHEN 'EQ' THEN " + m + ".Value = " + f + ".Value" +
		" WHEN 'LT' THEN " + m + ".Value < " + f + ".Value" +
		" WHEN 'LTE' THEN " + m + ".Value <= " + f + ".Value" +
		" WHEN 'GT' THEN " + m + ".Value > " + f + ".Value" +
		" WHEN 'GTE' THEN " + m + ".Value >= " + f + ".Value" +
		" END) = @" + countParam
}

// buildGraphQuery generates the clamped GQL statement for q under entID and the
// resolved scope set. Every emitted element carries clampPredicate; every caller
// value is a bound parameter. It errors (InvalidArgument-worthy) on an unknown
// filter key or a malformed identifier rather than emitting an unclamped or
// interpolated query.
func buildGraphQuery(entID string, sc ScopeSet, q *GraphQuery) (spanner.Statement, error) {
	if q == nil {
		return spanner.Statement{}, fmt.Errorf("graph query is nil")
	}
	// An empty scope set would emit a clamp bound to nothing. Refuse before any
	// text is generated: an empty result must never stand in for an authorization
	// outcome.
	if sc.Empty() {
		return spanner.Statement{}, ErrNoScope
	}

	// Metadata filters over SEVERAL scopes are refused, for the same reason the
	// semantic and log sections refuse them and with the same error. The predicate
	// correlates a metadata child to its element, and node/edge ids are unique within
	// a scope and not across them, so clamping the child to the same SET would let
	// one scope's tag admit another scope's identically-named node. The correlated
	// clamp that would be right (`m.AgentInstanceId = n0.AgentInstanceId`) is a THIRD
	// clamp form, and TestGraphStmtAlwaysClamped exists to make a third form
	// impossible. Filtering within one scope is unaffected.
	if sc.Len() > 1 && graphHasMetadataFilters(q) {
		return spanner.Statement{}, ErrMultiScopeFilters
	}

	params := map[string]any{"entId": entID, "agentId": sc.clamp()}
	// pn allocates the next bound-parameter name for a caller value. Names are
	// gateway-generated (p0, p1, ...), so a caller value only ever reaches the
	// query as @pN, never as text.
	pi := 0
	pn := func(v any) string {
		name := "p" + strconv.Itoa(pi)
		pi++
		params[name] = v
		return name
	}
	// bindMetadata binds one element's filter list plus its length and returns the
	// element predicate. The array and the count come from the SAME slice in one
	// place, so they cannot disagree — a count that exceeded the array would admit
	// nothing and a count that fell short would admit items matching only some of
	// the filters, and the second failure is the silent one.
	bindMetadata := func(alias, table, idCol string, filters []MetadataFilter) string {
		fp := pn(toFilterParams(filters))
		cp := pn(int64(len(filters)))
		return metadataPredicate(alias, table, idCol, fp, cp)
	}

	// Bi-temporal validity (add-temporal-graph). The asOf bounds are bound ONCE
	// (fixed names, not per-element) and referenced by every edge element, exactly
	// like the tenant/agent clamp — so the validity filter cannot be omitted from
	// any hop. Nodes carry no validity in this change (node lifecycle is tied to
	// workspace destruction), so the predicate applies to edge elements only.
	useAsOf := !q.AsOfValid.IsZero()
	useAsOfTx := useAsOf && !q.AsOfTx.IsZero()
	if useAsOf {
		params["asOfValid"] = q.AsOfValid
	}
	if useAsOfTx {
		params["asOfTx"] = q.AsOfTx
	}
	// edgeValidity returns the validity predicate(s) for edge alias. Default (no
	// asOf) = currently-held only. With asOf = valid-time interval containment
	// (and, if AsOfTx set, transaction-time containment too).
	edgeValidity := func(alias string) []string {
		if !useAsOf {
			return []string{alias + ".InvalidAt IS NULL", alias + ".ExpiredAt IS NULL"}
		}
		ps := []string{
			alias + ".ValidAt <= @asOfValid",
			"(" + alias + ".InvalidAt IS NULL OR " + alias + ".InvalidAt > @asOfValid)",
		}
		if useAsOfTx {
			ps = append(ps,
				alias+".CreatedAt <= @asOfTx",
				"("+alias+".ExpiredAt IS NULL OR "+alias+".ExpiredAt > @asOfTx)")
		}
		return ps
	}

	var pattern strings.Builder
	var returns []string

	// element writes one node/edge element: its label, the mandatory clamp, and
	// any caller filters (as bound params). alias is gateway-generated.
	writeNode := func(alias string, np GraphNodePattern) error {
		preds := []string{clampPredicate(alias, sc)}
		if np.Label != "" {
			preds = append(preds, alias+".Label = @"+pn(np.Label))
		}
		for _, f := range np.Filters {
			if !safeIdentRe.MatchString(f.Key) || !nodeFilterKeys[f.Key] {
				return fmt.Errorf("unsupported node filter key %q (allowed: %s)", f.Key, allowedNodeFilterKeys())
			}
			preds = append(preds, alias+"."+f.Key+" = @"+pn(f.Value))
		}
		// Metadata filters, validated by their OWN rule (the key charset) rather than
		// by nodeFilterKeys. A key that happens to spell a column name is an ordinary
		// metadata key here and matches only nodes carrying that literal tag — it
		// cannot reach the column, because the column is not what this predicate reads.
		//
		// Emitted into the ELEMENT's WHERE, which is what makes the filter narrow the
		// anchor BEFORE the traversal expands from it: a non-matching node never
		// produces a path to be discarded later.
		if len(np.Metadata) > 0 {
			for _, f := range np.Metadata {
				if !ValidMetadataKey(f.Key) {
					return fmt.Errorf("invalid node metadata filter key %q", f.Key)
				}
			}
			preds = append(preds, bindMetadata(alias, "GraphNodeMeta", "NodeId", np.Metadata))
		}
		pattern.WriteString("(" + alias + ":" + nodeLabel + " WHERE " + strings.Join(preds, " AND ") + ")")
		// The class rides on every returned node, unconditionally, because a node
		// carrying one must report it "wherever the node is returned" and a caller
		// must not need a second query to learn what an entity is a kind of. An
		// unclassified node projects NULL here, which the row renderer omits, so a
		// scope that has never declared a vocabulary sees the response it always saw.
		returns = append(returns,
			alias+".NodeId AS "+alias+"_id",
			alias+".Label AS "+alias+"_label",
			alias+".NodeType AS "+alias+graphNodeTypeSuffix)
		// Per-element scope provenance, and ONLY when the query spans several scopes.
		// Node ids are unique within a scope and not across them, so a multi-scope
		// traversal that returned bare ids could not say which scope a path lies in;
		// a single-scope traversal can, because there is only one, and its generated
		// GQL stays byte-identical to what TestGraphQueryShape pins.
		//
		// It is returned PER ELEMENT rather than once per row because that is what
		// makes "no path crosses scopes" checkable from the response itself: the
		// schema already forbids a crossing (an edge's endpoints are keyed by
		// (EnterpriseId, AgentInstanceId, NodeId), so they resolve in one slice), and
		// this is what lets a caller see it rather than take it on trust.
		if sc.Len() > 1 {
			returns = append(returns, alias+".AgentInstanceId AS "+alias+"_scope")
		}
		return nil
	}
	writeEdge := func(alias string, st GraphStepPattern) error {
		preds := []string{clampPredicate(alias, sc)}
		if st.RelationshipType != "" {
			preds = append(preds, alias+".RelationshipType = @"+pn(st.RelationshipType))
		}
		preds = append(preds, edgeValidity(alias)...)
		// Edge metadata, on the same terms as a node's and in the same place: the hop
		// is not taken from a non-matching edge rather than taken and thrown away.
		if len(st.Metadata) > 0 {
			for _, f := range st.Metadata {
				if !ValidMetadataKey(f.Key) {
					return fmt.Errorf("invalid edge metadata filter key %q", f.Key)
				}
			}
			preds = append(preds, bindMetadata(alias, "GraphEdgeMeta", "EdgeId", st.Metadata))
		}
		body := "[" + alias + ":" + edgeLabel + " WHERE " + strings.Join(preds, " AND ") + "]"
		switch st.Direction {
		case GraphDirIncoming:
			pattern.WriteString("<-" + body + "-")
		case GraphDirAny:
			pattern.WriteString("-" + body + "-")
		default: // GraphDirOutgoing
			pattern.WriteString("-" + body + "->")
		}
		// The edge's OWN id is returned as well as its relationship type
		// (add-uniform-metadata). It is needed so the edge's metadata can be attached
		// to the row it belongs to — a row can hold several edges, and without the id
		// there is nothing to key an edge's tags on. It is also the only way a caller
		// could name a returned edge afterwards (to supersede it, say), which the
		// traversal could not do before.
		//
		// This is the ONE way a traversal's generated text is not what it was before
		// this change, and it is forced: "metadata is returned wherever its item is"
		// cannot hold for edges otherwise. The MATCH pattern of an untagged traversal
		// is untouched, and the response is a schemaless row map, so a new key is
		// additive for every existing caller. See TestGraphUntaggedTraversalShape.
		//
		// The edge's VALID-TIME START is returned beside them (fix-date-blind-reconcile),
		// on the same terms and for a concrete caller: memory formation compares when a
		// recalled relationship became valid against when the contradicting statement was
		// made, and it may only reach the data plane through this ordinary clamped
		// traversal. Additive in the same way the id was, and it is the ONE projected
		// column that is not a string; see readGraph for how a row carries it.
		returns = append(returns,
			alias+".EdgeId AS "+alias+"_id",
			alias+".RelationshipType AS "+alias+"_type",
			alias+".ValidAt AS "+alias+graphValidAtSuffix)
		return nil
	}

	if err := writeNode("n0", q.Start); err != nil {
		return spanner.Statement{}, err
	}
	for i, st := range q.Steps {
		if err := writeEdge("e"+strconv.Itoa(i), st); err != nil {
			return spanner.Statement{}, err
		}
		if err := writeNode("n"+strconv.Itoa(i+1), st.Node); err != nil {
			return spanner.Statement{}, err
		}
	}

	lim := int64(q.Limit)
	switch {
	case lim <= 0:
		lim = graphDefaultLimit
	case lim > graphMaxLimit:
		lim = graphMaxLimit
	}
	params["lim"] = lim

	sql := "GRAPH " + graphName +
		"\nMATCH " + pattern.String() +
		"\nRETURN " + strings.Join(returns, ", ") +
		"\nLIMIT @lim"

	return spanner.Statement{SQL: sql, Params: params}, nil
}

// graphHasMetadataFilters reports whether any element of the traversal carries a
// metadata filter. Used only to decide the multi-scope refusal, ahead of generating
// any text — an unsupported combination must be refused, never answered from a
// statement that was built and then found wanting.
func graphHasMetadataFilters(q *GraphQuery) bool {
	if len(q.Start.Metadata) > 0 {
		return true
	}
	for _, st := range q.Steps {
		if len(st.Metadata) > 0 || len(st.Node.Metadata) > 0 {
			return true
		}
	}
	return false
}
