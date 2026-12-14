package dsstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/golang/glog"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Catalog errors. These carry the reason a declaration was refused so the handler
// can map it to a gRPC code without re-deriving it.
var (
	// ErrInvalidDeclaration is a declaration that fails validation: a bad
	// identifier, an unknown or misused column type, a primary key naming a column
	// that does not exist. Always InvalidArgument, and always raised BEFORE any DDL
	// is issued.
	ErrInvalidDeclaration = errors.New("invalid table declaration")
	// ErrDestructiveChange is an evolution that would drop or retype an existing
	// object. Refused in this version: it can rewrite or lose live tenant data and
	// deserves an explicit, separately-authorized migration path rather than being
	// reachable from the ordinary declare call.
	ErrDestructiveChange = errors.New("destructive schema change is not permitted")
	// ErrTableNotFound is a logical table absent from the dataset's catalog.
	ErrTableNotFound = errors.New("table not found in this dataset")
	// ErrTablePending is a logical table whose catalog entry EXISTS but whose
	// physical objects are not confirmed — a declaration that has been recorded and
	// whose schema change has not been observed to land.
	//
	// It is distinct from ErrTableNotFound on purpose, in two directions that both
	// matter. Downward, the entry must not resolve: the physical table may not exist
	// yet, so emitting its identifier would produce a raw backend failure instead of
	// a platform answer. Upward, the caller must be able to tell the two apart — one
	// resolves by waiting, the other by declaring the table — because reporting a
	// table the caller just declared as simply unknown is a wrong answer, not merely
	// a vague one.
	//
	// Being a distinct error is also what keeps a PENDING entry CONFIRMABLE. PENDING
	// is the catalog's first non-monotone answer: unlike an absence, which a fresher
	// read can only turn into a presence, a PENDING entry seen in a stale or cached
	// view may already be READY. It therefore joins catalogMissErrors rather than
	// being refused on the strength of the view that produced it.
	ErrTablePending = errors.New("table is still being created in this dataset")
)

// Column types, stored in DatasetColumns.ColumnType and mapped to Spanner types
// by spannerType. The strings are the persisted form; the Spanner mapping is the
// platform's, so a tenant never writes a Spanner type name.
const (
	TypeString    = "STRING"
	TypeInt64     = "INT64"
	TypeFloat64   = "FLOAT64"
	TypeBool      = "BOOL"
	TypeTimestamp = "TIMESTAMP"
	TypeDate      = "DATE"
	TypeBytes     = "BYTES"
	TypeJSON      = "JSON"
	TypeVector    = "VECTOR"
)

// ColumnDecl is one validated column in a declaration.
type ColumnDecl struct {
	Name     string
	Type     string
	Nullable bool
	// Managed marks a platform-added column (the truncation sidecars). A caller
	// can never set this: it is populated by the catalog when a managed vector
	// column is declared.
	Managed bool
	// VectorDims / SourceColumn / EmbeddingGen apply to TypeVector only.
	VectorDims   int64
	SourceColumn string
	EmbeddingGen string
}

// IndexDecl is one validated secondary index in a declaration.
type IndexDecl struct {
	Name    string
	Columns []string
	Unique  bool
	// PhysicalName is the minted identifier, populated when this IndexDecl was READ
	// from the catalog and empty when it came from a declaration (which names
	// logical objects only, and for which nothing has been minted yet).
	//
	// It exists so the teardown path drops the identifier the catalog actually
	// holds rather than one it re-derives — see DropTableAndIndexesDDL.
	PhysicalName string
	// Status is the index's OWN apply status (DatasetIndexes.Status), populated when
	// read from the catalog and empty for a declaration, like PhysicalName.
	//
	// It is separate from the table's status because an index added to an existing
	// table is built while that table stays READY and in use. Such an index is
	// PENDING here until the data plane reports it fully built, and only a READY
	// index is served (see Table.Served).
	Status string
}

// served reports whether an index may be relied on by a consumer that SERVES the
// catalog: the schema read and the query builder's uniqueness proof.
//
// Empty is served because it means the IndexDecl was not read from the catalog at
// all (a declaration, a table assembled in memory by a test or the smoke harness);
// every catalog row carries a status, since the column is NOT NULL.
func (ix IndexDecl) served() bool { return ix.Status == "" || ix.Status == SchemaReady }

// SameDefinition reports whether two indexes are the same index: same columns, in
// the same order, with the same uniqueness. Name, status and physical name are not
// part of the definition.
func (ix IndexDecl) SameDefinition(o IndexDecl) bool {
	return ix.Unique == o.Unique && equalStrings(ix.Columns, o.Columns)
}

// TableDecl is one validated table declaration.
type TableDecl struct {
	Name       string
	Columns    []ColumnDecl
	PrimaryKey []string
	Indexes    []IndexDecl
	// Retention is the declared row retention. Nil means "keep what the table
	// has" (none for a new table); Days == 0 removes it (add-dataset-row-retention).
	Retention *Retention
}

// Retention is a table's row retention: rows whose Column is older than Days are
// removed by the data plane's row deletion policy. Column is a logical name.
type Retention struct {
	Column string
	Days   int
}

// MaxRetentionDays bounds a retention. One day is Spanner's floor (the interval
// accepts whole days only); ten years is a sanity bound, since a longer retention
// is better expressed as none.
const MaxRetentionDays = 3650

// RetentionChange is what a declaration does to a table's retention. From and To
// are nil for "none". RemovesRows is true when existing rows already past the new
// limit will be removed: a retention added, its column changed, or its days
// shortened on the same column.
type RetentionChange struct {
	From, To    *Retention
	RemovesRows bool
}

// RetentionChangeOf compares a table's current retention with a declaration's. It
// is the ONE implementation of that comparison, shared by the server's evolution
// planning and the CLI's preview, so the two cannot disagree about which changes
// remove rows. It returns nil when nothing changes: next is nil ("keep"), or names
// the retention the table already has, or removes one the table doesn't have.
func RetentionChangeOf(prev, next *Retention) *RetentionChange {
	if next == nil {
		return nil
	}
	if next.Days == 0 {
		if prev == nil {
			return nil
		}
		return &RetentionChange{From: prev}
	}
	if prev != nil && *prev == *next {
		return nil
	}
	to := *next
	ch := &RetentionChange{From: prev, To: &to}
	ch.RemovesRows = prev == nil || prev.Column != next.Column || next.Days < prev.Days
	return ch
}

// RetentionDDL renders the statement that applies a retention change to a table
// that already exists. The column reaches the DDL only through PhysicalColumnName
// and QuoteColumn, like every other identifier; the days are a validated int.
func RetentionDDL(physicalTable string, ch *RetentionChange) string {
	switch {
	case ch.To == nil:
		return "ALTER TABLE " + physicalTable + " DROP ROW DELETION POLICY"
	case ch.From == nil:
		return "ALTER TABLE " + physicalTable + " ADD ROW DELETION POLICY " + retentionClause(ch.To)
	default:
		return "ALTER TABLE " + physicalTable + " REPLACE ROW DELETION POLICY " + retentionClause(ch.To)
	}
}

func retentionClause(r *Retention) string {
	return fmt.Sprintf("(OLDER_THAN(%s, INTERVAL %d DAY))", QuoteColumn(PhysicalColumnName(r.Column)), r.Days)
}

// ValidateRetention checks a declared retention against the columns it may name:
// the declaration's own and, for an evolution, the existing table's (existing is
// nil for a new table). ValidateTableDecl has already checked the day range.
func ValidateRetention(d *TableDecl, existing *Table) error {
	r := d.Retention
	if r == nil {
		return nil
	}
	if r.Days == 0 {
		if existing == nil {
			return fmt.Errorf("%w: table %q: a retention of 0 days removes a retention, and a new table has none to remove", ErrInvalidDeclaration, d.Name)
		}
		return nil
	}
	typ := ""
	for _, c := range d.Columns {
		if c.Name == r.Column {
			typ = c.Type
		}
	}
	if typ == "" && existing != nil {
		for _, c := range existing.Columns {
			if c.Name == r.Column {
				typ = c.Type
			}
		}
	}
	switch {
	case typ == "":
		return fmt.Errorf("%w: table %q retention names column %q, which the table does not have", ErrInvalidDeclaration, d.Name, r.Column)
	case typ != TypeTimestamp:
		return fmt.Errorf("%w: table %q retention column %q is %s; retention needs a TIMESTAMP column", ErrInvalidDeclaration, d.Name, r.Column, typ)
	}
	return nil
}

// ValidateTableDecl checks a declaration in full and returns a typed error naming
// the first problem. It is called BEFORE any DDL is issued and before any catalog
// row is written, so a rejected declaration leaves the schema untouched — the
// property that lets a caller retry a corrected declaration without first
// repairing a half-applied one.
//
// modelWidth is the output width of the embedding model registered on the target
// data-plane database, or <= 0 when none is registered. It governs MANAGED vector
// columns in two ways:
//
//   - A managed column is refused outright where no model is registered, rather
//     than accepted and left to fail at write time on every row.
//   - A managed column's declared width MUST EQUAL modelWidth. This rule came out
//     of the live-instance spike (§1.3): Spanner REJECTS an inline
//     `ML.PREDICT` write whose output does not fit the column, so a mismatched
//     declaration produces a table that accepts no managed write at all. Catching
//     it here turns a per-row runtime failure into one clear message at declare
//     time.
//
// A CALLER-SUPPLIED-ONLY column (no source column) is deliberately NOT width-
// constrained. The platform generates nothing for it, so no mismatch is possible,
// and a caller bringing vectors from their own model must be free to choose its
// width — constraining it would impose the platform's model on a path the platform
// does not participate in.
func ValidateTableDecl(d *TableDecl, modelWidth int64) error {
	if err := ValidateLogicalName("table", d.Name); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidDeclaration, err)
	}
	if len(d.Columns) == 0 {
		return fmt.Errorf("%w: table %q declares no columns", ErrInvalidDeclaration, d.Name)
	}
	byName := make(map[string]ColumnDecl, len(d.Columns))
	for _, c := range d.Columns {
		if err := ValidateLogicalName("column", c.Name); err != nil {
			return fmt.Errorf("%w: table %q: %s", ErrInvalidDeclaration, d.Name, err)
		}
		if _, dup := byName[c.Name]; dup {
			return fmt.Errorf("%w: table %q declares column %q twice", ErrInvalidDeclaration, d.Name, c.Name)
		}
		if _, ok := spannerType(c); !ok {
			return fmt.Errorf("%w: table %q column %q has unknown type %q", ErrInvalidDeclaration, d.Name, c.Name, c.Type)
		}
		byName[c.Name] = c
	}
	// Vector rules. Validated after every column is known, because a source column
	// refers to a sibling and the declaration order must not matter.
	for _, c := range d.Columns {
		if c.Type != TypeVector {
			if c.VectorDims != 0 || c.SourceColumn != "" {
				return fmt.Errorf("%w: table %q column %q sets vector options but is not a vector column", ErrInvalidDeclaration, d.Name, c.Name)
			}
			continue
		}
		if c.VectorDims <= 0 {
			return fmt.Errorf("%w: table %q vector column %q must declare a positive dimensions", ErrInvalidDeclaration, d.Name, c.Name)
		}
		if c.SourceColumn == "" {
			// Caller-supplied-only: the platform generates nothing, so there is no
			// width to agree with and nothing further to check.
			continue
		}
		src, ok := byName[c.SourceColumn]
		switch {
		case !ok:
			return fmt.Errorf("%w: table %q vector column %q names source column %q, which the table does not declare",
				ErrInvalidDeclaration, d.Name, c.Name, c.SourceColumn)
		case c.SourceColumn == c.Name:
			return fmt.Errorf("%w: table %q vector column %q names itself as its source column", ErrInvalidDeclaration, d.Name, c.Name)
		case src.Type != TypeString:
			return fmt.Errorf("%w: table %q vector column %q names source column %q of type %s; a source column must be %s",
				ErrInvalidDeclaration, d.Name, c.Name, c.SourceColumn, src.Type, TypeString)
		case modelWidth <= 0:
			// Refused at DECLARE time rather than at write time. Accepting it would
			// produce a table whose every managed write fails, which the caller can
			// only discover by writing to it.
			return fmt.Errorf("%w: table %q vector column %q requests server-side generation, but this dataset's location has no embedding model registered; omit source_column to supply vectors yourself",
				ErrInvalidDeclaration, d.Name, c.Name)
		case c.VectorDims != modelWidth:
			// Verified against the live instance (§1.3): a column narrower than the
			// model's output rejects the inline write outright — it does not silently
			// truncate, which would have been far worse. So this is a real constraint
			// and not a defensive guess.
			return fmt.Errorf("%w: table %q vector column %q declares width %d but requests server-side generation from a model that emits %d; a managed vector column must declare the model's width, or omit source_column to supply your own vectors at any width",
				ErrInvalidDeclaration, d.Name, c.Name, c.VectorDims, modelWidth)
		}
	}
	if len(d.PrimaryKey) == 0 {
		return fmt.Errorf("%w: table %q declares no primary key", ErrInvalidDeclaration, d.Name)
	}
	seenKey := map[string]bool{}
	for _, k := range d.PrimaryKey {
		c, ok := byName[k]
		switch {
		case !ok:
			return fmt.Errorf("%w: table %q primary key names column %q, which the table does not declare", ErrInvalidDeclaration, d.Name, k)
		case seenKey[k]:
			return fmt.Errorf("%w: table %q primary key names column %q twice", ErrInvalidDeclaration, d.Name, k)
		case c.Nullable:
			return fmt.Errorf("%w: table %q primary key column %q must not be nullable", ErrInvalidDeclaration, d.Name, k)
		case c.Type == TypeVector:
			return fmt.Errorf("%w: table %q primary key names vector column %q", ErrInvalidDeclaration, d.Name, k)
		}
		seenKey[k] = true
	}
	if r := d.Retention; r != nil {
		if r.Days == 0 {
			// Removal: the column is irrelevant and may be empty.
		} else {
			if err := ValidateLogicalName("column", r.Column); err != nil {
				return fmt.Errorf("%w: table %q retention: %s", ErrInvalidDeclaration, d.Name, err)
			}
		}
		if r.Days < 0 || r.Days > MaxRetentionDays {
			return fmt.Errorf("%w: table %q retention of %d days is out of range; use 1 to %d, or 0 to remove a retention",
				ErrInvalidDeclaration, d.Name, r.Days, MaxRetentionDays)
		}
	}
	seenIdx := map[string]bool{}
	for _, ix := range d.Indexes {
		if err := ValidateLogicalName("index", ix.Name); err != nil {
			return fmt.Errorf("%w: table %q: %s", ErrInvalidDeclaration, d.Name, err)
		}
		if seenIdx[ix.Name] {
			return fmt.Errorf("%w: table %q declares index %q twice", ErrInvalidDeclaration, d.Name, ix.Name)
		}
		seenIdx[ix.Name] = true
		if len(ix.Columns) == 0 {
			return fmt.Errorf("%w: table %q index %q names no columns", ErrInvalidDeclaration, d.Name, ix.Name)
		}
		for _, col := range ix.Columns {
			c, ok := byName[col]
			if !ok {
				return fmt.Errorf("%w: table %q index %q names column %q, which the table does not declare", ErrInvalidDeclaration, d.Name, ix.Name, col)
			}
			if c.Type == TypeVector {
				// No ANN index exists on this platform by design — vector search is
				// exact COSINE_DISTANCE over a dataset slice — so a secondary index on
				// a vector column would be a btree over an array, which is useless and
				// expensive rather than merely unsupported.
				return fmt.Errorf("%w: table %q index %q names vector column %q; vector columns are searched by exact distance and are not indexable",
					ErrInvalidDeclaration, d.Name, ix.Name, col)
			}
		}
	}
	return nil
}

// spannerType maps a declared column to its Spanner type text. ok is false for an
// unknown type. The returned text is a platform CONSTANT selected by a switch —
// never assembled from caller input — except for the vector width, which is an
// int64 already validated positive and so cannot carry a metacharacter.
func spannerType(c ColumnDecl) (string, bool) {
	switch c.Type {
	case TypeString:
		return "STRING(MAX)", true
	case TypeInt64:
		return "INT64", true
	case TypeFloat64:
		return "FLOAT64", true
	case TypeBool:
		return "BOOL", true
	case TypeTimestamp:
		return "TIMESTAMP", true
	case TypeDate:
		return "DATE", true
	case TypeBytes:
		return "BYTES(MAX)", true
	case TypeJSON:
		return "JSON", true
	case TypeVector:
		if c.VectorDims <= 0 {
			return "", false
		}
		return fmt.Sprintf("ARRAY<FLOAT32>(vector_length=>%d)", c.VectorDims), true
	default:
		return "", false
	}
}

// CreateTableDDL renders the CREATE TABLE for a validated declaration.
//
// Two properties are load-bearing and are asserted directly by
// TestCreateTableDDLIsClamped:
//
//   - The primary key is LED BY (EnterpriseId, DatasetId), prepended here and not
//     expressible in a declaration. That is what makes a dataset's rows a
//     contiguous key range and cross-slice access structurally impossible rather
//     than merely denied — and it is the additivity lock that keeps a property
//     graph over these tables a later addition instead of a migration.
//   - The table is created in the DEFAULT schema, unqualified. A named schema
//     would give cleaner identifier isolation and is refused anyway: the target
//     Spanner instance can host neither a vector column nor a property graph
//     inside one.
//
// Every identifier spliced here is platform-minted (physical) or a platform
// constant. Caller strings reached this function only after ValidateLogicalName,
// and only as the tail of a minted name.
func CreateTableDDL(physical string, d *TableDecl, managed []ColumnDecl) string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n", physical)
	// The clamp columns come first and are not part of the declaration.
	b.WriteString("\tEnterpriseId STRING(64) NOT NULL,\n")
	b.WriteString("\tDatasetId STRING(128) NOT NULL,\n")
	for _, c := range append(append([]ColumnDecl{}, d.Columns...), managed...) {
		t, _ := spannerType(c)
		null := ""
		if !c.Nullable {
			null = " NOT NULL"
		}
		fmt.Fprintf(&b, "\t%s %s%s,\n", QuoteColumn(PhysicalColumnName(c.Name)), t, null)
	}
	key := append([]string{"EnterpriseId", "DatasetId"}, physicalKeyColumns(d.PrimaryKey)...)
	fmt.Fprintf(&b, ") PRIMARY KEY (%s)", strings.Join(key, ", "))
	if r := d.Retention; r != nil && r.Days > 0 {
		b.WriteString(",\n  ROW DELETION POLICY " + retentionClause(r))
	}
	return b.String()
}

// AddColumnDDL renders the online ALTER TABLE ADD COLUMN for one new column.
func AddColumnDDL(physical string, c ColumnDecl) string {
	t, _ := spannerType(c)
	null := ""
	if !c.Nullable {
		null = " NOT NULL"
	}
	return fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s%s", physical, QuoteColumn(PhysicalColumnName(c.Name)), t, null)
}

// CreateIndexDDL renders a secondary index. The index key is led by the same
// clamp columns as the table's, so an index lookup is confined to one dataset
// slice and a UNIQUE index enforces uniqueness WITHIN the slice rather than
// across every tenant packed onto the shared database.
func CreateIndexDDL(physicalIndex, physicalTable string, ix IndexDecl) string {
	unique := ""
	if ix.Unique {
		unique = "UNIQUE "
	}
	cols := append([]string{"EnterpriseId", "DatasetId"}, physicalKeyColumns(ix.Columns)...)
	return fmt.Sprintf("CREATE %sINDEX %s ON %s (%s)", unique, physicalIndex, physicalTable, strings.Join(cols, ", "))
}

// DropTableDDL renders the drop issued during dataset teardown.
//
// A table's INDEXES MUST BE DROPPED FIRST: the backend refuses to drop a table
// that still carries one ("Cannot drop table X with indices: ..."). Use
// DropTableAndIndexesDDL rather than calling this directly, so the ordering cannot
// be forgotten at a call site.
//
// IF EXISTS is not defensive padding, it is what lets a teardown be RETRIED. A
// teardown drops the physical objects and then purges the catalog rows that name
// them; if it fails between those two steps the catalog still describes objects
// that are already gone, and a plain DROP would answer NotFound forever, wedging
// the dataset in DELETING with no way out. Verified against the emulator: a plain
// drop of an absent object is NotFound, and IF EXISTS is accepted on both tables
// and indexes.
func DropTableDDL(physical string) string { return "DROP TABLE IF EXISTS " + physical }

// DropIndexDDL renders a secondary-index drop. IF EXISTS for the reason on
// DropTableDDL.
func DropIndexDDL(physicalIndex string) string { return "DROP INDEX IF EXISTS " + physicalIndex }

// DropTableAndIndexesDDL renders a table's full teardown in the ONLY order the
// backend accepts: every index first, then the table.
//
// Returning both as one ordered batch is what makes the ordering a property of the
// function rather than a rule a caller has to remember. It was a caller
// remembering it that failed: teardown dropped tables directly, the backend
// refused every table carrying an index, and a cleanup message that reported
// success unconditionally hid the leak.
// The index identifier comes from the CATALOG's own PhysicalName wherever the
// Table was read back from it, and is re-minted only for a Table assembled in
// memory (the declare path, tests, the smoke command) where nothing has been
// persisted to read. Preferring the stored value is what makes "every identifier
// reaching a destructive statement is one the catalog holds" literally true rather
// than true-because-the-mint-is-deterministic. The two agree by construction; this
// removes the need to rely on that.
func DropTableAndIndexesDDL(t *Table) []string {
	out := make([]string, 0, len(t.Indexes)+1)
	for _, ix := range t.Indexes {
		physical := ix.PhysicalName
		if physical == "" {
			physical = MintIndexName(t.EnterpriseID, t.DatasetID, t.LogicalName, ix.Name)
		}
		out = append(out, DropIndexDDL(physical))
	}
	return append(out, DropTableDDL(t.PhysicalName))
}

// DropDatasetDDL renders the whole teardown for one dataset's catalog tables, as a
// single ordered batch.
//
// THE SAFETY PROPERTY, stated here because this is where it has to hold: every
// identifier in the returned statements is a name MintTableName / MintIndexName
// produced for the (EnterpriseId, DatasetId) of the tables passed in. Nothing is
// taken from a caller — a logical name is used only as the tail of a minted name,
// and only after ValidateLogicalName accepted it at declare time. This is the same
// invariant DeclareTables relies on, exercised in the destructive direction, which
// is why TestDropDatasetDDLIsExactlyTheMintedNames asserts the emitted set rather
// than inheriting confidence from the declare path's tests.
//
// One batch rather than one call per table: Spanner applies a batched schema change
// in order as a single operation, so a dataset with a dozen tables is one wait
// instead of a dozen — and a teardown slow enough to outlive its request deadline
// is itself a way to produce the interrupted state.
func DropDatasetDDL(tables []*Table) []string {
	out := make([]string, 0, len(tables)*2)
	for _, t := range tables {
		out = append(out, DropTableAndIndexesDDL(t)...)
	}
	return out
}

// physicalKeyColumns maps logical key or index columns to their physical names,
// quoted for the DDL key list they are written into.
func physicalKeyColumns(logical []string) []string {
	out := make([]string, 0, len(logical))
	for _, c := range logical {
		out = append(out, QuoteColumn(PhysicalColumnName(c)))
	}
	return out
}

// ManagedColumnsFor returns the platform-maintained truncation columns a table
// needs, given its declared columns: two per vector column that opted into
// server-side generation.
//
// They are nullable because a row whose vector the CALLER supplied has no
// truncation state to record — the platform embedded nothing there and can attest
// to nothing. An absent value therefore means "not measured", which is
// deliberately distinguishable from "measured, not truncated".
func ManagedColumnsFor(cols []ColumnDecl) []ColumnDecl {
	var out []ColumnDecl
	for _, c := range cols {
		if c.Type != TypeVector || c.SourceColumn == "" {
			continue
		}
		out = append(out,
			ColumnDecl{Name: ManagedTruncatedColumn(c.Name), Type: TypeBool, Nullable: true, Managed: true},
			ColumnDecl{Name: ManagedTokenCountColumn(c.Name), Type: TypeInt64, Nullable: true, Managed: true},
		)
	}
	return out
}

// Table is a catalog table record with its columns and indexes.
type Table struct {
	EnterpriseID string
	DatasetID    string
	LogicalName  string
	PhysicalName string
	PrimaryKey   []string
	Status       string
	StatusDetail string
	Columns      []ColumnDecl
	// Indexes is the OPERATIONAL view: every non-deleted index row, whatever its
	// status. Teardown, ceiling accounting and declaration planning need all of them,
	// because an index still building is a physical object to drop and a budget
	// already spent. A consumer that SERVES the catalog reads Served() instead.
	Indexes []IndexDecl
	// Retention is the retention in force on the data plane, nil for none
	// (add-dataset-row-retention).
	Retention *Retention
}

// Served returns the table as it may be served: the same entry with only its READY
// indexes (design D4).
//
// It is what makes a failing `CREATE UNIQUE INDEX` safe. Until the index is built,
// nothing may rely on its uniqueness, and the query builder's join proof
// (joinMatchesAtMostOne) is exactly such a reliance: keyset paging trusts it not to
// fan out. Applying the filter where a resolver is assembled, rather than in each
// consumer, is what stops a new consumer from forgetting it.
//
// The common table has no pending index and is returned as is, so the served view
// costs nothing unless an index is actually building. Otherwise it is a shallow copy:
// the receiver may be shared through the catalog cache and must not be mutated.
func (t *Table) Served() *Table {
	all := true
	for _, ix := range t.Indexes {
		if !ix.served() {
			all = false
			break
		}
	}
	if all {
		return t
	}
	cp := *t
	cp.Indexes = make([]IndexDecl, 0, len(t.Indexes))
	for _, ix := range t.Indexes {
		if ix.served() {
			cp.Indexes = append(cp.Indexes, ix)
		}
	}
	return &cp
}

// PendingIndexes returns the names of the table's indexes that are not built yet.
func (t *Table) PendingIndexes() []string {
	var out []string
	for _, ix := range t.Indexes {
		if !ix.served() {
			out = append(out, ix.Name)
		}
	}
	return out
}

// GetTable reads one logical table from the dataset's catalog, with its columns
// and indexes. A name the catalog does not hold is ErrTableNotFound — never a
// fallthrough that would let the caller's string reach query text.
//
// The caller NAMED the table, so an absence is a specific one and is confirmed
// before it is believed: a weak listing that does not hold the name is re-read
// authoritatively once. A table declared moments ago therefore resolves here rather
// than reporting not-found until a staleness bound lapses.
func (s *Store) GetTable(ctx context.Context, enterpriseID, datasetID, logical string) (*Table, error) {
	t, err := s.getTable(ctx, readWeak, enterpriseID, datasetID, logical)
	if errors.Is(err, ErrTableNotFound) && !s.strongByDefault() {
		return s.getTable(ctx, readStrong, enterpriseID, datasetID, logical)
	}
	return t, err
}

func (s *Store) getTable(ctx context.Context, m readMode, enterpriseID, datasetID, logical string) (*Table, error) {
	tables, err := s.listTables(ctx, m, enterpriseID, datasetID)
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		if t.LogicalName == logical {
			return t, nil
		}
	}
	return nil, ErrTableNotFound
}

// ListTables reads a dataset's whole logical schema, ordered by logical name, at
// bounded staleness.
//
// WEAK IS SOUND HERE ONLY BECAUSE THE RESULT IS CONSUMED TO RESOLVE A NAMED
// IDENTIFIER, never reported to a caller as the answer. A listing whose set IS the
// answer — schema inspection — must use ListTablesStrong, and so must any read that
// decides what the platform will do next. See the two callers' comments.
func (s *Store) ListTables(ctx context.Context, enterpriseID, datasetID string) ([]*Table, error) {
	return s.listTables(ctx, readWeak, enterpriseID, datasetID)
}

// ListTablesCached is ListTables for the application data path: the same weak,
// resolution-only read, served from this node's catalog cache when it can be.
//
// generation is the dataset's CreatedAt, which the caller gets from its placement
// resolution (see Placement.CreatedAt). It is what keeps a view cached for one
// occupant of a reclaimable dataset id from being served for the next. A ZERO
// generation caches nothing and hits nothing — it means "unknown", which arises during
// a rolling deploy before every node emits the column — so this degrades to exactly
// ListTables rather than to something subtly wrong.
//
// fromCache MUST be threaded into NewCatalog. It is the difference between a view that
// already reflects completed writes and one that does not, and on a deployment
// configured for strong reads that distinction is the only thing standing between a
// stale cached view and a wrongly refused table. See NewCatalog.
//
// NOT used by ListTablesStrong's callers, and it must not be: schema inspection,
// declaration planning, ceiling accounting and teardown enumeration all need a read
// reflecting completed writes, and a cache cannot provide one.
func (s *Store) ListTablesCached(ctx context.Context, enterpriseID, datasetID string, generation time.Time) (tables []*Table, fromCache bool, err error) {
	return s.catalog.loadThrough(enterpriseID, datasetID, generation, time.Now(), func() ([]*Table, error) {
		return s.listTables(ctx, readWeak, enterpriseID, datasetID)
	})
}

// ListTablesStrong reads a dataset's whole logical schema at a read reflecting all
// completed writes.
//
// For the reads where confirmation is not available as a remedy:
//
//   - the SET is the answer (schema inspection), so one short by a table the caller
//     just declared is indistinguishable from a complete one;
//   - the set decides what happens next (declaration planning, ceiling accounting),
//     so a stale read does not merely refuse — it plans the wrong change;
//   - the set must be COMPLETE (teardown enumeration), because a table missing from
//     it is a schema object that outlives the dataset that owned it.
func (s *Store) ListTablesStrong(ctx context.Context, enterpriseID, datasetID string) ([]*Table, error) {
	return s.listTables(ctx, readStrong, enterpriseID, datasetID)
}

// listTables assembles a dataset's logical schema at ONE INSTANT.
//
// Read at three instants — which is what three independent single-use reads gave —
// a declaration landing between them yields a table without the columns it was
// declared with. The caller sees "that column does not exist": the same symptom a
// stale read produces, from a different cause, and one that making each read
// authoritative on its own would not have fixed.
//
// The LEADING read establishes the instant and the other two are PINNED to it, which
// is the same composition the query handler uses across a query's sections (see
// readSnapshot in jennah/services/data.go). The alternative — one multi-use
// transaction for all three — cannot express the weak mode: Spanner permits max
// staleness on single-use transactions only, so a multi-use weak read would have to
// use exact staleness and would then read at exactly the bound every time, never
// fresher. That would make the confirming read the COMMON path for a full staleness
// window after every declaration, rather than the rare one it is meant to be.
//
// A leading read that reports no instant is an ERROR rather than a fallback to
// unpinned reads. A caller cannot tell a silently skewed catalog from a consistent
// one, so the platform must not hand them the former as the latter.
//
// WHAT PINS THE TWO FOLLOWING READS IS THE TIMESTAMP, NOT A SHARED TRANSACTION
// OBJECT, so they are issued as two INDEPENDENT single-use reads at that exact
// timestamp and run CONCURRENTLY. Both properties matter on a leader-remote MIG,
// where every control-plane round trip is tens of milliseconds:
//
//   - Client.ReadOnlyTransaction defaults to ExplicitBeginTransaction, so carrying
//     the two reads on one multi-use transaction spent a whole extra BeginTransaction
//     RPC before the first of them could be issued.
//   - Concurrency on that shared transaction would not have helped either: the second
//     caller into acquireMultiUse blocks on txReadyOrClosed until the first has the
//     transaction id, so the two reads serialize no matter how they are launched.
//
// Two single-use reads at spanner.ReadTimestamp(ts) observe exactly the instant the
// leading read resolved to — the same guarantee the shared transaction gave — in one
// round trip instead of three.
func (s *Store) listTables(ctx context.Context, m readMode, enterpriseID, datasetID string) ([]*Table, error) {
	start := time.Now()
	lead := s.controlPlaneRead(m)
	defer lead.Close()

	byName := map[string]*Table{}
	tIter := lead.Query(ctx, spanner.Statement{
		SQL: `SELECT LogicalName, PhysicalName, PrimaryKey, Status, StatusDetail
		      FROM DatasetTables
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND DeletedAt IS NULL
		      ORDER BY LogicalName`,
		Params: map[string]any{"ent": enterpriseID, "ds": datasetID},
	})
	err := func() error {
		defer tIter.Stop()
		for {
			row, err := tIter.Next()
			if errors.Is(err, iterator.Done) {
				return nil
			}
			if err != nil {
				return err
			}
			t := &Table{EnterpriseID: enterpriseID, DatasetID: datasetID}
			var detail spanner.NullString
			if err := row.Columns(&t.LogicalName, &t.PhysicalName, &t.PrimaryKey, &t.Status, &detail); err != nil {
				return err
			}
			t.StatusDetail = detail.StringVal
			byName[t.LogicalName] = t
		}
	}()
	if err != nil {
		return nil, err
	}
	// The instant the leading read resolved to. Everything below is pinned to it, so
	// the columns and indexes describe the tables above rather than a later catalog.
	ts, tsErr := lead.Timestamp()
	if tsErr != nil {
		return nil, fmt.Errorf("dsstore: catalog read established no instant: %w", tsErr)
	}
	// byName is READ-ONLY from here on, and the two goroutines below append to
	// DIFFERENT fields of the tables it holds (Columns / Indexes), so neither the map
	// nor any *Table is written concurrently at the same address.
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return s.readColumnsAt(gctx, ts, enterpriseID, datasetID, byName) })
	g.Go(func() error { return s.readIndexesAt(gctx, ts, enterpriseID, datasetID, byName) })
	if err := g.Wait(); err != nil {
		return nil, err
	}
	out := make([]*Table, 0, len(byName))
	for _, t := range byName {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LogicalName < out[j].LogicalName })
	logModeRead("DatasetCatalog.list", m, start, len(out) > 0, nil)
	return out, nil
}

// pinnedRead returns a single-use read at exactly ts — the instant listTables'
// leading read resolved to. Single-use rather than multi-use so the read costs one
// RPC with no BeginTransaction ahead of it, and so two of these can genuinely run at
// once (see listTables).
func (s *Store) pinnedRead(ts time.Time) *spanner.ReadOnlyTransaction {
	return s.sc.Single().WithTimestampBound(spanner.ReadTimestamp(ts))
}

// readColumnsAt fills in the columns of the tables in byName, at ts. A column whose
// table is absent from byName is skipped: the leading read defines the table set, so
// a row that arrived after it must not add one.
func (s *Store) readColumnsAt(ctx context.Context, ts time.Time, enterpriseID, datasetID string, byName map[string]*Table) error {
	txn := s.pinnedRead(ts)
	defer txn.Close()
	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT LogicalName, ColumnName, ColumnType, Nullable, Managed, VectorDims, SourceColumn, EmbeddingGen
		      FROM DatasetColumns
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND DeletedAt IS NULL
		      ORDER BY LogicalName, ColumnName`,
		Params: map[string]any{"ent": enterpriseID, "ds": datasetID},
	})
	defer iter.Stop()
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return err
		}
		var (
			table string
			c     ColumnDecl
			dims  spanner.NullInt64
			src   spanner.NullString
			gen   spanner.NullString
		)
		if err := row.Columns(&table, &c.Name, &c.Type, &c.Nullable, &c.Managed, &dims, &src, &gen); err != nil {
			return err
		}
		c.VectorDims, c.SourceColumn, c.EmbeddingGen = dims.Int64, src.StringVal, gen.StringVal
		if t := byName[table]; t != nil {
			t.Columns = append(t.Columns, c)
		}
	}
}

// readIndexesAt fills in the secondary indexes of the tables in byName, at ts. Same
// skip rule as readColumnsAt, for the same reason.
func (s *Store) readIndexesAt(ctx context.Context, ts time.Time, enterpriseID, datasetID string, byName map[string]*Table) error {
	txn := s.pinnedRead(ts)
	defer txn.Close()
	iter := txn.Query(ctx, spanner.Statement{
		SQL: `SELECT LogicalName, IndexName, Columns, Unique, PhysicalName, Status
		      FROM DatasetIndexes
		      WHERE EnterpriseId = @ent AND DatasetId = @ds AND DeletedAt IS NULL
		      ORDER BY LogicalName, IndexName`,
		Params: map[string]any{"ent": enterpriseID, "ds": datasetID},
	})
	defer iter.Stop()
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return err
		}
		var table string
		var ix IndexDecl
		if err := row.Columns(&table, &ix.Name, &ix.Columns, &ix.Unique, &ix.PhysicalName, &ix.Status); err != nil {
			return err
		}
		if t := byName[table]; t != nil {
			t.Indexes = append(t.Indexes, ix)
		}
	}
}

// CountTables / CountIndexes back the per-dataset counted ceilings.
//
// AUTHORITATIVE, unlike the enterprise-wide dataset count. The difference is not
// inconsistency: this count is read on the declaration path, immediately after
// declarations that may have just landed, so a stale count lets a tenant past a
// budget by declaring twice inside a staleness window. The dataset count guards a
// path with no such adjacency and stays weak.
func (s *Store) CountTables(ctx context.Context, enterpriseID, datasetID string) (int64, error) {
	return s.countCatalog(ctx, enterpriseID, datasetID, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM DatasetTables WHERE EnterpriseId = @ent AND DatasetId = @ds AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID, "ds": datasetID},
	})
}

func (s *Store) CountIndexes(ctx context.Context, enterpriseID, datasetID string) (int64, error) {
	return s.countCatalog(ctx, enterpriseID, datasetID, spanner.Statement{
		SQL:    `SELECT COUNT(*) FROM DatasetIndexes WHERE EnterpriseId = @ent AND DatasetId = @ds AND DeletedAt IS NULL`,
		Params: map[string]any{"ent": enterpriseID, "ds": datasetID},
	})
}

func (s *Store) countCatalog(ctx context.Context, enterpriseID, datasetID string, stmt spanner.Statement) (int64, error) {
	iter := s.controlPlaneRead(readStrong).Query(ctx, stmt)
	defer iter.Stop()
	row, err := iter.Next()
	if errors.Is(err, iterator.Done) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	if err := row.Column(0, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// RecordTable writes (or updates) a table's catalog rows in one transaction, so a
// table can never be half-cataloged — its columns and indexes land with it.
//
// EVERY ROW IS WRITTEN WITH DeletedAt EXPLICITLY NULL, at all three levels. Every
// catalog read filters on `DeletedAt IS NULL`, so a write that left a tombstone in
// place would produce a table the catalog holds and no read can see — a declaration
// that reports success and yields an invisible table. Clearing it on write repairs
// that state whatever produced it, rather than depending on every path that could
// set a tombstone to also know to clear it. The spelling is agentstore.InsertAgent's
// (`"DeletedAt": nil` with InsertOrUpdate, to resurrect a tombstone left by a prior
// teardown of the same name); this is the catalog-level counterpart.
//
// Doing it at all three levels is the point: a visible table whose columns stayed
// tombstoned is the same bug one level down, and DatasetColumns / DatasetIndexes are
// read with their own `DeletedAt IS NULL` filters.
//
// extra are additional mutations committed with the catalog rows, for the lifecycle
// intent a declaration records before issuing its DDL. Resolving that intent HERE
// rather than in a second commit is what makes "the catalog reflects the change" and
// "the declaration finished" one fact: a crash between two commits would otherwise
// leave a resolved intent over a table the catalog does not name — the orphan no
// sweep could then attribute to anything.
//
// As with SetDatasetStatus, this package does not import the journal; the caller
// builds the mutation and hands it in.
func (s *Store) RecordTable(ctx context.Context, t *Table, extra ...*spanner.Mutation) error {
	_, err := s.sc.ReadWriteTransaction(ctx, func(ctx context.Context, txn *spanner.ReadWriteTransaction) error {
		muts := append([]*spanner.Mutation{}, extra...)
		muts = append(muts, []*spanner.Mutation{
			spanner.InsertOrUpdateMap("DatasetTables", map[string]any{
				"EnterpriseId": t.EnterpriseID,
				"DatasetId":    t.DatasetID,
				"LogicalName":  t.LogicalName,
				"PhysicalName": t.PhysicalName,
				"PrimaryKey":   t.PrimaryKey,
				"Status":       t.Status,
				"StatusDetail": t.StatusDetail,
				"CreatedAt":    spanner.CommitTimestamp,
				"UpdatedAt":    spanner.CommitTimestamp,
				"DeletedAt":    nil,
			}),
		}...)
		for _, c := range t.Columns {
			row := map[string]any{
				"EnterpriseId": t.EnterpriseID,
				"DatasetId":    t.DatasetID,
				"LogicalName":  t.LogicalName,
				"ColumnName":   c.Name,
				"PhysicalName": PhysicalColumnName(c.Name),
				"ColumnType":   c.Type,
				"Nullable":     c.Nullable,
				"Managed":      c.Managed,
				"CreatedAt":    spanner.CommitTimestamp,
				"DeletedAt":    nil,
			}
			if c.Type == TypeVector {
				row["VectorDims"] = c.VectorDims
				if c.SourceColumn != "" {
					row["SourceColumn"] = c.SourceColumn
					row["EmbeddingGen"] = c.EmbeddingGen
				}
			}
			muts = append(muts, spanner.InsertOrUpdateMap("DatasetColumns", row))
		}
		for _, ix := range t.Indexes {
			muts = append(muts, spanner.InsertOrUpdateMap("DatasetIndexes", map[string]any{
				"EnterpriseId": t.EnterpriseID,
				"DatasetId":    t.DatasetID,
				"LogicalName":  t.LogicalName,
				"IndexName":    ix.Name,
				"PhysicalName": MintIndexName(t.EnterpriseID, t.DatasetID, t.LogicalName, ix.Name),
				"Columns":      ix.Columns,
				"Unique":       ix.Unique,
				"Status":       t.Status,
				"CreatedAt":    spanner.CommitTimestamp,
				"DeletedAt":    nil,
			}))
		}
		return txn.BufferWrite(muts)
	})
	if err != nil {
		return err
	}
	// AFTER the commit, never before. Dropping first would leave a window in which
	// another goroutine on this node repopulates the entry from a read that predates
	// the write, putting a superseded view back into a cache that had just been
	// corrected — and it would drop the entry even when the commit then failed.
	//
	// This is the layer that makes a declaration visible to its OWN node immediately,
	// rather than after the maximum age lapses. Other nodes are narrowed by the
	// broadcast and bounded by the age; see the catalogCache doc comment.
	s.invalidateAndPublish(t.EnterpriseID, t.DatasetID)
	return nil
}

// SetTableStatus moves a catalog table's apply status.
func (s *Store) SetTableStatus(ctx context.Context, enterpriseID, datasetID, logical, status, detail string) error {
	_, err := s.sc.Apply(ctx, []*spanner.Mutation{
		spanner.UpdateMap("DatasetTables", map[string]any{
			"EnterpriseId": enterpriseID,
			"DatasetId":    datasetID,
			"LogicalName":  logical,
			"Status":       status,
			"StatusDetail": detail,
			"UpdatedAt":    spanner.CommitTimestamp,
		}),
	})
	if err != nil {
		return err
	}
	// Status is part of the cached view (Table.Status), so a FAILED table left in a
	// cached catalog would keep resolving as though its DDL had applied. Same
	// after-the-commit ordering as RecordTable.
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// RecordIndexes writes PENDING catalog rows for indexes being added to an EXISTING
// table, before their schema change is issued (design D2).
//
// It writes the named index rows and nothing else. RecordTable would also rewrite the
// table row and its columns, and this table is READY and in use: the write must not
// touch anything a concurrent reader relies on. Recording before issuing is what lets
// teardown name an index whose build has not finished (or never started) and what lets
// the index ceiling count it from the moment it is requested.
//
// DeletedAt is written explicitly null for RecordTable's reason. extra are committed
// with the rows (the declaration's intent).
func (s *Store) RecordIndexes(ctx context.Context, enterpriseID, datasetID, logical string, ixs []IndexDecl, extra ...*spanner.Mutation) error {
	muts := append([]*spanner.Mutation{}, extra...)
	for _, ix := range ixs {
		muts = append(muts, spanner.InsertOrUpdateMap("DatasetIndexes", map[string]any{
			"EnterpriseId": enterpriseID,
			"DatasetId":    datasetID,
			"LogicalName":  logical,
			"IndexName":    ix.Name,
			"PhysicalName": MintIndexName(enterpriseID, datasetID, logical, ix.Name),
			"Columns":      ix.Columns,
			"Unique":       ix.Unique,
			"Status":       SchemaPending,
			"CreatedAt":    spanner.CommitTimestamp,
			"DeletedAt":    nil,
		}))
	}
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		return err
	}
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// IndexStatusMutation moves one catalog index row's status. It is a mutation rather
// than only a method so the declaration's settle step can commit index promotions in
// the same transaction as the columns that landed and the intent's resolution.
func IndexStatusMutation(enterpriseID, datasetID, logical, index, status string) *spanner.Mutation {
	return spanner.UpdateMap("DatasetIndexes", map[string]any{
		"EnterpriseId": enterpriseID,
		"DatasetId":    datasetID,
		"LogicalName":  logical,
		"IndexName":    index,
		"Status":       status,
	})
}

// WithdrawIndexMutation removes one index's catalog row, under WithdrawIndex's
// contract: the index must be known absent from the data plane.
func WithdrawIndexMutation(enterpriseID, datasetID, logical, index string) *spanner.Mutation {
	return spanner.Delete("DatasetIndexes", spanner.Key{enterpriseID, datasetID, logical, index})
}

// SetIndexStatus moves one catalog index row's status, with extra committed alongside
// (an intent resolution). It never touches the parent table row.
func (s *Store) SetIndexStatus(ctx context.Context, enterpriseID, datasetID, logical, index, status string, extra ...*spanner.Mutation) error {
	return s.PromoteIndexes(ctx, enterpriseID, datasetID, logical, nil,
		append([]*spanner.Mutation{IndexStatusMutation(enterpriseID, datasetID, logical, index, status)}, extra...)...)
}

// PromoteIndexes flips the named index rows to READY in one commit, with extra
// committed alongside. Like SetIndexStatus it never touches the parent table row,
// which is READY and in use throughout an index build.
func (s *Store) PromoteIndexes(ctx context.Context, enterpriseID, datasetID, logical string, indexes []string, extra ...*spanner.Mutation) error {
	muts := make([]*spanner.Mutation, 0, len(indexes)+len(extra))
	for _, ix := range indexes {
		muts = append(muts, IndexStatusMutation(enterpriseID, datasetID, logical, ix, SchemaReady))
	}
	muts = append(muts, extra...)
	if len(muts) == 0 {
		return nil
	}
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		return err
	}
	// The served view filters on this status, so a promotion must reach the cached
	// view as promptly as a table's. Same after-the-commit ordering as RecordTable.
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// WithdrawIndex deletes one index's catalog row, with extra committed alongside (an
// intent resolution).
//
// IT DROPS NOTHING PHYSICAL, and must only be reached once the index is known not to
// exist on the data plane (its creation failed, or a stalled build is confirmed
// absent): this row is the last thing naming the index, and teardown drops only what
// the catalog names, so withdrawing the row of an index that exists would leave a
// table teardown cannot drop. Same contract as RemoveTableCatalogRow, one level down.
func (s *Store) WithdrawIndex(ctx context.Context, enterpriseID, datasetID, logical, index string, extra ...*spanner.Mutation) error {
	muts := append([]*spanner.Mutation{}, extra...)
	muts = append(muts, WithdrawIndexMutation(enterpriseID, datasetID, logical, index))
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		return err
	}
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// DiffDeclaration compares a declaration against what the catalog already holds
// and returns the DDL needed to reconcile them, plus the columns and the secondary
// indexes being added.
//
// Evolution is ADDITIVE and IDEMPOTENT:
//
//   - an unchanged table, column or index produces no DDL, so re-declaring is a
//     genuine no-op rather than a rewrite;
//   - a new column produces an online ALTER TABLE ADD COLUMN;
//   - a new index produces an online CREATE INDEX, ordered after the columns so an
//     index over a column added in the same declaration names a column that exists;
//   - anything DESTRUCTIVE (a column disappearing from the declaration, a type
//     change, a nullability tightening, a primary-key change, an existing index
//     redefined) is ErrDestructiveChange.
//
// An index the catalog holds and the declaration OMITS is left alone, unlike a
// column. A declaration lists a table's full column set, but indexes have never been
// part of that contract, and making them so would turn every existing caller's
// re-declaration into a refusal (design D6). Dropping an index is not offered.
//
// The comparison is against the catalog's OPERATIONAL view, so an index still
// building is matched like a built one: re-declaring it is a no-op, never a second
// CREATE.
//
// Refusing destructive changes here rather than issuing them is the difference
// between a declaration that cannot lose data and one that merely usually does
// not. A caller that genuinely wants to drop a column needs a path that says so
// explicitly, which this version does not offer.
func DiffDeclaration(existing *Table, d *TableDecl) (ddl []string, added []ColumnDecl, newIndexes []IndexDecl, err error) {
	ddl, added, err = diffColumns(existing, d)
	if err != nil {
		return nil, nil, nil, err
	}
	// Retention is planned last so its statement follows any column it names
	// that this same declaration adds. An unset retention keeps the table's
	// current one: a client that predates retention never removes it.
	if err := ValidateRetention(d, existing); err != nil {
		return nil, nil, nil, err
	}
	defer func() {
		if err == nil {
			if ch := RetentionChangeOf(existing.Retention, d.Retention); ch != nil {
				ddl = append(ddl, RetentionDDL(existing.PhysicalName, ch))
			}
		}
	}()
	have := make(map[string]IndexDecl, len(existing.Indexes))
	for _, ix := range existing.Indexes {
		have[ix.Name] = ix
	}
	for _, ix := range d.Indexes {
		prev, exists := have[ix.Name]
		if !exists {
			ddl = append(ddl, CreateIndexDDL(MintIndexName(existing.EnterpriseID, existing.DatasetID, existing.LogicalName, ix.Name),
				existing.PhysicalName, ix))
			newIndexes = append(newIndexes, ix)
			continue
		}
		if !prev.SameDefinition(ix) {
			return nil, nil, nil, fmt.Errorf("%w: table %q index %q is redefined (%s -> %s); changing an existing index is not permitted",
				ErrDestructiveChange, d.Name, ix.Name, describeIndex(prev), describeIndex(ix))
		}
	}
	return ddl, added, newIndexes, nil
}

// describeIndex renders an index definition for an error message, e.g.
// "UNIQUE (customer_id, created_at)".
func describeIndex(ix IndexDecl) string {
	s := "(" + strings.Join(ix.Columns, ", ") + ")"
	if ix.Unique {
		return "UNIQUE " + s
	}
	return s
}

// diffColumns is DiffDeclaration's column and primary-key half.
func diffColumns(existing *Table, d *TableDecl) (ddl []string, added []ColumnDecl, err error) {
	if existing == nil {
		return nil, nil, fmt.Errorf("DiffDeclaration called with no existing table")
	}
	have := make(map[string]ColumnDecl, len(existing.Columns))
	for _, c := range existing.Columns {
		have[c.Name] = c
	}
	want := make(map[string]bool, len(d.Columns))
	for _, c := range d.Columns {
		want[c.Name] = true
	}
	// A column the catalog holds that the declaration omits would be a DROP.
	// Managed columns are exempt: the caller never declared them, so their absence
	// from a declaration is expected rather than a removal request.
	for name, c := range have {
		if c.Managed || want[name] {
			continue
		}
		return nil, nil, fmt.Errorf("%w: table %q column %q is absent from the declaration; dropping a column is not permitted",
			ErrDestructiveChange, d.Name, name)
	}
	if !equalStrings(existing.PrimaryKey, d.PrimaryKey) {
		return nil, nil, fmt.Errorf("%w: table %q primary key cannot be changed (%v -> %v)",
			ErrDestructiveChange, d.Name, existing.PrimaryKey, d.PrimaryKey)
	}
	for _, c := range d.Columns {
		prev, exists := have[c.Name]
		if !exists {
			if !c.Nullable {
				// A NOT NULL column added to a table that may already hold rows has no
				// value for them. Refused rather than issued and left to fail.
				return nil, nil, fmt.Errorf("%w: table %q column %q is added as NOT NULL; a new column must be nullable",
					ErrInvalidDeclaration, d.Name, c.Name)
			}
			ddl = append(ddl, AddColumnDDL(existing.PhysicalName, c))
			added = append(added, c)
			continue
		}
		switch {
		case prev.Type != c.Type:
			return nil, nil, fmt.Errorf("%w: table %q column %q changes type %s -> %s", ErrDestructiveChange, d.Name, c.Name, prev.Type, c.Type)
		case prev.Nullable && !c.Nullable:
			return nil, nil, fmt.Errorf("%w: table %q column %q becomes NOT NULL", ErrDestructiveChange, d.Name, c.Name)
		case c.Type == TypeVector && prev.VectorDims != c.VectorDims:
			return nil, nil, fmt.Errorf("%w: table %q vector column %q changes width %d -> %d; existing embeddings would not match",
				ErrDestructiveChange, d.Name, c.Name, prev.VectorDims, c.VectorDims)
		}
	}
	// Managed columns for a vector column newly opting into server-side generation.
	for _, c := range ManagedColumnsFor(added) {
		ddl = append(ddl, AddColumnDDL(existing.PhysicalName, c))
		added = append(added, c)
	}
	return ddl, added, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// DeclareWaitBudget is how long a DECLARATION may take before it reports its tables
// as still applying — the whole operation, not just the wait at the end of it.
//
// The number is set from the CALLER's side, not the load balancer's. The platform's
// 300s backend ceiling is not the binding constraint — the tightest deadline any
// client sets is, and 60s is a common default. A budget at 60s would have such a
// caller abort at roughly the instant the platform returned "still applying",
// turning a clean in-flight answer into the transport error this whole design exists
// to remove. 50s sits under that with room for the rest of the request.
//
// IT COVERS ISSUING TOO, and that is not a detail. Issuing was assumed sub-second
// when this constant was chosen; measured against a live instance, ONE
// UpdateDatabaseDdl round trip costs about 1.7 seconds, and the issue phase is
// sequential — three tables took 5.2s to issue before anything was waited on. A
// budget that started at the wait would let a six-table declaration spend ten
// seconds issuing and then a full 50s waiting, arriving at ~60s: past the client
// deadline the budget exists to stay inside. The caller of WaitDDLAll therefore
// passes what REMAINS of this, not this.
//
// The rule generalizes past this number: the budget must stay meaningfully below the
// tightest deadline a caller is expected to set, and it must be measured from the
// start of the work rather than from the last step of it. If a shorter client
// default appears, trim this rather than asking callers to raise theirs.
const DeclareWaitBudget = 50 * time.Second

// ErrSchemaChangeInFlight is a schema change that had not landed when its wait
// budget elapsed.
//
// It is NOT a failure and must never be reported as one. Spanner has accepted the
// operation and will apply it whether or not anyone is still waiting, so the
// declaration's outcome is pending, not lost. The caller polls; reconciliation is
// the backstop for a caller that does not.
var ErrSchemaChangeInFlight = errors.New("schema change is still being applied")

// SchemaOp is a schema change that has been ISSUED and not yet waited on.
//
// Splitting issue from wait is what lets a declaration hand every table's change to
// Spanner before blocking on any of them. Issuing is a single round trip; waiting is
// the part that can take minutes, so a sequential issue-and-wait per table made a
// declaration's wall clock the SUM of its tables' schema changes.
type SchemaOp struct {
	label string
	op    *database.UpdateDatabaseDdlOperation
}

// Label names the schema change, for logs and for attributing a wait's outcome.
func (o *SchemaOp) Label() string {
	if o == nil {
		return ""
	}
	return o.label
}

// IssueDDL hands a batch of schema changes to a data-plane database WITHOUT waiting
// for them to land. A nil SchemaOp with a nil error means there was nothing to issue.
//
// Statements are issued as ONE batched update per call. Spanner queues schema
// changes and applies them in order, so batching a table's CREATE with its indexes
// keeps them in one operation — though not, despite the ordering, atomically: a
// batch applies its statements sequentially and can stop part-way, which is why a
// declaration's readiness is confirmed against the database rather than inferred
// from this call returning.
func (s *Store) IssueDDL(ctx context.Context, dbPath, label string, statements []string) (*SchemaOp, error) {
	if len(statements) == 0 {
		return nil, nil
	}
	if s.dbAdmin == nil {
		return nil, fmt.Errorf("dsstore: no database admin client; cannot issue DDL")
	}
	glog.Infof("[spanner] IssueDDL %s db=%s statements=%d", label, dbPath, len(statements))
	op, err := s.dbAdmin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{
		Database:   dbPath,
		Statements: statements,
	})
	if err != nil {
		return nil, err
	}
	return &SchemaOp{label: label, op: op}, nil
}

// WaitDDL waits for an issued schema change to land, bounded by budget.
//
// The three outcomes are deliberately distinct, and telling them apart is the whole
// reason this is not a bare op.Wait:
//
//   - nil — the change landed (or already existed).
//   - ErrSchemaChangeInFlight — the budget elapsed. Spanner still holds the
//     operation; nothing has failed.
//   - anything else — a real failure, including the caller's own cancellation.
//
// The parent context is checked FIRST, and that order is load-bearing. A budget is
// imposed with a child context, so when the caller's own deadline or cancellation
// fires the child reports DeadlineExceeded or Canceled too — indistinguishable from
// our budget elapsing if read off the child alone. A request the caller abandoned
// must not be recorded as an in-flight declaration on the platform's account.
func (s *Store) WaitDDL(ctx context.Context, sop *SchemaOp, budget time.Duration) error {
	if sop == nil || sop.op == nil {
		return nil
	}
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	return waitOne(ctx, wctx, sop)
}

// waitOne waits on one op and classifies the outcome. callerCtx is the request's own
// context; waitCtx is that context under the wait budget. They are passed separately
// because the DIFFERENCE between them is the entire signal: an expiry on waitCtx that
// callerCtx does not share is the platform's budget, and therefore in-flight.
func waitOne(callerCtx, waitCtx context.Context, sop *SchemaOp) error {
	err := classifyWaitErr(sop.op.Wait(waitCtx), callerCtx.Err(), waitCtx.Err())
	if errors.Is(err, ErrSchemaChangeInFlight) {
		glog.Infof("[spanner] WaitDDL %s: budget elapsed, still applying", sop.label)
	}
	return err
}

// classifyWaitErr decides what a wait's failure MEANS, from the wait's error and the
// state of the two contexts governing it.
//
// It is a pure function because the precedence between these three inputs is the
// part that is easy to get wrong and impossible to observe once it is wrong: every
// branch returns a plausible error, and the damage — a request the caller abandoned
// recorded as a live in-flight declaration, or a genuine failure reported as
// in-flight and left for reconciliation to rediscover — shows up somewhere else
// entirely.
//
// waitErr is the error from waiting; parentErr is the CALLER's context error;
// budgetErr is the budgeted context's.
func classifyWaitErr(waitErr, parentErr, budgetErr error) error {
	switch {
	case waitErr == nil:
		return nil
	// AlreadyExists is idempotent success, and it outranks every context check: the
	// object exists, which is what the declaration wanted, whoever won the race.
	case spanner.ErrCode(waitErr) == codes.AlreadyExists:
		return nil
	// The CALLER went away. Checked before the budget because imposing a budget with
	// a child context means the caller's own cancellation or deadline also expires
	// the child — read off the child alone, an abandoned request is indistinguishable
	// from our budget elapsing, and would be recorded as an in-flight declaration
	// nobody is waiting for.
	case parentErr != nil:
		return parentErr
	// Our budget, and only ours. Spanner still holds the operation.
	//
	// This outranks the wait's own error, because once the budget has expired that
	// error is as likely to describe the abandoned poll as the operation, and the two
	// ways to be wrong do not cost the same. Calling a slow change FAILED leaves the
	// catalog permanently contradicting a database that holds the object. Calling a
	// failed change IN-FLIGHT leaves an entry PENDING that reconciliation resolves
	// once its deadline passes, having confirmed the object is absent — self-correcting,
	// at the cost of one deadline.
	case budgetErr != nil:
		return ErrSchemaChangeInFlight
	default:
		return waitErr
	}
}

// WaitDDLAll waits on several issued schema changes under ONE shared budget,
// returning a result per input op in the same order.
//
// One budget rather than one per op is the point: a declaration of five tables must
// bound its whole wait, not five sequential ones. The waits run concurrently because
// each is an independent poll against an operation Spanner is already applying.
//
// A WaitGroup rather than an errgroup, because every op's outcome is wanted. An
// errgroup would cancel its siblings on the first failure and report one error,
// which would turn one table's genuine failure into four tables wrongly recorded as
// in-flight.
func (s *Store) WaitDDLAll(ctx context.Context, ops []*SchemaOp, budget time.Duration) []error {
	errs := make([]error, len(ops))
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var wg sync.WaitGroup
	for i, sop := range ops {
		if sop == nil || sop.op == nil {
			continue
		}
		wg.Add(1)
		go func(i int, sop *SchemaOp) {
			defer wg.Done()
			errs[i] = waitOne(ctx, wctx, sop)
		}(i, sop)
	}
	wg.Wait()
	return errs
}

// ApplyDDL issues schema changes against a data-plane database and waits for them
// to land, with NO budget — it returns only when the change has settled or failed.
//
// Retained for the callers whose correctness depends on the change having landed
// before the next step runs: the once-per-database migrate path and the smoke
// harness. A declaration serving a request uses IssueDDL and a bounded wait instead,
// because there the caller's transport deadline, not the schema change, is what
// bounds how long anyone can wait.
func (s *Store) ApplyDDL(ctx context.Context, dbPath, label string, statements []string) error {
	sop, err := s.IssueDDL(ctx, dbPath, label, statements)
	if err != nil || sop == nil {
		return err
	}
	// No budget: wait as long as the caller's own context allows.
	return s.WaitDDL(ctx, sop, unboundedWait)
}

// unboundedWait is "as long as the caller's context allows". It is a concrete
// duration rather than a zero-means-forever sentinel so the wait path has exactly
// one shape, and it is far longer than any schema change Spanner will accept.
const unboundedWait = 24 * time.Hour

// RemoveTableCatalogRow deletes one table's catalog entry, optionally resolving a
// lifecycle intent in the same commit.
//
// The interleaved DatasetColumns and DatasetIndexes rows go with it (ON DELETE
// CASCADE), so this removes the whole entry rather than leaving a table's columns
// behind with no table naming them.
//
// IT IS NOT A TEARDOWN and must never be reached with a physical object still in
// place. The caller's job is to have confirmed the object is GONE first: this row is
// the last thing naming that object, so removing it while the object exists converts
// a recoverable state — a declaration that can still be confirmed or retried — into
// an orphan nothing can attribute.
func (s *Store) RemoveTableCatalogRow(ctx context.Context, enterpriseID, datasetID, logical string, extra ...*spanner.Mutation) error {
	muts := append([]*spanner.Mutation{}, extra...)
	muts = append(muts, spanner.Delete("DatasetTables",
		spanner.Key{enterpriseID, datasetID, logical}))
	if _, err := s.sc.Apply(ctx, muts); err != nil {
		return err
	}
	s.invalidateAndPublish(enterpriseID, datasetID)
	return nil
}

// InFlightDeclarations lists the logical tables in a dataset whose declaration is
// PENDING and still WITHIN its deadline, oldest first.
//
// BOUNDED BY THE DEADLINE ON PURPOSE, and the bound is the important half. The caller
// is a teardown deciding whether to refuse, and an unbounded "is anything pending"
// would let a single stalled entry make a dataset permanently undeletable — every
// delete re-refusing, which is precisely the state the dataset lifecycle contract
// forbids a tenant to be left holding. Past its deadline a declaration is
// reconciliation's to settle, and a teardown may proceed: by then the schema change
// has long since either landed or failed, and the teardown drops what it finds.
//
// It reads the CATALOG rather than the journal because the hazard is specific. Only a
// CREATE can resurrect an object after a teardown — a queued ALTER against a dropped
// table fails rather than recreating it — and a create in flight is exactly a PENDING
// row: the declaration records it before it issues any DDL, so no object can exist
// without this row already being there.
//
// AN INDEX BEING ADDED TO AN EXISTING TABLE COUNTS TOO, for a different reason
// (add-index-evolution). Its table is READY, so the table half never sees it, but
// Spanner refuses to drop an index while it is being built: the teardown's batch fails
// with FAILED_PRECONDITION ("Cannot modify index ... while it's being created") after
// dropping whatever came before it, leaving a half-dropped dataset in DELETING. Verified
// against a live instance. Such an index is reported as "<table> (index <name>)", and
// its deadline is its row's CreatedAt, the instant the declaration recorded it.
func (s *Store) InFlightDeclarations(ctx context.Context, enterpriseID, datasetID string, cutoff time.Time) ([]string, error) {
	stmt := spanner.Statement{
		SQL: `SELECT LogicalName AS Name, UpdatedAt AS Since FROM DatasetTables
		      WHERE EnterpriseId = @ent AND DatasetId = @ds
		        AND Status = @pending
		        AND DeletedAt IS NULL
		        AND UpdatedAt > @cutoff
		      UNION ALL
		      SELECT CONCAT(i.LogicalName, ' (index ', i.IndexName, ')') AS Name, i.CreatedAt AS Since
		      FROM DatasetIndexes i
		      JOIN DatasetTables t
		        ON t.EnterpriseId = i.EnterpriseId AND t.DatasetId = i.DatasetId AND t.LogicalName = i.LogicalName
		      WHERE i.EnterpriseId = @ent AND i.DatasetId = @ds
		        AND i.Status = @pending
		        AND t.Status = @ready
		        AND i.DeletedAt IS NULL
		        AND t.DeletedAt IS NULL
		        AND i.CreatedAt > @cutoff
		      ORDER BY Since`,
		Params: map[string]any{
			"ent": enterpriseID, "ds": datasetID,
			"pending": SchemaPending, "ready": SchemaReady, "cutoff": cutoff,
		},
	}
	txn := s.sc.ReadOnlyTransaction()
	defer txn.Close()
	it := txn.Query(ctx, stmt)
	defer it.Stop()

	var out []string
	for {
		row, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var name string
		if err := row.Column(0, &name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
}
