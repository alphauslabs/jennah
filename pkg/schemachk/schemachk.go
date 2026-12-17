// Package schemachk answers one question about a data-plane database: does it
// hold every object the running binary's statements name?
//
// It exists because the platform's statements are FIXED LITERALS. A statement
// names its metadata sidecar table on every read, filters or none, because
// identical statement text for any number of filters is what keeps it inside the
// static tenancy guard with no exemption (see internal/agentstore/memory.go's
// logQueryStmt). Spanner resolves that name when it ANALYZES the statement, not
// when it evaluates the predicate, so a database missing the table fails EVERY
// such read rather than only the reads that use the feature. One migration that
// reaches one region and not another is therefore enough to take a whole read
// surface down in the region it missed — which is exactly what happened to
// us-central-1 between the add-uniform-metadata deploy and 2026-08-24.
//
// THE REQUIRED SET IS DECLARED, NOT VERSIONED. Each package that owns data-plane
// DDL also declares an Inventory of the objects that DDL creates, and the check
// compares the inventory against INFORMATION_SCHEMA. There is deliberately no
// schema-version counter: a counter is a SECOND declaration of the same fact, and
// the failure being fixed here is precisely that two things which had to agree did
// not. Forgetting to bump a counter would produce a region that reports itself
// current while missing an object, which is strictly worse than today, where the
// drift is at least discoverable from INFORMATION_SCHEMA.
//
// The runtime NEVER parses DDL text to derive the required set (a check that can
// misparse its own input is not a check). The inventory and the DDL statements are
// held in agreement by a test instead; see ParseCreateStatements, which is
// test-only and guarded as such.
package schemachk

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// Table is one required table and the columns the binary's statements name on it.
//
// Columns are listed rather than inferred, because a column added by a later
// ALTER is exactly as load-bearing as one in the original CREATE: a statement
// selecting AgentVectorContext.AssertedAt fails on a database that has the table
// and not the column, in the same way and for the same reason.
type Table struct {
	Name    string
	Columns []string
}

// Inventory is the declared object set for ONE data-plane capability. Capability
// names what a database holding this set can serve ("agent-platform",
// "datastore"), and appears in logs and operator output.
//
// The two capabilities are evaluated SEPARATELY because they are provisioned
// independently: a config carrying one and not the other is a real deployment
// shape, so a database behind for one must not be reported as behind for the
// other.
type Inventory struct {
	Capability string
	Tables     []Table
	// Indexes names the required secondary indexes. A statement that names an index
	// the database lacks fails to compile, exactly as one naming a missing table
	// does.
	Indexes []string
}

// Merge returns the union of several inventories under one capability name. A table
// listed by more than one of them requires the columns of all of them, because a
// later package may add columns to a table an earlier one creates.
func Merge(capability string, invs ...Inventory) Inventory {
	cols := map[string]map[string]bool{}
	indexes := map[string]bool{}
	for _, inv := range invs {
		for _, t := range inv.Tables {
			if cols[t.Name] == nil {
				cols[t.Name] = map[string]bool{}
			}
			for _, c := range t.Columns {
				cols[t.Name][c] = true
			}
		}
		for _, x := range inv.Indexes {
			indexes[x] = true
		}
	}
	out := Inventory{Capability: capability, Indexes: sortedKeys(indexes)}
	for name, set := range cols {
		out.Tables = append(out.Tables, Table{Name: name, Columns: sortedKeys(set)})
	}
	sort.Slice(out.Tables, func(i, j int) bool { return out.Tables[i].Name < out.Tables[j].Name })
	return out
}

func sortedKeys(set map[string]bool) []string {
	var out []string
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TableNames returns the inventory's table names, sorted. Used to bind the
// INFORMATION_SCHEMA lookup to the tables actually required, so the read does not
// enumerate a tenant's own dataset tables.
func (inv Inventory) TableNames() []string {
	out := make([]string, 0, len(inv.Tables))
	for _, t := range inv.Tables {
		out = append(out, t.Name)
	}
	sort.Strings(out)
	return out
}

// Status is the outcome of one currency evaluation.
//
// THREE outcomes, not two, and the zero value is StatusUndetermined on purpose.
// A check that fails closed on its own malfunction is an outage generator: a
// permissions problem on INFORMATION_SCHEMA, or a transient admin error, would
// take a perfectly healthy region out of service. Only a POSITIVE answer that
// objects are missing marks a region behind. Making Undetermined the zero value
// also means an unevaluated Report can never read as CURRENT, which is the one
// direction in which a mistake here would be dangerous.
type Status int

const (
	// StatusUndetermined: the check could not answer. The region keeps serving and
	// keeps being advertised, and the error is logged.
	StatusUndetermined Status = iota
	// StatusCurrent: the database holds every object the inventory requires.
	StatusCurrent
	// StatusBehind: the database is missing at least one required object, and
	// Report.Missing names them.
	StatusBehind
)

// String renders a status for logs and operator output.
func (s Status) String() string {
	switch s {
	case StatusCurrent:
		return "CURRENT"
	case StatusBehind:
		return "BEHIND"
	default:
		return "UNDETERMINED"
	}
}

// Report is one database's currency for one capability.
type Report struct {
	Capability string
	Status     Status
	// Missing names the absent objects, sorted: "Table" for a table that does not
	// exist at all, "Table.Column" for a column missing from a table that does, and
	// "index Name" for an index. Only populated on StatusBehind.
	//
	// A missing table is reported as the TABLE, not as each of its columns: the
	// operator action is the same one migration either way, and listing fifteen
	// column names for three absent tables buries the fact that whole tables are
	// gone.
	Missing []string
	// Err carries why the check could not answer. Only set on StatusUndetermined.
	Err error
}

// Behind reports whether this capability is positively known to be behind. It is
// the ONLY predicate callers should gate refusals and advertisement on, so an
// undetermined answer can never be mistaken for a negative one.
func (r Report) Behind() bool { return r.Status == StatusBehind }

// MissingSummary renders the missing objects for a log line or operator output.
func (r Report) MissingSummary() string {
	if len(r.Missing) == 0 {
		return "none"
	}
	return strings.Join(r.Missing, ", ")
}

// Present is what a database actually holds: table name -> the set of its column
// names. Tables absent from the map do not exist. A usable index is an entry under
// its own name with no columns: Spanner keeps tables and indexes in one namespace,
// so the two cannot collide.
type Present map[string]map[string]bool

// Reader reads the present objects for one database. It is a function rather than
// a *spanner.Client so the evaluation is testable against a synthetic
// INFORMATION_SCHEMA result, including the failure that produces
// StatusUndetermined, without a live database.
type Reader func(ctx context.Context) (Present, error)

// Check evaluates one inventory against one database.
//
// It is READ-ONLY and issues no DDL, deliberately and permanently. Auto-repair at
// startup or at request time would mean a server issuing schema changes against a
// live database because a request arrived, which is a worse failure mode than the
// one this package exists to detect. Repair stays an operator action
// (`jennah migrate`), and the thing that REPORTS is deliberately not the thing
// that REPAIRS — that separation is the whole lesson of `dp-smoke` having
// provisioned the schema on its way in and therefore never having reported this.
func Check(ctx context.Context, read Reader, inv Inventory) Report {
	present, err := read(ctx)
	if err != nil {
		return Report{Capability: inv.Capability, Status: StatusUndetermined, Err: err}
	}
	return Evaluate(present, inv)
}

// Evaluate compares what a database holds against what an inventory requires.
// Exported so a caller that already has the schema in hand (an operator command
// reporting several capabilities from one read) does not read it twice.
func Evaluate(present Present, inv Inventory) Report {
	var missing []string
	for _, t := range inv.Tables {
		cols, ok := present[t.Name]
		if !ok {
			// The table itself is gone; its columns are not reported individually (see
			// Report.Missing).
			missing = append(missing, t.Name)
			continue
		}
		for _, c := range t.Columns {
			if !cols[c] {
				missing = append(missing, t.Name+"."+c)
			}
		}
	}
	for _, x := range inv.Indexes {
		if _, ok := present[x]; !ok {
			missing = append(missing, "index "+x)
		}
	}
	if len(missing) == 0 {
		return Report{Capability: inv.Capability, Status: StatusCurrent}
	}
	sort.Strings(missing)
	return Report{Capability: inv.Capability, Status: StatusBehind, Missing: missing}
}

// Models returns the model names registered in the database's default schema.
//
// Deliberately NOT part of an Inventory, and so not part of any CURRENT/BEHIND
// verdict. The shared embedding model is a CONDITIONAL object: it is registered only
// where an embedding endpoint is configured, so its absence where none is configured
// is correct rather than stale, and a database without it still serves
// bring-your-own-vector memory perfectly well. Folding it into BEHIND would refuse
// traffic to a region that can serve most of what callers ask of it. It is reported
// separately by `jennah region-check` instead, which is what an operator needs it
// for.
func Models(ctx context.Context, sc *spanner.Client) ([]string, error) {
	if sc == nil {
		return nil, fmt.Errorf("schemachk: no spanner client")
	}
	iter := sc.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT MODEL_NAME FROM INFORMATION_SCHEMA.MODELS WHERE MODEL_SCHEMA = ''`,
	})
	defer iter.Stop()
	var out []string
	for {
		row, err := iter.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read INFORMATION_SCHEMA.MODELS: %w", err)
		}
		var name string
		if err := row.Columns(&name); err != nil {
			return nil, fmt.Errorf("scan model row: %w", err)
		}
		out = append(out, name)
	}
	return out, nil
}

// SpannerReader returns a Reader that reads the DEFAULT schema's tables and
// columns for the inventory's tables from INFORMATION_SCHEMA.
//
// The default schema (TABLE_SCHEMA = ”) is where every data-plane object lives:
// tenancy is row-level, and Spanner cannot host a property graph or a vector index
// inside a named schema on the current instance.
//
// It is bound to the inventory's table names rather than reading every table,
// because a data-plane database also holds tenants' own dataset tables (t_*) and
// this read must not enumerate them.
func SpannerReader(sc *spanner.Client, inv Inventory) Reader {
	return func(ctx context.Context) (Present, error) {
		if sc == nil {
			return nil, fmt.Errorf("schemachk: no spanner client")
		}
		// Single-use read-only: INFORMATION_SCHEMA is readable in a single-use
		// transaction and not inside a read-write one. Strong, not stale: a schema read
		// answering from a stale replica could report an object an operator has just
		// created as still missing.
		iter := sc.Single().Query(ctx, spanner.Statement{
			SQL: `SELECT TABLE_NAME, COLUMN_NAME
			        FROM INFORMATION_SCHEMA.COLUMNS
			       WHERE TABLE_SCHEMA = '' AND TABLE_NAME IN UNNEST(@tables)`,
			Params: map[string]any{"tables": inv.TableNames()},
		})
		defer iter.Stop()
		present := Present{}
		for {
			row, err := iter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read INFORMATION_SCHEMA: %w", err)
			}
			var table, column string
			if err := row.Columns(&table, &column); err != nil {
				return nil, fmt.Errorf("scan INFORMATION_SCHEMA row: %w", err)
			}
			if present[table] == nil {
				present[table] = map[string]bool{}
			}
			present[table][column] = true
		}
		if len(inv.Indexes) == 0 {
			return present, nil
		}
		// READ_WRITE only: an index that is still backfilling exists, and a statement
		// naming it still fails.
		xiter := sc.Single().Query(ctx, spanner.Statement{
			SQL: `SELECT INDEX_NAME
			        FROM INFORMATION_SCHEMA.INDEXES
			       WHERE TABLE_SCHEMA = '' AND INDEX_STATE = 'READ_WRITE' AND INDEX_NAME IN UNNEST(@indexes)`,
			Params: map[string]any{"indexes": inv.Indexes},
		})
		defer xiter.Stop()
		for {
			row, err := xiter.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read INFORMATION_SCHEMA.INDEXES: %w", err)
			}
			var name string
			if err := row.Columns(&name); err != nil {
				return nil, fmt.Errorf("scan index row: %w", err)
			}
			present[name] = map[string]bool{}
		}
		return present, nil
	}
}
