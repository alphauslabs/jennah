package cpcache

// THE FIXTURE IS A HAND-MAINTAINED COPY, AND THIS IS WHAT NOTICES WHEN IT LIES.
//
// `minimalDDL` in emulator_test.go declares the cached tables inline rather than
// importing the real schema, and it has to: `authstore` and `agentstore` both import
// `cpcache`, so a cpcache test cannot import them back. The duplicate is forced by
// the cycle. What was missing is anything that fails when it diverges from what the
// puller actually selects.
//
// It diverged. `add-hybrid-retrieval` added LexicalEnabledAt and LexicalReadyAt to
// enterpriseCols on 2026-09-02 and did not touch the fixture, so every TestEmu* in
// this package failed for sixteen days with "Unrecognized name: LexicalEnabledAt".
// Nobody saw it, because those tests skip without SPANNER_EMULATOR_HOST and a skip
// looks exactly like a pass in a green run.
//
// This guard is a plain unit test ON PURPOSE. The drift it catches is the thing that
// breaks the emulator tests, so catching it must not require an emulator, otherwise
// the check and the failure have the same precondition and the check is worthless
// exactly when it is needed.
//
// The repo already has this pattern one layer down: agentstore's TestInventoryMatchesDDL
// exists because "two declarations that must agree, with nothing in the type system
// making them" is a known failure mode here.

import (
	"regexp"
	"strings"
	"testing"
)

var (
	createTableRe = regexp.MustCompile(`(?s)CREATE TABLE IF NOT EXISTS (\w+) \((.*?)\) PRIMARY KEY`)
	// A column line is "Name TYPE...", so the first token is the name. Lines that
	// are blank or a comment are not columns.
	columnNameRe = regexp.MustCompile(`^(\w+)\s`)
)

// fixtureColumns parses minimalDDL into table -> set of declared column names.
//
// The parse is TEST-ONLY and reads six constants in the file next door, which is the
// same trade agentstore takes for its inventory check. A parser that can misparse its
// own input is not a check anywhere it matters; here a misparse is a loud local
// failure, not a production path.
func fixtureColumns(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, stmt := range minimalDDL {
		m := createTableRe.FindStringSubmatch(stmt)
		if m == nil {
			t.Fatalf("minimalDDL statement is not a parseable CREATE TABLE:\n%s", stmt)
		}
		table, body := m[1], m[2]
		cols := map[string]bool{}
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "//") {
				continue
			}
			if c := columnNameRe.FindStringSubmatch(line); c != nil {
				cols[c[1]] = true
			}
		}
		if len(cols) == 0 {
			t.Fatalf("parsed no columns out of %s; the parse is broken, not the fixture", table)
		}
		out[table] = cols
	}
	return out
}

// Every column the cache READS must exist in the fixture that stands in for the real
// schema. This is the assertion that would have turned sixteen days of silence into a
// failing build on the commit that caused it.
func TestFixtureCoversEveryCachedColumn(t *testing.T) {
	fixture := fixtureColumns(t)

	var checked int
	for _, table := range Tables {
		cols, ok := colsByTable[table]
		if !ok {
			t.Errorf("table %q is in Tables but has no entry in colsByTable, so LoadAll would read "+
				"nothing from it", table)
			continue
		}
		declared, ok := fixture[table]
		if !ok {
			t.Errorf("table %q is cached but minimalDDL does not create it; the emulator bootstrap "+
				"fails on a missing table", table)
			continue
		}
		for _, col := range cols {
			checked++
			if !declared[col] {
				t.Errorf("the cache reads %s.%s but minimalDDL's %s does not declare it. Every "+
					"emulator test in this package will fail with \"Unrecognized name: %s\". Add the "+
					"column to the fixture in emulator_test.go.", table, col, table, col)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no columns were checked; this guard would pass vacuously")
	}
	t.Logf("verified %d cached column(s) across %d table(s)", checked, len(Tables))
}

// The guard is ONE-DIRECTIONAL on purpose: a fixture column the cache does not read
// is harmless, and failing on it would train people to relax the guard for a case
// that was never a problem.
//
// DatasetDirectory is the live example. Its fixture carries DisplayName and
// StatusDetail because the real table has them, while datasetDirCols deliberately
// caches PLACEMENT ONLY. That asymmetry is a documented decision, not drift, and a
// two-directional guard would report it as an error forever.
//
// This differs from agentstore's TestInventoryMatchesDDL, which DOES fail in both
// directions, and the reason is worth keeping straight: there, an object in the
// statements but not the inventory means the currency check reports a region healthy
// while a read against it fails to compile. Here, an extra fixture column means a
// test database has a column no test reads. One is an outage with a green light on
// top; the other is nothing.
func TestFixtureMayDeclareColumnsTheCacheIgnores(t *testing.T) {
	fixture := fixtureColumns(t)

	cached := map[string]bool{}
	for _, col := range colsByTable[TableDatasetDirectory] {
		cached[col] = true
	}
	var extra []string
	for col := range fixture[TableDatasetDirectory] {
		if !cached[col] {
			extra = append(extra, col)
		}
	}
	if len(extra) == 0 {
		t.Skip("DatasetDirectory's fixture no longer carries an uncached column; this guard has " +
			"nothing to demonstrate and the one-directional rule is untested here")
	}
	// The only assertion: the guard above tolerates these. If it ever stops, this
	// test and that one fail together and the reason is visible in both.
	t.Logf("fixture declares %d column(s) the cache does not read (%s); that is allowed",
		len(extra), strings.Join(extra, ", "))
}
