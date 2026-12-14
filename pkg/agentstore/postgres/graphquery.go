package postgres

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/alphauslabs/jennah/pkg/agentstore"
)

// sqlStatement is a parameterized PostgreSQL statement built by the graph
// compiler. All caller-supplied values travel in Args; SQL contains only
// gateway-owned identifiers, aliases, and $N parameter placeholders.
type sqlStatement struct {
	SQL  string
	Args []any
}

// graphClampPredicate returns the mandatory per-element enterprise and scope
// clamp for alias. $1 is always entID; $2 is always the resolved scope clamp
// (single string for 1 scope, []string for >1 scopes).
func graphClampPredicate(alias string, sc agentstore.ScopeSet) string {
	if sc.Len() > 1 {
		return alias + ".enterprise_id = $1 AND " + alias + ".agent_instance_id = ANY($2::text[])"
	}
	return alias + ".enterprise_id = $1 AND " + alias + ".agent_instance_id = $2"
}

// graphNodeFilterColumn maps an allowlisted caller filter key to its fixed
// PostgreSQL column identifier. No caller string ever enters SQL text.
func graphNodeFilterColumn(key string) (string, bool) {
	if !agentstore.IsAllowedNodeFilterKey(key) {
		return "", false
	}
	switch key {
	case "NodeId":
		return "node_id", true
	case "Label":
		return "label", true
	case "NodeType":
		return "node_type", true
	default:
		return "", false
	}
}

func splitMetadataFilters(filters []agentstore.MetadataFilter) (keys, vals, ops []string) {
	keys = make([]string, 0, len(filters))
	vals = make([]string, 0, len(filters))
	ops = make([]string, 0, len(filters))
	for _, f := range filters {
		keys = append(keys, f.Key)
		vals = append(vals, f.Value)
		ops = append(ops, agentstore.MetadataOpToken(f.Op))
	}
	return keys, vals, ops
}

// graphMetadataPredicate builds a correlated metadata count predicate with its
// own explicit (enterprise_id, agent_instance_id) clamp.
func graphMetadataPredicate(alias, table, idCol, keysP, valsP, opsP, countP string) string {
	m, f := "m_"+alias, "f_"+alias
	return "(SELECT COUNT(1) FROM " + table + " AS " + m +
		", unnest(" + keysP + "::text[], " + valsP + "::text[], " + opsP + "::text[]) AS " + f + "(k, v, op)" +
		" WHERE " + m + ".enterprise_id = $1 AND " + m + ".agent_instance_id = $2" +
		" AND " + m + "." + idCol + " = " + alias + "." + idCol +
		" AND " + m + ".key = " + f + ".k" +
		" AND CASE " + f + ".op" +
		" WHEN 'EQ' THEN " + m + ".value = " + f + ".v" +
		" WHEN 'LT' THEN " + m + ".value COLLATE \"C\" < " + f + ".v COLLATE \"C\"" +
		" WHEN 'LTE' THEN " + m + ".value COLLATE \"C\" <= " + f + ".v COLLATE \"C\"" +
		" WHEN 'GT' THEN " + m + ".value COLLATE \"C\" > " + f + ".v COLLATE \"C\"" +
		" WHEN 'GTE' THEN " + m + ".value COLLATE \"C\" >= " + f + ".v COLLATE \"C\"" +
		" END) = " + countP
}

// buildGraphQuery compiles a structured GraphQuery into a single parameterized
// PostgreSQL SELECT joining graph_nodes and graph_edges. Every node, edge, and
// metadata subquery carries an explicit tenant and scope clamp.
func buildGraphQuery(entID string, sc agentstore.ScopeSet, q *agentstore.GraphQuery) (sqlStatement, error) {
	if q == nil {
		return sqlStatement{}, fmt.Errorf("graph query is nil")
	}
	if sc.Empty() {
		return sqlStatement{}, agentstore.ErrNoScope
	}
	if sc.Len() > 1 && agentstore.GraphHasMetadataFilters(q) {
		return sqlStatement{}, agentstore.ErrMultiScopeFilters
	}

	var scopeArg any
	if sc.Len() == 1 {
		scopeArg = sc.IDs()[0]
	} else {
		scopeArg = sc.IDs()
	}

	args := []any{entID, scopeArg}
	bind := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	bindMetadata := func(alias, table, idCol string, filters []agentstore.MetadataFilter) string {
		keys, vals, ops := splitMetadataFilters(filters)
		kp := bind(keys)
		vp := bind(vals)
		op := bind(ops)
		cp := bind(int64(len(filters)))
		return graphMetadataPredicate(alias, table, idCol, kp, vp, op, cp)
	}

	useAsOf := !q.AsOfValid.IsZero()
	useAsOfTx := useAsOf && !q.AsOfTx.IsZero()
	var asOfValidP, asOfTxP string
	if useAsOf {
		asOfValidP = bind(q.AsOfValid)
	}
	if useAsOfTx {
		asOfTxP = bind(q.AsOfTx)
	}

	edgeValidity := func(alias string) []string {
		if !useAsOf {
			return []string{alias + ".invalid_at IS NULL", alias + ".expired_at IS NULL"}
		}
		ps := []string{
			alias + ".valid_at <= " + asOfValidP + "::timestamptz",
			"(" + alias + ".invalid_at IS NULL OR " + alias + ".invalid_at > " + asOfValidP + "::timestamptz)",
		}
		if useAsOfTx {
			ps = append(ps,
				alias+".created_at <= "+asOfTxP+"::timestamptz",
				"("+alias+".expired_at IS NULL OR "+alias+".expired_at > "+asOfTxP+"::timestamptz)")
		}
		return ps
	}

	var selects []string
	var joins []string
	var where []string

	addNodePredicates := func(alias string, np agentstore.GraphNodePattern) ([]string, error) {
		preds := []string{graphClampPredicate(alias, sc)}
		if np.Label != "" {
			preds = append(preds, alias+".label = "+bind(np.Label))
		}
		for _, f := range np.Filters {
			col, ok := graphNodeFilterColumn(f.Key)
			if !ok {
				return nil, fmt.Errorf("unsupported node filter key %q (allowed: %s)", f.Key, agentstore.AllowedNodeFilterKeys())
			}
			preds = append(preds, alias+"."+col+" = "+bind(f.Value))
		}
		if len(np.Metadata) > 0 {
			for _, f := range np.Metadata {
				if !agentstore.ValidMetadataKey(f.Key) {
					return nil, fmt.Errorf("invalid node metadata filter key %q", f.Key)
				}
			}
			preds = append(preds, bindMetadata(alias, "graph_node_meta", "node_id", np.Metadata))
		}
		selects = append(selects,
			alias+".node_id AS "+alias+"_id",
			alias+".label AS "+alias+"_label",
			alias+".node_type AS "+alias+agentstore.GraphNodeTypeSuffix)
		if sc.Len() > 1 {
			selects = append(selects, alias+".agent_instance_id AS "+alias+"_scope")
		}
		return preds, nil
	}

	startPreds, err := addNodePredicates("n0", q.Start)
	if err != nil {
		return sqlStatement{}, err
	}
	where = append(where, startPreds...)

	for i, st := range q.Steps {
		prevAlias := "n" + strconv.Itoa(i)
		edgeAlias := "e" + strconv.Itoa(i)
		nextAlias := "n" + strconv.Itoa(i+1)

		edgeConds := []string{
			graphClampPredicate(edgeAlias, sc),
			edgeAlias + ".enterprise_id = " + prevAlias + ".enterprise_id",
			edgeAlias + ".agent_instance_id = " + prevAlias + ".agent_instance_id",
		}
		switch st.Direction {
		case agentstore.GraphDirIncoming:
			edgeConds = append(edgeConds, edgeAlias+".target_node_id = "+prevAlias+".node_id")
		case agentstore.GraphDirAny:
			edgeConds = append(edgeConds, "("+edgeAlias+".source_node_id = "+prevAlias+".node_id OR "+edgeAlias+".target_node_id = "+prevAlias+".node_id)")
		default: // GraphDirOutgoing
			edgeConds = append(edgeConds, edgeAlias+".source_node_id = "+prevAlias+".node_id")
		}
		if st.RelationshipType != "" {
			edgeConds = append(edgeConds, edgeAlias+".relationship_type = "+bind(st.RelationshipType))
		}
		edgeConds = append(edgeConds, edgeValidity(edgeAlias)...)
		if len(st.Metadata) > 0 {
			for _, f := range st.Metadata {
				if !agentstore.ValidMetadataKey(f.Key) {
					return sqlStatement{}, fmt.Errorf("invalid edge metadata filter key %q", f.Key)
				}
			}
			edgeConds = append(edgeConds, bindMetadata(edgeAlias, "graph_edge_meta", "edge_id", st.Metadata))
		}
		joins = append(joins, "JOIN graph_edges AS "+edgeAlias+" ON "+strings.Join(edgeConds, " AND "))

		selects = append(selects,
			edgeAlias+".edge_id AS "+edgeAlias+"_id",
			edgeAlias+".relationship_type AS "+edgeAlias+"_type",
			edgeAlias+".valid_at AS "+edgeAlias+agentstore.GraphValidAtSuffix)

		nextPreds, err := addNodePredicates(nextAlias, st.Node)
		if err != nil {
			return sqlStatement{}, err
		}
		nextConds := append([]string{
			nextAlias + ".enterprise_id = " + edgeAlias + ".enterprise_id",
			nextAlias + ".agent_instance_id = " + edgeAlias + ".agent_instance_id",
		}, nextPreds...)
		switch st.Direction {
		case agentstore.GraphDirIncoming:
			nextConds = append(nextConds, nextAlias+".node_id = "+edgeAlias+".source_node_id")
		case agentstore.GraphDirAny:
			nextConds = append(nextConds,
				"(("+edgeAlias+".source_node_id = "+prevAlias+".node_id AND "+nextAlias+".node_id = "+edgeAlias+".target_node_id)"+
					" OR ("+edgeAlias+".target_node_id = "+prevAlias+".node_id AND "+nextAlias+".node_id = "+edgeAlias+".source_node_id))")
		default: // GraphDirOutgoing
			nextConds = append(nextConds, nextAlias+".node_id = "+edgeAlias+".target_node_id")
		}
		joins = append(joins, "JOIN graph_nodes AS "+nextAlias+" ON "+strings.Join(nextConds, " AND "))
	}

	lim := int64(q.Limit)
	switch {
	case lim <= 0:
		lim = agentstore.GraphDefaultLimit
	case lim > agentstore.GraphMaxLimit:
		lim = agentstore.GraphMaxLimit
	}
	limP := bind(lim)

	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(strings.Join(selects, ", "))
	b.WriteString("\nFROM graph_nodes AS n0")
	for _, j := range joins {
		b.WriteByte('\n')
		b.WriteString(j)
	}
	b.WriteString("\nWHERE ")
	b.WriteString(strings.Join(where, " AND "))
	b.WriteString("\nLIMIT ")
	b.WriteString(limP)

	return sqlStatement{SQL: b.String(), Args: args}, nil
}
