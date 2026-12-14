package agentstore

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"cloud.google.com/go/spanner"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
)

// This file is a DIAGNOSTIC surface, reachable only from operator tooling
// (`jennah dp-smoke --explain-metadata`). Nothing on a request path calls it.
//
// It exists to answer a question the timings alone cannot: WHY a metadata-filtered
// read costs what it costs, and specifically whether the plan scans the parent and
// probes the metadata child per item, or drives the query from the child. That
// distinction decides whether the interleaved `(EnterpriseId, AgentInstanceId, Key,
// Value)` index add-uniform-metadata leaves open would be used at all — an index the
// plan never picks is pure write amplification.

// ExplainedStatement is one statement's plan, alongside the SQL it belongs to.
type ExplainedStatement struct {
	// Section is the query section the statement serves ("semantic", "graph", "log").
	Section string
	SQL     string
	Plan    *sppb.QueryPlan
}

// ExplainQuery returns the query plan for every statement the given MemoryQuery would
// execute, WITHOUT executing any of them (Spanner's PLAN-only analyze mode).
//
// It selects its statements through the SAME semanticStmtFor / logStmtFor /
// graphStmtFor helpers QueryMemory uses, which is the whole reason those exist as
// functions. A plan for a re-derived lookalike statement would read as authoritative
// and be about a query nobody runs, which is worse than having no plan.
//
// All sections are analyzed in ONE read-only transaction, so a multi-section query is
// explained as one coherent set. The clamp is the caller's resolved scope set exactly
// as a real read would apply it: this is a diagnostic, not an escape hatch, and it can
// no more reach outside the slice than QueryMemory can.
func (s *Store) ExplainQuery(ctx context.Context, dbPath, entID string, sc ScopeSet, q *MemoryQuery) ([]ExplainedStatement, error) {
	if sc.Empty() {
		return nil, ErrNoScope
	}
	multi := sc.Len() > 1
	dp, err := s.dp(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("data-plane client for %s: %w", dbPath, err)
	}
	txn := dp.ReadOnlyTransaction()
	defer txn.Close()

	qc := resolveQueryClamp(ctx)
	var out []ExplainedStatement

	analyze := func(section string, stmt spanner.Statement) error {
		plan, err := txn.AnalyzeQuery(ctx, stmt)
		if err != nil {
			return fmt.Errorf("analyze %s: %w", section, err)
		}
		out = append(out, ExplainedStatement{Section: section, SQL: stmt.SQL, Plan: plan})
		return nil
	}

	if q.Semantic != nil {
		// Refused on the same terms the real query refuses it, and for the same
		// reason it is refused there: explaining a statement the product would never
		// execute is worse than explaining nothing.
		if err := validateSemanticSection(q.Semantic); err != nil {
			return nil, err
		}
		// The query vector is resolved the same way the real query resolves it, which
		// for a query-text section means one embedding call. That is the cost of
		// explaining the statement the product actually runs rather than a lookalike
		// built from a placeholder vector, and it is the whole reason these builders
		// were extracted in the first place (see the note above).
		queryVec, err := resolveSemanticQueryVector(ctx, txn, q.Semantic, multi)
		if err != nil {
			return nil, err
		}
		stmt, err := semanticStmtFor(entID, sc, q.Semantic, qc, multi, queryVec)
		if err != nil {
			return nil, err
		}
		if err := analyze("semantic", stmt); err != nil {
			return nil, err
		}
	}
	if q.Graph != nil {
		stmt, err := graphStmtFor(entID, sc, q.Graph, qc)
		if err != nil {
			return nil, err
		}
		if err := analyze("graph", stmt); err != nil {
			return nil, err
		}
	}
	if q.Log != nil {
		stmt, err := logStmtFor(entID, sc, q.Log, qc, multi)
		if err != nil {
			return nil, err
		}
		if err := analyze("log", stmt); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FormatQueryPlan renders a plan as an indented tree, one line per relational node.
//
// SCALAR nodes are omitted. There are many of them (every bound parameter and every
// comparison is one), they nest arbitrarily deep, and none of them answers the
// question this rendering exists for — which is the SHAPE of the relational plan and
// what each scan touches.
//
// Each line carries the node's display name, the scan's target when it has one, and
// whether that scan is FULL. `Full scan: true` against a metadata child is the
// signal that the predicate is not being served by a key lookup.
func FormatQueryPlan(plan *sppb.QueryPlan) string {
	if plan == nil || len(plan.GetPlanNodes()) == 0 {
		return "  (no plan returned)"
	}
	nodes := plan.GetPlanNodes()
	byIndex := make(map[int32]*sppb.PlanNode, len(nodes))
	for _, n := range nodes {
		byIndex[n.GetIndex()] = n
	}

	var b strings.Builder
	// Cycles are not expected in a plan, but a malformed one must not hang an
	// operator tool that is being run precisely because something is odd.
	seen := map[int32]bool{}
	var walk func(idx int32, depth int)
	walk = func(idx int32, depth int) {
		n := byIndex[idx]
		if n == nil || seen[idx] {
			return
		}
		seen[idx] = true
		if n.GetKind() != sppb.PlanNode_RELATIONAL {
			return
		}
		fmt.Fprintf(&b, "  %s%s", strings.Repeat("  ", depth), n.GetDisplayName())
		if md := n.GetMetadata().AsMap(); len(md) > 0 {
			var parts []string
			for _, k := range []string{"scan_type", "scan_target", "Full scan", "iterator_type"} {
				if v, ok := md[k]; ok {
					parts = append(parts, fmt.Sprintf("%s=%v", k, v))
				}
			}
			if len(parts) > 0 {
				fmt.Fprintf(&b, " [%s]", strings.Join(parts, " "))
			}
		}
		b.WriteString("\n")
		for _, cl := range n.GetChildLinks() {
			walk(cl.GetChildIndex(), depth+1)
		}
	}
	walk(0, 0)

	// Spanner's own index recommendation, when it has one. This is the most direct
	// answer available to "would an index help", and it is worth more than any
	// inference drawn from the tree above.
	if adv := plan.GetQueryAdvice().GetIndexAdvice(); len(adv) > 0 {
		b.WriteString("  INDEX ADVICE from Spanner:\n")
		for _, a := range adv {
			for _, ddl := range a.GetDdl() {
				fmt.Fprintf(&b, "    %s\n", ddl)
			}
		}
	} else {
		b.WriteString("  (Spanner offered no index recommendation for this statement)\n")
	}
	return b.String()
}

// ScanTargets reports every table or index the plan scans, with whether the scan is
// full, sorted for a stable diff between runs.
//
// It is the one-line summary the tree is too verbose to be: for the question at hand,
// "does this statement full-scan AgentExecutionLogs and probe AgentExecutionLogMeta,
// or does it scan the metadata child" is the whole answer.
func ScanTargets(plan *sppb.QueryPlan) []string {
	if plan == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, n := range plan.GetPlanNodes() {
		if n.GetKind() != sppb.PlanNode_RELATIONAL {
			continue
		}
		md := n.GetMetadata().AsMap()
		target, _ := md["scan_target"].(string)
		if target == "" {
			continue
		}
		kind, _ := md["scan_type"].(string)
		full := ""
		if v, ok := md["Full scan"]; ok && fmt.Sprintf("%v", v) == "true" {
			full = " FULL"
		}
		seen[fmt.Sprintf("%s (%s)%s", target, kind, full)] = true
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
