package subcmds

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsquery"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func datasetQueryCmd() *cobra.Command {
	var table, fromFile, near, vectorColumn, pageToken string
	var where, selectCols, orderBy []string
	var limit int
	var all bool
	cmd := &cobra.Command{
		Use:   "query <dataset-id>",
		Short: "Read rows from a dataset's tables",
		Long: `Read rows from one of a dataset's tables.

The common read is expressible in flags:

  jnh datasets query ds1 --table notes --where status=open \
      --where 'priority>=2' --order-by priority:desc --limit 20

Predicates support exactly the operators the platform implements (=, <, <=, >,
>=) and no others. There is no inequality operator and no disjunction; both
were cut from the platform's filter grammar deliberately, so the CLI refuses
them locally rather than sending a request the server would reject. Repeat
--where for each conjunct.

Comparison is TYPED, not lexicographic: the column's declared type is read from
the dataset catalog and the value is bound as that type, so an INT64 column
orders numerically (10 > 9). A column the catalog does not hold is refused here,
naming the columns the table does have. A row whose column is NULL matches no
operator, including equality.

--near ranks rows by exact cosine distance over a vector column instead of
filtering relationally. It needs --vector-column, and that column must declare
an embedding source, because the platform will not guess which model to embed a query
with for vectors it did not produce.

Joins, projections over joined tables, both sections in one request, and read
staleness have no readable flag form. Write those as a QueryDataRequest and pass
--from-file; the flags will tell you when a combination is not expressible
rather than silently dropping part of it.

--all pages the relational section to exhaustion, from flags or from a file,
and pins every page to the first page's read timestamp. A file that sets
staleness.read_timestamp is walked at that instant instead; one that sets any
other staleness is refused with --all, because its pages would not share one
snapshot.

--page-token continues a flag-built read from where an earlier page stopped:
pass the token that page printed, with the same --table, --where, --order-by,
and --select, since a token belongs to the query that produced it. A
--from-file request carries its token as relational.page_token instead.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeDatasetIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The flag guards run ahead of session() and the catalog read, so a
			// combination the flags cannot carry is named without a credential
			// and without a round trip.
			if err := checkQueryFlags(fromFile, table, near, vectorColumn, pageToken, where, selectCols, orderBy, limit, all); err != nil {
				return err
			}
			// A query's columns are the tenant's own, and the query already has a
			// projection: --select narrows the READ, server-side, rather than the
			// rendering of what came back. Offering a second, weaker one here would
			// invite a caller to fetch columns in order to hide them.
			if pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"%s does not apply to a query: its columns are your own, not a fixed set the CLI publishes",
					projectionFlag()).withHint("use --select, which projects the query itself rather than its rendering")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}

			if fromFile != "" {
				var in datastorepb.QueryDataRequest
				if err := readRequestProto(fromFile, "dataset_id", nil, &in); err != nil {
					return err
				}
				// --all is honoured here exactly as on the flag path, or refused by
				// walkQuery naming why; it is never dropped, which would print one page
				// as though it were the whole result.
				out, err := walkQuery(ctx, cl, creds, args[0], &in, all)
				if err != nil {
					return err
				}
				return printQueryResult(out, nil)
			}

			schema, err := fetchSchema(ctx, cl, creds, args[0])
			if err != nil {
				return err
			}
			cols, err := tableColumns(schema, table)
			if err != nil {
				return err
			}
			preds, err := buildPredicates(where, cols)
			if err != nil {
				return err
			}
			if err := checkColumns(selectCols, cols, table); err != nil {
				return err
			}

			if near != "" {
				return runVectorQuery(ctx, cl, creds, args[0], vectorQuerySpec{
					table:      table,
					column:     vectorColumn,
					queryText:  near,
					selectCols: selectCols,
					where:      preds,
					limit:      limit,
					orderBy:    orderBy,
					all:        all,
				}, cols)
			}

			order, err := buildOrderBy(orderBy, cols, table)
			if err != nil {
				return err
			}
			return runRelationalQuery(ctx, cl, creds, args[0], relationalQuerySpec{
				table:      table,
				selectCols: selectCols,
				where:      preds,
				orderBy:    order,
				limit:      limit,
				pageToken:  pageToken,
				all:        all,
			})
		},
	}
	cmd.Flags().StringVar(&table, "table", "", "logical table to read")
	cmd.Flags().StringArrayVar(&where, "where", nil, "predicate as col<op>value, repeatable (ops: =, <, <=, >, >=)")
	cmd.Flags().StringSliceVar(&selectCols, "select", nil, "logical columns to return (default: every column except vector columns, which must be named to be read)")
	cmd.Flags().StringArrayVar(&orderBy, "order-by", nil, "sort as col[:asc|:desc], repeatable")
	cmd.Flags().IntVar(&limit, "limit", 0, "max rows to return (server default when 0; a limit above the tier ceiling is served AT the ceiling)")
	cmd.Flags().BoolVar(&all, "all", false, "page the relational section to exhaustion and print one complete listing")
	cmd.Flags().StringVar(&pageToken, "page-token", "", "continue from the token an earlier page printed (repeat that page's query flags)")
	cmd.Flags().StringVar(&near, "near", "", "rank rows by cosine distance to this text, embedded server-side (needs --vector-column)")
	cmd.Flags().StringVar(&vectorColumn, "vector-column", "", "vector column to rank by with --near")
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a QueryDataRequest as JSON or YAML, for shapes the flags cannot carry")
	return cmd
}

// checkQueryFlags refuses a flag combination the request shape cannot carry,
// naming what is missing rather than silently dropping part of it. It runs
// before any credential or catalog work, so a caller learns the shape is wrong
// without a login and without a round trip.
func checkQueryFlags(fromFile, table, near, vectorColumn, pageToken string, where, selectCols, orderBy []string, limit int, all bool) error {
	if fromFile != "" {
		if table != "" || len(where) > 0 || len(selectCols) > 0 || len(orderBy) > 0 || limit > 0 || near != "" || vectorColumn != "" || pageToken != "" {
			return errors.New("--from-file carries the whole request; drop the other query flags")
		}
		return nil
	}
	if table == "" {
		return errors.New("--table is required (or pass --from-file for a request the flags cannot carry)")
	}
	if near == "" && vectorColumn != "" {
		return errors.New("--vector-column ranks a vector section; pass --near with it")
	}
	if pageToken != "" && near != "" {
		return errors.New("--page-token continues a relational read; a --near ranking is a top-N result with no next page")
	}
	// A walk that starts mid-listing would print a partial result under --all's
	// promise of a complete one.
	if pageToken != "" && all {
		return errors.New("--all already walks every page from the first; drop --page-token, or drop --all to fetch the one page after it")
	}
	return nil
}

// relationalQuerySpec is one flag-built relational read.
type relationalQuerySpec struct {
	table      string
	selectCols []string
	where      []*datastorepb.Predicate
	orderBy    []*datastorepb.OrderBy
	limit      int
	pageToken  string
	all        bool
}

// request renders the spec as a QueryDataRequest. dataset_id is a route path
// parameter and is deliberately left unset.
func (s relationalQuerySpec) request() *datastorepb.QueryDataRequest {
	return &datastorepb.QueryDataRequest{
		Relational: &datastorepb.RelationalQuery{
			Table:     s.table,
			Select:    s.selectCols,
			Where:     s.where,
			OrderBy:   s.orderBy,
			Limit:     int32(s.limit),
			PageToken: s.pageToken,
		},
	}
}

// runRelationalQuery issues the relational section and prints its rows. Without
// --all it prints one page plus the continuation token; an EMPTY token means the
// listing is exhausted, not merely that this page ended.
func runRelationalQuery(ctx context.Context, cl *apiClient, creds *Credentials, datasetID string, spec relationalQuerySpec) error {
	out, err := walkQuery(ctx, cl, creds, datasetID, spec.request(), spec.all)
	if err != nil {
		return err
	}
	return printQueryResult(out, spec.selectCols)
}

// walkPin decides how an --all walk over in is pinned to one instant (design D6 of
// fix-keyset-order-agreement). Pages are independently snapshotted, so an unpinned
// walk could see a commit land mid-walk and shift rows across page boundaries.
//
//	no staleness           pin every later page to the first page's read timestamp
//	exact read timestamp   already pinned; walk with it unchanged
//	any other mode         refused: overwriting it would discard what the caller
//	                       asked for, and keeping it would not pin the walk
//
// It is a pure function of the request so the refusal lands before any round trip.
func walkPin(in *datastorepb.QueryDataRequest) (pinFromFirstPage bool, err error) {
	switch m := in.GetStaleness().GetMode().(type) {
	case nil:
		return true, nil
	case *datastorepb.ReadStaleness_ReadTimestamp:
		return false, nil
	default:
		name := "a mode this CLI does not recognize"
		switch m.(type) {
		case *datastorepb.ReadStaleness_MaxStaleness:
			name = "max_staleness"
		case *datastorepb.ReadStaleness_ExactStaleness:
			name = "exact_staleness"
		}
		return false, refuse(ReasonConflictingFlags,
			"--all cannot walk a request whose staleness is %s: each page would resolve its own instant, so the listing would not be one snapshot", name).
			withHint("drop staleness to let --all pin the walk to its first page, or set staleness.read_timestamp")
	}
}

// walkQuery issues in and, with all, pages its relational section to exhaustion,
// returning one accumulated response.
//
// The loop is shape-independent: it rewrites only the page token (and, per walkPin,
// the staleness) between rounds, so a request built from flags and one read from a
// file walk identically. Pages after the first carry the relational section ALONE: a
// vector section is a top-N ranking with no continuation, already answered by the
// first page, and re-sending it would re-run (and, for query_text, re-embed) it once
// per page for a result the walk discards.
func walkQuery(ctx context.Context, cl *apiClient, creds *Credentials, datasetID string, in *datastorepb.QueryDataRequest, all bool) (*datastorepb.QueryDataResponse, error) {
	pin := false
	if all {
		if in.GetRelational() == nil {
			return nil, refuse(ReasonConflictingFlags,
				"--all pages the relational section, and this request carries none: the vector section is a top-N ranking, not a pageable listing").
				withHint("raise the vector section's limit for more neighbours, or drop --all")
		}
		var err error
		if pin, err = walkPin(in); err != nil {
			return nil, err
		}
	}
	var first datastorepb.QueryDataResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.queryData(ctx, tok, datasetID, in, &first)
	}); err != nil {
		return nil, err
	}
	if !all {
		return &first, nil
	}

	acc := &first
	in.Vector = nil
	if ts := first.GetReadTimestamp(); pin && ts != nil {
		in.Staleness = &datastorepb.ReadStaleness{
			Mode: &datastorepb.ReadStaleness_ReadTimestamp{ReadTimestamp: ts},
		}
	}
	for token := first.GetNextPageToken(); token != ""; {
		in.Relational.PageToken = token
		var page datastorepb.QueryDataResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.queryData(ctx, tok, datasetID, in, &page)
		}); err != nil {
			return nil, err
		}
		if page.GetRelational() != nil {
			if acc.Relational == nil {
				acc.Relational = &datastorepb.RelationalResult{}
			}
			acc.Relational.Rows = append(acc.Relational.Rows, page.GetRelational().GetRows()...)
		}
		token = page.GetNextPageToken()
	}
	// The walk is exhaustive; there is nothing left to continue.
	acc.NextPageToken = ""
	return acc, nil
}

// vectorQuerySpec is one flag-built vector read.
type vectorQuerySpec struct {
	table      string
	column     string
	queryText  string
	selectCols []string
	where      []*datastorepb.Predicate
	limit      int
	orderBy    []string
	all        bool
}

// runVectorQuery issues the exact-KNN vector section. The flags that only make
// sense for an enumerable listing are refused rather than dropped: the vector
// section is a top-`limit` ranking, so it has neither an ordering to choose nor
// a continuation to walk.
func runVectorQuery(ctx context.Context, cl *apiClient, creds *Credentials, datasetID string, spec vectorQuerySpec, cols []*datastorepb.ColumnSchema) error {
	if spec.column == "" {
		return errors.New("--near needs --vector-column naming the vector column to rank by")
	}
	if len(spec.orderBy) > 0 {
		return errors.New("--order-by is not expressible with --near: the vector section is ordered by ascending distance and has no other ordering")
	}
	if spec.all {
		return errors.New("--all is not expressible with --near: the vector section is a top-N ranking, not a pageable listing; raise --limit for more neighbours")
	}
	col, ok := findColumn(cols, spec.column)
	if !ok {
		return refuse(ReasonUnknownColumn, "table %q has no column %q; it has: %s", spec.table, spec.column, strings.Join(columnNames(cols), ", "))
	}
	if col.GetVector() == nil {
		return fmt.Errorf("column %q is %s, not a vector column", spec.column, columnTypeLabel(col.GetType()))
	}
	if col.GetVector().GetSourceColumn() == "" {
		return fmt.Errorf("column %q is caller-supplied only: it declares no embedding source, so the platform will not guess which model to embed --near with. Supply a vector via --from-file", spec.column)
	}

	in := &datastorepb.QueryDataRequest{
		Vector: &datastorepb.VectorQuery{
			Table:     spec.table,
			Column:    spec.column,
			QueryText: spec.queryText,
			Select:    spec.selectCols,
			Where:     spec.where,
			Limit:     int32(spec.limit),
		},
	}
	var out datastorepb.QueryDataResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.queryData(ctx, tok, datasetID, in, &out)
	}); err != nil {
		return err
	}
	return printQueryResult(&out, spec.selectCols)
}

// buildPredicates parses each --where into a Predicate, binding the value as the
// column's DECLARED type rather than guessing one from the literal's shape. The
// catalog is the source of that type, which is also what lets an unknown column
// be refused locally with a better message than a not-found.
// The query grammar lives in internal/dsquery, shared with the MCP surface's
// query_rows (rebuild-mcp-surface). These wrappers map its refusals to this CLI's
// failure reasons.

func cliQueryErr(err error) error {
	var e *dsquery.Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Kind {
	case dsquery.KindUnknownColumn:
		return refuse(ReasonUnknownColumn, "%s", e.Msg)
	case dsquery.KindUnsupportedOperator:
		return refuse(ReasonUnsupportedOperator, "%s", e.Msg)
	}
	return errors.New(e.Msg)
}

func buildPredicates(where []string, cols []*datastorepb.ColumnSchema) ([]*datastorepb.Predicate, error) {
	out, err := dsquery.Predicates(where, cols)
	return out, cliQueryErr(err)
}

func parsePredicate(raw string, cols []*datastorepb.ColumnSchema) (*datastorepb.Predicate, error) {
	p, err := dsquery.Predicate(raw, cols)
	return p, cliQueryErr(err)
}

func bindValue(col *datastorepb.ColumnSchema, literal string) (*datastorepb.Value, error) {
	v, err := dsquery.BindValue(col, literal)
	return v, cliQueryErr(err)
}

func buildOrderBy(specs []string, cols []*datastorepb.ColumnSchema, table string) ([]*datastorepb.OrderBy, error) {
	out, err := dsquery.OrderBy(specs, cols, table)
	return out, cliQueryErr(err)
}

func checkColumns(names []string, cols []*datastorepb.ColumnSchema, table string) error {
	return cliQueryErr(dsquery.CheckColumns(names, cols, table))
}

func tableColumns(schema *datastorepb.GetSchemaResponse, table string) ([]*datastorepb.ColumnSchema, error) {
	cols, err := dsquery.TableColumns(schema, table)
	if err != nil && len(schema.GetTables()) == 0 {
		return nil, fmt.Errorf("%s (see: jnh datasets schema declare)", err)
	}
	return cols, cliQueryErr(err)
}

func findColumn(cols []*datastorepb.ColumnSchema, name string) (*datastorepb.ColumnSchema, bool) {
	return dsquery.FindColumn(cols, name)
}

func columnNames(cols []*datastorepb.ColumnSchema) []string { return dsquery.ColumnNames(cols) }

func datasetCommitCmd() *cobra.Command {
	var fromFile string
	var rejectOnTruncation bool
	cmd := &cobra.Command{
		Use:   "commit <dataset-id> --from-file <file>",
		Short: "Apply a transactional set of row operations from a file",
		Long: `Apply a set of structured row operations across one or more of the
dataset's tables, in a single transaction, from a file carrying the
CommitDataRequest as JSON or YAML.

This is file-driven on purpose. A commit is all-or-nothing across tables, and a
partially-specified commit is worse than none: there is no readable flag form
for an operation tree, and pretending otherwise would produce a command nobody
can review before running it. The one exception is deleting a single row by
primary key; see ` + "`jnh datasets delete-row`" + `.

An enum value may drop the prefix its values share, in any case: ` + "`insert`" + `
means ` + "`OPERATION_TYPE_INSERT`" + ` and ` + "`equals`" + ` means ` + "`OPERATOR_EQUALS`" + `. A value
that names no value of its enum is refused before anything is sent.

  operations:
    - table: notes
      type: insert
      row:
        columns:
          note_id: { string_value: "n-1" }
          body:    { string_value: "call back" }

--reject-on-truncation makes a truncated SERVER-GENERATED embedding fatal to the
WHOLE commit: no row from any table in it is written. It never fires for a
caller-supplied vector, since the platform embedded nothing there. Without it,
the receipt reports the same fact and the rows are written, and a truncated
embedding means the stored content is complete while the stored embedding is
not, so the tail of that column is unreachable by vector search.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeDatasetIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromFile == "" {
				return errors.New("--from-file is required: a multi-table commit has no readable flag form")
			}
			ctx := cmd.Context()
			var in datastorepb.CommitDataRequest
			if err := readRequestProto(fromFile, "dataset_id", nil, &in); err != nil {
				return err
			}
			if rejectOnTruncation {
				in.RejectOnTruncation = true
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out datastorepb.CommitDataResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.commitData(ctx, tok, args[0], &in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() { printCommitReceipt(&out) })
		},
	}
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a CommitDataRequest as JSON or YAML")
	cmd.Flags().BoolVar(&rejectOnTruncation, "reject-on-truncation", false, "discard the WHOLE commit if the model truncates any server-generated embedding (not just the offending row)")
	return cmd
}

func datasetDeleteRowCmd() *cobra.Command {
	var table string
	var keys []string
	var ifExists bool
	cmd := &cobra.Command{
		Use:   "delete-row <dataset-id> --table <table> --key <col>=<value>",
		Short: "Delete one row by its primary key",
		Long: `Delete exactly one row, named by its full primary key.

This is the only write with a flag form. It is unambiguous and its blast radius
is one row: every primary-key column must be named, so it cannot widen into a
range delete. A partial key is refused here rather than sent, since the API would
accept it and delete every matching row in the dataset slice.

Deleting a row that is not there SUCCEEDS by default, reporting zero rows. Pass
--if-exists to make its presence a precondition instead: the commit is refused
and nothing is written when no row matches.

Anything else is a commit; see ` + "`jnh datasets commit`" + `.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeDatasetIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if table == "" {
				return errors.New("--table is required")
			}
			if len(keys) == 0 {
				return errors.New("--key is required: name every primary-key column, so the delete is bounded to one row")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			schema, err := fetchSchema(ctx, cl, creds, args[0])
			if err != nil {
				return err
			}
			preds, err := buildPrimaryKeyPredicates(schema, table, keys)
			if err != nil {
				return err
			}
			op := &datastorepb.RowOperation{
				Table: table,
				Type:  datastorepb.OperationType_OPERATION_TYPE_DELETE,
				Where: preds,
			}
			if ifExists {
				// at_least_one rather than exactly:1. The key is full, so the two
				// coincide here, and the weaker form is what the flag's name says,
				// which is the one to publish when they cannot disagree.
				op.Expect = &datastorepb.RowExpectation{
					Kind: &datastorepb.RowExpectation_AtLeastOne{AtLeastOne: true},
				}
			}
			in := &datastorepb.CommitDataRequest{Operations: []*datastorepb.RowOperation{op}}
			var out datastorepb.CommitDataResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.commitData(ctx, tok, args[0], in, &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() { printCommitReceipt(&out) })
		},
	}
	cmd.Flags().StringVar(&table, "table", "", "logical table holding the row")
	cmd.Flags().StringArrayVar(&keys, "key", nil, "primary-key column as col=value, repeated once per key column")
	cmd.Flags().BoolVar(&ifExists, "if-exists", false, "fail if no row matches, instead of succeeding with zero rows deleted")
	return cmd
}

// buildPrimaryKeyPredicates turns --key flags into equality predicates, refusing
// anything that would not identify exactly one row: a key column left unnamed
// (which would delete every row sharing the named prefix) or a non-key column
// (which is a range delete wearing a key's clothes).
func buildPrimaryKeyPredicates(schema *datastorepb.GetSchemaResponse, table string, keys []string) ([]*datastorepb.Predicate, error) {
	var target *datastorepb.TableSchema
	for _, t := range schema.GetTables() {
		if t.GetName() == table {
			target = t
			break
		}
	}
	if target == nil {
		// tableColumns builds the "this dataset has: ..." message for a table the
		// catalog does not hold.
		_, err := tableColumns(schema, table)
		if err == nil {
			err = fmt.Errorf("no table %q", table)
		}
		return nil, err
	}
	if len(target.GetPrimaryKey()) == 0 {
		return nil, fmt.Errorf("table %q declares no primary key; delete its rows with `jnh datasets commit`", table)
	}

	named := map[string]string{}
	for _, kv := range keys {
		name, value, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("--key %q is not col=value", kv)
		}
		named[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	var missing, extra []string
	for _, k := range target.GetPrimaryKey() {
		if _, ok := named[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range named {
		if !containsString(target.GetPrimaryKey(), k) {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	if len(missing) > 0 {
		return nil, fmt.Errorf("--key does not name the whole primary key of %q (missing: %s); a partial key deletes every matching row, so name all of (%s)",
			table, strings.Join(missing, ", "), strings.Join(target.GetPrimaryKey(), ", "))
	}
	if len(extra) > 0 {
		return nil, fmt.Errorf("--key names non-key column(s) %s on %q; delete-row is bounded to a primary key, use `jnh datasets commit` for anything wider",
			strings.Join(extra, ", "), table)
	}

	preds := make([]*datastorepb.Predicate, 0, len(target.GetPrimaryKey()))
	for _, k := range target.GetPrimaryKey() {
		col, ok := findColumn(target.GetColumns(), k)
		if !ok {
			return nil, fmt.Errorf("primary-key column %q is absent from the catalog for %q", k, table)
		}
		value, err := bindValue(col, named[k])
		if err != nil {
			return nil, err
		}
		preds = append(preds, &datastorepb.Predicate{
			Column:   k,
			Operator: datastorepb.Predicate_OPERATOR_EQUALS,
			Value:    value,
		})
	}
	return preds, nil
}

func containsString(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// readRequestFile parses a published request message from a JSON or YAML file
// into a generic object.
//
// Field-name spellings are deliberately NOT normalized. protojson accepts both
// snake_case and lowerCamelCase already, and rewriting keys generically would
// corrupt the request: `Row.columns` and `TruncationReport.primary_key` are proto
// MAPS keyed by the tenant's own column names, so a walker that camelCases every
// key it sees would silently rename `note_id` to `noteId` and produce a commit
// missing its primary key. A generic walker cannot tell a field name from a map
// key; not touching either is what keeps that impossible.
//
// The two edits below are safe precisely because they name keys that are spelled
// identically in both conventions, or delete both spellings outright.
//
// routeParam names the route's path parameter (`dataset_id` on the datastore
// surface, `agent_instance_id` on the memory one), which is dropped in both
// spellings: it is carried by the route, and honoring one from the body would
// let a file silently target a resource other than the one named on the command
// line.
func readRequestFile(path, routeParam string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	body, err := decodeJSONOrYAML(raw, path)
	if err != nil {
		return nil, err
	}
	delete(body, routeParam)
	delete(body, lowerCamel(routeParam))
	return body, nil
}

// lowerCamel spells a snake_case proto field the way protojson does, so a route
// parameter can be dropped under either convention from its one canonical name.
func lowerCamel(s string) string {
	parts := strings.Split(s, "_")
	for i := 1; i < len(parts); i++ {
		if parts[i] == "" {
			continue
		}
		parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
	}
	return strings.Join(parts, "")
}

// readRequestProto reads a request file into a published message.
//
// It routes through the generic form rather than handing the file to protojson
// directly, because the CLI edits the body first: it strips the route's path
// parameter, applies the surface's own rewrite where it has one, and checks the
// body against the request (normalizeRequest): every enum value is resolved to its
// full name, and an unknown enum value or an unknown field is refused with its
// path, since a lenient decode would drop either and send a different request. The
// decode itself is strict (requestUnmarshal), as the backstop.
//
// edit is per-surface and may be nil. It is passed rather than applied
// unconditionally because a rewrite that is right for one request shape is not
// merely useless on another, it is a walker loose in a body it does not
// understand.
func readRequestProto(path, routeParam string, edit func(map[string]any), out proto.Message) error {
	body, err := readRequestFile(path, routeParam)
	if err != nil {
		return err
	}
	if edit != nil {
		edit(body)
	}
	if err := normalizeRequest(body, out.ProtoReflect().Descriptor(), path); err != nil {
		return err
	}
	normalized, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if err := requestUnmarshal.Unmarshal(normalized, out); err != nil {
		return fmt.Errorf("%s is not a valid request: %w", path, err)
	}
	return nil
}

// printCommitReceipt renders a CommitData receipt in full: the commit timestamp,
// the per-table row counts, and every truncation.
//
// Truncations are printed even though the commit succeeded, because a truncated
// embedding is a retrieval-quality problem that no exit code conveys: the stored
// content is complete, the stored embedding is not.
func printCommitReceipt(resp *datastorepb.CommitDataResponse) {
	fmt.Fprintf(stdout, "Committed at %s\n", formatTimestamp(resp.GetCommitTimestamp()))
	rows := resp.GetRowsByTable()
	if len(rows) > 0 {
		w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "TABLE\tROWS")
		for _, name := range sortedInt64Keys(rows) {
			fmt.Fprintf(w, "%s\t%d\n", cell(name), rows[name])
		}
		w.Flush()
	}
	truncations := resp.GetTruncations()
	if len(truncations) == 0 {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintf(stdout, "%d embedding(s) were TRUNCATED. The rows were written and their content is complete,\n", len(truncations))
	fmt.Fprintln(stdout, "but the tail of each is unreachable by vector search. Split the content and re-commit.")
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "TABLE\tCOLUMN\tROW\tTOKENS SUBMITTED")
	for _, t := range truncations {
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\n",
			cell(t.GetTable()), cell(t.GetColumn()), cell(formatRowKey(t.GetPrimaryKey())), t.GetTokenCount())
	}
	w.Flush()
}

// formatRowKey renders a truncation report's primary key as col=value pairs, so
// a caller knows exactly which row to split and re-commit.
func formatRowKey(key map[string]*datastorepb.Value) string {
	if len(key) == 0 {
		return ""
	}
	names := make([]string, 0, len(key))
	for k := range key {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+displayValue(key[name]))
	}
	return strings.Join(parts, ", ")
}

// printQueryResult renders a QueryData response. Rows arrive as typed Values
// keyed by logical column name, which is faithful but unreadable, so the human
// rendering flattens each section into a table.
//
// json prints the response verbatim, both sections and the page token together,
// because the response IS the document. ndjson streams one row per line instead,
// each tagged with the section it came from, because a stream has nowhere to put
// a structure wrapping two lists.
//
// preferred is the caller's --select order, used for column order when supplied;
// otherwise columns are ordered by name so repeated runs print identically.
func printQueryResult(resp *datastorepb.QueryDataResponse, preferred []string) error {
	switch pres.format {
	case FormatJSON:
		return printProto(resp)
	case FormatNDJSON:
		return streamQueryRows(resp)
	}
	printed := false
	if rel := resp.GetRelational(); rel != nil {
		printRowTable(rel.GetRows(), preferred, nil)
		printed = true
	}
	if vec := resp.GetVector(); vec != nil {
		matches := vec.GetMatches()
		rows := make([]*datastorepb.Row, 0, len(matches))
		distances := make([]string, 0, len(matches))
		for _, m := range matches {
			rows = append(rows, m.GetRow())
			distances = append(distances, strconv.FormatFloat(m.GetDistance(), 'g', -1, 64))
		}
		if printed {
			fmt.Fprintln(stdout)
		}
		printRowTable(rows, preferred, distances)
		printed = true
	}
	if !printed {
		fmt.Fprintln(stdout, "No sections in response.")
		return nil
	}
	if token := resp.GetNextPageToken(); token != "" {
		fmt.Fprintln(stdout)
		fmt.Fprintln(stdout, "More rows remain. Re-run with --all for the complete listing, or re-run the")
		fmt.Fprintln(stdout, "same query with --page-token (relational.page_token in a --from-file request):")
		fmt.Fprintln(stdout, "  "+token)
	}
	return nil
}

// streamQueryRows writes one row per line, each carrying the section it came
// from and, for a vector match, its distance.
//
// The section is a FIELD of the record rather than a prefix on the line, so each
// line parses on its own: that is the whole point of the stream format, and the
// reason the same rule removed `--tail`'s padded section prefix. The row itself
// is nested verbatim, so its typed Values survive exactly as the platform sent
// them.
//
// A page token has no line of its own: a stream is rows, and inventing a
// trailing record that is not a row would break the one promise the format
// makes. A caller who needs it reads the response with -o json.
func streamQueryRows(resp *datastorepb.QueryDataResponse) error {
	emit := func(section string, distance *float64, row *datastorepb.Row) error {
		b, err := protojson.Marshal(row)
		if err != nil {
			return err
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, b); err != nil {
			return err
		}
		var line bytes.Buffer
		line.WriteString(`{"section":`)
		writeJSONString(&line, section)
		if distance != nil {
			fmt.Fprintf(&line, `,"distance":%s`, strconv.FormatFloat(*distance, 'g', -1, 64))
		}
		line.WriteString(`,"row":`)
		line.Write(compact.Bytes())
		line.WriteByte('}')
		_, err = fmt.Fprintln(stdout, line.String())
		return err
	}
	if rel := resp.GetRelational(); rel != nil {
		for _, row := range rel.GetRows() {
			if err := emit("relational", nil, row); err != nil {
				return err
			}
		}
	}
	if vec := resp.GetVector(); vec != nil {
		for _, m := range vec.GetMatches() {
			d := m.GetDistance()
			if err := emit("vector", &d, m.GetRow()); err != nil {
				return err
			}
		}
	}
	return nil
}

// printRowTable renders rows as a table. distances, when non-nil, is one cosine
// distance per row and is rendered as a leading column.
func printRowTable(rows []*datastorepb.Row, preferred []string, distances []string) {
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "No rows.")
		return
	}
	cols := rowColumns(rows, preferred)
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	header := cols
	if distances != nil {
		header = append([]string{"DISTANCE"}, cols...)
	}
	headerCells := upperAll(header)
	for i, h := range headerCells {
		headerCells[i] = cell(h)
	}
	fmt.Fprintln(w, strings.Join(headerCells, "\t"))
	for i, row := range rows {
		values := row.GetColumns()
		cells := make([]string, 0, len(cols)+1)
		if distances != nil {
			cells = append(cells, distances[i])
		}
		for _, c := range cols {
			cells = append(cells, cell(displayValue(values[c])))
		}
		fmt.Fprintln(w, strings.Join(cells, "\t"))
	}
	w.Flush()
	fmt.Fprintf(stdout, "(%d row(s))\n", len(rows))
}

// rowColumns determines the column order for a rendered result: the caller's
// --select order when they gave one, otherwise the union of the rows' columns by
// name. A projection is not repeated per row on the wire, and rows may differ
// (a LEFT join leaves columns absent), so the union is taken across all of them.
func rowColumns(rows []*datastorepb.Row, preferred []string) []string {
	seen := map[string]bool{}
	var union []string
	for _, row := range rows {
		for name := range row.GetColumns() {
			if !seen[name] {
				seen[name] = true
				union = append(union, name)
			}
		}
	}
	sort.Strings(union)
	if len(preferred) == 0 {
		return union
	}
	ordered := make([]string, 0, len(union))
	for _, p := range preferred {
		if seen[p] {
			ordered = append(ordered, p)
			delete(seen, p)
		}
	}
	for _, name := range union {
		if seen[name] {
			ordered = append(ordered, name)
		}
	}
	return ordered
}

func upperAll(s []string) []string {
	out := make([]string, len(s))
	for i, v := range s {
		out[i] = strings.ToUpper(v)
	}
	return out
}

// displayValue renders one typed Value for a table cell. A vector is summarized
// rather than printed: it is large and not human-readable.
func displayValue(v *datastorepb.Value) string {
	switch k := v.GetKind().(type) {
	case nil:
		return ""
	case *datastorepb.Value_NullValue:
		return "NULL"
	case *datastorepb.Value_StringValue:
		return k.StringValue
	case *datastorepb.Value_Int64Value:
		return strconv.FormatInt(k.Int64Value, 10)
	case *datastorepb.Value_Float64Value:
		return strconv.FormatFloat(k.Float64Value, 'g', -1, 64)
	case *datastorepb.Value_BoolValue:
		return strconv.FormatBool(k.BoolValue)
	case *datastorepb.Value_TimestampValue:
		return formatTimestamp(k.TimestampValue)
	case *datastorepb.Value_DateValue:
		return k.DateValue
	case *datastorepb.Value_BytesValue:
		return base64.StdEncoding.EncodeToString(k.BytesValue)
	case *datastorepb.Value_JsonValue:
		return k.JsonValue
	case *datastorepb.Value_VectorValue:
		return fmt.Sprintf("[%d dims]", len(k.VectorValue.GetValues()))
	default:
		return ""
	}
}
