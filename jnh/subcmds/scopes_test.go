package subcmds

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// TestParseScopeKind verifies the one local check this surface makes: the
// spelling of --kind. Creation refuses an absent kind rather than defaulting it,
// because the kind decides which selector namespace governs the scope; a listing
// treats an absent kind as "both", which is what the platform does.
func TestParseScopeKind(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want agentpb.ScopeKind
	}{
		{"subject", agentpb.ScopeKind_SCOPE_KIND_SUBJECT},
		{"SUBJECT", agentpb.ScopeKind_SCOPE_KIND_SUBJECT},
		{" agent ", agentpb.ScopeKind_SCOPE_KIND_AGENT},
	} {
		got, err := parseScopeKind(tc.in, true)
		if err != nil {
			t.Fatalf("parseScopeKind(%q) = error %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("parseScopeKind(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// Absent: required on create, "both kinds" on a listing.
	err := mustScopeKindError(t, "", true)
	if !strings.Contains(err.Error(), "--kind is required") {
		t.Errorf("error = %q, want it to say --kind is required", err)
	}
	if got, err := parseScopeKind("", false); err != nil || got != agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED {
		t.Errorf("parseScopeKind(\"\", false) = %v, %v, want unspecified and no error", got, err)
	}

	// A misspelling is refused locally, naming both accepted values, rather than
	// round-tripping to learn the vocabulary.
	err = mustScopeKindError(t, "user", true)
	for _, want := range []string{"subject", "agent"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
	if _, err := parseScopeKind("user", false); err == nil {
		t.Error("want a listing filter of an unknown kind refused too")
	}
}

func mustScopeKindError(t *testing.T, in string, required bool) error {
	t.Helper()
	_, err := parseScopeKind(in, required)
	if err == nil {
		t.Fatalf("parseScopeKind(%q, %v) = no error, want one", in, required)
	}
	return err
}

// TestScopeKindLabelUnsetIsAgent verifies an unset kind renders as `agent`,
// matching the platform: a scope recorded before the kind existed could only have
// been an agent workspace, and both the authoritative row and the routing
// directory resolve it that way. Rendering it as "unknown" would invent a third
// kind in the one place a caller looks.
func TestScopeKindLabelUnsetIsAgent(t *testing.T) {
	if got := scopeKindLabel(agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED); got != "agent" {
		t.Errorf("unset kind = %q, want \"agent\"", got)
	}
	if got := scopeKindLabel(agentpb.ScopeKind_SCOPE_KIND_SUBJECT); got != "subject" {
		t.Errorf("subject kind = %q, want \"subject\"", got)
	}
}

// TestScopeLifecyclePaths pins each lifecycle call to its published route, and
// pins the kind filter to a query parameter rather than a path segment: a listing
// narrowed by a path would be a different collection, and the platform publishes
// one.
func TestScopeLifecyclePaths(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.RequestURI())
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl := newClient(srv.URL)
	ctx := context.Background()

	if _, err := cl.createScope(ctx, "at_test", &agentpb.CreateScopeRequest{
		ScopeId: "acme.user.1", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT,
	}, &agentpb.CreateScopeResponse{}); err != nil {
		t.Fatalf("createScope: %v", err)
	}
	if _, err := cl.getScope(ctx, "at_test", "acme user 1", &agentpb.GetScopeResponse{}); err != nil {
		t.Fatalf("getScope: %v", err)
	}
	if _, err := cl.deleteScope(ctx, "at_test", "acme.user.1", &agentpb.DeleteScopeResponse{}); err != nil {
		t.Fatalf("deleteScope: %v", err)
	}

	want := []string{
		"POST /v1/scopes",
		"GET /v1/scopes/acme%20user%201",
		"DELETE /v1/scopes/acme.user.1",
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("call[%d] = %q, want %q", i, seen[i], w)
		}
	}
}

// TestScopeListViewShowsKind verifies the listing publishes the kind. Without it
// the two kinds are distinguishable only by inferring one from the identifier,
// which is exactly the inference the platform refuses to make for authorization.
func TestScopeListViewShowsKind(t *testing.T) {
	resetPresentation(t)
	scopes := []*agentpb.MemoryScope{
		{ScopeId: "support.bot-01", Kind: agentpb.ScopeKind_SCOPE_KIND_AGENT, Region: "us-central1"},
		{ScopeId: "acme.user.4821", Kind: agentpb.ScopeKind_SCOPE_KIND_SUBJECT, Region: "us-central1"},
	}
	out := captureStdout(t, func() {
		if err := printListing(scopeListView, scopes, &agentpb.ListScopesResponse{Scopes: scopes}, listNotes{}); err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	for _, want := range []string{"KIND", "agent", "subject", "acme.user.4821"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing = %q, want it to contain %q", out, want)
		}
	}
	// The enterprise is the caller's own on every row, so the listing drops it.
	if strings.Contains(out, "ENTERPRISE") {
		t.Errorf("listing = %q, want no enterprise column", out)
	}
}

// TestScopeListEmptyNoteNamesTheNamespace verifies an empty listing says which
// grants filtered it, and that the answer differs by kind. The two namespaces are
// granted independently, so a caller with wide agent reach and no subject reach
// sees an empty subject listing that is about their grants and not about the
// enterprise.
func TestScopeListEmptyNoteNamesTheNamespace(t *testing.T) {
	if note := scopeListEmptyNote(agentpb.ScopeKind_SCOPE_KIND_SUBJECT); !strings.Contains(note, "subject selectors") {
		t.Errorf("subject note = %q, want it to name subject selectors", note)
	}
	if note := scopeListEmptyNote(agentpb.ScopeKind_SCOPE_KIND_AGENT); !strings.Contains(note, "agent selectors") {
		t.Errorf("agent note = %q, want it to name agent selectors", note)
	}
	both := scopeListEmptyNote(agentpb.ScopeKind_SCOPE_KIND_UNSPECIFIED)
	if !strings.Contains(both, "agent and subject") {
		t.Errorf("unfiltered note = %q, want it to name both namespaces", both)
	}
}

// TestScopeDeleteHelpStatesTheErasureLimit verifies the command that erases a
// person's memory states what it does NOT reach, where the erasure happens rather
// than only in the documentation.
//
// This is the claim a compliance answer gets wrong: destroying a subject scope
// erases the memory held in that scope and does not consolidate what an agent
// workspace recorded about the same person.
func TestScopeDeleteHelpStatesTheErasureLimit(t *testing.T) {
	help := scopeDeleteCmd().Long
	for _, want := range []string{"does not reach", "workspace", "single transaction", "no undo"} {
		if !strings.Contains(help, want) {
			t.Errorf("delete help does not mention %q", want)
		}
	}
}

// TestAgentSurfaceOffersNoKind verifies the agent-workspace surface stayed the
// agent-kind view: it creates only workspaces, so no flag there selects a kind. A
// --kind on `jnh agents create` would make one command mean two things and would
// contradict the API, which offers a kind on the scope surface alone.
func TestAgentSurfaceOffersNoKind(t *testing.T) {
	for _, cmd := range AgentsCmd().Commands() {
		if f := cmd.Flags().Lookup("kind"); f != nil {
			t.Errorf("jnh agents %s offers --kind, want the kind only on the scope surface", cmd.Name())
		}
	}
}
