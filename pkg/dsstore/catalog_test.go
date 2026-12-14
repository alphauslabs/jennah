package dsstore

import (
	"errors"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
)

func decl(cols ...ColumnDecl) *TableDecl {
	return &TableDecl{Name: "orders", Columns: cols, PrimaryKey: []string{cols[0].Name}}
}

func TestValidateTableDeclRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		d    *TableDecl
		want error
	}{
		{"no columns", &TableDecl{Name: "orders", PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"bad table name", &TableDecl{Name: "orders; DROP TABLE x", Columns: []ColumnDecl{{Name: "id", Type: TypeString}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"bad column name", decl(ColumnDecl{Name: "id`", Type: TypeString}), ErrInvalidDeclaration},
		{"duplicate column", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "id", Type: TypeInt64}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"unknown type", decl(ColumnDecl{Name: "id", Type: "MONEY"}), ErrInvalidDeclaration},
		{"no primary key", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}}}, ErrInvalidDeclaration},
		{"pk names unknown column", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}}, PrimaryKey: []string{"nope"}}, ErrInvalidDeclaration},
		{"pk column nullable", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString, Nullable: true}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"pk names a vector", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "v", Type: TypeVector, VectorDims: 8}}, PrimaryKey: []string{"v"}}, ErrInvalidDeclaration},
		{"vector without dims", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "v", Type: TypeVector, Nullable: true}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"vector options on a non-vector", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString, VectorDims: 8}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"source column absent", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "v", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "nope"}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"source column is itself", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "v", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "v"}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"source column not a string", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "n", Type: TypeInt64, Nullable: true}, {Name: "v", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "n"}}, PrimaryKey: []string{"id"}}, ErrInvalidDeclaration},
		{"index on a vector", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "v", Type: TypeVector, Nullable: true, VectorDims: 8}}, PrimaryKey: []string{"id"}, Indexes: []IndexDecl{{Name: "ix", Columns: []string{"v"}}}}, ErrInvalidDeclaration},
		{"index on unknown column", &TableDecl{Name: "orders", Columns: []ColumnDecl{{Name: "id", Type: TypeString}}, PrimaryKey: []string{"id"}, Indexes: []IndexDecl{{Name: "ix", Columns: []string{"nope"}}}}, ErrInvalidDeclaration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTableDecl(tc.d, 8)
			if err == nil {
				t.Fatalf("accepted an invalid declaration")
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// A managed vector column is refused where the target database has no embedding
// model, at DECLARE time — accepting it would produce a table whose every managed
// write fails, discoverable only by writing.
func TestManagedVectorNeedsAnEmbeddingModel(t *testing.T) {
	d := &TableDecl{
		Name:       "docs",
		Columns:    []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "body", Type: TypeString, Nullable: true}, {Name: "v", Type: TypeVector, Nullable: true, VectorDims: 8, SourceColumn: "body"}},
		PrimaryKey: []string{"id"},
	}
	if err := ValidateTableDecl(d, 0); err == nil {
		t.Fatal("accepted a managed vector column with no embedding model available")
	}
	if err := ValidateTableDecl(d, 8); err != nil {
		t.Fatalf("rejected it where a model IS available: %v", err)
	}
	// A caller-supplied-only vector column needs no model.
	d.Columns[2].SourceColumn = ""
	if err := ValidateTableDecl(d, 0); err != nil {
		t.Fatalf("rejected a caller-supplied-only vector column: %v", err)
	}
}

// The two additivity locks, asserted on the rendered DDL directly rather than
// inferred from behavior, so a refactor that breaks one fails here.
func TestCreateTableDDLCarriesTheLocks(t *testing.T) {
	d := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true})
	physical := MintTableName("e1", "acme.prod", d.Name)
	ddl := CreateTableDDL(physical, d, nil)

	if !strings.Contains(ddl, "PRIMARY KEY (EnterpriseId, DatasetId, `id`)") {
		t.Errorf("primary key is not led by (EnterpriseId, DatasetId):\n%s", ddl)
	}
	// Unqualified table name = the DEFAULT schema. A named schema can host neither
	// a vector column nor a property graph, so this is a lock, not a preference.
	if !strings.HasPrefix(ddl, "CREATE TABLE "+physical+" (") {
		t.Errorf("table is not created unqualified in the default schema:\n%s", ddl)
	}
	if strings.Contains(ddl, ".") {
		t.Errorf("DDL contains a qualified identifier; application tables live in the default schema:\n%s", ddl)
	}
	// The clamp columns are declared, not assumed.
	for _, want := range []string{"EnterpriseId STRING(64) NOT NULL", "DatasetId STRING(128) NOT NULL"} {
		if !strings.Contains(ddl, want) {
			t.Errorf("DDL is missing %q:\n%s", want, ddl)
		}
	}
}

// A secondary index is clamped too, so a UNIQUE index enforces uniqueness WITHIN
// the dataset slice rather than across every tenant on the shared database.
func TestCreateIndexDDLIsClamped(t *testing.T) {
	ddl := CreateIndexDDL("t_x_orders_ix_by_customer", "t_x_orders", IndexDecl{Name: "by_customer", Columns: []string{"customer_id"}, Unique: true})
	if !strings.Contains(ddl, "(EnterpriseId, DatasetId, `customer_id`)") {
		t.Errorf("index key is not led by the clamp columns; a UNIQUE index would span tenants:\n%s", ddl)
	}
}

func existingOrders() *Table {
	return &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders",
		PhysicalName: MintTableName("e1", "acme.prod", "orders"),
		Status:       SchemaReady,
		PrimaryKey:   []string{"id"},
		Columns:      []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "note", Type: TypeString, Nullable: true}},
	}
}

// Evolution is additive and idempotent, and destructive changes are refused.
func TestDiffDeclaration(t *testing.T) {
	base := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true})

	// Re-declaring an unchanged table is a genuine no-op.
	ddl, added, _, err := DiffDeclaration(existingOrders(), base)
	if err != nil || len(ddl) != 0 || len(added) != 0 {
		t.Fatalf("re-declare produced ddl=%v added=%v err=%v, want a no-op", ddl, added, err)
	}

	// Adding a nullable column is one online ALTER.
	grow := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true}, ColumnDecl{Name: "total", Type: TypeInt64, Nullable: true})
	ddl, added, _, err = DiffDeclaration(existingOrders(), grow)
	if err != nil {
		t.Fatalf("additive evolution: %v", err)
	}
	if len(ddl) != 1 || !strings.HasPrefix(ddl[0], "ALTER TABLE ") || !strings.Contains(ddl[0], "ADD COLUMN `total` INT64") {
		t.Fatalf("expected one online ADD COLUMN, got %v", ddl)
	}
	if len(added) != 1 || added[0].Name != "total" {
		t.Fatalf("added = %v, want [total]", added)
	}

	for _, tc := range []struct {
		name string
		d    *TableDecl
		want error
	}{
		{"dropping a column", decl(ColumnDecl{Name: "id", Type: TypeString}), ErrDestructiveChange},
		{"retyping a column", decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeInt64, Nullable: true}), ErrDestructiveChange},
		{"tightening nullability", decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString}), ErrDestructiveChange},
		{"a new NOT NULL column", &TableDecl{Name: "orders", PrimaryKey: []string{"id"}, Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "note", Type: TypeString, Nullable: true}, {Name: "req", Type: TypeString}}}, ErrInvalidDeclaration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := DiffDeclaration(existingOrders(), tc.d); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}

	// Changing the primary key is destructive.
	pk := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true})
	pk.PrimaryKey = []string{"note"}
	if _, _, _, err := DiffDeclaration(existingOrders(), pk); !errors.Is(err, ErrDestructiveChange) {
		t.Fatalf("primary key change: err = %v, want ErrDestructiveChange", err)
	}
}

// A managed column's absence from a declaration is NOT a drop request: the caller
// never declared it, so it must not read as a removal.
func TestManagedColumnsSurviveRedeclaration(t *testing.T) {
	prev := existingOrders()
	prev.Columns = append(prev.Columns, ColumnDecl{Name: ManagedTruncatedColumn("v"), Type: TypeBool, Nullable: true, Managed: true})
	base := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true})
	if _, _, _, err := DiffDeclaration(prev, base); err != nil {
		t.Fatalf("a declaration omitting a MANAGED column was treated as a drop: %v", err)
	}
}

// A MANAGED vector column must declare the model's width. This rule came out of
// the live-instance spike (§1.3): Spanner REJECTS an inline ML.PREDICT write whose
// output does not fit the column — verified, not assumed — so a mismatched
// declaration produces a table that accepts no managed write at all. Catching it
// at declare time turns a per-row runtime failure into one clear message.
func TestManagedVectorMustMatchModelWidth(t *testing.T) {
	mk := func(dims int64, source string) *TableDecl {
		return &TableDecl{
			Name: "docs",
			Columns: []ColumnDecl{
				{Name: "id", Type: TypeString},
				{Name: "body", Type: TypeString, Nullable: true},
				{Name: "v", Type: TypeVector, Nullable: true, VectorDims: dims, SourceColumn: source},
			},
			PrimaryKey: []string{"id"},
		}
	}
	const modelWidth = 3072

	if err := ValidateTableDecl(mk(modelWidth, "body"), modelWidth); err != nil {
		t.Fatalf("a managed column at the model's width was rejected: %v", err)
	}
	for _, dims := range []int64{768, 1536, 4096} {
		err := ValidateTableDecl(mk(dims, "body"), modelWidth)
		if !errors.Is(err, ErrInvalidDeclaration) {
			t.Errorf("managed column at width %d (model %d): err = %v, want ErrInvalidDeclaration", dims, modelWidth, err)
		}
		if err != nil && !strings.Contains(err.Error(), "omit source_column") {
			t.Errorf("the error should tell the caller how to proceed, got: %v", err)
		}
	}

	// A CALLER-SUPPLIED-ONLY column is deliberately unconstrained: the platform
	// generates nothing for it, so no mismatch is possible, and someone bringing
	// vectors from their own model must be free to choose its width.
	for _, dims := range []int64{768, 1536, 3072, 4096} {
		if err := ValidateTableDecl(mk(dims, ""), modelWidth); err != nil {
			t.Errorf("caller-supplied-only column at width %d was rejected: %v", dims, err)
		}
	}
	// ...and it stays unconstrained where no model is registered at all.
	if err := ValidateTableDecl(mk(768, ""), 0); err != nil {
		t.Errorf("caller-supplied-only column with no model registered was rejected: %v", err)
	}
}

// A table's teardown must drop its INDEXES BEFORE the table: the backend refuses
// to drop a table that still carries one. This was found by ds-smoke leaking
// tables on every run while its cleanup message claimed success, so the ordering
// is pinned here rather than left to a call site to remember.
func TestDropOrdersIndexesBeforeTable(t *testing.T) {
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "orders",
		PhysicalName: MintTableName("e1", "acme.prod", "orders"),
		Status:       SchemaReady,
		Indexes: []IndexDecl{
			{Name: "by_customer", Columns: []string{"customer_id"}},
			{Name: "by_total", Columns: []string{"total"}},
		},
	}
	ddl := DropTableAndIndexesDDL(tbl)
	if len(ddl) != 3 {
		t.Fatalf("got %d statements, want 2 index drops + 1 table drop: %v", len(ddl), ddl)
	}
	for i, stmt := range ddl[:2] {
		if !strings.HasPrefix(stmt, "DROP INDEX ") {
			t.Errorf("statement %d is %q, want an index drop before the table", i, stmt)
		}
	}
	if !strings.HasPrefix(ddl[2], "DROP TABLE ") {
		t.Errorf("the last statement is %q, want the table drop", ddl[2])
	}
	// A table with no indexes is just the table.
	if got := DropTableAndIndexesDDL(&Table{Status: SchemaReady, PhysicalName: "t_x"}); len(got) != 1 {
		t.Errorf("an index-free table produced %v, want one statement", got)
	}
}

// add-index-evolution 3.1: a new index on an existing table is planned as an online
// CREATE INDEX, a matching one is a no-op, a redefined one is refused as destructive,
// and an omitted one produces nothing.
func TestDiffDeclarationIndexes(t *testing.T) {
	existing := func() *Table {
		tbl := existingOrders()
		tbl.Indexes = []IndexDecl{{Name: "by_note", Columns: []string{"note"}, Status: SchemaReady,
			PhysicalName: MintIndexName("e1", "acme.prod", "orders", "by_note")}}
		return tbl
	}
	withIndexes := func(ixs ...IndexDecl) *TableDecl {
		d := decl(ColumnDecl{Name: "id", Type: TypeString}, ColumnDecl{Name: "note", Type: TypeString, Nullable: true})
		d.Indexes = ixs
		return d
	}
	byNote := IndexDecl{Name: "by_note", Columns: []string{"note"}}

	t.Run("add", func(t *testing.T) {
		ddl, added, newIx, err := DiffDeclaration(existing(), withIndexes(byNote, IndexDecl{Name: "by_id_note", Columns: []string{"id", "note"}}))
		if err != nil {
			t.Fatalf("adding an index: %v", err)
		}
		if len(added) != 0 {
			t.Errorf("added columns = %v, want none", added)
		}
		if len(newIx) != 1 || newIx[0].Name != "by_id_note" {
			t.Fatalf("new indexes = %v, want [by_id_note]", newIx)
		}
		want := CreateIndexDDL(MintIndexName("e1", "acme.prod", "orders", "by_id_note"), existing().PhysicalName, newIx[0])
		if len(ddl) != 1 || ddl[0] != want {
			t.Fatalf("ddl = %v, want [%s]", ddl, want)
		}
	})

	t.Run("add with a new column orders the column first", func(t *testing.T) {
		d := withIndexes(byNote, IndexDecl{Name: "by_total", Columns: []string{"total"}})
		d.Columns = append(d.Columns, ColumnDecl{Name: "total", Type: TypeInt64, Nullable: true})
		ddl, added, newIx, err := DiffDeclaration(existing(), d)
		if err != nil {
			t.Fatalf("column plus index: %v", err)
		}
		if len(added) != 1 || len(newIx) != 1 || len(ddl) != 2 {
			t.Fatalf("added=%v newIx=%v ddl=%v, want one of each", added, newIx, ddl)
		}
		if !strings.HasPrefix(ddl[0], "ALTER TABLE ") || !strings.HasPrefix(ddl[1], "CREATE INDEX ") {
			t.Fatalf("ddl = %v, want the ADD COLUMN before the CREATE INDEX that names it", ddl)
		}
	})

	t.Run("match", func(t *testing.T) {
		ddl, _, newIx, err := DiffDeclaration(existing(), withIndexes(byNote))
		if err != nil || len(ddl) != 0 || len(newIx) != 0 {
			t.Fatalf("re-declaring a matching index: ddl=%v newIx=%v err=%v, want a no-op", ddl, newIx, err)
		}
	})

	t.Run("match a pending index", func(t *testing.T) {
		prev := existing()
		prev.Indexes[0].Status = SchemaPending
		ddl, _, newIx, err := DiffDeclaration(prev, withIndexes(byNote))
		if err != nil || len(ddl) != 0 || len(newIx) != 0 {
			t.Fatalf("re-declaring an index still building: ddl=%v newIx=%v err=%v, want a no-op (never a second CREATE)", ddl, newIx, err)
		}
	})

	for _, tc := range []struct {
		name string
		ix   IndexDecl
	}{
		{"redefine columns", IndexDecl{Name: "by_note", Columns: []string{"note", "id"}}},
		{"redefine column order", IndexDecl{Name: "by_note", Columns: []string{"id"}}},
		{"redefine uniqueness", IndexDecl{Name: "by_note", Columns: []string{"note"}, Unique: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := DiffDeclaration(existing(), withIndexes(tc.ix))
			if !errors.Is(err, ErrDestructiveChange) {
				t.Fatalf("err = %v, want ErrDestructiveChange", err)
			}
			if !strings.Contains(err.Error(), `"by_note"`) {
				t.Errorf("the refusal does not name the index: %v", err)
			}
		})
	}

	t.Run("redefine order of a composite index", func(t *testing.T) {
		prev := existing()
		prev.Indexes[0].Columns = []string{"id", "note"}
		_, _, _, err := DiffDeclaration(prev, withIndexes(IndexDecl{Name: "by_note", Columns: []string{"note", "id"}}))
		if !errors.Is(err, ErrDestructiveChange) {
			t.Fatalf("err = %v, want ErrDestructiveChange", err)
		}
	})

	t.Run("omit", func(t *testing.T) {
		ddl, _, newIx, err := DiffDeclaration(existing(), withIndexes())
		if err != nil || len(ddl) != 0 || len(newIx) != 0 {
			t.Fatalf("omitting an index: ddl=%v newIx=%v err=%v, want a no-op that keeps it", ddl, newIx, err)
		}
	})
}

// add-index-evolution 1.3 (design D4): the served view holds READY indexes only, and
// every resolver is assembled from it, so the query builder's join proof never relies
// on a UNIQUE index that is still building. The operational view keeps it, because
// teardown must drop it.
func TestServedViewHidesPendingIndexes(t *testing.T) {
	tbl := &Table{
		EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "users",
		PhysicalName: MintTableName("e1", "acme.prod", "users"),
		Status:       SchemaReady, PrimaryKey: []string{"id"},
		Columns: []ColumnDecl{{Name: "id", Type: TypeString}, {Name: "email", Type: TypeString, Nullable: true}},
		Indexes: []IndexDecl{
			{Name: "by_email", Columns: []string{"email"}, Unique: true, Status: SchemaPending},
			{Name: "by_id_email", Columns: []string{"id", "email"}, Status: SchemaReady},
		},
	}
	res := NewResolver([]*Table{tbl})
	got, err := res.Table("users")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if joinMatchesAtMostOne(got, "email") {
		t.Fatal("a PENDING unique index was accepted as proof that a join cannot fan out")
	}
	if len(got.Indexes) != 1 || got.Indexes[0].Name != "by_id_email" {
		t.Fatalf("served indexes = %v, want only the READY one", got.Indexes)
	}
	// The same table through a confirming Catalog.
	cat := NewCatalog(nil, "e1", "acme.prod", []*Table{tbl}, time.Time{}, false)
	if got, _ := cat.Table("users"); joinMatchesAtMostOne(got, "email") {
		t.Fatal("Catalog served a PENDING unique index")
	}
	// The source table, possibly shared through the catalog cache, is untouched, and
	// teardown still drops the pending index.
	if len(tbl.Indexes) != 2 {
		t.Fatalf("the served view mutated the operational table: %v", tbl.Indexes)
	}
	ddl := DropTableAndIndexesDDL(tbl)
	if len(ddl) != 3 || !strings.Contains(ddl[0], MintIndexName("e1", "acme.prod", "users", "by_email")) {
		t.Fatalf("teardown does not drop the pending index: %v", ddl)
	}
	if p := tbl.PendingIndexes(); len(p) != 1 || p[0] != "by_email" {
		t.Fatalf("PendingIndexes = %v, want [by_email]", p)
	}

	// Once built, it is served and the proof holds.
	tbl.Indexes[0].Status = SchemaReady
	if got, _ := NewResolver([]*Table{tbl}).Table("users"); !joinMatchesAtMostOne(got, "email") {
		t.Fatal("a READY unique index was not accepted as proof")
	}
	if tbl.Served() != tbl {
		t.Fatal("a table with no pending index should be served as is, without a copy")
	}
}

// add-index-evolution 2.1 (design D3): only READ_WRITE is built. A listed index in any
// other state, or with no state, is still building.
func TestIndexStateDecoder(t *testing.T) {
	for _, tc := range []struct {
		state spanner.NullString
		want  IndexState
	}{
		{spanner.NullString{StringVal: "READ_WRITE", Valid: true}, IndexBuilt},
		{spanner.NullString{StringVal: "WRITE_ONLY", Valid: true}, IndexBuilding},
		{spanner.NullString{StringVal: "PREPARE_ONLY", Valid: true}, IndexBuilding},
		{spanner.NullString{StringVal: "SOMETHING_NEW", Valid: true}, IndexBuilding},
		{spanner.NullString{}, IndexBuilding},
	} {
		if got := indexStateOf(tc.state); got != tc.want {
			t.Errorf("indexStateOf(%v) = %v, want %v", tc.state, got, tc.want)
		}
	}
}
