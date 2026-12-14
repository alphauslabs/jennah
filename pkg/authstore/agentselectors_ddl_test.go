package authstore

import (
	"strings"
	"testing"
)

// TestAgentSelectorColumnsInDDL pins the two additive columns the selector layer
// stores. They are the only storage the feature adds — there is no AgentAccess
// table — so if a DDL edit dropped one, selector resolution would silently
// degrade to "no agent access anywhere" (fail-closed, but a total outage of the
// data plane). Both must be ARRAY<STRING(128)> to match AgentInstanceId's width,
// since a selector is an agent id, an id prefix, or "*".
func TestAgentSelectorColumnsInDDL(t *testing.T) {
	want := []struct {
		table string
		stmt  string
	}{
		{"Roles", "ALTER TABLE Roles ADD COLUMN IF NOT EXISTS AgentSelectors ARRAY<STRING(128)>"},
		{"ApiKeys", "ALTER TABLE ApiKeys ADD COLUMN IF NOT EXISTS AgentSelectors ARRAY<STRING(128)>"},
	}
	for _, w := range want {
		idx := indexOfStmt(t, w.stmt)
		if idx < 0 {
			t.Errorf("DDL is missing: %s", w.stmt)
			continue
		}
		// The ALTER must follow the CREATE TABLE it modifies: Spanner applies the
		// list in order, so a column added before its table exists fails migrate.
		create := indexOfContains("CREATE TABLE IF NOT EXISTS " + w.table + " (")
		if create < 0 {
			t.Fatalf("no CREATE TABLE for %s in DDL", w.table)
		}
		if idx < create {
			t.Errorf("AgentSelectors ALTER for %s at %d precedes its CREATE TABLE at %d", w.table, idx, create)
		}
	}
}

// indexOfStmt returns the position of an exact DDL statement, ignoring
// whitespace differences.
func indexOfStmt(t *testing.T, want string) int {
	t.Helper()
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	for i, stmt := range DDL {
		if norm(stmt) == norm(want) {
			return i
		}
	}
	return -1
}

// indexOfContains returns the position of the first DDL statement containing sub.
func indexOfContains(sub string) int {
	for i, stmt := range DDL {
		if strings.Contains(stmt, sub) {
			return i
		}
	}
	return -1
}
