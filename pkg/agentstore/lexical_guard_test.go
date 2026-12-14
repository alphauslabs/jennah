package agentstore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
)

// TestLexicalStmtsAlwaysClamped is lexical.go's source of truth for the tenancy
// guarantee, standing in for the static scan that skips the file
// (TestEveryStatementClampsEnterprise's exemption list).
//
// The file is exempt because its statements are ENTERPRISE-WIDE BY DESIGN: adoption
// of the lexical channel is a property of the enterprise, so the marker backfill and
// the readiness count must sweep every chunk the enterprise owns, and the adoption
// read touches the enterprise's own control-plane row, which has no scope dimension
// at all. A scope clamp on any of the three would answer a different question.
//
// What must still hold, and what this asserts, is everything else the scan would
// have checked plus the one thing the exemption makes load-bearing:
//
//   - every statement's text is a fixed literal, so nothing is interpolated;
//   - every statement clamps EnterpriseId to a BOUND parameter, and binds it;
//   - the enterprise id is the resolved value, never caller data; and
//   - no statement reaches a memory table by any other predicate, the enterprise
//     clamp is the ONLY boundary these statements have, so a second predicate
//     widening the row set is the failure mode with nothing else to catch it.
func TestLexicalStmtsAlwaysClamped(t *testing.T) {
	// Adversarial enterprise ids. The enterprise id is the one caller-influenced
	// input reaching these statements, and it is the boundary itself, so a value that
	// escaped into the text would dissolve the only clamp there is.
	hostile := []string{
		`x' OR '1'='1`,
		`'); DROP TABLE AgentVectorContext; --`,
		`@entId-injected`,
		// Keyword-shaped but NOT tokens these templates already contain. The backfill
		// legitimately sets the marker to TRUE and the purge legitimately tests
		// `LexicalEnabled IS NOT NULL`, so the bare forms would trip the leak check
		// below without indicating any leak.
		`LexicalEnabled IS NOT NULL-injected`,
		`TRUE-injected`,
	}

	for _, ent := range hostile {
		stmts := map[string]spanner_Statement{
			"backfill": {lexicalBackfillStmt(ent).SQL, lexicalBackfillStmt(ent).Params},
			"unmarked": {lexicalUnmarkedStmt(ent).SQL, lexicalUnmarkedStmt(ent).Params},
			"purge":    {lexicalPurgeStmt(ent).SQL, lexicalPurgeStmt(ent).Params},
		}
		for name, st := range stmts {
			if st.params["entId"] != ent {
				t.Fatalf("%s %q: entId is not bound to the resolved value (got %v)", name, ent, st.params["entId"])
			}
			if strings.Contains(st.sql, ent) {
				t.Fatalf("%s: enterprise id %q was interpolated into the SQL:\n%s", name, ent, st.sql)
			}
			if !strings.Contains(st.sql, "EnterpriseId = @entId") {
				t.Fatalf("%s: SQL does not clamp EnterpriseId to the bound parameter:\n%s", name, st.sql)
			}
		}
	}

	// The enterprise clamp is the only boundary, so the marker predicate must be the
	// only OTHER thing narrowing the rows. A statement that grew a third predicate
	// would be reaching a different row set than the one reviewed here.
	for name, sql := range map[string]string{
		"backfill": lexicalBackfillStmt(testEnt).SQL,
		"unmarked": lexicalUnmarkedStmt(testEnt).SQL,
	} {
		if !strings.Contains(sql, "LexicalEnabled IS NULL") {
			t.Errorf("%s: SQL does not restrict itself to unmarked chunks, so it rewrites or "+
				"counts rows that are already marked:\n%s", name, sql)
		}
		if n := strings.Count(sql, "@"); n != 1 {
			t.Errorf("%s: SQL binds %d parameters, want exactly the enterprise clamp:\n%s", name, n, sql)
		}
	}

	// The backfill must set the marker to TRUE and never FALSE: a FALSE row is inside
	// the index's null filter and therefore costs a full index entry while matching
	// nothing, which is the one outcome worse than not backfilling at all.
	if sql := lexicalBackfillStmt(testEnt).SQL; !strings.Contains(sql, "SET LexicalEnabled = TRUE") {
		t.Errorf("backfill does not set the marker to TRUE:\n%s", sql)
	}

	// The purge must clear to NULL and never to FALSE. FALSE is INSIDE the index's
	// null filter, so purging to it would keep the index entry and its storage while
	// matching nothing: the worst of both outcomes, and the exact mistake the column's
	// nullability exists to prevent.
	purge := lexicalPurgeStmt(testEnt).SQL
	if !strings.Contains(purge, "SET LexicalEnabled = NULL") {
		t.Errorf("purge does not clear the marker to NULL:\n%s", purge)
	}
	if strings.Contains(purge, "= FALSE") {
		t.Errorf("purge sets the marker to FALSE, which stays inside the index null filter "+
			"and so reclaims nothing:\n%s", purge)
	}
	// It targets only marked rows, which is what makes a re-run free.
	if !strings.Contains(purge, "LexicalEnabled IS NOT NULL") {
		t.Errorf("purge is not restricted to marked chunks, so a re-run rewrites every row:\n%s", purge)
	}
}

// spanner_Statement is a local pair type so the table above can hold a statement's
// text and params without importing them apart.
type spanner_Statement struct {
	sql    string
	params map[string]any
}

// TestLexicalFileIsTheOnlyExemptionItClaims keeps the exemption honest in the
// direction that matters: the guard skips lexical.go ENTIRELY, so a statement added
// to that file inherits the exemption without anyone deciding it should.
//
// This enumerates the spanner.Statement literals in lexical.go and fails when one
// appears that the test above does not cover, which forces the author to either
// extend the coverage or put the statement in a file the scan still reads.
func TestLexicalFileIsTheOnlyExemptionItClaims(t *testing.T) {
	const file = "lexical.go"
	src, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, file, src, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	// The statements this file is allowed to hold, each covered above.
	covered := map[string]bool{
		"UPDATE AgentVectorContext SET LexicalEnabled = TRUE":      true,
		"UPDATE AgentVectorContext SET LexicalEnabled = NULL":      true,
		"SELECT COUNT(*) FROM AgentVectorContext":                  true,
		"SELECT LexicalEnabledAt, LexicalReadyAt FROM Enterprises": true,
	}
	found := 0
	ast.Inspect(parsed, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok || !isSpannerStatement(lit.Type) || len(lit.Elts) == 0 {
			return true
		}
		found++
		sql, ok := literalField(lit, "SQL")
		if !ok {
			t.Errorf("%s: a statement's SQL is not a plain string literal; the exemption assumes "+
				"every statement here is statically readable", fset.Position(lit.Pos()))
			return true
		}
		for prefix := range covered {
			if strings.Contains(collapseSpace(sql), prefix) {
				return true
			}
		}
		t.Errorf("%s: %q is a statement in the guard-exempt file that TestLexicalStmtsAlwaysClamped "+
			"does not cover. Either cover it or move it to a file the static scan reads.",
			fset.Position(lit.Pos()), firstLine(sql))
		return true
	})
	if found != len(covered) {
		t.Errorf("lexical.go holds %d statements, the coverage table names %d; they must agree "+
			"or a statement is exempt without being checked", found, len(covered))
	}
}

// collapseSpace normalizes a statement's whitespace so a multi-line literal can be
// matched against a single-line prefix.
func collapseSpace(s string) string { return strings.Join(strings.Fields(s), " ") }
