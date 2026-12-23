package subcmds

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"google.golang.org/protobuf/encoding/protojson"
)

// The memory tree has two spellings and one implementation. These pin the two
// properties that makes worth having: they offer the same thing, and each one
// addresses its own route family.

// TestMemorySpellingsOfferTheSameCommandsAndFlags verifies the retained
// agent-shaped spelling is an alternative name rather than a downgrade: same
// subcommands, same flags, including the ones added for multi-scope recall and for
// redirecting a write.
//
// A spelling that omitted them would leave a caller who scripted the old path
// unable to reach the new capability without rewriting their scripts, which is the
// thing keeping the old path is supposed to avoid.
func TestMemorySpellingsOfferTheSameCommandsAndFlags(t *testing.T) {
	agentTree := memoryCmd(agentMemoryFamily())
	scopeTree := memoryCmd(scopeMemoryFamily())

	// agentOnly are the commands the agent spelling has and the scope spelling
	// deliberately lacks, because the platform publishes the route for agents
	// alone. Formation is the one: there is no /v1/scopes/{id}/memory:form or
	// /v1/scopes/{id}/formations. Anything else missing from either tree still fails.
	agentOnly := map[string]bool{"form": true, "formation": true}
	var shared []string
	for _, name := range commandNames(agentTree) {
		if !agentOnly[name] {
			shared = append(shared, name)
		}
	}
	if got, want := commandNames(scopeTree), shared; !equalStrings(got, want) {
		t.Fatalf("scope tree offers %v, agent tree offers %v (plus agent-only %v); want the same commands", got, want, agentOnly)
	}
	for name := range agentOnly {
		if childByName(t, agentTree, name) == nil {
			t.Errorf("the agent tree lacks its agent-only %s command", name)
		}
	}
	for _, name := range shared {
		a, s := childByName(t, agentTree, name), childByName(t, scopeTree, name)
		if got, want := flagNames(s), flagNames(a); !equalStrings(got, want) {
			t.Errorf("%s: scope spelling has flags %v, agent spelling has %v; want the same", name, got, want)
		}
	}

	// The flags this change adds, named explicitly, so a future refactor that
	// drops one from both spellings still fails here.
	if childByName(t, scopeTree, "query").Flags().Lookup("scope") == nil {
		t.Error("memory query has no --scope flag")
	}
	for _, name := range []string{"commit", "add-step"} {
		if childByName(t, scopeTree, name).Flags().Lookup("target-scope") == nil {
			t.Errorf("memory %s has no --target-scope flag", name)
		}
	}
}

// TestMemorySpellingsAddressTheirOwnRoutes verifies each spelling sends to its own
// route family. Both bindings reach one handler, so this is not about
// authorization; it is about the CLI reaching the surface it says it does, and
// about the agent-shaped spelling's URLs staying byte-identical to what they were.
func TestMemorySpellingsAddressTheirOwnRoutes(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl := newClient(srv.URL)
	ctx := context.Background()

	for _, fam := range []memoryFamily{agentMemoryFamily(), scopeMemoryFamily()} {
		if _, err := cl.queryMemory(ctx, "at_test", fam.path, "s-1", &agentpb.QueryMemoryRequest{}, &agentpb.QueryMemoryResponse{}); err != nil {
			t.Fatalf("queryMemory: %v", err)
		}
		if _, err := cl.inspectMemory(ctx, "at_test", fam.path, "s-1", &agentpb.InspectMemoryRequest{}, &agentpb.InspectMemoryResponse{}); err != nil {
			t.Fatalf("inspectMemory: %v", err)
		}
	}

	want := []string{
		"/v1/agents/s-1/memory:query",
		"/v1/agents/s-1/memory:inspect",
		"/v1/scopes/s-1/memory:query",
		"/v1/scopes/s-1/memory:inspect",
	}
	if !equalStrings(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}
}

// TestAgentSpellingSendsASubjectIdentifier verifies a subject scope's identifier
// on the agent-shaped spelling is SENT rather than refused locally.
//
// The platform accepts it: which selector namespace governs the call follows the
// scope's kind, which the platform resolves, never the route the call arrived on.
// Refusing here would withhold an operation the platform performs, and could only
// be decided by a control-plane lookup the CLI deliberately does not make.
func TestAgentSpellingSendsASubjectIdentifier(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Path
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	fam := agentMemoryFamily()
	if _, err := newClient(srv.URL).queryMemory(context.Background(), "at_test", fam.path, "acme.user.4821",
		&agentpb.QueryMemoryRequest{Log: &agentpb.LogQuery{Limit: 5}}, &agentpb.QueryMemoryResponse{}); err != nil {
		t.Fatalf("queryMemory: %v", err)
	}
	if got != "/v1/agents/acme.user.4821/memory:query" {
		t.Errorf("path = %q, want the subject identifier sent on the agent route", got)
	}
}

// TestQuerySendsAdditionalScopes verifies --scope reaches the request body, and
// that nothing local bounds how many are named: the ceiling is a per-tenant
// parameter, so a constant here would refuse requests the platform permits as soon
// as the two differ. The platform refuses an over-wide request naming its limit,
// which is the answer a caller can act on.
func TestQuerySendsAdditionalScopes(t *testing.T) {
	var body agentpb.QueryMemoryRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = protojson.Unmarshal(raw, &body)
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()

	many := []string{"s-1", "s-2", "s-3", "s-4", "s-5", "s-6", "s-7", "s-8", "s-9", "s-10"}
	in := &agentpb.QueryMemoryRequest{AdditionalScopes: many, Log: &agentpb.LogQuery{Limit: 5}}
	if _, err := newClient(srv.URL).queryMemory(context.Background(), "at_test", scopePath, "s-0", in,
		&agentpb.QueryMemoryResponse{}); err != nil {
		t.Fatalf("queryMemory: %v", err)
	}
	if !equalStrings(body.GetAdditionalScopes(), many) {
		t.Errorf("additionalScopes = %v, want all %d sent unmodified", body.GetAdditionalScopes(), len(many))
	}
}

// TestMemoryQueryProvenanceOnlyWhenScopesSpan verifies the SCOPE column appears
// for a multi-scope recall and is absent for a single-scope one.
//
// The second half is the load-bearing one: a column carrying one repeated value
// would change every rendering that existed before scopes had a kind, and a
// scopeId field published on a single-scope result would appear in --fields and in
// -o ndjson where it never was.
func TestMemoryQueryProvenanceOnlyWhenScopesSpan(t *testing.T) {
	resetPresentation(t)
	resp := &agentpb.QueryMemoryResponse{
		Log: &agentpb.LogResult{Steps: []*agentpb.ExecutionLogStep{
			{StepId: "st-1", ScopeId: "acme.user.4821"},
			{StepId: "st-2", ScopeId: "support.bot-01"},
		}},
	}

	multi := captureStdout(t, func() {
		if err := printMemoryQuery(resp, true, timeBounds{}); err != nil {
			t.Fatalf("printMemoryQuery: %v", err)
		}
	})
	for _, want := range []string{"SCOPE", "acme.user.4821", "support.bot-01"} {
		if !strings.Contains(multi, want) {
			t.Errorf("multi-scope rendering = %q, want it to contain %q", multi, want)
		}
	}

	single := captureStdout(t, func() {
		if err := printMemoryQuery(resp, false, timeBounds{}); err != nil {
			t.Fatalf("printMemoryQuery: %v", err)
		}
	})
	if strings.Contains(single, "SCOPE") || strings.Contains(single, "acme.user.4821") {
		t.Errorf("single-scope rendering = %q, want no provenance column", single)
	}
	if !strings.Contains(single, "st-1") {
		t.Errorf("single-scope rendering = %q, want the steps themselves", single)
	}

	// The verbatim stream is not narrowed, and was already carrying provenance
	// before this change: the platform stamps a single-scope result's rows with the
	// one scope they came from, and a stream prints what it sent. Narrowing that
	// would make the CLI's formatting the reason something the API reported is
	// unreadable.
	pres = presentation{format: FormatNDJSON}
	stream := captureStdout(t, func() {
		if err := printMemoryQuery(resp, false, timeBounds{}); err != nil {
			t.Fatalf("printMemoryQuery: %v", err)
		}
	})
	if !strings.Contains(stream, `"scopeId":"acme.user.4821"`) {
		t.Errorf("stream = %q, want the platform's provenance carried verbatim", stream)
	}
}

// TestMemoryQuerySingleScopeFieldsUnchanged verifies the field names a
// single-scope query publishes are exactly the pre-change set, so a --fields or -o
// name invocation that worked before still works and scopeId is not among them.
func TestMemoryQuerySingleScopeFieldsUnchanged(t *testing.T) {
	if names := publishedNames(matchView); containsString(names, "scopeId") {
		t.Errorf("single-scope match fields = %v, want no scopeId", names)
	}
	if names := publishedNames(stepView); containsString(names, "scopeId") {
		t.Errorf("single-scope step fields = %v, want no scopeId", names)
	}
	// And the provenance-carrying views do publish it, under the platform's own
	// field name, so a projection can select it where it exists.
	if names := publishedNames(matchScopeView); !containsString(names, "scopeId") {
		t.Errorf("multi-scope match fields = %v, want scopeId", names)
	}
	if names := publishedNames(stepScopeView); !containsString(names, "scopeId") {
		t.Errorf("multi-scope step fields = %v, want scopeId", names)
	}
}

// TestCommitFileCannotNameTheDestination verifies a request file carrying
// target_scope is refused locally, naming the flag.
//
// `agent-memory-cli` promises a request file cannot redirect a write, and
// target_scope is the first body field that could. Honouring it would break that
// promise; dropping it silently would discard something the caller wrote; letting
// the flag win would make a request that named two destinations succeed at one of
// them.
func TestCommitFileCannotNameTheDestination(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "commit.json")
	body := map[string]any{
		"target_scope": "acme.user.4821",
		"log":          map[string]any{"step_id": "st-1"},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := memoryCommitCmd(scopeMemoryFamily())
	cmd.SetArgs([]string{"support.bot-01", "--from-file", path})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	err = cmd.Execute()
	if err == nil {
		t.Fatal("want a refusal when the request file names a destination")
	}
	if !strings.Contains(err.Error(), "target_scope") || !strings.Contains(err.Error(), "command line") {
		t.Errorf("error = %q, want it to name target_scope and say the destination comes from the command line", err)
	}
}

// TestCommitReceiptNamesTheScopeWritten verifies the receipt reports where the
// write landed, so a caller relying on the route's default confirms it rather than
// assuming it.
func TestCommitReceiptNamesTheScopeWritten(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		printMemoryCommitReceipt(&agentpb.CommitMemoryResponse{ScopeId: "acme.user.4821", VectorRows: 2})
	})
	if !strings.Contains(out, "acme.user.4821") {
		t.Errorf("receipt = %q, want it to name the scope written", out)
	}

	// Against a backend that does not report one, the line is absent rather than
	// empty: claiming a scope of "" would be worse than claiming nothing.
	out = captureStdout(t, func() {
		printMemoryCommitReceipt(&agentpb.CommitMemoryResponse{VectorRows: 2})
	})
	if strings.Contains(out, "Wrote scope") {
		t.Errorf("receipt = %q, want no scope line when the platform reported none", out)
	}
}

// TestQueryHelpStatesTheMultiScopeRefusals verifies the refusals a caller can meet
// are documented where the flag is offered, rather than being discovered one round
// trip at a time.
func TestQueryHelpStatesTheMultiScopeRefusals(t *testing.T) {
	help := memoryQueryCmd(scopeMemoryFamily()).Long
	for _, want := range []string{
		"too many scopes",   // the bound
		"unknown scope",     // not found
		"out of reach",      // permission
		"different regions", // co-residency
		"metadata",          // the first refused shape
		"precomputed",       // the second: server-side embedding is single-scope
	} {
		if !strings.Contains(help, want) {
			t.Errorf("query help does not mention %q", want)
		}
	}
}

func commandNames(cmd *cobra.Command) []string {
	var out []string
	for _, c := range cmd.Commands() {
		out = append(out, c.Name())
	}
	sort.Strings(out)
	return out
}

func childByName(t *testing.T, parent *cobra.Command, name string) *cobra.Command {
	t.Helper()
	for _, c := range parent.Commands() {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("%s has no subcommand %q", parent.Name(), name)
	return nil
}

func flagNames(cmd *cobra.Command) []string {
	var out []string
	cmd.Flags().VisitAll(func(f *pflag.Flag) { out = append(out, f.Name) })
	sort.Strings(out)
	return out
}
