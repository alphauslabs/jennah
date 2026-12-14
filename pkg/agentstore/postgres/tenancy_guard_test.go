package postgres

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/pkg/agentstore"
	"github.com/alphauslabs/jennah/pkg/authz"
)

const (
	testEnt   = "ent-under-test"
	testAgent = "agent-under-test"
)

func mustAdmitScope(t *testing.T, ids ...string) agentstore.ScopeSet {
	t.Helper()
	ctx := authz.WithSelectors(context.Background(), authz.BlanketGrants())
	adm, err := authz.Admit(ctx, authz.NamespaceAgent, ids...)
	if err != nil {
		t.Fatalf("authz.Admit failed for %v: %v", ids, err)
	}
	sc, err := agentstore.AdmittedScopes(adm)
	if err != nil {
		t.Fatalf("AdmittedScopes: %v", err)
	}
	return sc
}

func aliasesOf(q *agentstore.GraphQuery) (nodes, edges []string) {
	nodes = append(nodes, "n0")
	for i := range q.Steps {
		edges = append(edges, fmt.Sprintf("e%d", i))
		nodes = append(nodes, fmt.Sprintf("n%d", i+1))
	}
	return nodes, edges
}

func callerValues(q *agentstore.GraphQuery) []string {
	var vs []string
	meta := func(fs []agentstore.MetadataFilter) {
		for _, f := range fs {
			vs = append(vs, f.Key, f.Value)
		}
	}
	collect := func(np agentstore.GraphNodePattern) {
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

var (
	pgEntClampRe   = regexp.MustCompile(`\benterprise_id\s*=\s*\$1\b`)
	pgScopeClampRe = regexp.MustCompile(`\bagent_instance_id\s*(?:=\s*\$2\b|=\s*ANY\(\$2::text\[\]\))`)
	pgParamRe      = regexp.MustCompile(`\$(\d+)`)
)

// TestGraphStmtAlwaysClamped is the adversarial security guard for
// graphquery.go, mirroring agentstore.TestGraphStmtAlwaysClamped.
func TestGraphStmtAlwaysClamped(t *testing.T) {
	inj := "x') OR (1=1"
	crossTenant := "other-tenants-node"
	fakeParam := "$1-injected"
	escape := "KNOWS; DROP TABLE graph_nodes; --"

	hostileMeta := []agentstore.MetadataFilter{{Key: "session", Value: "s') OR (1=1"}}
	rangeMeta := []agentstore.MetadataFilter{
		{Key: "date", Value: "2026-07-01", Op: agentstore.MetaOpGreaterOrEqual},
		{Key: "date", Value: "2026-07-31", Op: agentstore.MetaOpLessOrEqual},
	}

	single := mustAdmitScope(t, testAgent)
	multi := mustAdmitScope(t, testAgent, "second-scope-under-test")

	cases := []struct {
		name string
		sc   agentstore.ScopeSet
		q    *agentstore.GraphQuery
	}{
		{
			name: "zero-hop start only",
			sc:   single,
			q:    &agentstore.GraphQuery{Start: agentstore.GraphNodePattern{Label: inj}},
		},
		{
			name: "single outgoing hop with node filters and metadata",
			sc:   single,
			q: &agentstore.GraphQuery{
				Start: agentstore.GraphNodePattern{
					Label: "Person",
					Filters: []agentstore.GraphPropFilter{
						{Key: "NodeId", Value: crossTenant},
						{Key: "NodeType", Value: fakeParam},
					},
					Metadata: hostileMeta,
				},
				Steps: []agentstore.GraphStepPattern{
					{
						RelationshipType: escape,
						Direction:        agentstore.GraphDirOutgoing,
						Metadata:         rangeMeta,
						Node: agentstore.GraphNodePattern{
							Label:    inj,
							Metadata: hostileMeta,
						},
					},
				},
				Limit: 10,
			},
		},
		{
			name: "three-hop mixed directions with bi-temporal bounds",
			sc:   single,
			q: &agentstore.GraphQuery{
				Start: agentstore.GraphNodePattern{Label: "Root"},
				Steps: []agentstore.GraphStepPattern{
					{RelationshipType: "WORKS_AT", Direction: agentstore.GraphDirOutgoing, Node: agentstore.GraphNodePattern{Label: "Org"}},
					{RelationshipType: "EMPLOYS", Direction: agentstore.GraphDirIncoming, Node: agentstore.GraphNodePattern{Label: "Person"}},
					{RelationshipType: "KNOWS", Direction: agentstore.GraphDirAny, Node: agentstore.GraphNodePattern{Label: inj}},
				},
				AsOfValid: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
				AsOfTx:    time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
				Limit:     999999,
			},
		},
		{
			name: "multi-scope two-hop traversal",
			sc:   multi,
			q: &agentstore.GraphQuery{
				Start: agentstore.GraphNodePattern{Label: "Person"},
				Steps: []agentstore.GraphStepPattern{
					{RelationshipType: "KNOWS", Direction: agentstore.GraphDirAny, Node: agentstore.GraphNodePattern{Label: "Person"}},
					{RelationshipType: "LIVES_IN", Direction: agentstore.GraphDirOutgoing, Node: agentstore.GraphNodePattern{Label: "City"}},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stmt, err := buildGraphQuery(testEnt, tc.sc, tc.q)
			if err != nil {
				t.Fatalf("buildGraphQuery: %v", err)
			}
			if len(stmt.Args) < 2 {
				t.Fatalf("expected at least 2 args (ent, scope), got %d", len(stmt.Args))
			}
			if stmt.Args[0] != testEnt {
				t.Fatalf("arg[0] = %v, want %q", stmt.Args[0], testEnt)
			}
			if tc.sc.Len() == 1 {
				if got, ok := stmt.Args[1].(string); !ok || got != testAgent {
					t.Fatalf("arg[1] = %#v, want string %q", stmt.Args[1], testAgent)
				}
			} else {
				if got, ok := stmt.Args[1].([]string); !ok || len(got) != tc.sc.Len() {
					t.Fatalf("arg[1] = %#v, want []string len %d", stmt.Args[1], tc.sc.Len())
				}
			}

			// No caller value may ever appear in the generated SQL text.
			for _, cv := range callerValues(tc.q) {
				if strings.Contains(stmt.SQL, cv) {
					t.Fatalf("caller value %q leaked into SQL:\n%s", cv, stmt.SQL)
				}
			}

			// Every node and edge alias must carry its own explicit clamp.
			nodes, edges := aliasesOf(tc.q)
			for _, alias := range append(nodes, edges...) {
				want := graphClampPredicate(alias, tc.sc)
				if !strings.Contains(stmt.SQL, want) {
					t.Errorf("alias %s missing clamp %q in SQL:\n%s", alias, want, stmt.SQL)
				}
			}

			// Every $N parameter referenced must be in range of stmt.Args.
			for _, m := range pgParamRe.FindAllStringSubmatch(stmt.SQL, -1) {
				idx, _ := strconv.Atoi(m[1])
				if idx < 1 || idx > len(stmt.Args) {
					t.Errorf("SQL references $%d, but Args has len %d:\n%s", idx, len(stmt.Args), stmt.SQL)
				}
			}
		})
	}

	// Refusals: empty scope, multi-scope metadata, invalid node filter key, invalid metadata key.
	if _, err := buildGraphQuery(testEnt, agentstore.ScopeSet{}, &agentstore.GraphQuery{}); !errors.Is(err, agentstore.ErrNoScope) {
		t.Errorf("empty scope = %v, want ErrNoScope", err)
	}
	if _, err := buildGraphQuery(testEnt, multi, &agentstore.GraphQuery{
		Start: agentstore.GraphNodePattern{Metadata: hostileMeta},
	}); !errors.Is(err, agentstore.ErrMultiScopeFilters) {
		t.Errorf("multi-scope metadata = %v, want ErrMultiScopeFilters", err)
	}
	for _, badKey := range []string{"enterprise_id", "EnterpriseId", "AgentInstanceId", "Properties", "Label OR 1=1"} {
		if _, err := buildGraphQuery(testEnt, single, &agentstore.GraphQuery{
			Start: agentstore.GraphNodePattern{
				Filters: []agentstore.GraphPropFilter{{Key: badKey, Value: "v"}},
			},
		}); err == nil {
			t.Errorf("bad node filter key %q was accepted", badKey)
		}
	}
	if _, err := buildGraphQuery(testEnt, single, &agentstore.GraphQuery{
		Start: agentstore.GraphNodePattern{
			Metadata: []agentstore.MetadataFilter{{Key: "bad key!", Value: "v"}},
		},
	}); err == nil {
		t.Errorf("invalid metadata key was accepted")
	}
}

// TestEveryPostgresStatementClampsEnterprise statically scans all non-test
// Go files in internal/agentstore/postgres for SQL passed to Query, QueryRow,
// or Exec and verifies that every statement is a static literal (never
// assembled dynamically outside graphquery.go) and clamps enterprise_id = $1
// (and agent_instance_id on per-scope data-plane tables).
func TestEveryPostgresStatementClampsEnterprise(t *testing.T) {
	exemptFiles := map[string]bool{
		"ddl.go":        true, // DDL only
		"graphquery.go": true, // covered adversarially by TestGraphStmtAlwaysClamped
	}
	// Functions whose single statement is intentionally enterprise-wide
	// (recovery sweep or background TTL deletion) or timestamp-only.
	enterpriseWideFuncs := map[string]bool{
		"ListOwedFormations":         true,
		"SweepExpiredFormations":     true,
		"SweepExpiredFormationUsage": true,
	}
	// Tables that are enterprise-scoped by design (not per-scope).
	enterpriseOnlyTables := []string{
		"agent_directory",
		"agent_formation_usage",
		"agent_formation_tokens",
		"enterprises",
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

		// Collect package-level string constants (e.g. formationColumns).
		consts := map[string]string{}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						if s, ok := staticString(vs.Values[i], consts); ok {
							consts[n.Name] = s
						}
					}
				}
			}
		}

		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if enterpriseWideFuncs[fn.Name.Name] {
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
				// runGraphQuery passes stmt.SQL from buildGraphQuery (tested separately).
				if fn.Name.Name == "runGraphQuery" {
					return true
				}
				sqlText, ok := staticString(call.Args[1], consts)
				if !ok {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): SQL argument to %s is not a static string literal", fname, pos.Line, fn.Name.Name, sel.Sel.Name)
					return true
				}
				trimmed := strings.TrimSpace(sqlText)
				if strings.EqualFold(trimmed, "SELECT now()") {
					return true
				}
				checked++
				upper := strings.ToUpper(trimmed)
				if strings.HasPrefix(upper, "INSERT") {
					// INSERT binds enterprise_id (and scope where applicable) in VALUES.
					if !strings.Contains(trimmed, "enterprise_id") || !strings.Contains(trimmed, "$1") {
						pos := fset.Position(call.Pos())
						t.Errorf("%s:%d (%s): INSERT missing enterprise_id / $1:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
					}
					return true
				}
				if !pgEntClampRe.MatchString(trimmed) {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): statement missing `enterprise_id = $1` clamp:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
				}
				isEnterpriseOnly := false
				for _, tbl := range enterpriseOnlyTables {
					if strings.Contains(trimmed, tbl) {
						isEnterpriseOnly = true
						break
					}
				}
				// Enterprise-wide data-plane maintenance sweeps in lexical.go / volume.go
				// intentionally operate across all scopes of one enterprise.
				if fn.Name.Name == "PurgeLexicalMarker" || fn.Name.Name == "BackfillLexicalMarker" ||
					fn.Name.Name == "LexicalUnmarkedChunks" || fn.Name.Name == "scopeVolumesInTx" {
					isEnterpriseOnly = true
				}
				if !isEnterpriseOnly && !pgScopeClampRe.MatchString(trimmed) {
					pos := fset.Position(call.Pos())
					t.Errorf("%s:%d (%s): per-scope statement missing `agent_instance_id = $2` (or `= ANY($2::text[])`) clamp:\n%s", fname, pos.Line, fn.Name.Name, trimmed)
				}
				return true
			})
		}
	}
	if checked == 0 {
		t.Fatal("tenancy guard scanned zero statements")
	}
}

func staticString(expr ast.Expr, consts map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		s, err := strconv.Unquote(e.Value)
		return s, err == nil
	case *ast.Ident:
		s, ok := consts[e.Name]
		return s, ok
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		l, lok := staticString(e.X, consts)
		r, rok := staticString(e.Y, consts)
		if !lok || !rok {
			return "", false
		}
		return l + r, true
	default:
		return "", false
	}
}
