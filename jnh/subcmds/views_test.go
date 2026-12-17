package subcmds

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	datastorepb "github.com/alphauslabs/jennah-sdk-go/jennah/datastore/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/proto"
)

// viewFacts is what can be asserted about any view without knowing which
// message it presents: the shape every declaration has to hold.
type viewFacts struct {
	name    string
	id      string
	names   []string
	headers []string
}

// factsOf reduces a view to its declared shape. It is generic so one invariant
// test can cover every view in the CLI, which is the point: the guarantee that
// --fields, -o name, the table, and the stream all read one declaration is only
// worth anything if every declaration is well formed.
func factsOf[T proto.Message](name string, v view[T]) viewFacts {
	f := viewFacts{name: name, id: v.id}
	for _, c := range v.cols {
		f.names = append(f.names, c.name)
		f.headers = append(f.headers, c.header)
	}
	return f
}

// allViews is every presentation the CLI declares. A new command's view belongs
// here, which is the cheapest possible reminder that its field names are a
// published vocabulary rather than a local formatting choice.
func allViews() []viewFacts {
	now := time.Now()
	return []viewFacts{
		factsOf("dataset", datasetView),
		factsOf("datasetList", datasetListView),
		factsOf("schemaTable", schemaTableView),
		factsOf("apiKey", apiKeyView(now)),
		factsOf("permission", permissionView),
		factsOf("agent", agentView),
		factsOf("agentList", agentListView),
		factsOf("scope", scopeView),
		factsOf("scopeList", scopeListView),
		factsOf("approval", approvalView),
		factsOf("approvalList", approvalListView),
		factsOf("approver", approverView),
		factsOf("questionChoice", choiceView(nil)),
		factsOf("allowlistEntry", allowlistEntryView),
		factsOf("whoami", whoamiView(nil)),
		factsOf("membership", membershipView("e1", nil)),
		factsOf("role", roleView),
		factsOf("roleDetail", roleDetailView),
		factsOf("location", locationView),
		factsOf("chunk", chunkView),
		factsOf("chunkPlain", chunkPlainView),
		factsOf("match", matchView),
		factsOf("matchPlain", matchPlainView),
		factsOf("matchScope", matchScopeView),
		factsOf("matchScopePlain", matchScopePlainView),
		factsOf("node", nodeView),
		factsOf("nodePlain", nodePlainView),
		factsOf("edge", edgeView),
		factsOf("edgePlain", edgePlainView),
		factsOf("step", stepView),
		factsOf("stepPlain", stepPlainView),
		factsOf("stepScope", stepScopeView),
		factsOf("stepScopePlain", stepScopePlainView),
		factsOf("gatewayPrice", gatewayPriceView),
		factsOf("gatewayPriceChange", gatewayPriceChangeView),
		factsOf("gatewayPriceResolution", gatewayPriceResolutionView),
	}
}

// TestUntaggedViewsDropOnlyTheTagColumn pins what "the same rendering as before"
// means for every memory listing: the plain spelling of each view is its full
// declaration minus `metadata`, with nothing else moved, renamed or dropped. A
// column added to a declaration and accidentally left out of the derived view
// would otherwise vanish from every untagged run, which is the common one.
func TestUntaggedViewsDropOnlyTheTagColumn(t *testing.T) {
	for _, pair := range []struct {
		name          string
		full, dropped viewFacts
	}{
		{"chunk", factsOf("chunk", chunkView), factsOf("chunkPlain", chunkPlainView)},
		{"match", factsOf("match", matchView), factsOf("matchPlain", matchPlainView)},
		{"matchScope", factsOf("matchScope", matchScopeView), factsOf("matchScopePlain", matchScopePlainView)},
		{"node", factsOf("node", nodeView), factsOf("nodePlain", nodePlainView)},
		{"edge", factsOf("edge", edgeView), factsOf("edgePlain", edgePlainView)},
		{"step", factsOf("step", stepView), factsOf("stepPlain", stepPlainView)},
		{"stepScope", factsOf("stepScope", stepScopeView), factsOf("stepScopePlain", stepScopePlainView)},
	} {
		var want []string
		for _, n := range pair.full.names {
			if n != "metadata" {
				want = append(want, n)
			}
		}
		if len(want) == len(pair.full.names) {
			t.Errorf("%s: the full view publishes no metadata column", pair.name)
		}
		if strings.Join(pair.dropped.names, ",") != strings.Join(want, ",") {
			t.Errorf("%s plain columns = %v, want %v", pair.name, pair.dropped.names, want)
		}
		if pair.dropped.id != pair.full.id {
			t.Errorf("%s plain identifier = %q, want %q", pair.name, pair.dropped.id, pair.full.id)
		}
	}
}

func TestEveryViewIsWellFormed(t *testing.T) {
	for _, v := range allViews() {
		if len(v.names) == 0 {
			t.Errorf("%s: no columns", v.name)
			continue
		}

		// -o name reduces a record to its identifier, so a view without one has
		// to say so by leaving it empty rather than naming a column it lacks.
		if v.id != "" {
			found := false
			for _, n := range v.names {
				if n == v.id {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: identifier %q is not one of its columns %v", v.name, v.id, v.names)
			}
		}

		seen := map[string]bool{}
		for i, n := range v.names {
			if n == "" {
				t.Errorf("%s: column %d has no name, so --fields could not select it", v.name, i)
			}
			if seen[strings.ToLower(n)] {
				// --fields matches case-insensitively, so two names differing
				// only in case would make a selection ambiguous.
				t.Errorf("%s: duplicate column name %q", v.name, n)
			}
			seen[strings.ToLower(n)] = true

			if v.headers[i] == "" {
				t.Errorf("%s: column %q has no header", v.name, n)
			}
			if strings.Contains(v.headers[i], "—") {
				t.Errorf("%s: header %q contains an em-dash", v.name, v.headers[i])
			}
		}
	}
}

// A bounded listing must be reported as bounded in the STRUCTURED formats too,
// where there is no note to read and no flags to see. The marker is the
// response's own continuation token, so a caller learns "this is a page" in the
// API's vocabulary rather than the CLI's.
func TestBoundedListingCarriesTheContinuationToken(t *testing.T) {
	var seenPageSizes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/datasets" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		seenPageSizes = append(seenPageSizes, r.URL.Query().Get("pageSize"))
		switch r.URL.Query().Get("pageToken") {
		case "":
			fmt.Fprint(w, `{"datasets":[{"dataset_id":"ds1"}],"next_page_token":"p2"}`)
		case "p2":
			fmt.Fprint(w, `{"datasets":[{"dataset_id":"ds2"}],"next_page_token":""}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	// Bounded: stops at the limit and keeps the token that says more remain.
	got, token, err := walkDatasets(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 1)
	if err != nil {
		t.Fatalf("walkDatasets: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d datasets, want the 1 asked for", len(got))
	}
	if token == "" {
		t.Fatal("a bounded listing came back with no continuation token, so nothing marks it incomplete")
	}
	// The limit is sent as the page size, so the server decides what remains:
	// cutting a larger page down here would leave a truncation with no token.
	if seenPageSizes[0] != "1" {
		t.Errorf("pageSize = %q, want the limit to be pushed to the server", seenPageSizes[0])
	}

	// Unbounded: walks to exhaustion and reports no token, because there is
	// nothing left to continue.
	got, token, err = walkDatasets(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 0)
	if err != nil {
		t.Fatalf("walkDatasets: %v", err)
	}
	if len(got) != 2 || token != "" {
		t.Fatalf("exhaustive walk returned %d datasets and token %q, want 2 and empty", len(got), token)
	}
}

// A dry run must send nothing that changes state, and must not claim anything
// about what the platform would have said.
func TestDryRunSendsNoMutation(t *testing.T) {
	resetPresentation(t)
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	params.DryRun = true
	t.Cleanup(func() { params.DryRun = false })

	cl := newClient(srv.URL)
	in := &datastorepb.CreateDatasetRequest{DatasetId: "ds1", Location: "ap-northeast-1"}
	var created datastorepb.CreateDatasetResponse
	out := captureStdout(t, func() {
		_, err := cl.createDataset(context.Background(), "at_test", in, &created)
		if !errors.Is(err, ErrDryRun) {
			t.Fatalf("err = %v, want the dry-run sentinel", err)
		}
	})
	if len(methods) != 0 {
		t.Fatalf("a dry run issued %v, want nothing sent", methods)
	}
	// Stdout carries the REQUEST and nothing else, so it can be redirected to a
	// file or narrowed by a format. The disclaimer is a statement about the run,
	// so it goes to stderr and is never suppressed.
	if strings.Contains(out, "nothing was checked with the platform") {
		t.Fatalf("stdout = %q, want the disclaimer on stderr, not mixed into the request", out)
	}
	if !strings.Contains(out, "POST /v1/datasets") || !strings.Contains(out, `"ds1"`) {
		t.Fatalf("stdout = %q, want the request it would have sent", out)
	}

	// A read is not a mutation, so it still goes.
	var fetched datastorepb.GetDatasetResponse
	if _, err := cl.getDataset(context.Background(), "at_test", "ds1", &fetched); err != nil {
		t.Fatalf("a read was blocked by --dry-run: %v", err)
	}
	if len(methods) != 1 || methods[0] != http.MethodGet {
		t.Fatalf("requests = %v, want exactly one GET", methods)
	}
}
