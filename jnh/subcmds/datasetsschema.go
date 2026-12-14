package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/pkg/dsstore"
	"github.com/goccy/go-yaml"
	"github.com/spf13/cobra"
)

// schemaPollInterval is how often a declare waits between GetSchema polls.
// Schema changes are queued and measured in seconds, not milliseconds.
const schemaPollInterval = 2 * time.Second

func datasetSchemaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schema",
		Short: "Declare and inspect a dataset's tables",
		Long: `Read a dataset's logical table catalog, and declare or evolve its
tables from a file.`,
	}
	cmd.AddCommand(datasetSchemaGetCmd(), datasetSchemaDeclareCmd())
	return cmd
}

func datasetSchemaGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "get <dataset-id>",
		Short: "Show a dataset's declared tables, columns, indexes, and usage",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			schema, err := fetchSchema(cmd.Context(), cl, creds, args[0])
			if err != nil {
				return err
			}
			// json prints the whole catalog verbatim, because the catalog IS the
			// document: its tables, their columns, and the tier usage only mean
			// something together. ndjson and a projection work per TABLE, which is
			// the only record shape a catalog has, and drop the usage section: a
			// stream of tables has nowhere to put a total, and pretending one of
			// its lines is a total would break the format's one promise.
			if pres.format == FormatJSON && !pres.projecting() {
				return printProto(schema)
			}
			if pres.format == FormatTable && !pres.projecting() {
				printSchema(schema)
				return nil
			}
			return printListing(schemaTableView, schema.GetTables(), schema,
				listNotes{empty: "No tables declared."})
		},
	}
	return cmd
}

// schemaTableView presents one declared table as a record. It summarises rather
// than nests: a column list and an index list cannot be a table cell, and the
// caller who needs them reads the catalog with -o json, which is where they are
// carried in full.
var schemaTableView = view[*datastorepb.TableSchema]{
	id: "name",
	cols: []column[*datastorepb.TableSchema]{
		{name: "name", header: "TABLE", value: func(t *datastorepb.TableSchema) string { return t.GetName() }},
		{name: "status", header: "STATUS", value: func(t *datastorepb.TableSchema) string { return schemaStatusLabel(t.GetStatus()) }},
		{name: "columns", header: "COLUMNS", value: func(t *datastorepb.TableSchema) string { return strconv.Itoa(len(t.GetColumns())) }},
		{name: "primaryKey", header: "PRIMARY KEY", value: func(t *datastorepb.TableSchema) string { return strings.Join(t.GetPrimaryKey(), ", ") }},
		{name: "indexes", header: "INDEXES", value: func(t *datastorepb.TableSchema) string { return strconv.Itoa(len(t.GetIndexes())) }},
		{name: "statusDetail", header: "DETAIL", omitEmpty: true, value: func(t *datastorepb.TableSchema) string { return t.GetStatusDetail() }},
	},
}

// fetchSchema reads a dataset's catalog.
func fetchSchema(ctx context.Context, cl *apiClient, creds *Credentials, datasetID string) (*datastorepb.GetSchemaResponse, error) {
	var out datastorepb.GetSchemaResponse
	if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
		return cl.getSchema(ctx, tok, datasetID, &out)
	}); err != nil {
		return nil, err
	}
	return &out, nil
}

// printSchema renders the catalog: each table's columns (marking the ones the
// platform maintains), its primary key, its indexes, and its apply status;
// followed by usage against the tier's ceilings.
func printSchema(s *datastorepb.GetSchemaResponse) {
	if len(s.GetTables()) == 0 {
		fmt.Fprintln(stdout, "No tables declared.")
	}
	for i, t := range s.GetTables() {
		if i > 0 {
			fmt.Fprintln(stdout)
		}
		fmt.Fprintf(stdout, "TABLE %s (%s)", t.GetName(), schemaStatusLabel(t.GetStatus()))
		if detail := t.GetStatusDetail(); detail != "" {
			fmt.Fprintf(stdout, ": %s", detail)
		}
		fmt.Fprintln(stdout)

		w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
		fmt.Fprintln(w, "  COLUMN\tTYPE\tNULL\tKEY\tNOTES")
		key := map[string]int{}
		for i, c := range t.GetPrimaryKey() {
			key[c] = i + 1
		}
		for _, c := range t.GetColumns() {
			keyPos := ""
			if pos, ok := key[c.GetName()]; ok {
				keyPos = "pk" + strconv.Itoa(pos)
			}
			nullable := "no"
			if c.GetNullable() {
				nullable = "yes"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", cell(c.GetName()), columnTypeLabel(c.GetType()), nullable, keyPos, cell(columnNotes(c)))
		}
		w.Flush()
		if r := t.GetRetention(); r != nil {
			fmt.Fprintf(stdout, "  RETENTION %s, %d day(s): rows older than that are removed\n", cell(r.GetColumn()), r.GetDays())
		}

		if len(t.GetIndexes()) > 0 {
			w = tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(w, "  INDEX\tCOLUMNS\tUNIQUE")
			for _, ix := range t.GetIndexes() {
				unique := "no"
				if ix.GetUnique() {
					unique = "yes"
				}
				fmt.Fprintf(w, "  %s\t%s\t%s\n", cell(ix.GetName()), cell(strings.Join(ix.GetColumns(), ", ")), unique)
			}
			w.Flush()
		}
	}

	usage := s.GetUsage()
	if usage == nil {
		return
	}
	fmt.Fprintln(stdout)
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "USAGE\tUSED\tCEILING")
	fmt.Fprintf(w, "tables\t%d\t%s\n", usage.GetTables(), ceilingLabel(usage.GetMaxTables()))
	fmt.Fprintf(w, "indexes\t%d\t%s\n", usage.GetIndexes(), ceilingLabel(usage.GetMaxIndexes()))
	fmt.Fprintf(w, "columns per table\t%d\t%s\n", widestTable(s.GetTables()), ceilingLabel(usage.GetMaxColumnsPerTable()))
	w.Flush()
}

// widestTable reports the largest column count across the catalog's tables, the
// figure the per-table column ceiling is compared against. Managed columns count.
func widestTable(tables []*datastorepb.TableSchema) int {
	widest := 0
	for _, t := range tables {
		if n := len(t.GetColumns()); n > widest {
			widest = n
		}
	}
	return widest
}

// ceilingLabel renders a tier limit. -1 means unlimited.
func ceilingLabel(limit int64) string {
	if limit < 0 {
		return "unlimited"
	}
	return strconv.FormatInt(limit, 10)
}

// columnNotes describes a column's non-obvious properties: whether the platform
// maintains it, and how a vector column gets its values.
func columnNotes(c *datastorepb.ColumnSchema) string {
	var notes []string
	if c.GetManaged() {
		notes = append(notes, "platform-managed")
	}
	if v := c.GetVector(); v != nil {
		notes = append(notes, fmt.Sprintf("dim=%d", v.GetDimensions()))
		if src := v.GetSourceColumn(); src != "" {
			notes = append(notes, "embedded from "+src)
		} else {
			notes = append(notes, "caller-supplied")
		}
		if gen := v.GetEmbeddingGeneration(); gen != "" {
			notes = append(notes, "generation "+gen)
		}
	}
	return strings.Join(notes, "; ")
}

func datasetSchemaDeclareCmd() *cobra.Command {
	var fromFile string
	var noWait bool
	var waitTimeout time.Duration
	cmd := &cobra.Command{
		Use:   "declare <dataset-id> --from-file <file>",
		Short: "Declare or evolve a dataset's tables from a file",
		Long: `Declare or evolve a dataset's tables from a file carrying the
DeclareTablesRequest, as JSON or YAML.

A declaration belongs in a file under version control rather than in shell
history, and its shape is nested enough that flags could not carry it. Field
names may be written in either camelCase or snake_case, and a column type may
drop its COLUMN_TYPE_ prefix (` + "`string`" + ` means ` + "`COLUMN_TYPE_STRING`" + `), as any
enum value in a request file may. A type that names no column type is refused
before anything is sent.

Before issuing anything, the current catalog is read and the change is printed:
new tables, new columns, and new indexes. A change the server would refuse as
destructive (dropping or retyping a column, changing a primary key, adding a
NOT NULL column to an existing table, redefining an index, or naming a
platform-managed column) is refused HERE, before any request. A declaration
that would change nothing is reported as a no-op and issues no schema change,
so you learn that without waiting for DDL to apply.

An index added to an existing table is built online: the table stays READY and
usable while it builds, and the index is listed once it is built. Changing an
existing index (its columns, their order, or its uniqueness) is refused as
destructive. Leaving an existing index out of the file keeps it; indexes are
never dropped by a declaration.

Declaration is asynchronous and slow, so this polls until every declared table
is READY and every index printed as "+ index" is built. --no-wait returns as
soon as the declaration is accepted, with tables or indexes still pending.

--dry-run prints the change and the request it would send, and issues no schema
change. It READS the catalog to compute that change, which is what the printed
diff is: the read is the only thing it does with the platform, and nothing about
permissions or quota is checked.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromFile == "" {
				return errors.New("--from-file is required: a table declaration is a nested shape and has no flag form")
			}
			ctx := cmd.Context()
			decl, err := readDeclaration(fromFile)
			if err != nil {
				return err
			}
			if len(decl.GetTables()) == 0 {
				return fmt.Errorf("%s declares no tables", fromFile)
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			current, err := fetchSchema(ctx, cl, creds, args[0])
			if err != nil {
				return err
			}

			diff := diffSchema(decl.GetTables(), current.GetTables())
			diff.print()
			if len(diff.destructive) > 0 {
				return refuse(ReasonDestructiveSchema,
					"refusing to declare: %d destructive change(s); this surface is additive only", len(diff.destructive))
			}
			// A dry run is NOT stopped here. This command used to declare its own
			// --dry-run, which shadowed the shared one: the shared flag's variable
			// could never be set on this command, so the binary carried two dry-run
			// mechanisms and this one skipped the shared depiction and its
			// disclaimer. The diff above is this command's own contribution and
			// prints either way; the declare call below reaches the shared
			// interception, which depicts the request, says what it did not check,
			// and stops before anything is written.
			//
			// The destructive refusal stays AHEAD of it deliberately: it is computed
			// locally, from the diff, and it is the answer the caller asked for.
			if diff.empty() {
				// Nothing to apply, and DDL costs seconds per table: issuing a
				// declaration the catalog already satisfies would only make the
				// caller wait to be told the same thing.
				return nil
			}

			var resp datastorepb.DeclareTablesResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.declareTables(ctx, tok, args[0], decl, &resp)
			}); err != nil {
				return err
			}
			printTableStatuses(resp.GetTables())
			// A table the declaration itself reports FAILED is final, and is returned
			// now rather than polled for. A failed EVOLUTION leaves its table READY in
			// the catalog (the table is intact; only the change did not land), so a poll
			// would see nothing failed and, waiting on an index that will never be
			// listed, run until --wait-timeout.
			if err := failedTables(resp.GetTables()); err != nil {
				return err
			}
			if noWait {
				return nil
			}
			fetch := func(ctx context.Context) (*datastorepb.GetSchemaResponse, error) {
				return fetchSchema(ctx, cl, creds, args[0])
			}
			return waitForSchema(ctx, fetch, declaredNames(decl.GetTables()), diff.addedIndexes, diff.wantRetention, waitTimeout, schemaPollInterval)
		},
	}
	cmd.Flags().StringVar(&fromFile, "from-file", "", "path to a DeclareTablesRequest as JSON or YAML")
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return as soon as the declaration is accepted, without polling to READY")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "how long to poll for tables to become READY and new indexes to be built")
	return cmd
}

// readDeclaration parses a DeclareTablesRequest from a JSON or YAML file.
//
// Field names are normalized from snake_case to the lowerCamelCase protojson
// spelling, and column types are expanded to their full enum names, so a
// hand-written file may use either convention. A dataset_id in the file is
// dropped: it is a route path parameter, and honoring one from the body would
// let a file silently target a dataset other than the one on the command line.
func readDeclaration(path string) (*datastorepb.DeclareTablesRequest, error) {
	var out datastorepb.DeclareTablesRequest
	if err := readRequestProto(path, "dataset_id", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// decodeJSONOrYAML parses a request file into a generic object. YAML is a
// superset of JSON, so one parser handles both; the JSON parser runs first so a
// malformed JSON file reports a JSON error rather than a confusing YAML one.
func decodeJSONOrYAML(raw []byte, path string) (map[string]any, error) {
	var out map[string]any
	if json.Unmarshal(raw, &out) == nil {
		return out, nil
	}
	if err := yaml.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("%s is neither valid JSON nor YAML: %w", path, err)
	}
	return out, nil
}

// schemaDiff is what a declaration would change against the current catalog.
type schemaDiff struct {
	newTables  []string
	newColumns []string
	newIndexes []string
	// addedIndexes names, per table, the indexes printed as `+ index`: indexes added
	// to a table that already exists. They are built while that table is already
	// READY, so the readiness poll waits on them separately.
	addedIndexes map[string][]string
	// destructive lists changes the server refuses outright. They are collected
	// rather than reported one at a time so a caller fixes their file once.
	destructive []string
	// retention lists retention changes, already worded for the preview.
	retention []string
	// wantRetention is, per table, the retention a declaration sets or removes
	// (a nil value means "removed"). A retention change leaves its table READY,
	// so the readiness poll waits for GetSchema to report it separately.
	wantRetention map[string]*dsstore.Retention
}

func (d *schemaDiff) empty() bool {
	return len(d.newTables) == 0 && len(d.newColumns) == 0 && len(d.newIndexes) == 0 && len(d.retention) == 0
}

func (d *schemaDiff) print() {
	if d.empty() && len(d.destructive) == 0 {
		fmt.Fprintln(stdout, "No change: the catalog already satisfies this declaration.")
		return
	}
	for _, t := range d.newTables {
		fmt.Fprintf(stdout, "+ table   %s\n", t)
	}
	for _, c := range d.newColumns {
		fmt.Fprintf(stdout, "+ column  %s\n", c)
	}
	for _, ix := range d.newIndexes {
		fmt.Fprintf(stdout, "+ index   %s\n", ix)
	}
	for _, r := range d.retention {
		fmt.Fprintf(stdout, "~ retention %s\n", r)
	}
	for _, r := range d.destructive {
		fmt.Fprintf(stdout, "REFUSED   %s\n", r)
	}
}

// diffSchema compares a declaration against the current catalog.
//
// A catalog column the declaration omits is NOT a drop: this surface is
// additive, and the server treats an omitted column as untouched. Only an
// explicit conflict (a different type, a different nullability, a new NOT NULL
// column on an existing table, a changed primary key or index, or a declaration
// of a platform-managed column) is a change the server refuses, and those are
// collected as destructive.
func diffSchema(declared []*datastorepb.TableDeclaration, catalog []*datastorepb.TableSchema) *schemaDiff {
	d := &schemaDiff{}
	existing := make(map[string]*datastorepb.TableSchema, len(catalog))
	for _, t := range catalog {
		existing[t.GetName()] = t
	}

	for _, want := range declared {
		have, ok := existing[want.GetName()]
		if !ok {
			d.newTables = append(d.newTables, fmt.Sprintf("%s (%d column(s), %d index(es))", want.GetName(), len(want.GetColumns()), len(want.GetIndexes())))
			if r := retentionOf(want.GetRetention()); r != nil && r.Days > 0 {
				d.retention = append(d.retention, fmt.Sprintf("%s: %s", want.GetName(), retentionLabel(r)))
			}
			continue
		}
		diffTable(d, want, have)
		diffRetention(d, want, have)
	}
	return d
}

// diffTable compares one declared table against the catalog's version of it.
func diffTable(d *schemaDiff, want *datastorepb.TableDeclaration, have *datastorepb.TableSchema) {
	name := want.GetName()
	haveCols := make(map[string]*datastorepb.ColumnSchema, len(have.GetColumns()))
	for _, c := range have.GetColumns() {
		haveCols[c.GetName()] = c
	}
	for _, wc := range want.GetColumns() {
		hc, ok := haveCols[wc.GetName()]
		if !ok {
			if !wc.GetNullable() {
				// The server refuses a NOT NULL column added to an existing table
				// whatever its row count, so this is refused here too.
				d.destructive = append(d.destructive, fmt.Sprintf("%s.%s is NOT NULL; a new column must be nullable", name, wc.GetName()))
				continue
			}
			d.newColumns = append(d.newColumns, fmt.Sprintf("%s.%s %s", name, wc.GetName(), columnTypeLabel(wc.GetType())))
			continue
		}
		if hc.GetManaged() {
			d.destructive = append(d.destructive, fmt.Sprintf("%s.%s is platform-managed and cannot be declared", name, wc.GetName()))
			continue
		}
		if wc.GetType() != datastorepb.ColumnType_COLUMN_TYPE_UNSPECIFIED && wc.GetType() != hc.GetType() {
			d.destructive = append(d.destructive, fmt.Sprintf("%s.%s would be retyped from %s to %s", name, wc.GetName(), columnTypeLabel(hc.GetType()), columnTypeLabel(wc.GetType())))
		}
		if wc.GetNullable() != hc.GetNullable() {
			d.destructive = append(d.destructive, fmt.Sprintf("%s.%s would change nullability from %t to %t", name, wc.GetName(), hc.GetNullable(), wc.GetNullable()))
		}
		if wv, hv := wc.GetVector(), hc.GetVector(); wv != nil && hv != nil {
			if wv.GetDimensions() != 0 && wv.GetDimensions() != hv.GetDimensions() {
				d.destructive = append(d.destructive, fmt.Sprintf("%s.%s would change vector width from %d to %d", name, wc.GetName(), hv.GetDimensions(), wv.GetDimensions()))
			}
			if wv.GetSourceColumn() != hv.GetSourceColumn() {
				d.destructive = append(d.destructive, fmt.Sprintf("%s.%s would change its embedding source from %q to %q", name, wc.GetName(), hv.GetSourceColumn(), wv.GetSourceColumn()))
			}
		}
	}

	if len(want.GetPrimaryKey()) > 0 && !equalStrings(want.GetPrimaryKey(), have.GetPrimaryKey()) {
		d.destructive = append(d.destructive, fmt.Sprintf("%s would change its primary key from (%s) to (%s)", name, strings.Join(have.GetPrimaryKey(), ", "), strings.Join(want.GetPrimaryKey(), ", ")))
	}

	haveIndexes := make(map[string]*datastorepb.IndexDeclaration, len(have.GetIndexes()))
	for _, ix := range have.GetIndexes() {
		haveIndexes[ix.GetName()] = ix
	}
	for _, wx := range want.GetIndexes() {
		hx, ok := haveIndexes[wx.GetName()]
		if !ok {
			d.newIndexes = append(d.newIndexes, fmt.Sprintf("%s.%s (%s)", name, wx.GetName(), strings.Join(wx.GetColumns(), ", ")))
			if d.addedIndexes == nil {
				d.addedIndexes = map[string][]string{}
			}
			d.addedIndexes[name] = append(d.addedIndexes[name], wx.GetName())
			continue
		}
		if !equalStrings(wx.GetColumns(), hx.GetColumns()) || wx.GetUnique() != hx.GetUnique() {
			d.destructive = append(d.destructive, fmt.Sprintf("%s.%s would be redefined; an index is not evolvable in place", name, wx.GetName()))
		}
	}
}

// diffRetention adds a table's retention change to the preview. It uses the
// server's own comparison (dsstore.RetentionChangeOf), so the preview and the
// server cannot disagree about which changes remove rows.
func diffRetention(d *schemaDiff, want *datastorepb.TableDeclaration, have *datastorepb.TableSchema) {
	ch := dsstore.RetentionChangeOf(retentionOf(have.GetRetention()), retentionOf(want.GetRetention()))
	if ch == nil {
		return
	}
	line := fmt.Sprintf("%s: %s -> %s", want.GetName(), retentionLabel(ch.From), retentionLabel(ch.To))
	if ch.RemovesRows {
		line += fmt.Sprintf("; rows with\n  %s older than %d day(s) will be removed", ch.To.Column, ch.To.Days)
	}
	d.retention = append(d.retention, line)
	if d.wantRetention == nil {
		d.wantRetention = map[string]*dsstore.Retention{}
	}
	d.wantRetention[want.GetName()] = ch.To
}

// retentionOf converts an API retention to the store's; unset stays nil.
func retentionOf(r *datastorepb.RowRetention) *dsstore.Retention {
	if r == nil {
		return nil
	}
	return &dsstore.Retention{Column: r.GetColumn(), Days: int(r.GetDays())}
}

func retentionLabel(r *dsstore.Retention) string {
	if r == nil || r.Days == 0 {
		return "none"
	}
	return fmt.Sprintf("%s, %d day(s)", r.Column, r.Days)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// declaredNames returns the logical names of the declared tables, the set a
// readiness poll waits on.
func declaredNames(tables []*datastorepb.TableDeclaration) []string {
	out := make([]string, 0, len(tables))
	for _, t := range tables {
		out = append(out, t.GetName())
	}
	return out
}

// printTableStatuses renders the per-table apply state a declaration came back
// with. A table whose declaration was already satisfied comes back READY
// immediately; anything requiring DDL comes back PENDING.
func printTableStatuses(tables []*datastorepb.TableStatus) {
	w := tabwriter.NewWriter(stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "TABLE\tSTATUS\tDETAIL")
	for _, t := range tables {
		fmt.Fprintf(w, "%s\t%s\t%s\n", cell(t.GetName()), schemaStatusLabel(t.GetStatus()), cell(t.GetStatusDetail()))
	}
	w.Flush()
}

// failedTables returns an error naming the first table a declaration response
// reports FAILED, or nil.
func failedTables(tables []*datastorepb.TableStatus) error {
	for _, t := range tables {
		if t.GetStatus() == datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED {
			detail := t.GetStatusDetail()
			if detail == "" {
				detail = "no detail provided"
			}
			return fmt.Errorf("table %q failed to apply: %s", t.GetName(), detail)
		}
	}
	return nil
}

// waitForSchema polls GetSchema until every named table is READY and every index in
// wantIndexes (keyed by table) is listed, or returns an error naming the first table
// that FAILED. A table missing from the catalog is still applying, not an error: the
// declaration was accepted, so the row lands.
//
// The index condition is separate because an index added to an existing table is
// built while that table is already READY: the table's status alone would end the
// poll while the index it was asked to wait for is still building. GetSchema lists an
// index only once it is built, so "listed" is "built".
//
// wantRetention, when given, also waits for each named table's retention to be
// reported as declared (nil meaning removed): a retention change leaves its table
// READY, and GetSchema reports a retention only once Spanner applies it.
func waitForSchema(ctx context.Context, fetch func(context.Context) (*datastorepb.GetSchemaResponse, error),
	want []string, wantIndexes map[string][]string, wantRetention map[string]*dsstore.Retention, timeout, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		schema, err := fetch(ctx)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s waiting for tables to become ready", timeout)
			}
			return err
		}
		byName := make(map[string]*datastorepb.TableSchema, len(schema.GetTables()))
		for _, t := range schema.GetTables() {
			byName[t.GetName()] = t
		}
		pending, pendingIx, pendingRet := 0, 0, 0
		for _, name := range want {
			t, ok := byName[name]
			switch {
			case !ok, t.GetStatus() == datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING:
				pending++
			case t.GetStatus() == datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED:
				detail := t.GetStatusDetail()
				if detail == "" {
					detail = "no detail provided"
				}
				return fmt.Errorf("table %q failed to apply: %s", name, detail)
			default:
				pendingIx += unlistedIndexes(t, wantIndexes[name])
				if target, ok := wantRetention[name]; ok && !sameRetentionTarget(retentionOf(t.GetRetention()), target) {
					pendingRet++
				}
			}
		}
		if pending == 0 && pendingIx == 0 && pendingRet == 0 {
			fmt.Fprintf(stdout, "All %d table(s) are ready.\n", len(want))
			return nil
		}

		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				switch {
				case pending > 0:
				case pendingIx > 0:
					return fmt.Errorf("timed out after %s waiting for %d index(es) to be built", timeout, pendingIx)
				default:
					return fmt.Errorf("timed out after %s waiting for %d retention change(s) to apply", timeout, pendingRet)
				}
				return fmt.Errorf("timed out after %s waiting for %d table(s) to become ready", timeout, pending)
			}
			return ctx.Err() // parent cancelled (e.g. Ctrl-C)
		case <-ticker.C:
		}
	}
}

// sameRetentionTarget reports whether a table's reported retention is the one a
// declaration asked for; a nil target means "removed".
func sameRetentionTarget(have, target *dsstore.Retention) bool {
	if target == nil || target.Days == 0 {
		return have == nil
	}
	return have != nil && *have == *target
}

// unlistedIndexes counts the names t does not list among its indexes.
func unlistedIndexes(t *datastorepb.TableSchema, names []string) int {
	listed := make(map[string]bool, len(t.GetIndexes()))
	for _, ix := range t.GetIndexes() {
		listed[ix.GetName()] = true
	}
	n := 0
	for _, name := range names {
		if !listed[name] {
			n++
		}
	}
	return n
}

// schemaStatusLabel maps a schema status to a friendly label, passing anything
// unrecognized through as its enum name.
func schemaStatusLabel(status datastorepb.SchemaStatus) string {
	switch status {
	case datastorepb.SchemaStatus_SCHEMA_STATUS_READY:
		return "ready"
	case datastorepb.SchemaStatus_SCHEMA_STATUS_PENDING:
		return "pending"
	case datastorepb.SchemaStatus_SCHEMA_STATUS_FAILED:
		return "failed"
	case datastorepb.SchemaStatus_SCHEMA_STATUS_UNSPECIFIED:
		return "unknown"
	default:
		return status.String()
	}
}

// columnTypeLabel strips the COLUMN_TYPE_ prefix for display.
func columnTypeLabel(t datastorepb.ColumnType) string {
	if t == datastorepb.ColumnType_COLUMN_TYPE_UNSPECIFIED {
		return "unknown"
	}
	return strings.ToLower(strings.TrimPrefix(t.String(), "COLUMN_TYPE_"))
}
