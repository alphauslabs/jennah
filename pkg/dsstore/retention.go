package dsstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"

	"cloud.google.com/go/spanner"
	"google.golang.org/api/iterator"
)

// ReadRetentions returns the row retention in force for each of tables, keyed by
// LOGICAL table name, read from the data plane itself. A table with no retention
// is absent from the map.
//
// The data plane is the only place retention is stored (add-dataset-row-retention
// design D5): the catalog keeps no copy that could drift, so what this returns is
// by construction what Spanner applies.
func (s *Store) ReadRetentions(ctx context.Context, dbPath string, tables []*Table) (map[string]*Retention, error) {
	if len(tables) == 0 {
		return map[string]*Retention{}, nil
	}
	client, err := s.dataPlane(ctx, dbPath)
	if err != nil {
		return nil, err
	}
	exprs, err := presentRetentions(ctx, client, tables)
	if err != nil {
		return nil, err
	}
	out := map[string]*Retention{}
	for _, t := range tables {
		expr, ok := exprs[t.PhysicalName]
		if !ok || expr == "" {
			continue
		}
		r, err := ParseRetentionExpression(expr)
		if err != nil {
			return nil, fmt.Errorf("table %q: %w", t.LogicalName, err)
		}
		out[t.LogicalName] = r
	}
	return out, nil
}

// presentRetentions reads ROW_DELETION_POLICY_EXPRESSION for the given catalog
// tables, keyed by physical name.
//
// Like presentTables it clamps neither tenancy key, because INFORMATION_SCHEMA has
// none, and it is safe for the same reason: it answers only about its OWN BOUND
// INPUT, physical names the caller read out of one dataset's catalog, and returns
// schema metadata of those tables, never a row. Dropping `IN UNNEST(@names)` would
// turn it into a read of every tenant's policies on a shared database and must not
// be done.
func presentRetentions(ctx context.Context, client *spanner.Client, tables []*Table) (map[string]string, error) {
	names := make([]string, 0, len(tables))
	for _, t := range tables {
		names = append(names, t.PhysicalName)
	}
	iter := client.Single().Query(ctx, spanner.Statement{
		SQL: `SELECT TABLE_NAME, ROW_DELETION_POLICY_EXPRESSION FROM INFORMATION_SCHEMA.TABLES
		      WHERE TABLE_SCHEMA = '' AND TABLE_NAME IN UNNEST(@names)`,
		Params: map[string]any{"names": names},
	})
	defer iter.Stop()
	out := make(map[string]string, len(names))
	for {
		row, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var name string
		var expr spanner.NullString
		if err := row.Columns(&name, &expr); err != nil {
			return nil, err
		}
		if expr.Valid {
			out[name] = expr.StringVal
		}
	}
}

// retentionExprRe matches the expression Spanner stores for a row deletion policy,
// with or without backquotes around the column and with any spacing.
var retentionExprRe = regexp.MustCompile("^\\s*OLDER_THAN\\(\\s*`?([A-Za-z_][A-Za-z0-9_]*)`?\\s*,\\s*INTERVAL\\s+(\\d+)\\s+DAY\\s*\\)\\s*$")

// ParseRetentionExpression turns a stored ROW_DELETION_POLICY_EXPRESSION back into
// a Retention. Physical column names equal logical ones (PhysicalColumnName is the
// identity), so the column maps back directly.
func ParseRetentionExpression(expr string) (*Retention, error) {
	m := retentionExprRe.FindStringSubmatch(expr)
	if m == nil {
		return nil, fmt.Errorf("unrecognized row deletion policy %q", expr)
	}
	days, err := strconv.Atoi(m[2])
	if err != nil {
		return nil, fmt.Errorf("row deletion policy %q: %w", expr, err)
	}
	return &Retention{Column: m[1], Days: days}, nil
}
