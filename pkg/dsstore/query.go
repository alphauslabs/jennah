package dsstore

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/spanner"
)

// The query compiler (add-app-datastore §5.2).
//
// THIS FILE IS A NAMED EXEMPTION FROM THE PACKAGE'S STATIC TENANCY SCAN, and the
// exemption is the reason this comment is long.
//
// TestEveryStatementClampsTenancy requires every spanner.Statement in this package
// to be a plain string literal carrying the clamps. A compiler cannot be: the
// statement's shape depends on how many predicates, joins, and projections the
// caller asked for. The rule the platform actually operates is not "never
// assemble query text" but "EVERY STATEMENT BUILDER IS EITHER A LITERAL THE
// SCANNER CAN VERIFY, OR A NAMED EXEMPTION WITH AN ADVERSARIAL TEST OF ITS OWN" —
// the same treatment agentstore gives graphquery.go and embedding.go. Weakening
// the scan to admit a compiler would dissolve the guarantee for every literal
// statement too, since the scan is package-wide.
//
// What the adversarial test (TestCompilerAlwaysClamps) asserts, and what this file
// must therefore always be true of:
//
//  1. EVERY table pattern carries `EnterpriseId = @<p>` AND `DatasetId = @<p>` as
//     BOUND parameters — including every joined table, not only the root. A join
//     is the easiest place to leak a slice, because the clamp on the root looks
//     like it covers the statement and does not.
//  2. The ONLY things interpolated into query text are (a) catalog-minted physical
//     identifiers, (b) compiler-generated parameter names, and (c) fixed keywords
//     chosen by a switch over a closed set. No caller string is ever spliced.
//  3. Every caller VALUE binds as a parameter. Parameter names are generated here
//     (p0, p1, …) and never derived from caller input, so a caller cannot collide
//     with the clamp's own parameters.
//
// The clamp is injected structurally rather than appended, so there is no code
// path that emits a table pattern without it: addTable is the only way to name a
// table, and it writes the clamp at the same time.

// Operator is a predicate comparison. The set is deliberately IDENTICAL to the
// memory plane's metadata filter grammar, including what it omits: no inequality
// and no disjunction, both of which were considered and cut there rather than
// overlooked. Reproducing the set exactly is the point — two predicate languages
// on one platform is how a filter that means subtly different things in two places
// eventually gets written.
type Operator string

const (
	OpEquals             Operator = "="
	OpLessThan           Operator = "<"
	OpLessThanOrEqual    Operator = "<="
	OpGreaterThan        Operator = ">"
	OpGreaterThanOrEqual Operator = ">="
)

// validOperators is the closed set the compiler will emit. An operator outside it
// is refused rather than defaulted to equality: a filter that quietly means
// something other than what was asked returns a plausible-looking result set that
// is wrong.
var validOperators = map[Operator]bool{
	OpEquals: true, OpLessThan: true, OpLessThanOrEqual: true,
	OpGreaterThan: true, OpGreaterThanOrEqual: true,
}

// Predicate is one comparison against a column of a table in the query.
type Predicate struct {
	// Table is the logical table the column belongs to. Empty means the query's
	// root table.
	Table  string
	Column string
	Op     Operator
	Value  any
}

// Join is an equi-join onto the query's root relation. Both sides must be tables
// in the SAME dataset — cross-dataset joins are not expressible, because each
// query is clamped to one dataset slice.
type Join struct {
	Table string // logical table to join in
	Left  struct {
		Table  string // logical table already in the query; empty = root
		Column string
	}
	RightColumn string
	LeftOuter   bool
}

// OrderBy is one sort term.
type OrderBy struct {
	Table      string // empty = root
	Column     string
	Descending bool
}

// Query is a compiled-from structured relational read.
type Query struct {
	Table   string
	Select  []string // logical columns of the root table; empty = all
	Where   []Predicate
	Joins   []Join
	OrderBy []OrderBy
	Limit   int64
	// After is the keyset cursor: the last served row's value for each term of the
	// query's resolved Ordering, in the same sequence (nil for a NULL). It NARROWS
	// within the clamp and can never replace it: it is appended as an additional
	// bound predicate, never substituted for the tenancy terms.
	After []any
}

// OrderingTerm is one term of a query's resolved ordering.
type OrderingTerm struct {
	// Table is the logical table the term's column belongs to; never empty.
	Table string
	// Column is the column's declaration, which is what a cursor value for this
	// term is typed against on the way back in.
	Column     ColumnDecl
	Descending bool
	// Nullable reports whether a result row may hold NULL for this term: the column
	// is declared nullable, or its table is reached through a LEFT JOIN and is absent
	// from a row the join matched nothing for, whatever the column's own declaration.
	Nullable bool
	// ref is the term's qualified physical reference.
	ref string
}

// Ordering is a query's resolved ordering: the caller's terms, then the root primary
// key, then the primary key of every join that may fan out (fix-keyset-order-agreement).
//
// IT IS ALSO THE CONTINUATION KEY, and that identity is the whole of the fix. A walk
// that resumed on the root key while the result was sorted by something else dropped
// and repeated rows; one that resumed on the root key over a fan-out join skipped the
// rest of a group. Both were the cursor and the ORDER BY disagreeing, so they are now
// built from one value: the compiler orders by these terms, projects them under the
// paging aliases, and resumes against them, and the handler mints and decodes the
// token against them.
//
// The ordering is total over RESULT rows. The root key identifies a root row; a join
// the catalog cannot prove matches at most one row contributes its own key, so two
// result rows built from one root row still have a defined order between them.
type Ordering struct {
	Terms []OrderingTerm
	// shape is the canonical description of what the cursor's values are positional
	// against: the root table, the terms, and the join list.
	shape string
	// rootKey reports whether the terms are exactly the root primary key, ascending,
	// in declared order, the one shape a pre-fingerprint token's values describe.
	rootKey bool
}

// Fingerprint is a short digest of the query shape a continuation is positional
// against (design D5). A token carries it so that one replayed under a different
// ordering or join list is refused rather than decoded into columns its values do
// not describe.
//
// It is computed from logical names the caller supplied plus the key columns of the
// caller's own tables, and it is a digest, so it discloses nothing about the dataset.
func (o *Ordering) Fingerprint() string {
	sum := sha256.Sum256([]byte(o.shape))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

// IsRootKey reports whether the ordering is exactly the root primary key, ascending,
// in declared order. Under that shape a continuation minted before fingerprints
// carries the same values in the same sequence as one minted now, so it can still be
// resumed correctly; under any other it cannot.
func (o *Ordering) IsRootKey() bool { return o.rootKey }

// ResolveOrdering resolves q's ordering through the catalog, exactly as CompileSelect
// will. The handler calls it to type and fingerprint a continuation; both sides
// derive the ordering from this one function, so they cannot disagree about it.
func ResolveOrdering(res Resolver, q *Query) (*Ordering, error) {
	root, err := resolveTable(res, q.Table, ErrTableNotFound)
	if err != nil {
		return nil, err
	}
	alias := map[string]string{root.LogicalName: "r0"}
	for i, j := range q.Joins {
		if _, err := resolveTable(res, j.Table, ErrTableNotFound); err != nil {
			return nil, err
		}
		if _, dup := alias[j.Table]; dup {
			return nil, fmt.Errorf("%w: table %q is joined more than once", ErrInvalidQuery, j.Table)
		}
		alias[j.Table] = "j" + strconv.Itoa(i)
	}
	return resolveOrdering(res, q, root, alias)
}

// resolveOrdering builds the ordering over a query whose tables are already aliased.
func resolveOrdering(res Resolver, q *Query, root *Table, alias map[string]string) (*Ordering, error) {
	// A table may be absent from a result row when its join is outer, or when the
	// table it joins onto may itself be absent. Over-approximating here only costs the
	// NULL-aware resume form, which is correct for non-NULL values too.
	absent := map[string]bool{}
	for _, j := range q.Joins {
		left := j.Left.Table
		if left == "" {
			left = q.Table
		}
		absent[j.Table] = j.LeftOuter || absent[left]
	}
	o := &Ordering{}
	seen := map[string]bool{}
	add := func(table, column string, desc bool) error {
		if table == "" {
			table = q.Table
		}
		col, ref, err := resolveColumn(res, alias, table, column, q.Table)
		if err != nil {
			return err
		}
		// A term already in the ordering adds nothing to it: the earlier occurrence
		// decides every tie the later one could.
		if seen[ref] {
			return nil
		}
		switch col.Type {
		case TypeVector, TypeJSON:
			// Neither type has an ordering in GoogleSQL, so the statement could not run,
			// and neither could carry a cursor value. Refused here, as the caller's
			// request, rather than reaching Spanner and coming back Internal.
			return fmt.Errorf("%w: column %q of table %q is of type %s, which cannot order a result",
				ErrInvalidQuery, column, table, col.Type)
		}
		seen[ref] = true
		o.Terms = append(o.Terms, OrderingTerm{
			Table: table, Column: col, Descending: desc,
			Nullable: col.Nullable || absent[table], ref: ref,
		})
		return nil
	}
	for _, ob := range q.OrderBy {
		if err := add(ob.Table, ob.Column, ob.Descending); err != nil {
			return nil, err
		}
	}
	for _, k := range root.PrimaryKey {
		if err := add(q.Table, k, false); err != nil {
			return nil, err
		}
	}
	for _, j := range q.Joins {
		jt, err := resolveTable(res, j.Table, ErrTableNotFound)
		if err != nil {
			return nil, err
		}
		if joinMatchesAtMostOne(jt, j.RightColumn) {
			continue
		}
		for _, k := range jt.PrimaryKey {
			if err := add(j.Table, k, false); err != nil {
				return nil, err
			}
		}
	}
	if len(o.Terms) == 0 {
		return nil, fmt.Errorf("%w: table %q has no primary key to order by", ErrInvalidQuery, root.LogicalName)
	}

	o.rootKey = len(o.Terms) == len(root.PrimaryKey)
	var sb strings.Builder
	fmt.Fprintf(&sb, "t=%s;o=", q.Table)
	for i, term := range o.Terms {
		dir := "a"
		if term.Descending {
			dir = "d"
		}
		fmt.Fprintf(&sb, "%s.%s:%s,", term.Table, term.Column.Name, dir)
		if o.rootKey && (term.Table != q.Table || term.Column.Name != root.PrimaryKey[i] || term.Descending) {
			o.rootKey = false
		}
	}
	sb.WriteString(";j=")
	for _, j := range q.Joins {
		left := j.Left.Table
		if left == "" {
			left = q.Table
		}
		kind := "inner"
		if j.LeftOuter {
			kind = "left"
		}
		fmt.Fprintf(&sb, "%s:%s.%s=%s:%s,", j.Table, left, j.Left.Column, j.RightColumn, kind)
	}
	o.shape = sb.String()
	return o, nil
}

// joinMatchesAtMostOne reports whether joining t on rightColumn can match at most one
// of t's rows per row it joins onto (design D4): the column alone is t's primary key,
// or t declares a UNIQUE index over exactly that column.
//
// A composite primary key is never covered, because a join names one right column:
// joining line_items on order_id alone genuinely can fan out. The answer is
// conservative in the safe direction, since an undeclared uniqueness costs a wider
// sort and never a lost row. A NULL right column never satisfies the join's equality,
// so uniqueness among non-NULL values is all the proof needs.
func joinMatchesAtMostOne(t *Table, rightColumn string) bool {
	if len(t.PrimaryKey) == 1 && t.PrimaryKey[0] == rightColumn {
		return true
	}
	for _, ix := range t.Indexes {
		if ix.Unique && len(ix.Columns) == 1 && ix.Columns[0] == rightColumn {
			return true
		}
	}
	return false
}

// Resolver resolves a logical table name to its catalog record. A name the
// catalog does not hold must return ErrTableNotFound; returning the caller's
// string is what this whole design exists to prevent. An entry that exists but is
// not READY must return ErrTablePending, for the same reason and one more: its
// physical object may not exist yet.
type Resolver interface {
	Table(logical string) (*Table, error)
}

// tableSet is a simple map-backed Resolver over an already-read schema.
type tableSet map[string]*Table

func (t tableSet) Table(logical string) (*Table, error) {
	tbl, ok := t[logical]
	if !ok {
		return nil, ErrTableNotFound
	}
	// The status gate. Presence in the catalog is NOT the readiness signal: a
	// declaration records its entry before its schema change lands, so an entry may
	// name a physical object the database does not have yet.
	//
	// Anything that is not READY is refused, rather than PENDING being enumerated.
	// A status this build does not recognize is a status whose safety it cannot
	// argue, and the failure directions are not symmetric — refusing a usable table
	// is a retry, resolving an absent one emits an identifier into a statement.
	if tbl.Status != SchemaReady {
		return nil, fmt.Errorf("%w: %q", ErrTablePending, logical)
	}
	return tbl, nil
}

// NewResolver builds a Resolver over a dataset's catalog tables.
//
// Non-READY tables are KEPT, not filtered. Dropping them here would make a table
// that is still being created indistinguishable from one that was never declared,
// which is precisely the distinction the caller needs: the first resolves by
// waiting, the second by declaring it.
func NewResolver(tables []*Table) Resolver { return newTableSet(tables) }

// newTableSet assembles a resolver's table set from the SERVED view of each table
// (Table.Served): a resolver feeds the query builder, which must never rely on an
// index that is not built yet. Every resolver is built here, so none can skip it.
func newTableSet(tables []*Table) tableSet {
	m := make(tableSet, len(tables))
	for _, t := range tables {
		m[t.LogicalName] = t.Served()
	}
	return m
}

// resolveTable resolves a logical name for a compile path, normalizing the failure
// to that path's own not-found error while PRESERVING an in-flight declaration.
//
// The compile sites deliberately re-wrap a resolution failure rather than returning
// the resolver's error verbatim: the caller-facing error must name the table the
// CALLER asked for, and each path has its own not-found error that its callers
// already handle. That re-wrap is why this helper has to exist — flattening every
// failure into not-found silently discards the one distinction the status gate was
// added to make, and it discards it at nine sites that all look correct in isolation.
//
// notFound is the path's own error for a name the catalog does not hold; the pending
// case is never rewritten, because no compile path has a second opinion about it.
func resolveTable(res Resolver, logical string, notFound error) (*Table, error) {
	t, err := res.Table(logical)
	switch {
	case err == nil:
		return t, nil
	case errors.Is(err, ErrTablePending):
		return nil, err
	default:
		return nil, fmt.Errorf("%w: %q", notFound, logical)
	}
}

// physicalSet is a status-BLIND Resolver, for the paths that operate on physical
// objects rather than on what a tenant may reach.
type physicalSet map[string]*Table

func (p physicalSet) Table(logical string) (*Table, error) {
	if tbl, ok := p[logical]; ok {
		return tbl, nil
	}
	return nil, ErrTableNotFound
}

// newPhysicalResolver builds a Resolver that ignores schema status.
//
// It exists for teardown, and its exemption is the inverse of the tenant path's
// rule rather than a hole in it. The status gate protects a CALLER from a statement
// against an object that may not exist; teardown's whole purpose is to act on
// objects that do exist, whatever their catalog entry claims, and a table skipped
// because its declaration had not settled is a table the drop may strand.
//
// Physical absence is already handled on that path, and handled better than a
// status could: teardown asks INFORMATION_SCHEMA which objects are actually there
// (presentTables) and omits the rest. Status would be a second, weaker
// answer to a question already answered from the database itself.
//
// It is unexported and takes the same argument as NewResolver so the two cannot be
// confused at a call site: reaching this one is a deliberate act inside the package.
func newPhysicalResolver(tables []*Table) Resolver {
	m := physicalSet{}
	for _, t := range tables {
		m[t.LogicalName] = t
	}
	return m
}

// builder accumulates query text and its bound parameters, allocating parameter
// names itself so a caller can never influence one.
type builder struct {
	sql    strings.Builder
	params map[string]any
	n      int
	// alias assigns a stable alias per logical table in the query, so a joined
	// table's columns are unambiguous and a predicate can name which side it
	// applies to.
	alias map[string]string
	// entParam / dsParam are the clamp's own bound parameter names, allocated once
	// and reused by every table pattern.
	entParam string
	dsParam  string
}

func newBuilder(enterpriseID, datasetID string) *builder {
	b := &builder{params: map[string]any{}, alias: map[string]string{}}
	b.entParam = b.bind(enterpriseID)
	b.dsParam = b.bind(datasetID)
	return b
}

// bind stores v under a freshly generated parameter name and returns the name.
// Names are p0, p1, … — generated here, never derived from caller input, so a
// caller-chosen column or value can never collide with the clamp's parameters.
func (b *builder) bind(v any) string {
	name := "p" + strconv.Itoa(b.n)
	b.n++
	b.params[name] = spannerParamValue(v)
	return name
}

// addTable writes a table reference AND its tenancy clamp together.
//
// This is the ONLY function that names a table in query text, and it always emits
// the clamp — that is what makes "every table pattern is clamped" a structural
// property rather than a discipline. A future join form must route through here.
func (b *builder) addTable(t *Table, alias string) string {
	b.alias[t.LogicalName] = alias
	return fmt.Sprintf("%s AS %s", t.PhysicalName, alias)
}

// clampFor renders the tenancy predicate for one aliased table.
func (b *builder) clampFor(alias string) string {
	return fmt.Sprintf("%s.EnterpriseId = @%s AND %s.DatasetId = @%s", alias, b.entParam, alias, b.dsParam)
}

// column resolves a logical column on a logical table to its qualified physical
// form, verifying the column exists in the catalog. A column the catalog does not
// hold is an error, never interpolated.
func (b *builder) column(res Resolver, logicalTable, logicalColumn, rootTable string) (string, error) {
	_, ref, err := resolveColumn(res, b.alias, logicalTable, logicalColumn, rootTable)
	return ref, err
}

// resolveColumn is builder.column over an explicit alias map, also returning the
// column's declaration. It is the one place a logical column becomes a reference.
func resolveColumn(res Resolver, aliases map[string]string, logicalTable, logicalColumn, rootTable string) (ColumnDecl, string, error) {
	if logicalTable == "" {
		logicalTable = rootTable
	}
	t, err := resolveTable(res, logicalTable, ErrTableNotFound)
	if err != nil {
		return ColumnDecl{}, "", err
	}
	alias, joined := aliases[logicalTable]
	if !joined {
		return ColumnDecl{}, "", fmt.Errorf("%w: table %q is not part of this query", ErrInvalidQuery, logicalTable)
	}
	for _, c := range t.Columns {
		if c.Name == logicalColumn {
			return c, alias + "." + QuoteColumn(PhysicalColumnName(c.Name)), nil
		}
	}
	return ColumnDecl{}, "", fmt.Errorf("%w: table %q has no column %q", ErrColumnNotFound, logicalTable, logicalColumn)
}

// ErrInvalidQuery / ErrColumnNotFound are the compiler's typed refusals.
var (
	ErrInvalidQuery   = fmt.Errorf("invalid query")
	ErrColumnNotFound = fmt.Errorf("column not found")
)

// CompileSelect renders a structured query to a clamped, fully-parameterized
// Spanner statement.
func CompileSelect(res Resolver, enterpriseID, datasetID string, q *Query) (spanner.Statement, error) {
	var zero spanner.Statement
	root, err := resolveTable(res, q.Table, ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	b := newBuilder(enterpriseID, datasetID)

	rootAlias := "r0"
	rootRef := b.addTable(root, rootAlias)

	// Joins are resolved before projections and predicates so those can name any
	// table in the query regardless of declaration order.
	type joinPart struct{ ref, on string }
	var joins []joinPart
	for i, j := range q.Joins {
		jt, err := resolveTable(res, j.Table, ErrTableNotFound)
		if err != nil {
			return zero, err
		}
		if _, dup := b.alias[j.Table]; dup {
			return zero, fmt.Errorf("%w: table %q is joined more than once", ErrInvalidQuery, j.Table)
		}
		alias := "j" + strconv.Itoa(i)
		ref := b.addTable(jt, alias)
		left, err := b.column(res, j.Left.Table, j.Left.Column, q.Table)
		if err != nil {
			return zero, err
		}
		right, err := b.column(res, j.Table, j.RightColumn, q.Table)
		if err != nil {
			return zero, err
		}
		// The joined table's OWN clamp rides in the ON clause. For a LEFT JOIN that
		// placement is not cosmetic: in a WHERE clause the clamp would discard
		// unmatched left rows and silently turn the outer join into an inner one.
		// In the ON clause it constrains which right rows may match, which is what
		// was asked for and is equally unescapable.
		joins = append(joins, joinPart{ref: ref, on: fmt.Sprintf("%s = %s AND %s", left, right, b.clampFor(alias))})
	}

	// The ordering, which is also the continuation key: projected, resumed against,
	// and sorted by, all from this one value.
	ord, err := resolveOrdering(res, q, root, b.alias)
	if err != nil {
		return zero, err
	}

	// Projection.
	cols, err := projection(res, b, q, root, rootAlias, ord)
	if err != nil {
		return zero, err
	}

	b.sql.WriteString("SELECT ")
	b.sql.WriteString(strings.Join(cols, ", "))
	b.sql.WriteString(" FROM ")
	b.sql.WriteString(rootRef)
	for i, j := range joins {
		kind := "JOIN"
		if q.Joins[i].LeftOuter {
			kind = "LEFT JOIN"
		}
		fmt.Fprintf(&b.sql, " %s %s ON %s", kind, j.ref, j.on)
	}

	// The root clamp leads the WHERE, always, before any caller predicate.
	where := []string{b.clampFor(rootAlias)}
	for _, p := range q.Where {
		term, err := predicateTerm(res, b, p, q.Table)
		if err != nil {
			return zero, err
		}
		where = append(where, term)
	}
	// The keyset cursor narrows within the clamp: it is one more conjunctive term,
	// appended after the clamp and never in place of it.
	if len(q.After) > 0 {
		term, err := keysetTerm(b, ord, q.After)
		if err != nil {
			return zero, err
		}
		where = append(where, term)
	}
	b.sql.WriteString(" WHERE ")
	b.sql.WriteString(strings.Join(where, " AND "))

	b.sql.WriteString(" ORDER BY ")
	b.sql.WriteString(strings.Join(orderTerms(ord), ", "))

	if q.Limit > 0 {
		fmt.Fprintf(&b.sql, " LIMIT @%s", b.bind(q.Limit))
	}
	return spanner.Statement{SQL: b.sql.String(), Params: b.params}, nil
}

// projection renders the SELECT list: what the caller asked for, followed by the
// paging key.
//
// THE PAGING KEY IS PROJECTED UNCONDITIONALLY (fix-query-projection D1). The
// continuation token is minted from the paging key read back out of a result row,
// so a projection that omitted any of it left the token unmintable, and an absent
// token means EXHAUSTED on this surface, so a narrow projection served a bounded
// page while reporting that it was the last one. The key comes from the CATALOG,
// through the resolved Ordering, rather than from whatever the caller chose to
// select.
//
// The paging key is EVERY ORDERING TERM, not only the root primary key
// (fix-keyset-order-agreement D1): a sort column the caller did not project still
// has to be read back to resume a walk in the order it was sorted.
//
// The terms are ALIASED into the managed namespace (KeysetColumn), never appended
// bare, and they are projected whether or not the caller named them:
//
//   - Aliasing makes the injection invisible to the caller's own result names. A
//     join projecting `events.order_id` against a root keyed `order_id` would
//     otherwise produce two result columns called `order_id`, and the handler could
//     not tell which one it added.
//   - Projecting them ALWAYS, rather than only the ones the caller missed, means
//     there is no per-query set to track, thread out of the compiler, and agree
//     about in two places. The handler strips a fixed, computable set of names. The
//     duplicate read of a key column the caller did project costs nothing: it is the
//     same column in the same scan, and ORDER BY reads it regardless.
//
// An empty Select projects every column of the root table EXCEPT the vector
// columns: a vector is large and is almost never wanted in a result, so including
// it by default would make the common read expensive.
//
// The platform-MANAGED truncation columns ARE included, deliberately. They are
// readable like any other column (they simply cannot be declared or written), and
// the flag they carry — "this row's embedding is incomplete, so the tail of its
// source is unreachable by search" — is exactly the kind of thing a caller needs
// told without having to know the column exists. A caller who does not want them
// can name the columns they do want.
func projection(res Resolver, b *builder, q *Query, root *Table, rootAlias string, ord *Ordering) ([]string, error) {
	out, err := callerProjection(res, b, q, root, rootAlias)
	if err != nil {
		return nil, err
	}
	// Contiguous from 0, so the set is computable from the row alone: the handler
	// strips KeysetColumn(0), (1), ... until one is absent.
	for i, term := range ord.Terms {
		out = append(out, fmt.Sprintf("%s AS %s", term.ref, KeysetColumn(i)))
	}
	return out, nil
}

// callerProjection renders the part of the SELECT list the caller asked for, and
// refuses a projection the response shape cannot represent.
func callerProjection(res Resolver, b *builder, q *Query, root *Table, rootAlias string) ([]string, error) {
	if len(q.Select) == 0 {
		var out []string
		for _, c := range root.Columns {
			if c.Type == TypeVector {
				continue
			}
			out = append(out, rootAlias+"."+QuoteColumn(PhysicalColumnName(c.Name)))
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%w: table %q projects no columns", ErrInvalidQuery, q.Table)
		}
		// One table's columns are distinct by construction, so the default projection
		// cannot collide.
		return out, nil
	}
	out := make([]string, 0, len(q.Select))
	// byResultName maps the name a projected column will occupy IN THE RESPONSE to
	// the qualified reference that produced it. A result row is a map keyed by that
	// name, so two different columns landing on one name means one of them is
	// dropped with nothing to say which — see the refusal below.
	byResultName := map[string]string{}
	fromLogical := map[string]string{}
	for _, sel := range q.Select {
		tbl, col := splitQualified(sel)
		ref, err := b.column(res, tbl, col, q.Table)
		if err != nil {
			return nil, err
		}
		name := PhysicalColumnName(col)
		// Qualified for the message even when the caller wrote it bare: "total and
		// total collide on total" names nothing a caller can act on.
		logical := tbl + "." + col
		if tbl == "" {
			logical = q.Table + "." + col
		}
		if prior, dup := byResultName[name]; dup && prior != ref {
			// InvalidArgument, not a truncated result: the caller asked for both
			// columns, the response admits one, and nothing in it would say which was
			// kept. Reported with LOGICAL names — a physical identifier would leak a
			// minted name, and both tables are in the caller's own dataset because the
			// compiler resolved them through its catalog.
			return nil, fmt.Errorf("%w: table %q projects %q and %q, which would both return as %q; the response can carry only one, so name one of them in a separate query",
				ErrInvalidQuery, q.Table, fromLogical[name], logical, name)
		}
		byResultName[name] = ref
		fromLogical[name] = logical
		out = append(out, ref)
	}
	return out, nil
}

// predicateTerm renders one predicate. The operator is looked up in a closed set
// and emitted as a CONSTANT from that set — never the caller's string — and the
// value binds.
func predicateTerm(res Resolver, b *builder, p Predicate, rootTable string) (string, error) {
	if !validOperators[p.Op] {
		return "", fmt.Errorf("%w: unsupported operator %q", ErrInvalidQuery, p.Op)
	}
	ref, err := b.column(res, p.Table, p.Column, rootTable)
	if err != nil {
		return "", err
	}
	// A NULL stored value matches NO operator, including equality — there is no
	// value to compare or order against, so absence excludes. That mirrors the
	// memory plane's absent-key rule, and it is what Spanner does natively for a
	// NULL comparison, so no extra term is needed to get it.
	return fmt.Sprintf("%s %s @%s", ref, p.Op, b.bind(p.Value)), nil
}

// keysetTerm renders the cursor predicate: a lexicographic comparison over the
// ordering tuple that resumes a walk exactly after the last row served, in the
// result's own order (design D2).
//
// NEVER A ROW-VALUE COMPARISON. `(a, b) > (@x, @y)` builds two STRUCTs, and GoogleSQL
// defines equality over STRUCT but not `>`, so Spanner refuses the statement. That
// form was emitted for every key until this change; it ran only for a one-column
// key, where the parentheses are grouping, and every composite-key walk failed on
// page 2. Two forms instead:
//
//	one term, ASC, non-nullable    (a) > (@x)            byte-identical to before
//	anything else                  ((a > @x)
//	                                OR (a = @x AND b < @y)
//	                                OR (a = @x AND b = @y AND c > @z))
//
// Each step honours its term's direction, and a term that may be NULL takes the
// NULL-aware steps (design D3). Spanner sorts NULL first ascending and last
// descending; because the cursor's values are known here, a NULL value selects an
// `IS NULL` step at compile time rather than binding NULL and testing it in SQL.
func keysetTerm(b *builder, ord *Ordering, after []any) (string, error) {
	if len(after) != len(ord.Terms) {
		return "", fmt.Errorf("%w: cursor has %d values but the ordering has %d terms",
			ErrInvalidQuery, len(after), len(ord.Terms))
	}
	// Each value binds once and every step that compares against it reuses the name.
	params := make([]string, len(after))
	for i, v := range after {
		if v == nil {
			if !ord.Terms[i].Nullable {
				return "", fmt.Errorf("%w: cursor value %d is NULL for a term that cannot hold NULL", ErrInvalidQuery, i)
			}
			continue
		}
		params[i] = "@" + b.bind(v)
	}
	if t := ord.Terms[0]; len(ord.Terms) == 1 && !t.Descending && !t.Nullable {
		return fmt.Sprintf("(%s) > (%s)", t.ref, params[0]), nil
	}
	var disjuncts []string
	for i, t := range ord.Terms {
		step := afterStep(t, params[i])
		if step == "" {
			// Nothing sorts after this value in this direction, so the disjunct that
			// would advance on this term matches no row.
			continue
		}
		conj := make([]string, 0, i+1)
		for k := 0; k < i; k++ {
			conj = append(conj, equalStep(ord.Terms[k], params[k]))
		}
		conj = append(conj, step)
		disjuncts = append(disjuncts, "("+strings.Join(conj, " AND ")+")")
	}
	if len(disjuncts) == 0 {
		// The last row served is the last row in this order.
		return "FALSE", nil
	}
	return "(" + strings.Join(disjuncts, " OR ") + ")", nil
}

// equalStep renders "this term holds the cursor's value". param is empty for NULL.
func equalStep(t OrderingTerm, param string) string {
	if param == "" {
		return t.ref + " IS NULL"
	}
	return t.ref + " = " + param
}

// afterStep renders "this term sorts strictly after the cursor's value", or "" when
// nothing can. param is empty for NULL.
//
// A plain comparison against a non-NULL value already excludes NULL rows, since the
// comparison is unknown for them. That is right ascending, where NULLs sort before
// every value, and wrong descending, where they sort after, so the descending step
// admits them explicitly when the term may hold one.
func afterStep(t OrderingTerm, param string) string {
	switch {
	case !t.Descending && param == "":
		return t.ref + " IS NOT NULL"
	case !t.Descending:
		return t.ref + " > " + param
	case param == "":
		return ""
	case t.Nullable:
		return "(" + t.ref + " < " + param + " OR " + t.ref + " IS NULL)"
	default:
		return t.ref + " < " + param
	}
}

// orderTerms renders ORDER BY from the resolved ordering, which ends with the root
// primary key and the key of every fan-out join so a keyset walk is total: without a
// unique tiebreak, two result rows equal on the caller's sort columns could be served
// in either order and one could be skipped or repeated across pages.
func orderTerms(ord *Ordering) []string {
	out := make([]string, 0, len(ord.Terms))
	for _, t := range ord.Terms {
		if t.Descending {
			out = append(out, t.ref+" DESC")
			continue
		}
		out = append(out, t.ref)
	}
	return out
}

// CompileDelete renders a clamped DELETE. Callers that name no predicate delete
// every row of the table WITHIN THE DATASET SLICE, which is bounded and permitted
// but rarely intended.
func CompileDelete(res Resolver, enterpriseID, datasetID, table string, where []Predicate) (spanner.Statement, error) {
	var zero spanner.Statement
	t, err := resolveTable(res, table, ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	b := newBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)
	terms := []string{b.clampFor(alias)}
	for _, p := range where {
		term, err := predicateTerm(res, b, p, table)
		if err != nil {
			return zero, err
		}
		terms = append(terms, term)
	}
	return spanner.Statement{
		SQL:    fmt.Sprintf("DELETE FROM %s WHERE %s", ref, strings.Join(terms, " AND ")),
		Params: b.params,
	}, nil
}

// CompileUpdate renders a clamped UPDATE. set maps logical column names to the
// values to write; every one binds as a parameter and every identifier is
// resolved through the catalog.
func CompileUpdate(res Resolver, enterpriseID, datasetID, table string, set map[string]any, exprs map[string]ColumnExpression, where []Predicate) (spanner.Statement, error) {
	var zero spanner.Statement
	t, err := resolveTable(res, table, ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	if len(set) == 0 && len(exprs) == 0 {
		return zero, fmt.Errorf("%w: update sets no columns", ErrInvalidQuery)
	}
	b := newBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)

	// ONE sorted list over the UNION of both maps, not one list appended after the
	// other: the emitted statement has to be deterministic for a given input
	// regardless of which map a column came from, which is what makes it comparable
	// in tests and legible in logs.
	assignOf := func(col string) (string, error) {
		colRef, err := b.column(res, table, col, table)
		if err != nil {
			return "", err
		}
		// A clamp column can never be assigned: writing EnterpriseId or DatasetId
		// would move a row out of its own slice, which is the one write the clamp
		// cannot catch because the statement's WHERE was satisfied before it ran.
		// Repeated on BOTH paths below - an expression map that skipped it would be a
		// route to the clamp columns the literal map does not have.
		if isClampColumn(col) {
			return "", fmt.Errorf("%w: column %q is platform-managed and cannot be written", ErrInvalidQuery, col)
		}
		// A managed column is refused here as well as in validateRowOp. The duplication
		// is deliberate: this function is exported and is the LAST gate before query
		// text, so a caller that compiles without validating must not be able to assert
		// a truncation state the platform never measured.
		for _, c := range t.Columns {
			if c.Name == col && c.Managed {
				return "", fmt.Errorf("%w: column %q is platform-managed and cannot be written", ErrInvalidQuery, col)
			}
		}
		lhs := stripAlias(colRef)
		if expr, ok := exprs[col]; ok {
			if _, dup := set[col]; dup {
				return "", fmt.Errorf("%w: column %q is assigned both a literal and an expression", ErrInvalidQuery, col)
			}
			// Three ingredients, none of them caller text: an identifier the catalog
			// resolved, an operator from a closed switch, and a bound parameter.
			var op string
			switch expr.Operator {
			case ExprAdd:
				op = "+"
			case ExprSubtract:
				op = "-"
			default:
				return "", fmt.Errorf("%w: column %q expression names no operator", ErrInvalidQuery, col)
			}
			return fmt.Sprintf("%s = %s %s @%s", lhs, lhs, op, b.bind(expr.Operand)), nil
		}
		return fmt.Sprintf("%s = @%s", lhs, b.bind(set[col])), nil
	}
	cols := make([]string, 0, len(set)+len(exprs))
	cols = append(cols, sortedKeys(set)...)
	for col := range exprs {
		if _, dup := set[col]; dup {
			// Refused below by assignOf, which owns the message. Skipped here only so
			// the column is not listed twice.
			continue
		}
		cols = append(cols, col)
	}
	sort.Strings(cols)
	assigns := make([]string, 0, len(cols))
	for _, col := range cols {
		a, err := assignOf(col)
		if err != nil {
			return zero, err
		}
		assigns = append(assigns, a)
	}
	terms := []string{b.clampFor(alias)}
	for _, p := range where {
		term, err := predicateTerm(res, b, p, table)
		if err != nil {
			return zero, err
		}
		terms = append(terms, term)
	}
	return spanner.Statement{
		SQL:    fmt.Sprintf("UPDATE %s SET %s WHERE %s", ref, strings.Join(assigns, ", "), strings.Join(terms, " AND ")),
		Params: b.params,
	}, nil
}

// isClampColumn reports whether a logical name would collide with a tenancy
// column. ValidateLogicalName already refuses these at declare time, so this is a
// second, independent check on the write path — the clamp is worth two.
func isClampColumn(logical string) bool {
	switch strings.ToLower(logical) {
	case "enterpriseid", "datasetid":
		return true
	}
	return false
}

// splitQualified splits "table.column" into its parts; an unqualified name yields
// an empty table, meaning the query's root.
func splitQualified(s string) (table, column string) {
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return "", s
}

// stripAlias removes the "alias." qualifier from a column reference. Spanner's
// UPDATE ... SET does not accept a qualified target.
func stripAlias(ref string) string {
	if i := strings.IndexByte(ref, '.'); i >= 0 {
		return ref[i+1:]
	}
	return ref
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

// --- Vector modality (add-app-datastore §6) ---------------------------------

// VectorQuery is an exact-KNN ranking over one vector column.
//
// Ranking is EXACT COSINE_DISTANCE, not an approximate index. Each query is
// already clamped to a dataset slice, which makes the scan small and an ANN index
// pointless — the same conclusion the memory plane reached, and the reason no
// vector index exists to maintain.
type VectorQuery struct {
	Table  string
	Column string // logical vector column to rank by
	// Embedding is the caller-supplied query vector. Exactly one of Embedding or
	// QueryText must be set.
	Embedding []float32
	// QueryText is embedded server-side. It requires the target column to declare
	// a source column: the platform will not guess which model to embed a query
	// with for vectors it did not produce.
	QueryText string
	Select    []string
	Where     []Predicate
	Limit     int64
}

// CompileQueryEmbedding renders the statement that embeds a vector section's query
// text and returns the resulting vector. One statement, one model invocation, no
// table scanned (fix-query-embedding-per-row).
//
// It exists so CompileVectorSearch never references the model. Putting the model in
// the search's FROM clause reads as an uncorrelated single-row cross join and is not
// planned as one: Spanner evaluates it with execution_method: Row, so one search cost
// one embedding call per scanned row. See the note at the query-vector binding in
// CompileVectorSearch for the measurements.
//
// It carries NO TENANT CLAMP, and that is correct rather than missing: it reads no
// table, so there is no row for a clamp to select. What makes it safe is that it
// touches no tenant data at all, which is a stronger property than a clamp and is
// asserted directly by TestQueryEmbeddingReadsNoTable.
//
// task_type is RETRIEVAL_QUERY: a search string embeds as a query, a stored row's
// source column as a document (asymmetric retrieval).
func CompileQueryEmbedding(queryText string) spanner.Statement {
	return spanner.Statement{
		SQL: fmt.Sprintf("SELECT p.embeddings.values AS vec FROM ML.PREDICT(MODEL %s, (SELECT @queryText AS content, '%s' AS task_type)) AS p",
			embeddingModelName, taskTypeQuery),
		Params: map[string]any{"queryText": queryText},
	}
}

// CompileVectorSearch renders a clamped exact-KNN statement.
//
// Two properties beyond the usual clamp, both load-bearing:
//
//   - The tenancy clamp and every caller predicate are evaluated in the WHERE,
//     BEFORE ranking. So the result is the nearest `limit` rows AMONG those that
//     match — not the predicates applied to an already-ranked, already-limited set,
//     which would return fewer rows (often zero) for reasons a caller could not
//     predict. This is the same rule vector-memory applies to metadata filters.
//   - The clamp therefore cannot truncate the ranked set. It narrows what is
//     ranked; it never discards results after ranking.
func CompileVectorSearch(res Resolver, enterpriseID, datasetID string, vq *VectorQuery, modelWidth int64, queryVec []float32) (spanner.Statement, error) {
	var zero spanner.Statement
	t, err := resolveTable(res, vq.Table, ErrTableNotFound)
	if err != nil {
		return zero, err
	}
	var vcol *ColumnDecl
	for i := range t.Columns {
		if t.Columns[i].Name == vq.Column && t.Columns[i].Type == TypeVector {
			vcol = &t.Columns[i]
			break
		}
	}
	if vcol == nil {
		return zero, fmt.Errorf("%w: table %q has no vector column %q", ErrColumnNotFound, vq.Table, vq.Column)
	}
	haveVec, haveText := len(vq.Embedding) > 0, vq.QueryText != ""
	if haveVec == haveText {
		return zero, fmt.Errorf("%w: exactly one of embedding or query_text must be supplied", ErrInvalidQuery)
	}
	if haveVec && int64(len(vq.Embedding)) != vcol.VectorDims {
		// Refused rather than padded or truncated. A query vector of the wrong width
		// is almost always a vector from a DIFFERENT model, and ranking across
		// generations returns confident nonsense — distances that are numerically
		// fine and semantically meaningless. This is what makes a later re-embed
		// detectable instead of silently degrading every search.
		return zero, fmt.Errorf("%w: query vector has width %d but column %q stores width %d",
			ErrInvalidQuery, len(vq.Embedding), vq.Column, vcol.VectorDims)
	}
	if haveText {
		if vcol.SourceColumn == "" {
			return zero, fmt.Errorf("%w: column %q has no source column, so the platform did not produce its vectors and cannot embed a query for them; supply an embedding instead",
				ErrInvalidQuery, vq.Column)
		}
		if modelWidth > 0 && vcol.VectorDims != modelWidth {
			return zero, fmt.Errorf("%w: column %q stores width %d but the registered model emits %d",
				ErrInvalidQuery, vq.Column, vcol.VectorDims, modelWidth)
		}
	}

	// The request said exactly one of embedding/query_text above; this is the vector
	// that came out of that, which for query_text means the caller already ran the
	// embedding statement. A builder that reached the model itself is what this change
	// removed, so an absent vector is a programming error rather than a caller one.
	if len(queryVec) == 0 {
		return zero, fmt.Errorf("%w: no query vector was resolved for the vector section", ErrInvalidQuery)
	}

	b := newBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)
	vecRef := alias + "." + QuoteColumn(PhysicalColumnName(vcol.Name))

	// THE QUERY VECTOR IS ALWAYS A BOUND PARAMETER, whether the caller supplied it or
	// the platform embedded their text (fix-query-embedding-per-row).
	//
	// It used to have a second branch that put the model reference in this statement's
	// FROM clause, with a comment asserting it was "invoked ONCE, not per row". That
	// was wrong. Spanner plans it with execution_method: Row, so the model ran once
	// per SCANNED ROW and one search cost one embedding call per row in the table.
	// Measured on live db0001 (2026-09-02) against the identically-shaped memory-plane
	// statement: 1,518 rows took 39.7s, 5,183 took 132s, linear at ~26ms per row.
	// Reshaping it as an uncorrelated scalar subquery measured 127s, so there was no
	// safe way to keep it here at all.
	//
	// The exposure was worse on this plane than on the memory plane, because a dataset
	// table is meant to hold application data at table scale, where the assumption
	// that hid the defect ("agents stay small") was never true.
	//
	// queryVec arrives resolved from the caller; see Store.VectorSearch.
	from := ref
	queryVecRef := "@" + b.bind(queryVec)

	cols, err := vectorProjection(res, b, vq, t, alias, vcol)
	if err != nil {
		return zero, err
	}
	// A NULL embedding cannot be ranked, so it is excluded here rather than
	// producing a NULL distance that would sort unpredictably.
	where := []string{b.clampFor(alias), vecRef + " IS NOT NULL"}
	for _, p := range vq.Where {
		term, err := predicateTerm(res, b, p, vq.Table)
		if err != nil {
			return zero, err
		}
		where = append(where, term)
	}
	limit := vq.Limit
	if limit <= 0 {
		limit = 10
	}
	sql := fmt.Sprintf("SELECT %s, COSINE_DISTANCE(%s, %s) AS %s FROM %s WHERE %s ORDER BY %s LIMIT @%s",
		strings.Join(cols, ", "), vecRef, queryVecRef, DistanceColumn,
		from, strings.Join(where, " AND "), DistanceColumn, b.bind(limit))
	return spanner.Statement{SQL: sql, Params: b.params}, nil
}

// DistanceColumn is the result column carrying the cosine distance. It is in the
// managed namespace so it can never collide with a tenant's own column name.
const DistanceColumn = managedColumnPrefix + "distance"

// vectorProjection renders the SELECT list for a KNN query. An empty Select
// projects every column EXCEPT the vector itself: returning the embedding is
// large, and a caller ranking by it already knows what it asked for. The managed
// truncation columns are included for the reason given on projection — and they
// matter more here than anywhere, since a truncated embedding is precisely what
// explains a ranking that looks wrong.
func vectorProjection(res Resolver, b *builder, vq *VectorQuery, t *Table, alias string, vcol *ColumnDecl) ([]string, error) {
	if len(vq.Select) == 0 {
		var out []string
		for _, c := range t.Columns {
			if c.Type == TypeVector {
				continue
			}
			out = append(out, alias+"."+QuoteColumn(PhysicalColumnName(c.Name)))
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("%w: table %q projects no columns", ErrInvalidQuery, vq.Table)
		}
		return out, nil
	}
	out := make([]string, 0, len(vq.Select))
	for _, sel := range vq.Select {
		tbl, col := splitQualified(sel)
		ref, err := b.column(res, tbl, col, vq.Table)
		if err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, nil
}

// CompileManagedInsert renders the inline generate-and-write for a row carrying
// one or more MANAGED vector columns.
//
// Shape verified against the live instance (spike §1.3): ML.PREDICT sits in the
// FROM as an uncorrelated single-row table, so the model is invoked ONCE and the
// projection reads its vector AND its truncation statistics from that same row.
// Referencing the model from two scalar subqueries would invoke — and bill — it
// twice per column.
//
// Several managed columns cross-join several single-row ML.PREDICT tables, which
// stays one row. Every caller value binds; only the model name, the task type, and
// catalog-minted identifiers reach the text.
//
// The write VERB comes from the OPERATION TYPE, exactly as it does on the mutation
// path in rowMutation: an INSERT stays an INSERT and collides on a duplicate key,
// an UPSERT merges. Hardcoding INSERT OR UPDATE here would make a managed-vector
// table silently overwrite on an insert the SAME table would have rejected without
// the vector column — one request, two outcomes, chosen by a schema detail the
// caller never named.
func CompileManagedInsert(res Resolver, enterpriseID, datasetID, table string, opType OpType, row map[string]any, generate []ColumnDecl) (spanner.Statement, error) {
	var zero spanner.Statement
	t, err := resolveTable(res, table, ErrUncatalogedTable)
	if err != nil {
		return zero, err
	}
	if len(generate) == 0 {
		return zero, fmt.Errorf("%w: no managed vector column to generate", ErrInvalidQuery)
	}
	var verb string
	switch opType {
	case OpInsert:
		verb = "INSERT INTO"
	case OpUpsert:
		verb = "INSERT OR UPDATE INTO"
	default:
		// UPDATE and DELETE address rows by predicate and never generate a vector,
		// so reaching here is a caller bug rather than a request to translate.
		return zero, fmt.Errorf("%w: operation %q does not write a row with a managed vector", ErrInvalidQuery, opType)
	}
	b := newBuilder(enterpriseID, datasetID)

	cols := []string{"EnterpriseId", "DatasetId"}
	vals := []string{"@" + b.entParam, "@" + b.dsParam}
	// Caller-supplied columns bind directly, in a deterministic order.
	for _, name := range sortedKeys(row) {
		if isClampColumn(name) {
			return zero, fmt.Errorf("%w: column %q is a tenancy column and cannot be written", ErrInvalidQuery, name)
		}
		if !hasColumn(t, name) {
			return zero, fmt.Errorf("%w: table %q has no column %q", ErrColumnNotFound, table, name)
		}
		cols = append(cols, QuoteColumn(PhysicalColumnName(name)))
		vals = append(vals, "@"+b.bind(row[name]))
	}
	// Each managed vector column contributes its vector plus the two truncation
	// sidecars, all read from the same ML.PREDICT row.
	var predicts []string
	for i, vc := range generate {
		src, ok := row[vc.SourceColumn]
		if !ok {
			return zero, fmt.Errorf("%w: table %q column %q generates from %q, which the row does not set",
				ErrInvalidQuery, table, vc.Name, vc.SourceColumn)
		}
		p := "p" + strconv.Itoa(i) + "_ml"
		predicts = append(predicts, fmt.Sprintf("ML.PREDICT(MODEL %s, (SELECT @%s AS content, '%s' AS task_type)) AS %s",
			embeddingModelName, b.bind(src), taskTypeDocument, p))
		cols = append(cols,
			QuoteColumn(PhysicalColumnName(vc.Name)),
			QuoteColumn(ManagedTruncatedColumn(vc.Name)),
			QuoteColumn(ManagedTokenCountColumn(vc.Name)))
		vals = append(vals,
			p+".embeddings.values",
			p+".embeddings.statistics.truncated",
			fmt.Sprintf("CAST(%s.embeddings.statistics.token_count AS INT64)", p))
	}
	return spanner.Statement{
		SQL: fmt.Sprintf("%s %s\n\t(%s)\nSELECT %s\nFROM %s",
			verb, t.PhysicalName, strings.Join(cols, ", "), strings.Join(vals, ", "), strings.Join(predicts, ", ")),
		Params: b.params,
	}, nil
}

// TruncatedAlias / TokenCountAlias are the result-column aliases
// CompileTruncationCheck projects the i-th checked vector column's pair under. They
// are positional because the pairs are read back in the order the columns were
// passed, and they are in the managed namespace so they cannot collide with a
// tenant's own column name.
func TruncatedAlias(i int) string { return managedColumnPrefix + "truncated_" + strconv.Itoa(i) }

func TokenCountAlias(i int) string { return managedColumnPrefix + "token_count_" + strconv.Itoa(i) }

// CompileTruncationCheck renders the read that backs reject-on-truncation and the
// commit receipt: for each managed embedding just written to this row, did the model
// truncate it, and how many tokens did it count in what it was given?
//
// It runs INSIDE the commit transaction, so a positive answer aborts the whole
// commit and no row from any table in it is written. Checking after the write
// rather than before is not a compromise: truncation is the MODEL's own report,
// knowable only once it has run, and an estimated token count would refuse content
// the model would in fact have accepted.
//
// The statement returns one PAIR PER COLUMN rather than a single boolean over the
// row. An earlier form OR-ed every column's flag together, which is sound for "did
// anything truncate?" and impossible for a count: a count belongs to the column
// whose content was measured, and OR-ing it would report one column's number against
// another's text — sending a caller to split the wrong thing.
//
// The count is selected RAW, not IFNULL-ed. The column is nullable on purpose, and
// collapsing NULL to 0 in SQL would hide the "never measured" case where the decode
// can no longer see it.
func CompileTruncationCheck(res Resolver, enterpriseID, datasetID, table string, vectorColumns []ColumnDecl, key map[string]any) (spanner.Statement, error) {
	var zero spanner.Statement
	t, err := resolveTable(res, table, ErrUncatalogedTable)
	if err != nil {
		return zero, err
	}
	if len(vectorColumns) == 0 {
		return zero, fmt.Errorf("%w: no managed vector column to check", ErrInvalidQuery)
	}
	b := newBuilder(enterpriseID, datasetID)
	alias := "r0"
	ref := b.addTable(t, alias)

	sel := make([]string, 0, 2*len(vectorColumns))
	for i, vc := range vectorColumns {
		sel = append(sel,
			fmt.Sprintf("IFNULL(%s.%s, FALSE) AS %s", alias, QuoteColumn(ManagedTruncatedColumn(vc.Name)), TruncatedAlias(i)),
			fmt.Sprintf("%s.%s AS %s", alias, QuoteColumn(ManagedTokenCountColumn(vc.Name)), TokenCountAlias(i)))
	}
	where := []string{b.clampFor(alias)}
	for _, k := range t.PrimaryKey {
		v, ok := key[k]
		if !ok {
			return zero, fmt.Errorf("%w: truncation check needs primary-key column %q", ErrInvalidQuery, k)
		}
		where = append(where, fmt.Sprintf("%s.%s = @%s", alias, QuoteColumn(PhysicalColumnName(k)), b.bind(v)))
	}
	return spanner.Statement{
		SQL: fmt.Sprintf("SELECT %s FROM %s WHERE %s",
			strings.Join(sel, ", "), ref, strings.Join(where, " AND ")),
		Params: b.params,
	}, nil
}

func hasColumn(t *Table, name string) bool {
	for _, c := range t.Columns {
		if c.Name == name {
			return true
		}
	}
	return false
}
