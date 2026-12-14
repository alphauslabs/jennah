package postgres

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/jackc/pgx/v5"
)

// sqlStatement is a compiled PostgreSQL statement with positional $N args.
// colNames and colTypes carry the projected column names and dsstore.Type*
// declarations for SELECT / VectorSearch decoding.
type sqlStatement struct {
	SQL      string
	Args     []any
	colNames []string
	colTypes []string
}

// execDDLStatements runs validated DDL statements inside tx. Lives in
// compiler.go so static tenancy guards cover all non-compiler files cleanly.
func execDDLStatements(ctx context.Context, tx pgx.Tx, stmts []string) error {
	for _, stmt := range stmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// dropTablesInTx drops indexes, tables, and retention records for dropList.
func dropTablesInTx(ctx context.Context, tx pgx.Tx, dropList []*dsstore.Table) error {
	for _, t := range dropList {
		for _, ix := range t.Indexes {
			if _, err := tx.Exec(ctx, dropIndexDDL(dsstore.PhysicalIndexName(t, ix))); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, dropTableDDL(t.PhysicalName)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM dataset_table_retentions WHERE physical_table = $1`, t.PhysicalName); err != nil && !isUndefinedTable(err) {
			return err
		}
	}
	return nil
}

// sweepRetentionTable deletes rows older than retentionDays from one physical
// dataset table. Only catalog-validated physical table and column names reach
// this function (enforced by ValidateLogicalName at declare time).
func sweepRetentionTable(ctx context.Context, tx pgx.Tx, physicalTable, col string, days int) (int64, error) {
	if err := dsstore.ValidateLogicalName("column", col); err != nil {
		return 0, err
	}
	qCol := quotePGIdent(dsstore.PhysicalColumnName(col))
	tag, err := tx.Exec(ctx,
		fmt.Sprintf(`DELETE FROM %s WHERE %s IS NOT NULL AND %s < now() - make_interval(days => $1)`,
			physicalTable, qCol, qCol),
		days,
	)
	if isUndefinedTable(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

type pgBuilder struct {
	args     []any
	alias    map[string]string
	entParam string
	dsParam  string
}

func newPGBuilder(enterpriseID, datasetID string) *pgBuilder {
	b := &pgBuilder{alias: map[string]string{}}
	b.entParam = b.bind(enterpriseID)
	b.dsParam = b.bind(datasetID)
	return b
}

func (b *pgBuilder) bind(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

// bindTyped converts v for colType and returns the SQL placeholder (with any
// PostgreSQL cast required for unambiguous typing).
func (b *pgBuilder) bindTyped(colType string, v any) string {
	if v == nil {
		switch colType {
		case dsstore.TypeVector:
			return b.bind(nil) + "::vector"
		case dsstore.TypeJSON:
			return b.bind(nil) + "::jsonb"
		case dsstore.TypeDate:
			return b.bind(nil) + "::date"
		case dsstore.TypeTimestamp:
			return b.bind(nil) + "::timestamptz"
		default:
			return b.bind(nil)
		}
	}
	switch t := v.(type) {
	case dsstore.JSONValue:
		return b.bind(string(t)) + "::jsonb"
	case []float32:
		return b.bind(formatVector(t)) + "::vector"
	case civil.Date:
		return b.bind(t.String()) + "::date"
	case time.Time:
		if colType == dsstore.TypeDate {
			return b.bind(t.UTC().Format("2006-01-02")) + "::date"
		}
		return b.bind(t.UTC()) + "::timestamptz"
	case string:
		if colType == dsstore.TypeDate {
			return b.bind(t) + "::date"
		}
		if colType == dsstore.TypeJSON {
			return b.bind(t) + "::jsonb"
		}
		return b.bind(t)
	default:
		return b.bind(v)
	}
}

func (b *pgBuilder) addTable(t *dsstore.Table, alias string) string {
	b.alias[t.LogicalName] = alias
	return fmt.Sprintf("%s AS %s", t.PhysicalName, alias)
}

func (b *pgBuilder) clampFor(alias string) string {
	return fmt.Sprintf("%s.enterprise_id = %s AND %s.dataset_id = %s", alias, b.entParam, alias, b.dsParam)
}

func (b *pgBuilder) resolveCol(res dsstore.Resolver, logicalTable, logicalColumn, rootTable string) (dsstore.ColumnDecl, string, error) {
	if logicalTable == "" {
		logicalTable = rootTable
	}
	t, err := dsstore.ResolveTable(res, logicalTable, dsstore.ErrTableNotFound)
	if err != nil {
		return dsstore.ColumnDecl{}, "", err
	}
	alias, joined := b.alias[logicalTable]
	if !joined {
		return dsstore.ColumnDecl{}, "", fmt.Errorf("%w: table %q is not part of this query", dsstore.ErrInvalidQuery, logicalTable)
	}
	for _, c := range t.Columns {
		if c.Name == logicalColumn {
			return c, alias + "." + quotePGIdent(dsstore.PhysicalColumnName(c.Name)), nil
		}
	}
	return dsstore.ColumnDecl{}, "", fmt.Errorf("%w: table %q has no column %q", dsstore.ErrColumnNotFound, logicalTable, logicalColumn)
}

func projectExpr(col dsstore.ColumnDecl, ref string) string {
	switch col.Type {
	case dsstore.TypeVector, dsstore.TypeJSON:
		return ref + "::text"
	default:
		return ref
	}
}

func pgPredicateTerm(res dsstore.Resolver, b *pgBuilder, p dsstore.Predicate, rootTable string) (string, error) {
	if !dsstore.IsValidOperator(p.Op) {
		return "", fmt.Errorf("%w: unsupported operator %q", dsstore.ErrInvalidQuery, p.Op)
	}
	col, ref, err := b.resolveCol(res, p.Table, p.Column, rootTable)
	if err != nil {
		return "", err
	}
	param := b.bindTyped(col.Type, p.Value)
	if col.Type == dsstore.TypeString && p.Op != dsstore.OpEquals {
		return fmt.Sprintf(`%s COLLATE "C" %s %s COLLATE "C"`, ref, p.Op, param), nil
	}
	return fmt.Sprintf("%s %s %s", ref, p.Op, param), nil
}

// compileSelect compiles a structured Query into a clamped, parameterized
// PostgreSQL SELECT with Spanner-identical NULLS FIRST/LAST ordering and
// keyset cursor pagination.
func compileSelect(res dsstore.Resolver, enterpriseID, datasetID string, q *dsstore.Query) (sqlStatement, error) {
	var zero sqlStatement
	root, err := dsstore.ResolveTable(res, q.Table, dsstore.ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	ord, err := dsstore.ResolveOrdering(res, q)
	if err != nil {
		return zero, err
	}

	b := newPGBuilder(enterpriseID, datasetID)
	rootAlias := "r0"
	rootRef := b.addTable(root, rootAlias)

	type joinPart struct {
		kind, ref, on string
	}
	var joins []joinPart
	for i, j := range q.Joins {
		jt, err := dsstore.ResolveTable(res, j.Table, dsstore.ErrTableNotFound)
		if err != nil {
			return zero, err
		}
		if _, dup := b.alias[j.Table]; dup {
			return zero, fmt.Errorf("%w: table %q is joined more than once", dsstore.ErrInvalidQuery, j.Table)
		}
		alias := "j" + strconv.Itoa(i)
		ref := b.addTable(jt, alias)
		_, left, err := b.resolveCol(res, j.Left.Table, j.Left.Column, q.Table)
		if err != nil {
			return zero, err
		}
		_, right, err := b.resolveCol(res, j.Table, j.RightColumn, q.Table)
		if err != nil {
			return zero, err
		}
		kind := "JOIN"
		if j.LeftOuter {
			kind = "LEFT JOIN"
		}
		joins = append(joins, joinPart{
			kind: kind,
			ref:  ref,
			on:   fmt.Sprintf("%s = %s AND %s", left, right, b.clampFor(alias)),
		})
	}

	var selectExprs []string
	var colNames []string
	var colTypes []string

	if len(q.Select) == 0 {
		for _, c := range root.Columns {
			if c.Type == dsstore.TypeVector {
				continue
			}
			phys := dsstore.PhysicalColumnName(c.Name)
			ref := rootAlias + "." + quotePGIdent(phys)
			selectExprs = append(selectExprs, fmt.Sprintf("%s AS %s", projectExpr(c, ref), quotePGIdent(phys)))
			colNames = append(colNames, phys)
			colTypes = append(colTypes, c.Type)
		}
		if len(selectExprs) == 0 {
			return zero, fmt.Errorf("%w: table %q projects no columns", dsstore.ErrInvalidQuery, q.Table)
		}
	} else {
		byResultName := map[string]string{}
		fromLogical := map[string]string{}
		for _, sel := range q.Select {
			tbl, colName := dsstore.SplitQualified(sel)
			col, ref, err := b.resolveCol(res, tbl, colName, q.Table)
			if err != nil {
				return zero, err
			}
			name := dsstore.PhysicalColumnName(colName)
			logical := tbl + "." + colName
			if tbl == "" {
				logical = q.Table + "." + colName
			}
			if prior, dup := byResultName[name]; dup && prior != ref {
				return zero, fmt.Errorf("%w: table %q projects %q and %q, which would both return as %q; the response can carry only one, so name one of them in a separate query",
					dsstore.ErrInvalidQuery, q.Table, fromLogical[name], logical, name)
			}
			byResultName[name] = ref
			fromLogical[name] = logical
			selectExprs = append(selectExprs, fmt.Sprintf("%s AS %s", projectExpr(col, ref), quotePGIdent(name)))
			colNames = append(colNames, name)
			colTypes = append(colTypes, col.Type)
		}
	}

	// Build resolved ordering refs and project keyset aliases.
	termRefs := make([]string, len(ord.Terms))
	for i, term := range ord.Terms {
		_, ref, err := b.resolveCol(res, term.Table, term.Column.Name, q.Table)
		if err != nil {
			return zero, err
		}
		termRefs[i] = ref
		ks := dsstore.KeysetColumn(i)
		selectExprs = append(selectExprs, fmt.Sprintf("%s AS %s", projectExpr(term.Column, ref), quotePGIdent(ks)))
		colNames = append(colNames, ks)
		colTypes = append(colTypes, term.Column.Type)
	}

	where := []string{b.clampFor(rootAlias)}
	for _, p := range q.Where {
		term, err := pgPredicateTerm(res, b, p, q.Table)
		if err != nil {
			return zero, err
		}
		where = append(where, term)
	}
	if len(q.After) > 0 {
		ksPred, err := pgKeysetTerm(b, ord, termRefs, q.After)
		if err != nil {
			return zero, err
		}
		where = append(where, ksPred)
	}

	orderBy := make([]string, len(ord.Terms))
	for i, term := range ord.Terms {
		ref := termRefs[i]
		if term.Column.Type == dsstore.TypeString {
			ref += ` COLLATE "C"`
		}
		if term.Descending {
			orderBy[i] = ref + " DESC NULLS LAST"
		} else {
			orderBy[i] = ref + " ASC NULLS FIRST"
		}
	}

	var sb strings.Builder
	sb.WriteString("SELECT ")
	sb.WriteString(strings.Join(selectExprs, ", "))
	sb.WriteString(" FROM ")
	sb.WriteString(rootRef)
	for _, j := range joins {
		fmt.Fprintf(&sb, " %s %s ON %s", j.kind, j.ref, j.on)
	}
	sb.WriteString(" WHERE ")
	sb.WriteString(strings.Join(where, " AND "))
	sb.WriteString(" ORDER BY ")
	sb.WriteString(strings.Join(orderBy, ", "))
	if q.Limit > 0 {
		fmt.Fprintf(&sb, " LIMIT %s", b.bind(q.Limit))
	}
	return sqlStatement{
		SQL:      sb.String(),
		Args:     b.args,
		colNames: colNames,
		colTypes: colTypes,
	}, nil
}

func pgKeysetTerm(b *pgBuilder, ord *dsstore.Ordering, refs []string, after []any) (string, error) {
	if len(after) != len(ord.Terms) {
		return "", fmt.Errorf("%w: cursor has %d values but the ordering has %d terms",
			dsstore.ErrInvalidQuery, len(after), len(ord.Terms))
	}
	params := make([]string, len(after))
	for i, v := range after {
		if v == nil {
			if !ord.Terms[i].Nullable {
				return "", fmt.Errorf("%w: cursor value %d is NULL for a term that cannot hold NULL", dsstore.ErrInvalidQuery, i)
			}
			continue
		}
		params[i] = b.bindTyped(ord.Terms[i].Column.Type, v)
	}
	var disjuncts []string
	for i, t := range ord.Terms {
		step := pgAfterStep(t, refs[i], params[i])
		if step == "" {
			continue
		}
		conj := make([]string, 0, i+1)
		for k := 0; k < i; k++ {
			conj = append(conj, pgEqualStep(refs[k], params[k]))
		}
		conj = append(conj, step)
		disjuncts = append(disjuncts, "("+strings.Join(conj, " AND ")+")")
	}
	if len(disjuncts) == 0 {
		return "FALSE", nil
	}
	return "(" + strings.Join(disjuncts, " OR ") + ")", nil
}

func pgEqualStep(ref, param string) string {
	if param == "" {
		return ref + " IS NULL"
	}
	return ref + " = " + param
}

func pgAfterStep(t dsstore.OrderingTerm, ref, param string) string {
	cmpRef, cmpParam := ref, param
	if t.Column.Type == dsstore.TypeString && param != "" {
		cmpRef = ref + ` COLLATE "C"`
		cmpParam = param + ` COLLATE "C"`
	}
	switch {
	case !t.Descending && param == "":
		return ref + " IS NOT NULL"
	case !t.Descending:
		return cmpRef + " > " + cmpParam
	case param == "":
		return ""
	case t.Nullable:
		return "(" + cmpRef + " < " + cmpParam + " OR " + ref + " IS NULL)"
	default:
		return cmpRef + " < " + cmpParam
	}
}

// compileInsertOrUpsert compiles an INSERT or UPSERT row operation into a
// clamped, parameterized PostgreSQL INSERT statement.
func compileInsertOrUpsert(enterpriseID, datasetID string, t *dsstore.Table, op dsstore.RowOp, rowVals map[string]any) (sqlStatement, error) {
	colByName := make(map[string]dsstore.ColumnDecl, len(t.Columns))
	for _, c := range t.Columns {
		colByName[c.Name] = c
	}

	b := newPGBuilder(enterpriseID, datasetID)
	cols := []string{"enterprise_id", "dataset_id"}
	vals := []string{b.entParam, b.dsParam}

	keys := make([]string, 0, len(rowVals))
	for k := range rowVals {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pkSet := make(map[string]bool, len(t.PrimaryKey))
	for _, k := range t.PrimaryKey {
		pkSet[k] = true
	}

	var updateSets []string
	for _, k := range keys {
		c, ok := colByName[k]
		if !ok {
			return sqlStatement{}, fmt.Errorf("%w: table %q has no column %q", dsstore.ErrColumnNotFound, t.LogicalName, k)
		}
		qCol := quotePGIdent(dsstore.PhysicalColumnName(k))
		cols = append(cols, qCol)
		vals = append(vals, b.bindTyped(c.Type, rowVals[k]))
		if !pkSet[k] {
			updateSets = append(updateSets, fmt.Sprintf("%s = EXCLUDED.%s", qCol, qCol))
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "INSERT INTO %s (%s) VALUES (%s)", t.PhysicalName, strings.Join(cols, ", "), strings.Join(vals, ", "))
	if op.Type == dsstore.OpUpsert {
		pkCols := append([]string{"enterprise_id", "dataset_id"}, pgKeyColumns(t.PrimaryKey)...)
		if len(updateSets) > 0 {
			fmt.Fprintf(&sb, " ON CONFLICT (%s) DO UPDATE SET %s", strings.Join(pkCols, ", "), strings.Join(updateSets, ", "))
		} else {
			fmt.Fprintf(&sb, " ON CONFLICT (%s) DO NOTHING", strings.Join(pkCols, ", "))
		}
	}
	return sqlStatement{SQL: sb.String(), Args: b.args}, nil
}

// compileUpdate compiles a clamped, parameterized PostgreSQL UPDATE.
func compileUpdate(res dsstore.Resolver, enterpriseID, datasetID, table string, set map[string]any, exprs map[string]dsstore.ColumnExpression, where []dsstore.Predicate) (sqlStatement, error) {
	var zero sqlStatement
	t, err := dsstore.ResolveTable(res, table, dsstore.ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	if len(set) == 0 && len(exprs) == 0 {
		return zero, fmt.Errorf("%w: update sets no columns", dsstore.ErrInvalidQuery)
	}

	b := newPGBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)

	cols := make([]string, 0, len(set)+len(exprs))
	seen := map[string]bool{}
	for k := range set {
		cols = append(cols, k)
		seen[k] = true
	}
	for k := range exprs {
		if !seen[k] {
			cols = append(cols, k)
		}
	}
	sort.Strings(cols)

	assigns := make([]string, 0, len(cols))
	for _, colName := range cols {
		if dsstore.IsClampColumn(colName) {
			return zero, fmt.Errorf("%w: column %q is platform-managed and cannot be written", dsstore.ErrInvalidQuery, colName)
		}
		colDecl, _, err := b.resolveCol(res, table, colName, table)
		if err != nil {
			return zero, err
		}
		if colDecl.Managed {
			return zero, fmt.Errorf("%w: column %q is platform-managed and cannot be written", dsstore.ErrInvalidQuery, colName)
		}
		lhs := quotePGIdent(dsstore.PhysicalColumnName(colName))
		if expr, ok := exprs[colName]; ok {
			if _, dup := set[colName]; dup {
				return zero, fmt.Errorf("%w: column %q is assigned both a literal and an expression", dsstore.ErrInvalidQuery, colName)
			}
			var opSym string
			switch expr.Operator {
			case dsstore.ExprAdd:
				opSym = "+"
			case dsstore.ExprSubtract:
				opSym = "-"
			default:
				return zero, fmt.Errorf("%w: column %q expression names no operator", dsstore.ErrInvalidQuery, colName)
			}
			assigns = append(assigns, fmt.Sprintf("%s = %s %s %s", lhs, lhs, opSym, b.bindTyped(colDecl.Type, expr.Operand)))
		} else {
			assigns = append(assigns, fmt.Sprintf("%s = %s", lhs, b.bindTyped(colDecl.Type, set[colName])))
		}
	}

	terms := []string{b.clampFor(alias)}
	for _, p := range where {
		term, err := pgPredicateTerm(res, b, p, table)
		if err != nil {
			return zero, err
		}
		terms = append(terms, term)
	}
	return sqlStatement{
		SQL:  fmt.Sprintf("UPDATE %s SET %s WHERE %s", ref, strings.Join(assigns, ", "), strings.Join(terms, " AND ")),
		Args: b.args,
	}, nil
}

// compileDelete compiles a clamped, parameterized PostgreSQL DELETE.
func compileDelete(res dsstore.Resolver, enterpriseID, datasetID, table string, where []dsstore.Predicate) (sqlStatement, error) {
	var zero sqlStatement
	t, err := dsstore.ResolveTable(res, table, dsstore.ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	b := newPGBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)
	terms := []string{b.clampFor(alias)}
	for _, p := range where {
		term, err := pgPredicateTerm(res, b, p, table)
		if err != nil {
			return zero, err
		}
		terms = append(terms, term)
	}
	return sqlStatement{
		SQL:  fmt.Sprintf("DELETE FROM %s WHERE %s", ref, strings.Join(terms, " AND ")),
		Args: b.args,
	}, nil
}

// compileVectorSearch compiles a clamped exact-KNN cosine search over one
// vector column in PostgreSQL using pgvector's <=> operator.
func compileVectorSearch(res dsstore.Resolver, enterpriseID, datasetID string, vq *dsstore.VectorQuery, modelWidth int64, queryVec []float32) (sqlStatement, error) {
	var zero sqlStatement
	t, err := dsstore.ResolveTable(res, vq.Table, dsstore.ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	var vcol *dsstore.ColumnDecl
	for i := range t.Columns {
		if t.Columns[i].Name == vq.Column && t.Columns[i].Type == dsstore.TypeVector {
			vcol = &t.Columns[i]
			break
		}
	}
	if vcol == nil {
		return zero, fmt.Errorf("%w: table %q has no vector column %q", dsstore.ErrColumnNotFound, vq.Table, vq.Column)
	}
	haveVec, haveText := len(vq.Embedding) > 0, vq.QueryText != ""
	if haveVec == haveText {
		return zero, fmt.Errorf("%w: exactly one of embedding or query_text must be supplied", dsstore.ErrInvalidQuery)
	}
	if haveVec && int64(len(vq.Embedding)) != vcol.VectorDims {
		return zero, fmt.Errorf("%w: query vector has width %d but column %q stores width %d",
			dsstore.ErrInvalidQuery, len(vq.Embedding), vq.Column, vcol.VectorDims)
	}
	if haveText {
		if vcol.SourceColumn == "" {
			return zero, fmt.Errorf("%w: column %q has no source column, so the platform did not produce its vectors and cannot embed a query for them; supply an embedding instead",
				dsstore.ErrInvalidQuery, vq.Column)
		}
		if modelWidth > 0 && vcol.VectorDims != modelWidth {
			return zero, fmt.Errorf("%w: column %q stores width %d but the registered model emits %d",
				dsstore.ErrInvalidQuery, vq.Column, vcol.VectorDims, modelWidth)
		}
	}
	if len(queryVec) == 0 {
		return zero, fmt.Errorf("%w: no query vector was resolved for the vector section", dsstore.ErrInvalidQuery)
	}

	b := newPGBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)
	vecRef := alias + "." + quotePGIdent(dsstore.PhysicalColumnName(vcol.Name))
	queryVecParam := b.bind(formatVector(queryVec)) + "::vector"

	var selectExprs []string
	var colNames []string
	var colTypes []string
	if len(vq.Select) == 0 {
		for _, c := range t.Columns {
			if c.Type == dsstore.TypeVector {
				continue
			}
			phys := dsstore.PhysicalColumnName(c.Name)
			cRef := alias + "." + quotePGIdent(phys)
			selectExprs = append(selectExprs, fmt.Sprintf("%s AS %s", projectExpr(c, cRef), quotePGIdent(phys)))
			colNames = append(colNames, phys)
			colTypes = append(colTypes, c.Type)
		}
		if len(selectExprs) == 0 {
			return zero, fmt.Errorf("%w: table %q projects no columns", dsstore.ErrInvalidQuery, vq.Table)
		}
	} else {
		for _, sel := range vq.Select {
			tbl, colName := dsstore.SplitQualified(sel)
			c, cRef, err := b.resolveCol(res, tbl, colName, vq.Table)
			if err != nil {
				return zero, err
			}
			phys := dsstore.PhysicalColumnName(colName)
			selectExprs = append(selectExprs, fmt.Sprintf("%s AS %s", projectExpr(c, cRef), quotePGIdent(phys)))
			colNames = append(colNames, phys)
			colTypes = append(colTypes, c.Type)
		}
	}
	selectExprs = append(selectExprs, fmt.Sprintf("(%s <=> %s)::double precision AS %s", vecRef, queryVecParam, quotePGIdent(dsstore.DistanceColumn)))
	colNames = append(colNames, dsstore.DistanceColumn)
	colTypes = append(colTypes, dsstore.TypeFloat64)

	where := []string{b.clampFor(alias), vecRef + " IS NOT NULL"}
	for _, p := range vq.Where {
		term, err := pgPredicateTerm(res, b, p, vq.Table)
		if err != nil {
			return zero, err
		}
		where = append(where, term)
	}
	limit := vq.Limit
	if limit <= 0 {
		limit = 10
	}
	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s ASC LIMIT %s",
		strings.Join(selectExprs, ", "), ref, strings.Join(where, " AND "),
		quotePGIdent(dsstore.DistanceColumn), b.bind(limit))

	return sqlStatement{
		SQL:      sql,
		Args:     b.args,
		colNames: colNames,
		colTypes: colTypes,
	}, nil
}

// execCompiledDML / queryCompiled execute compiled statements. Kept here in
// compiler.go so the static guard scans all non-compiler files cleanly.
func execCompiledDML(ctx context.Context, tx pgx.Tx, stmt sqlStatement) (int64, error) {
	tag, err := tx.Exec(ctx, stmt.SQL, stmt.Args...)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func queryCompiled(ctx context.Context, tx pgx.Tx, stmt sqlStatement) ([]map[string]dsstore.ColumnValue, error) {
	rows, err := tx.Query(ctx, stmt.SQL, stmt.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []map[string]dsstore.ColumnValue
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, err
		}
		row := make(map[string]dsstore.ColumnValue, len(stmt.colNames))
		for i, name := range stmt.colNames {
			cv, err := decodePGValue(stmt.colTypes[i], vals[i])
			if err != nil {
				return nil, fmt.Errorf("column %q: %w", name, err)
			}
			row[name] = cv
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func decodePGValue(colType string, raw any) (dsstore.ColumnValue, error) {
	if raw == nil {
		return dsstore.ColumnValue{Type: colType, Null: true}, nil
	}
	switch colType {
	case dsstore.TypeString:
		s, ok := raw.(string)
		if !ok {
			return dsstore.ColumnValue{}, fmt.Errorf("expected string, got %T", raw)
		}
		return dsstore.ColumnValue{Type: dsstore.TypeString, String: s}, nil
	case dsstore.TypeInt64:
		switch v := raw.(type) {
		case int64:
			return dsstore.ColumnValue{Type: dsstore.TypeInt64, Int64: v}, nil
		case int32:
			return dsstore.ColumnValue{Type: dsstore.TypeInt64, Int64: int64(v)}, nil
		default:
			return dsstore.ColumnValue{}, fmt.Errorf("expected int64, got %T", raw)
		}
	case dsstore.TypeFloat64:
		switch v := raw.(type) {
		case float64:
			return dsstore.ColumnValue{Type: dsstore.TypeFloat64, Float64: v}, nil
		case float32:
			return dsstore.ColumnValue{Type: dsstore.TypeFloat64, Float64: float64(v)}, nil
		default:
			return dsstore.ColumnValue{}, fmt.Errorf("expected float64, got %T", raw)
		}
	case dsstore.TypeBool:
		b, ok := raw.(bool)
		if !ok {
			return dsstore.ColumnValue{}, fmt.Errorf("expected bool, got %T", raw)
		}
		return dsstore.ColumnValue{Type: dsstore.TypeBool, Bool: b}, nil
	case dsstore.TypeTimestamp:
		ts, ok := raw.(time.Time)
		if !ok {
			return dsstore.ColumnValue{}, fmt.Errorf("expected time.Time, got %T", raw)
		}
		return dsstore.ColumnValue{Type: dsstore.TypeTimestamp, Timestamp: ts.UTC()}, nil
	case dsstore.TypeDate:
		switch v := raw.(type) {
		case time.Time:
			return dsstore.ColumnValue{Type: dsstore.TypeDate, Date: v.UTC().Format("2006-01-02")}, nil
		case string:
			return dsstore.ColumnValue{Type: dsstore.TypeDate, Date: v}, nil
		default:
			return dsstore.ColumnValue{}, fmt.Errorf("expected date, got %T", raw)
		}
	case dsstore.TypeBytes:
		by, ok := raw.([]byte)
		if !ok {
			return dsstore.ColumnValue{}, fmt.Errorf("expected []byte, got %T", raw)
		}
		return dsstore.ColumnValue{Type: dsstore.TypeBytes, Bytes: by}, nil
	case dsstore.TypeJSON:
		switch v := raw.(type) {
		case string:
			return dsstore.ColumnValue{Type: dsstore.TypeJSON, JSON: v}, nil
		case []byte:
			return dsstore.ColumnValue{Type: dsstore.TypeJSON, JSON: string(v)}, nil
		default:
			return dsstore.ColumnValue{}, fmt.Errorf("expected json text, got %T", raw)
		}
	case dsstore.TypeVector:
		s, ok := raw.(string)
		if !ok {
			return dsstore.ColumnValue{}, fmt.Errorf("expected vector text, got %T", raw)
		}
		vec, err := parsePGVector(s)
		if err != nil {
			return dsstore.ColumnValue{}, err
		}
		return dsstore.ColumnValue{Type: dsstore.TypeVector, Vector: vec}, nil
	default:
		return dsstore.ColumnValue{}, fmt.Errorf("unsupported column type %q", colType)
	}
}

func parsePGVector(s string) ([]float32, error) {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, fmt.Errorf("malformed vector literal %q", s)
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []float32{}, nil
	}
	parts := strings.Split(inner, ",")
	out := make([]float32, len(parts))
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, fmt.Errorf("vector element %d: %w", i, err)
		}
		out[i] = float32(f)
	}
	return out, nil
}
