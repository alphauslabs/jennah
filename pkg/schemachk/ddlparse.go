package schemachk

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ParseCreateStatements extracts the tables and columns a data-plane DDL statement
// list would create, as an Inventory.
//
// FOR TESTS ONLY. The runtime check derives its required set from a DECLARED
// inventory and never from DDL text (see the package comment): a parser that can
// misparse its own input is not a check, and a statement reformatted tomorrow must
// not be able to make a live region silently report itself current. What this
// function is for is the other half of that decision — holding the declared
// inventory and the DDL statements in agreement with a test, so the drift risk
// lives in two declarations in one file with a test between them rather than in two
// databases in production.
//
// TestParserIsTestOnly enumerates its callers and fails if a non-test file calls
// it, which is what keeps "for tests only" true rather than merely stated.
//
// It understands exactly the statement shapes the DDL uses:
//
//	CREATE TABLE IF NOT EXISTS <name> ( <col> <type> [opts], ... ) PRIMARY KEY (...) ...
//	ALTER TABLE <name> ADD COLUMN IF NOT EXISTS <col> <type> [opts]
//	CREATE [UNIQUE] [NULL_FILTERED] INDEX IF NOT EXISTS <name> ON ...
//	CREATE PROPERTY GRAPH / CREATE MODEL / CREATE SEARCH INDEX /
//	  ALTER TABLE ... REPLACE ROW DELETION POLICY (ignored)
//
// A statement it does not recognize as one of these is IGNORED rather than
// guessed at, and the ignored kinds are named above so the omission is a decision
// rather than a silent gap. A new statement KIND that creates a required object
// therefore has to be taught to this parser, and the agreement test is what
// notices: the object will be in the inventory and not in the parse.
func ParseCreateStatements(capability string, statements []string) (Inventory, error) {
	cols := map[string][]string{}
	order := []string{}
	var indexes []string
	note := func(table string) {
		if _, ok := cols[table]; !ok {
			cols[table] = nil
			order = append(order, table)
		}
	}
	for _, raw := range statements {
		s := strings.TrimSpace(raw)
		up := strings.ToUpper(s)
		switch {
		case strings.HasPrefix(up, "CREATE TABLE"):
			name, body, err := createTableParts(s)
			if err != nil {
				return Inventory{}, err
			}
			note(name)
			for _, decl := range splitTopLevel(body) {
				c := firstToken(decl)
				if c == "" {
					continue
				}
				cols[name] = append(cols[name], c)
			}
		case strings.HasPrefix(up, "ALTER TABLE") && strings.Contains(up, "ADD COLUMN"):
			name, col, err := addColumnParts(s)
			if err != nil {
				return Inventory{}, err
			}
			note(name)
			cols[name] = append(cols[name], col)
		case createIndexRE.MatchString(s):
			indexes = append(indexes, createIndexRE.FindStringSubmatch(s)[1])
		default:
			// CREATE PROPERTY GRAPH, CREATE MODEL, CREATE SEARCH INDEX,
			// ALTER ... REPLACE ROW DELETION POLICY: none of them creates a table or a
			// column, so none contributes here. The search index is the one whose
			// absence a caller could notice, and it is left uncheckable deliberately:
			// see the note on it in agentstore.DataPlaneSchemaDDL.
		}
	}
	sort.Strings(indexes)
	inv := Inventory{Capability: capability, Indexes: indexes}
	sort.Strings(order)
	for _, t := range order {
		c := cols[t]
		sort.Strings(c)
		inv.Tables = append(inv.Tables, Table{Name: t, Columns: c})
	}
	return inv, nil
}

// createIndexRE matches a secondary index. A SEARCH or VECTOR index does not match:
// those stay unchecked, as noted above.
var createIndexRE = regexp.MustCompile(`(?i)^CREATE\s+(?:UNIQUE\s+)?(?:NULL_FILTERED\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?(\w+)`)

// createTableParts splits a CREATE TABLE statement into its table name and the
// parenthesized column-declaration body. The body is delimited by BALANCED
// parens, because column types carry their own (STRING(64),
// ARRAY<FLOAT32>(vector_length=>3072), OPTIONS (...)) and a naive scan to the
// first ')' would truncate the first column.
func createTableParts(s string) (name, body string, err error) {
	open := strings.Index(s, "(")
	if open < 0 {
		return "", "", fmt.Errorf("CREATE TABLE with no column list: %q", firstLine(s))
	}
	head := strings.Fields(s[:open])
	if len(head) == 0 {
		return "", "", fmt.Errorf("CREATE TABLE with no name: %q", firstLine(s))
	}
	name = head[len(head)-1]
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return name, s[open+1 : i], nil
			}
		}
	}
	return "", "", fmt.Errorf("CREATE TABLE %s: unbalanced parentheses", name)
}

// addColumnParts pulls the table and column out of an
// `ALTER TABLE t ADD COLUMN IF NOT EXISTS c TYPE ...` statement.
func addColumnParts(s string) (table, column string, err error) {
	f := strings.Fields(s)
	// ALTER(0) TABLE(1) <t>(2) ADD(3) COLUMN(4) [IF(5) NOT(6) EXISTS(7)] <c>
	if len(f) < 6 || !strings.EqualFold(f[0], "ALTER") || !strings.EqualFold(f[1], "TABLE") {
		return "", "", fmt.Errorf("unrecognized ALTER TABLE: %q", firstLine(s))
	}
	table = f[2]
	i := 5
	if len(f) > 7 && strings.EqualFold(f[5], "IF") && strings.EqualFold(f[6], "NOT") && strings.EqualFold(f[7], "EXISTS") {
		i = 8
	}
	if i >= len(f) {
		return "", "", fmt.Errorf("ALTER TABLE %s ADD COLUMN with no column name", table)
	}
	return table, f[i], nil
}

// splitTopLevel splits a column-declaration body on commas at paren depth 0, so a
// type's own commas (OPTIONS lists, parameterized types) do not split a
// declaration in two.
func splitTopLevel(body string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, body[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, body[start:])
	return out
}

// firstToken returns the first whitespace-delimited token of a column
// declaration, which is its name. An empty result means the fragment held no
// declaration (the trailing comma every table's last column carries).
func firstToken(decl string) string {
	f := strings.Fields(decl)
	if len(f) == 0 {
		return ""
	}
	return f[0]
}

// firstLine trims a statement to its first line for an error message.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
