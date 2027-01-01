package subcmds

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// datasetPollInterval is how often `datasets create --wait` re-checks GetDataset.
// A variable so unit tests can shorten it without sleeping two seconds per poll.
var datasetPollInterval = 2 * time.Second

// datasetListPageSize is the page size a `list` walk asks for when the caller
// names none. The listing pages to exhaustion regardless; this only trades
// request count against page size.
const datasetListPageSize = 100

// DatasetsCmd is the parent for application-datastore commands, mapping to the
// DatasetService, SchemaService, and DataService REST surfaces under
// /v1/datasets. Every subcommand is authenticated with the stored session (or an
// API key) and transparently refreshes the access token on a 401.
//
// A dataset is peer to an agent workspace, not nested under one, so this is a
// top-level command rather than a branch of `jnh agents`.
func DatasetsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "datasets",
		Short: "Manage application datasets (the application datastore)",
		Long: `Create, inspect, list, and delete application datasets; declare their
tables; and read and write their rows.`,
		Example: `  # What you have, as a table
  jnh datasets list

  # The same listing as one document, for a program
  jnh datasets list -o json

  # Just the ids, one per line, to loop over
  for ds in $(jnh datasets list -o name); do jnh datasets schema get "$ds" -o name; done

  # A bounded read for a context window, marked incomplete if more remain
  jnh datasets list --limit 10 -o json

  # Read rows, projecting server-side rather than in the rendering
  jnh datasets query ds1 --table notes --where 'priority>=2' --select note_id,body

  # See what a write would send, without sending it
  jnh datasets create ds2 --location ap-northeast-1 --dry-run`,
	}
	cmd.AddCommand(
		datasetCreateCmd(),
		datasetGetCmd(),
		datasetListCmd(),
		datasetDeleteCmd(),
		datasetSchemaCmd(),
		datasetQueryCmd(),
		datasetCommitCmd(),
		datasetDeleteRowCmd(),
	)
	return cmd
}

func datasetCreateCmd() *cobra.Command {
	var name, location string
	var withKey, wait bool
	var waitTimeout time.Duration
	var keyScopes []string
	cmd := &cobra.Command{
		Use:   "create <dataset-id>",
		Short: "Create an application dataset",
		Long: `Create an application dataset under your enterprise.

A dataset selects its own location at creation (see: jnh locations --surface
datasets) and is fixed there for its lifetime. When the data-plane database for
that location must be provisioned first, the dataset comes back PROVISIONING;
pass --wait or poll with ` + "`jnh datasets get`" + ` until it is ACTIVE.

Creating a dataset grants no access to it: dataset selectors live on roles and
keys, so you must already reach this dataset id. --with-key mints a key that
does reach it, subject to the same rule.

A key minted here is an ordinary API key: see it with ` + "`jnh keys list`" + ` and
kill it with ` + "`jnh keys revoke`" + `. Use ` + "`jnh keys create`" + ` directly
when you want one that is not tied to creating a dataset.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(keyScopes) > 0 && !withKey {
				return errors.New("--key-scope is only meaningful with --with-key")
			}
			// A projection selects named fields, and the one-time secret is not one
			// of them: it is printed once and is unrecoverable afterwards, so
			// dropping it silently is not a rendering choice the CLI may make. The
			// structured formats are fine, because the secret is IN the response.
			if withKey && pres.projecting() {
				return refuse(ReasonConflictingFlags,
					"--with-key cannot be combined with %s: the key's secret is shown exactly once and would be dropped",
					projectionFlag()).withHint("use -o json to capture the whole response, secret included")
			}
			ctx := cmd.Context()
			cl, creds, err := session()
			if err != nil {
				return err
			}
			in := &datastorepb.CreateDatasetRequest{
				DatasetId:    args[0],
				DisplayName:  name,
				Location:     location,
				CreateApiKey: withKey,
			}
			if withKey {
				in.ApiKeyScopes = keyScopes
			}
			var out datastorepb.CreateDatasetResponse
			if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
				return cl.createDataset(ctx, tok, in, &out)
			}); err != nil {
				return err
			}
			ds := out.GetDataset()
			if wait {
				// Emit the one-time key secret BEFORE polling in table mode so a failed,
				// timed-out, or interrupted wait never discards an already-minted secret.
				keyPrinted := false
				if withKey && pres.format == FormatTable {
					printOneTimeKey(out.GetApiKeyId(), out.GetApiKeySecret())
					keyPrinted = true
				}
				waited, waitErr := waitForDataset(ctx, cl, creds, args[0], ds, waitTimeout)
				if waited != nil {
					ds = waited
					out.Dataset = waited
				}
				if waitErr != nil {
					// In structured formats, still emit the CreateDatasetResponse carrying
					// the one-time secret before exiting non-zero with the wait error.
					if withKey && pres.format.structured() {
						_ = printProto(&out)
					}
					return waitErr
				}
				if withKey && pres.format.structured() {
					return printProto(&out)
				}
				if keyPrinted {
					sectionBreak()
				}
				return printRecord(datasetView, ds, &out)
			}
			if withKey && pres.format.structured() {
				return printProto(&out)
			}
			if err := printRecord(datasetView, ds, &out); err != nil {
				return err
			}
			if withKey && pres.format == FormatTable {
				// Rendered by the shared renderer in apikeys.go rather than a local
				// one: a secret shown once must carry the same warning wherever it is
				// shown, and two copies of that wording drift.
				printOneTimeKey(out.GetApiKeyId(), out.GetApiKeySecret())
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "human-readable dataset name")
	cmd.Flags().StringVar(&location, "location", "", "location id (see `jnh locations --surface datasets`); platform default when empty")
	cmd.Flags().BoolVar(&withKey, "with-key", false, "also mint an API key scoped to this dataset and print its one-time secret")
	cmd.Flags().StringSliceVar(&keyScopes, "key-scope", nil, "permission for the --with-key key (repeatable); defaults to the member data-plane scope, which excludes datastore.schema:manage")
	cmd.Flags().BoolVar(&wait, "wait", false, "wait for the dataset to finish provisioning (poll until ACTIVE/FAILED)")
	cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 5*time.Minute, "how long --wait polls before giving up")
	return cmd
}

// waitForDataset polls GetDataset until the dataset reaches a terminal status,
// returning the final Dataset. created is inspected first so an already-terminal
// dataset needs no polling. Transient NotFound responses are tolerated while
// provisioning lands the catalog row.
func waitForDataset(ctx context.Context, cl *apiClient, creds *Credentials, id string, created *datastorepb.Dataset, timeout time.Duration) (*datastorepb.Dataset, error) {
	if done, err := datasetTerminal(id, created); done || err != nil {
		return created, err
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(datasetPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out after %s waiting for dataset %q to become active", timeout, id)
			}
			return nil, ctx.Err()
		case <-ticker.C:
		}

		var out datastorepb.GetDatasetResponse
		err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.getDataset(ctx, tok, id, &out)
		})
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, fmt.Errorf("timed out after %s waiting for dataset %q to become active", timeout, id)
			}
			var ae *apiError
			if errors.As(err, &ae) && ae.status == http.StatusNotFound {
				continue
			}
			return nil, err
		}
		if done, err := datasetTerminal(id, out.GetDataset()); done || err != nil {
			return out.GetDataset(), err
		}
	}
}

// datasetTerminal inspects a Create/Get dataset response. ACTIVE is success;
// FAILED returns an error carrying status_detail; PROVISIONING or unknown is
// not yet terminal.
func datasetTerminal(id string, ds *datastorepb.Dataset) (bool, error) {
	if ds == nil {
		return false, nil
	}
	switch ds.GetStatus() {
	case datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE:
		return true, nil
	case datastorepb.DatasetStatus_DATASET_STATUS_FAILED:
		detail := ds.GetStatusDetail()
		if detail == "" {
			detail = "no detail provided"
		}
		name := ds.GetDatasetId()
		if name == "" {
			name = id
		}
		return true, fmt.Errorf("dataset %q provisioning failed: %s", name, detail)
	default:
		return false, nil
	}
}

func datasetGetCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:               "get <dataset-id>",
		Short:             "Show one application dataset",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeDatasetIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out datastorepb.GetDatasetResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.getDataset(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printRecord(datasetView, out.GetDataset(), &out)
		},
	}
	return cmd
}

func datasetListCmd() *cobra.Command {
	var pageSize, limit int
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List your application datasets",
		Long: `List the application datasets you can reach.

The listing is walked to EXHAUSTION: pages are followed until the continuation
token comes back empty, so what you see is every dataset your selectors reach
and never a first page that looks complete. --page-size only trades request
count against page size.

The listing is filtered to what your dataset selectors reach rather than gated,
so an empty list means "no dataset selector reaches anything", not "no datasets
exist".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, creds, err := session()
			if err != nil {
				return err
			}
			size := pageSize
			if size <= 0 {
				size = datasetListPageSize
			}
			datasets, token, err := walkDatasets(cmd.Context(), cl, creds, size, limit)
			if err != nil {
				return err
			}
			// An exhaustive walk carries no continuation token: there is nothing
			// left to continue. A walk stopped at --limit carries the server's own
			// token, which is how a caller who cannot see the command line learns
			// the listing is a page rather than the whole set.
			return printListing(datasetListView, datasets,
				&datastorepb.ListDatasetsResponse{Datasets: datasets, NextPageToken: token},
				listNotes{
					empty:     "No datasets reachable (the listing is filtered to what your dataset selectors reach).",
					truncated: limitNote(token, limit),
				})
		},
	}
	cmd.Flags().IntVar(&pageSize, "page-size", 0, "datasets per request while walking the listing (server default when 0)")
	cmd.Flags().IntVar(&limit, "limit", 0, "stop after this many datasets instead of walking to the end; the result is marked incomplete")
	return cmd
}

// walkDatasets pages ListDatasets and returns the datasets the caller reaches,
// plus the continuation token to report.
//
// With no limit it walks to EXHAUSTION and returns an empty token: it stops when
// the continuation token comes back empty, which is the API's proof of
// exhaustion, since a page that merely ended still carries one.
//
// With a limit it stops early and returns the token the server gave, so the
// truncation is expressed in the API's own vocabulary rather than by a flag the
// output cannot show. The limit is also sent as the page size, so the server
// decides what "more remain" means: cutting a larger page down client-side would
// leave a truncation with no token to name it.
func walkDatasets(ctx context.Context, cl *apiClient, creds *Credentials, pageSize, limit int) ([]*datastorepb.Dataset, string, error) {
	if limit > 0 && limit < pageSize {
		pageSize = limit
	}
	var all []*datastorepb.Dataset
	token := ""
	for {
		q := url.Values{}
		q.Set("pageSize", strconv.Itoa(pageSize))
		if token != "" {
			q.Set("pageToken", token)
		}
		var page datastorepb.ListDatasetsResponse
		if err := withRefresh(ctx, cl, creds, func(tok string) (int, error) {
			return cl.listDatasets(ctx, tok, q, &page)
		}); err != nil {
			return nil, "", err
		}
		all = append(all, page.GetDatasets()...)
		token = page.GetNextPageToken()
		if token == "" {
			return all, "", nil
		}
		if limit > 0 && len(all) >= limit {
			return all[:limit], token, nil
		}
	}
}

// completeDatasetIDs offers the caller's reachable dataset ids. It bounds the
// listing rather than walking to exhaustion: a completion is a suggestion, and
// waiting on every page of a large listing at a TAB press is worse than offering
// the first hundred.
func completeDatasetIDs(cmd *cobra.Command) ([]string, error) {
	cl, creds, err := session()
	if err != nil {
		return nil, err
	}
	datasets, _, err := walkDatasets(cmd.Context(), cl, creds, datasetListPageSize, datasetListPageSize)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(datasets))
	for _, d := range datasets {
		ids = append(ids, d.GetDatasetId())
	}
	return ids, nil
}

// limitNote is the human rendering's version of the continuation token a bounded
// listing carries: a listing cut short must not read as a complete one. It says
// nothing when nothing was cut.
func limitNote(token string, limit int) string {
	if token == "" || limit <= 0 {
		return ""
	}
	return fmt.Sprintf("\nStopped at --limit %d. More remain: this is not the whole listing.", limit)
}

func datasetDeleteCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "delete <dataset-id>",
		Short: "Delete a dataset and every row in it (prompts unless --yes)",
		Long: `Delete a dataset: drop its declared tables and remove its catalog and
directory records, cascading to every application row it holds.

This prompts for the dataset id before acting, because the teardown is not
reversible and a dataset holds a tenant's own application tables. Pass --yes to
skip the prompt in a script.

` + "`jnh agents delete`" + ` prompts too, but differently: it prints the workspace
and asks you to type 'yes', since an agent instance id is long enough that
retyping it is a copy rather than a recognition.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeFrom(completeDatasetIDs),
		RunE: func(cmd *cobra.Command, args []string) error {
			// A dry run sends nothing, so there is nothing to confirm.
			if !yes && !params.DryRun {
				if err := confirmDatasetDelete(args[0]); err != nil {
					return err
				}
			}
			cl, creds, err := session()
			if err != nil {
				return err
			}
			var out datastorepb.DeleteDatasetResponse
			if err := withRefresh(cmd.Context(), cl, creds, func(tok string) (int, error) {
				return cl.deleteDataset(cmd.Context(), tok, args[0], &out)
			}); err != nil {
				return err
			}
			return printReceipt(&out, func() { printDeletionReceipt(args[0], &out) })
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt (required when stdin is not a terminal)")
	return cmd
}

// confirmDatasetDelete requires the caller to type the dataset id back. When
// stdin is not a terminal it refuses rather than auto-confirming: a piped or
// redirected stdin cannot answer, and silently proceeding would turn the guard
// into an illusion in exactly the scripted case it exists for.
func confirmDatasetDelete(id string) error {
	info, err := os.Stdin.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return refuse(ReasonConfirmationRequired, "refusing to delete dataset %q without confirmation: stdin is not a terminal", id).withHint("pass --yes to assert the intent explicitly")
	}
	fmt.Fprintf(stderr, "This deletes dataset %q and every row in it. This cannot be undone.\n", id)
	fmt.Fprintf(stderr, "Type the dataset id to confirm: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) && strings.TrimSpace(line) == "" {
			// stdin is readable but answers nothing — /dev/null passes the
			// character-device check above. Same situation, same refusal.
			return refuse(ReasonConfirmationRequired, "refusing to delete dataset %q without confirmation: nothing was read from stdin", id).withHint("pass --yes to assert the intent explicitly")
		}
		return fmt.Errorf("read confirmation: %w", err)
	}
	if strings.TrimSpace(line) != id {
		return refuse(ReasonConfirmationRequired, "confirmation did not match; nothing was deleted")
	}
	return nil
}

// datasetView is the single declaration of how a dataset presents: the names
// --fields accepts, the headers the table prints, and where each value comes
// from.
//
// The dataset's physical data-plane database is deliberately absent: it is fleet
// topology the platform may move, not tenant state, and printing it would invite
// a caller to depend on it. The published message does not carry it either; this
// is a note against adding it later.
var datasetView = view[*datastorepb.Dataset]{
	id: "datasetId",
	cols: []column[*datastorepb.Dataset]{
		{name: "datasetId", header: "DATASET", value: func(d *datastorepb.Dataset) string { return d.GetDatasetId() }},
		{name: "displayName", header: "NAME", omitEmpty: true, value: func(d *datastorepb.Dataset) string { return d.GetDisplayName() }},
		{name: "status", header: "STATUS", value: func(d *datastorepb.Dataset) string { return datasetStatusLabel(d.GetStatus()) }},
		{name: "location", header: "LOCATION", value: func(d *datastorepb.Dataset) string { return d.GetLocation() }},
		{name: "enterpriseId", header: "ENTERPRISE", value: func(d *datastorepb.Dataset) string { return d.GetEnterpriseId() }},
		{name: "createdAt", header: "CREATED", value: func(d *datastorepb.Dataset) string { return formatTimestamp(d.GetCreatedAt()) }},
		{name: "statusDetail", header: "DETAIL", omitEmpty: true, value: func(d *datastorepb.Dataset) string { return d.GetStatusDetail() }},
	},
}

// datasetListView drops the two columns that carry nothing across a listing: the
// enterprise is the caller's own on every row, and the status detail is empty
// except on a failure. Both remain reachable by name and in the response.
var datasetListView = datasetView.selecting("datasetId", "status", "location", "displayName", "createdAt")

// printDeletionReceipt renders a DeleteDataset receipt: the instant the teardown
// committed. It reports no per-table row counts, because the platform no longer
// makes an itemised erasure claim on any surface (drop-erasure-counts) — a caller
// that needs to know what a dataset held reads its table catalog before deleting it.
func printDeletionReceipt(id string, resp *datastorepb.DeleteDatasetResponse) {
	fmt.Fprintf(stdout, "Deleted dataset %s at %s\n", id, formatTimestamp(resp.GetDeletedAt()))
}

// datasetStatusLabel maps a dataset status to a friendly label, passing anything
// unrecognized through as its enum name so a newly added status is still shown.
func datasetStatusLabel(status datastorepb.DatasetStatus) string {
	switch status {
	case datastorepb.DatasetStatus_DATASET_STATUS_ACTIVE:
		return "active"
	case datastorepb.DatasetStatus_DATASET_STATUS_PROVISIONING:
		return "provisioning"
	case datastorepb.DatasetStatus_DATASET_STATUS_FAILED:
		return "failed"
	case datastorepb.DatasetStatus_DATASET_STATUS_DELETING:
		return "deleting"
	case datastorepb.DatasetStatus_DATASET_STATUS_UNSPECIFIED:
		return "unknown"
	default:
		return status.String()
	}
}

// formatTimestamp renders a proto timestamp as RFC3339, or empty when absent.
// protojson omits an unset timestamp entirely, so nil is the normal shape for a
// field the server did not populate rather than an error.
func formatTimestamp(ts *timestamppb.Timestamp) string {
	if ts == nil {
		return ""
	}
	return ts.AsTime().Format(time.RFC3339Nano)
}

// sortedInt64Keys returns a count map's keys in a stable order, so repeated runs
// of a listing print identically.
func sortedInt64Keys(m map[string]int64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
