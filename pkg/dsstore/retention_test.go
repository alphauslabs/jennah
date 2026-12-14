package dsstore

import (
	"errors"
	"strings"
	"testing"
)

func eventsDecl(r *Retention, cols ...ColumnDecl) *TableDecl {
	base := []ColumnDecl{{Name: "event_id", Type: TypeString}, {Name: "occurred_at", Type: TypeTimestamp, Nullable: true}, {Name: "kind", Type: TypeString}}
	return &TableDecl{Name: "events", Columns: append(base, cols...), PrimaryKey: []string{"event_id"}, Retention: r}
}

func eventsTable(r *Retention) *Table {
	d := eventsDecl(nil)
	return &Table{EnterpriseID: "e1", DatasetID: "acme.prod", LogicalName: "events",
		PhysicalName: MintTableName("e1", "acme.prod", "events"), Status: SchemaReady,
		PrimaryKey: d.PrimaryKey, Columns: d.Columns, Retention: r}
}

func TestValidateRetention(t *testing.T) {
	cases := []struct {
		name     string
		d        *TableDecl
		existing *Table
		want     string // substring of the error; "" means valid
	}{
		{"valid, nullable column", eventsDecl(&Retention{Column: "occurred_at", Days: 400}), nil, ""},
		{"no retention", eventsDecl(nil), nil, ""},
		{"not a timestamp", eventsDecl(&Retention{Column: "kind", Days: 30}), nil, "needs a TIMESTAMP column"},
		{"unknown column", eventsDecl(&Retention{Column: "nope", Days: 30}), nil, "does not have"},
		{"zero on a new table", eventsDecl(&Retention{Days: 0}), nil, "new table has none to remove"},
		{"zero on an existing table", eventsDecl(&Retention{Days: 0}), eventsTable(&Retention{Column: "occurred_at", Days: 30}), ""},
		{"column only in the existing table", &TableDecl{Name: "events", Columns: []ColumnDecl{{Name: "event_id", Type: TypeString}},
			PrimaryKey: []string{"event_id"}, Retention: &Retention{Column: "occurred_at", Days: 30}}, eventsTable(nil), ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateRetention(c.d, c.existing)
			if c.want == "" && err != nil {
				t.Fatalf("want valid, got %v", err)
			}
			if c.want != "" && (err == nil || !errors.Is(err, ErrInvalidDeclaration) || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestValidateTableDeclRetentionRange(t *testing.T) {
	for _, days := range []int{-1, MaxRetentionDays + 1} {
		if err := ValidateTableDecl(eventsDecl(&Retention{Column: "occurred_at", Days: days}), 0); err == nil || !strings.Contains(err.Error(), "out of range") {
			t.Errorf("%d days: %v", days, err)
		}
	}
	for _, days := range []int{0, 1, MaxRetentionDays} {
		if err := ValidateTableDecl(eventsDecl(&Retention{Column: "occurred_at", Days: days}), 0); err != nil {
			t.Errorf("%d days should pass range checks: %v", days, err)
		}
	}
}

func TestRetentionChangeOf(t *testing.T) {
	r := func(col string, days int) *Retention { return &Retention{Column: col, Days: days} }
	cases := []struct {
		name        string
		prev, next  *Retention
		nilChange   bool
		removesRows bool
		stmt        string // ADD, REPLACE or DROP
	}{
		{"none to set", nil, r("occurred_at", 30), false, true, "ADD"},
		{"set to none", r("occurred_at", 30), r("", 0), false, false, "DROP"},
		{"unset keeps", r("occurred_at", 30), nil, true, false, ""},
		{"remove when there is none", nil, r("", 0), true, false, ""},
		{"same", r("occurred_at", 30), r("occurred_at", 30), true, false, ""},
		{"longer", r("occurred_at", 30), r("occurred_at", 400), false, false, "REPLACE"},
		{"shorter", r("occurred_at", 400), r("occurred_at", 30), false, true, "REPLACE"},
		{"changed column", r("occurred_at", 30), r("received_at", 30), false, true, "REPLACE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := RetentionChangeOf(c.prev, c.next)
			if c.nilChange {
				if ch != nil {
					t.Fatalf("want no change, got %+v", ch)
				}
				return
			}
			if ch == nil || ch.RemovesRows != c.removesRows {
				t.Fatalf("change %+v, want removesRows=%v", ch, c.removesRows)
			}
			stmt := RetentionDDL("t_phys", ch)
			if !strings.Contains(stmt, c.stmt+" ROW DELETION POLICY") {
				t.Fatalf("statement %q, want %s", stmt, c.stmt)
			}
		})
	}
}

func TestRetentionIdentifiersAreQuoted(t *testing.T) {
	ch := RetentionChangeOf(nil, &Retention{Column: "occurred_at", Days: 30})
	if got, want := RetentionDDL("t_phys", ch), "ALTER TABLE t_phys ADD ROW DELETION POLICY (OLDER_THAN("+QuoteColumn(PhysicalColumnName("occurred_at"))+", INTERVAL 30 DAY))"; got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	create := CreateTableDDL("t_phys", eventsDecl(&Retention{Column: "occurred_at", Days: 400}), nil)
	if !strings.HasSuffix(create, "PRIMARY KEY (EnterpriseId, DatasetId, `event_id`),\n  ROW DELETION POLICY (OLDER_THAN(`occurred_at`, INTERVAL 400 DAY))") {
		t.Fatalf("create:\n%s", create)
	}
	if strings.Contains(CreateTableDDL("t_phys", eventsDecl(nil), nil), "ROW DELETION POLICY") {
		t.Fatal("no retention, no policy")
	}
}

func TestDiffDeclarationPlansRetention(t *testing.T) {
	// Adding a retention to an existing table.
	ddl, _, _, err := DiffDeclaration(eventsTable(nil), eventsDecl(&Retention{Column: "occurred_at", Days: 30}))
	if err != nil || len(ddl) != 1 || !strings.Contains(ddl[0], "ADD ROW DELETION POLICY") {
		t.Fatalf("add: %v %v", ddl, err)
	}
	// A declaration without retention on a table that has one: no DDL.
	ddl, _, _, err = DiffDeclaration(eventsTable(&Retention{Column: "occurred_at", Days: 30}), eventsDecl(nil))
	if err != nil || len(ddl) != 0 {
		t.Fatalf("unset must keep: %v %v", ddl, err)
	}
	// A column and its retention added in one declaration: the column comes first.
	withNew := eventsDecl(&Retention{Column: "received_at", Days: 7}, ColumnDecl{Name: "received_at", Type: TypeTimestamp, Nullable: true})
	ddl, _, _, err = DiffDeclaration(eventsTable(nil), withNew)
	if err != nil || len(ddl) != 2 || !strings.Contains(ddl[0], "ADD COLUMN") || !strings.Contains(ddl[1], "ADD ROW DELETION POLICY") {
		t.Fatalf("column then policy: %v %v", ddl, err)
	}
	// An invalid retention on an evolution is refused.
	if _, _, _, err := DiffDeclaration(eventsTable(nil), eventsDecl(&Retention{Column: "kind", Days: 7})); !errors.Is(err, ErrInvalidDeclaration) {
		t.Fatalf("want invalid, got %v", err)
	}
}

func TestParseRetentionExpression(t *testing.T) {
	cases := map[string]Retention{
		"OLDER_THAN(occurred_at, INTERVAL 400 DAY)":        {Column: "occurred_at", Days: 400},
		"OLDER_THAN(`occurred_at`, INTERVAL 1 DAY)":        {Column: "occurred_at", Days: 1},
		"  OLDER_THAN( received_at ,INTERVAL  30   DAY ) ": {Column: "received_at", Days: 30},
	}
	for expr, want := range cases {
		got, err := ParseRetentionExpression(expr)
		if err != nil || *got != want {
			t.Errorf("%q: got %+v %v, want %+v", expr, got, err, want)
		}
	}
	for _, bad := range []string{"", "OLDER_THAN(x, INTERVAL 2 HOUR)", "DROP TABLE x", "OLDER_THAN(a b, INTERVAL 1 DAY)"} {
		if _, err := ParseRetentionExpression(bad); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}
