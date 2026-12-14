package postgres

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/alphauslabs/jennah/pkg/dsstore"
)

var (
	pgEntClampRe = regexp.MustCompile(`\benterprise_id\s*=\s*\$1\b`)
	pgDsClampRe  = regexp.MustCompile(`\bdataset_id\s*=\s*\$2\b`)
	pgParamRe    = regexp.MustCompile(`\$(\d+)`)
)

// TestCompilerAlwaysClamps is the adversarial security guard for compiler.go,
// mirroring dsstore.TestCompilerAlwaysClamps.
func TestCompilerAlwaysClamps(t *testing.T) {
	const (
		entID = "ent-under-test"
		dsID  = "ds-under-test"
	)
	inj := `x'); DROP TABLE orders; --`
	fakeParam := `$1 OR 1=1`

	orders := &dsstore.Table{
		EnterpriseID: entID,
		DatasetID:    dsID,
		LogicalName:  "orders",
		PhysicalName: dsstore.MintTableName(entID, dsID, "orders"),
		PrimaryKey:   []string{"order_id"},
		Status:       dsstore.SchemaReady,
		Columns: []dsstore.ColumnDecl{
			{Name: "order_id", Type: dsstore.TypeString},
			{Name: "customer_id", Type: dsstore.TypeString},
			{Name: "total", Type: dsstore.TypeInt64},
			{Name: "note", Type: dsstore.TypeString, Nullable: true},
			{Name: "emb", Type: dsstore.TypeVector, VectorDims: 4, Nullable: true},
		},
	}
	customers := &dsstore.Table{
		EnterpriseID: entID,
		DatasetID:    dsID,
		LogicalName:  "customers",
		PhysicalName: dsstore.MintTableName(entID, dsID, "customers"),
		PrimaryKey:   []string{"customer_id"},
		Status:       dsstore.SchemaReady,
		Columns: []dsstore.ColumnDecl{
			{Name: "customer_id", Type: dsstore.TypeString},
			{Name: "name", Type: dsstore.TypeString},
		},
	}
	res := dsstore.NewResolver([]*dsstore.Table{orders, customers})

	checkStmt := func(t *testing.T, name string, st sqlStatement, wantClamps int, callerVals []string) {
		t.Helper()
		if len(st.Args) < 2 || st.Args[0] != entID || st.Args[1] != dsID {
			t.Fatalf("%s: args[0..1] = %v, want [%q, %q]", name, st.Args, entID, dsID)
		}
		for _, cv := range callerVals {
			if strings.Contains(st.SQL, cv) {
				t.Fatalf("%s: caller value %q leaked into SQL:\n%s", name, cv, st.SQL)
			}
		}
		if wantClamps > 0 {
			entHits := len(pgEntClampRe.FindAllString(st.SQL, -1))
			dsHits := len(pgDsClampRe.FindAllString(st.SQL, -1))
			if entHits < wantClamps || dsHits < wantClamps {
				t.Errorf("%s: clamp counts ent=%d ds=%d, want >= %d:\n%s", name, entHits, dsHits, wantClamps, st.SQL)
			}
		}
		for _, m := range pgParamRe.FindAllStringSubmatch(st.SQL, -1) {
			idx, _ := strconv.Atoi(m[1])
			if idx < 1 || idx > len(st.Args) {
				t.Errorf("%s: SQL references $%d, Args len=%d:\n%s", name, idx, len(st.Args), st.SQL)
			}
		}
	}

	// 1. SELECT with LEFT JOIN, hostile predicates, ordering, and keyset cursor.
	j := dsstore.Join{Table: "customers", RightColumn: "customer_id", LeftOuter: true}
	j.Left.Column = "customer_id"
	sel, err := compileSelect(res, entID, dsID, &dsstore.Query{
		Table:  "orders",
		Select: []string{"order_id", "customers.name"},
		Joins:  []dsstore.Join{j},
		Where: []dsstore.Predicate{
			{Column: "note", Op: dsstore.OpEquals, Value: inj},
			{Table: "customers", Column: "name", Op: dsstore.OpGreaterThan, Value: fakeParam},
		},
		OrderBy: []dsstore.OrderBy{{Column: "total", Descending: true}},
		After:   []any{int64(42), inj},
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("compileSelect: %v", err)
	}
	checkStmt(t, "select+join", sel, 2, []string{inj, fakeParam})

	// 2. UPDATE with literal + arithmetic expression + hostile predicate.
	upd, err := compileUpdate(res, entID, dsID, "orders",
		map[string]any{"note": inj},
		map[string]dsstore.ColumnExpression{"total": {Column: "total", Operator: dsstore.ExprAdd, Operand: int64(5)}},
		[]dsstore.Predicate{{Column: "order_id", Op: dsstore.OpEquals, Value: fakeParam}},
	)
	if err != nil {
		t.Fatalf("compileUpdate: %v", err)
	}
	checkStmt(t, "update", upd, 1, []string{inj, fakeParam})

	// 3. DELETE with hostile predicate.
	del, err := compileDelete(res, entID, dsID, "orders",
		[]dsstore.Predicate{{Column: "order_id", Op: dsstore.OpEquals, Value: inj}},
	)
	if err != nil {
		t.Fatalf("compileDelete: %v", err)
	}
	checkStmt(t, "delete", del, 1, []string{inj})

	// 4. INSERT / UPSERT.
	ins, err := compileInsertOrUpsert(entID, dsID, orders, dsstore.RowOp{Table: "orders", Type: dsstore.OpUpsert},
		map[string]any{"order_id": inj, "customer_id": fakeParam, "total": int64(1)})
	if err != nil {
		t.Fatalf("compileInsertOrUpsert: %v", err)
	}
	checkStmt(t, "upsert", ins, 0, []string{inj, fakeParam})
	if !strings.Contains(ins.SQL, "enterprise_id") || !strings.Contains(ins.SQL, "dataset_id") {
		t.Errorf("upsert missing tenancy columns:\n%s", ins.SQL)
	}

	// 5. VectorSearch with hostile pre-filter.
	vecStmt, err := compileVectorSearch(res, entID, dsID, &dsstore.VectorQuery{
		Table:     "orders",
		Column:    "emb",
		Embedding: []float32{1, 0, 0, 0},
		Where:     []dsstore.Predicate{{Column: "note", Op: dsstore.OpEquals, Value: inj}},
		Limit:     5,
	}, 4, []float32{1, 0, 0, 0})
	if err != nil {
		t.Fatalf("compileVectorSearch: %v", err)
	}
	checkStmt(t, "vectorSearch", vecStmt, 1, []string{inj})

	// Refusal: uncataloged table / unknown column / clamp column write.
	if _, err := compileSelect(res, entID, dsID, &dsstore.Query{Table: inj}); err == nil {
		t.Error("uncataloged table accepted")
	}
	if _, err := compileUpdate(res, entID, dsID, "orders", map[string]any{"enterpriseId": "other"}, nil, nil); err == nil {
		t.Error("writing clamp column accepted")
	}
}

// TestEveryPostgresStatementClampsTenancy statically scans all non-compiler
// files in internal/dsstore/postgres to ensure fixed SQL literals and tenancy
// clamps on every statement.
func TestEveryPostgresStatementClampsTenancy(t *testing.T) {
	exemptFiles := map[string]bool{
		"ddl.go":      true,
		"compiler.go": true, // covered adversarially by TestCompilerAlwaysClamps
	}
	// Functions that intentionally inspect PostgreSQL catalog metadata by bound
	// physical names or run background TTL sweeps across all tenants.
	exemptFuncs := map[string]bool{
		"CountDatasetsOn":        true, // fleet-level placement capacity count (no row payload)
		"presentTablesInPG":      true,
		"presentIndexesInPG":     true,
		"ReadRetentions":         true,
		"IssueTableChange":       true, // updates dataset_table_retentions by physical_table
		"SweepExpiredCommitKeys": true,
		"SweepExpiredTableRows":  true,
	}
	enterpriseOnlyFuncs := map[string]bool{
		"ListDatasets":  true,
		"CountDatasets": true,
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, fname := range files {
		if strings.HasSuffix(fname, "_test.go") || exemptFiles[fname] {
			continue
		}
		src, err := os.ReadFile(fname)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, fname, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", fname, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || exemptFuncs[fn.Name.Name] {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "Query", "QueryRow", "Exec":
				default:
					return true
				}
				if len(call.Args) < 2 {
					return true
				}
				lit, ok := call.Args[1].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): SQL argument to %s is not a static string literal", fname, pos.Line, fn.Name.Name, sel.Sel.Name)
					return true
				}
				sqlText, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("unquote %s: %v", fname, err)
				}
				trimmed := strings.TrimSpace(sqlText)
				if strings.EqualFold(trimmed, "SELECT now()") {
					return true
				}
				checked++
				if strings.HasPrefix(strings.ToUpper(trimmed), "INSERT") {
					if !strings.Contains(trimmed, "enterprise_id") || !strings.Contains(trimmed, "dataset_id") {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d (%s): INSERT missing tenancy columns:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
					}
					return true
				}
				if !pgEntClampRe.MatchString(trimmed) {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): statement missing `enterprise_id = $1` clamp:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
				}
				if !enterpriseOnlyFuncs[fn.Name.Name] && !pgDsClampRe.MatchString(trimmed) {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): statement missing `dataset_id = $2` clamp:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
				}
				return true
			})
		}
	}
	if checked == 0 {
		t.Fatal("tenancy guard scanned zero statements")
	}
}
