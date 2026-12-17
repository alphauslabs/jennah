package schemachk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testInv is a two-table inventory standing in for a real one: the check's logic is
// about presence and absence, not about which objects the platform happens to need,
// so a small fixture makes each outcome legible.
var testInv = Inventory{
	Capability: "test",
	Tables: []Table{
		{Name: "Parent", Columns: []string{"EnterpriseId", "Id", "Extra"}},
		{Name: "Child", Columns: []string{"EnterpriseId", "Id", "Key"}},
	},
}

// full is what a database at the required level holds, plus a column and a table
// the inventory does not require — a database AHEAD of the binary, or one holding a
// tenant's own tables, is CURRENT rather than a mismatch.
func full() Present {
	return Present{
		"Parent":   {"EnterpriseId": true, "Id": true, "Extra": true, "AddedLater": true},
		"Child":    {"EnterpriseId": true, "Id": true, "Key": true},
		"t_x_rows": {"note": true},
	}
}

// TestCurrent: every required object present.
func TestCurrent(t *testing.T) {
	r := Check(context.Background(), reader(full(), nil), testInv)
	if r.Status != StatusCurrent {
		t.Fatalf("status = %v (missing %v), want CURRENT", r.Status, r.Missing)
	}
	if r.Behind() {
		t.Error("a current database reported Behind()")
	}
	if r.Capability != "test" {
		t.Errorf("capability = %q, want the inventory's", r.Capability)
	}
}

// TestBehindMissingTable is the shape the production drift took: whole tables
// absent, every other object present. The report must name the TABLE rather than
// each of its columns, because the operator action is one migration either way and
// a column list buries the fact that a table is gone.
func TestBehindMissingTable(t *testing.T) {
	p := full()
	delete(p, "Child")
	r := Check(context.Background(), reader(p, nil), testInv)
	if r.Status != StatusBehind {
		t.Fatalf("status = %v, want BEHIND", r.Status)
	}
	if len(r.Missing) != 1 || r.Missing[0] != "Child" {
		t.Fatalf("missing = %v, want exactly [Child] (the table, not its columns)", r.Missing)
	}
	if !strings.Contains(r.MissingSummary(), "Child") {
		t.Errorf("summary %q does not name the missing table", r.MissingSummary())
	}
}

// TestBehindMissingColumn: a column added by a later ALTER is exactly as
// load-bearing as one in the original CREATE, so a table present without it is
// BEHIND, named as Table.Column.
func TestBehindMissingColumn(t *testing.T) {
	p := full()
	delete(p["Parent"], "Extra")
	r := Check(context.Background(), reader(p, nil), testInv)
	if r.Status != StatusBehind {
		t.Fatalf("status = %v, want BEHIND", r.Status)
	}
	if len(r.Missing) != 1 || r.Missing[0] != "Parent.Extra" {
		t.Fatalf("missing = %v, want exactly [Parent.Extra]", r.Missing)
	}
}

// TestUndeterminedOnReadFailure is the risk this outcome exists for: a check that
// fails CLOSED on its own malfunction is an outage generator. A permissions problem
// on INFORMATION_SCHEMA, or a transient admin error, must not mark a healthy region
// behind — it reports UNDETERMINED, carries the error for the log, and leaves the
// region serving and advertised.
func TestUndeterminedOnReadFailure(t *testing.T) {
	boom := errors.New("permission denied on INFORMATION_SCHEMA")
	r := Check(context.Background(), reader(nil, boom), testInv)
	if r.Status != StatusUndetermined {
		t.Fatalf("status = %v, want UNDETERMINED", r.Status)
	}
	if r.Behind() {
		t.Fatal("an undetermined check reported Behind(); only a POSITIVE answer may mark a region behind")
	}
	if !errors.Is(r.Err, boom) {
		t.Errorf("Err = %v, want the read error", r.Err)
	}
	if len(r.Missing) != 0 {
		t.Errorf("missing = %v, want none: nothing was determined to be missing", r.Missing)
	}
}

// TestZeroReportIsNotCurrent pins the direction a mistake here would be dangerous
// in. A Report that was never evaluated — a map lookup that missed, a struct not yet
// filled in — must not read as CURRENT, or a caller would advertise and serve a
// region nothing ever checked.
func TestZeroReportIsNotCurrent(t *testing.T) {
	var r Report
	if r.Status == StatusCurrent {
		t.Fatal("the zero Report reads as CURRENT; an unevaluated region would be advertised")
	}
	if r.Behind() {
		t.Fatal("the zero Report reads as BEHIND; an unevaluated region would be refused")
	}
	if r.Status.String() != "UNDETERMINED" {
		t.Errorf("zero status renders as %q, want UNDETERMINED", r.Status.String())
	}
}

// TestTableNamesBoundsTheRead: the INFORMATION_SCHEMA lookup binds the inventory's
// table names, so it never enumerates a tenant's own dataset tables.
func TestTableNamesBoundsTheRead(t *testing.T) {
	got := testInv.TableNames()
	if len(got) != 2 || got[0] != "Child" || got[1] != "Parent" {
		t.Fatalf("TableNames() = %v, want the inventory's tables sorted", got)
	}
}

// reader returns a Reader serving a synthetic INFORMATION_SCHEMA result, so every
// outcome is testable without a live database.
func reader(p Present, err error) Reader {
	return func(context.Context) (Present, error) { return p, err }
}

// TestParserIsTestOnly enforces what ParseCreateStatements' doc comment claims: the
// runtime derives its required set from a DECLARED inventory and NEVER from DDL
// text. A parser that can misparse its own input is not a check, so a live region
// must never be able to report itself current on the strength of a reformatted
// statement.
//
// Adding a caller is a deliberate decision, exactly like agentstore's
// TestTrustedScopeCallers: if a non-test file needs this, the question to answer
// first is why the runtime is parsing SQL.
func TestParserIsTestOnly(t *testing.T) {
	root := filepath.Join("..", "..")
	var callers []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case "vendor", ".git", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// A CALL, not a mention: the trailing paren is what distinguishes invoking the
		// parser from referring to it in a doc comment (this package's own comments
		// explain why the runtime must not use it).
		if !strings.Contains(string(src), "ParseCreateStatements(") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == "pkg/schemachk/ddlparse.go" { // the definition itself
			return nil
		}
		callers = append(callers, rel)
		return nil
	})
	if err != nil {
		t.Fatalf("walk repository: %v", err)
	}
	for _, c := range callers {
		t.Errorf("%s calls schemachk.ParseCreateStatements from non-test code. The required set is a DECLARED "+
			"inventory precisely so the runtime never parses DDL text; compare the two with a test instead.", c)
	}
}

// TestParseCreateStatements covers the three shapes the data-plane DDL uses, with
// the two that a naive parser gets wrong: a parameterized type carries its own
// parens (so the column list must be delimited by BALANCED parens, or the first
// column swallows the rest), and a trailing comma before the closing paren must not
// yield a phantom column.
func TestParseCreateStatements(t *testing.T) {
	inv, err := ParseCreateStatements("t", []string{
		`CREATE TABLE IF NOT EXISTS Thing (
			EnterpriseId    STRING(64)  NOT NULL,
			ThingId         STRING(128) NOT NULL,
			Embedding       ARRAY<FLOAT32>(vector_length=>3072) NOT NULL,
			CreatedAt       TIMESTAMP   NOT NULL OPTIONS (allow_commit_timestamp=true),
		) PRIMARY KEY (EnterpriseId, ThingId),
		  INTERLEAVE IN PARENT Other ON DELETE CASCADE`,
		`ALTER TABLE Thing ADD COLUMN IF NOT EXISTS Later TIMESTAMP OPTIONS (allow_commit_timestamp=true)`,
		`CREATE MODEL IF NOT EXISTS EmbeddingModel INPUT (content STRING(MAX)) REMOTE OPTIONS (endpoint = 'x')`,
		`CREATE PROPERTY GRAPH IF NOT EXISTS G NODE TABLES (Thing KEY (EnterpriseId, ThingId))`,
		`ALTER TABLE Thing REPLACE ROW DELETION POLICY (OLDER_THAN(CreatedAt, INTERVAL 7 DAY))`,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(inv.Tables) != 1 || inv.Tables[0].Name != "Thing" {
		t.Fatalf("parsed tables = %+v, want exactly Thing (the model, graph and policy statements create no table)", inv.Tables)
	}
	want := []string{"CreatedAt", "Embedding", "EnterpriseId", "Later", "ThingId"}
	got := inv.Tables[0].Columns
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("parsed columns = %v, want %v", got, want)
	}
}

// TestParseRejectsMalformed: an unparseable CREATE TABLE is an ERROR, never a
// silently empty table. A parser that returned "no columns" for a statement it could
// not read would make the agreement test pass by finding nothing.
func TestParseRejectsMalformed(t *testing.T) {
	for _, s := range []string{
		`CREATE TABLE IF NOT EXISTS Broken`,
		`CREATE TABLE IF NOT EXISTS Broken ( Id STRING(64)`,
		`ALTER TABLE Thing ADD COLUMN`,
	} {
		if _, err := ParseCreateStatements("t", []string{s}); err == nil {
			t.Errorf("parsed a malformed statement without error: %q", s)
		}
	}
}

// TestIndexesAndMerge covers secondary indexes and the union of inventories that
// share a table.
func TestIndexesAndMerge(t *testing.T) {
	parsed, err := ParseCreateStatements("t", []string{
		`CREATE TABLE IF NOT EXISTS A (X STRING(8), Y INT64) PRIMARY KEY (X)`,
		`CREATE INDEX IF NOT EXISTS AByY ON A(Y)`,
		`CREATE UNIQUE NULL_FILTERED INDEX IF NOT EXISTS AByX ON A(X)`,
		`CREATE SEARCH INDEX IF NOT EXISTS ASearch ON A(X)`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(parsed.Indexes, ","); got != "AByX,AByY" {
		t.Errorf("indexes = %q, want the two secondary indexes and not the search index", got)
	}
	inv := Merge("m", parsed, Inventory{Tables: []Table{{Name: "A", Columns: []string{"Y", "Z"}}}})
	if len(inv.Tables) != 1 || strings.Join(inv.Tables[0].Columns, ",") != "X,Y,Z" {
		t.Errorf("merged tables = %+v, want one table A with X, Y, Z", inv.Tables)
	}
	r := Evaluate(Present{"A": {"X": true, "Y": true}, "AByY": {}}, inv)
	if got := r.MissingSummary(); r.Status != StatusBehind || got != "A.Z, index AByX" {
		t.Errorf("status %v missing %q, want BEHIND with the column and the index", r.Status, got)
	}
}
