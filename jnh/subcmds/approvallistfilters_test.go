package subcmds

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/alphauslabs/jennah/jnh/params"
)

// add-approval-list-filters: `jnh approvals list` maps --request-key-prefix and
// --decided-after onto the listing query and surfaces the resume token.

// listServer answers GET /v1/approvals with body and records each query it saw.
func listServer(t *testing.T, body string) *[]url.Values {
	t.Helper()
	var seen []url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/approvals" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		seen = append(seen, r.URL.Query())
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })
	return &seen
}

func runApprovalsList(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		cmd := ApprovalsCmd()
		cmd.SetArgs(append([]string{"list"}, args...))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
	})
	return out, err
}

const emptySettlementPage = `{"approvals":[],"resumeToken":"RESUME-1"}`

func TestApprovalsListMapsTheFilters(t *testing.T) {
	resetPresentation(t)
	seen := listServer(t, emptySettlementPage)
	if _, err := runApprovalsList(t, "--request-key-prefix", "prism-q-", "--decided-after", "2026-11-01T00:00:00Z"); err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(*seen) != 1 {
		t.Fatalf("made %d requests, want 1", len(*seen))
	}
	q := (*seen)[0]
	if q.Get("requestKeyPrefix") != "prism-q-" || q.Get("decidedAfter") != "2026-11-01T00:00:00Z" {
		t.Errorf("query = %v", q)
	}
}

func TestApprovalsListDecidedAfterDuration(t *testing.T) {
	resetPresentation(t)
	fixed := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	cliNow = func() time.Time { return fixed }
	t.Cleanup(func() { cliNow = time.Now })
	seen := listServer(t, emptySettlementPage)
	if _, err := runApprovalsList(t, "--decided-after", "24h"); err != nil {
		t.Fatalf("list: %v", err)
	}
	if got := (*seen)[0].Get("decidedAfter"); got != "2026-11-10T12:00:00Z" {
		t.Errorf("decidedAfter = %q, want 24 hours before the fixed clock", got)
	}
}

func TestApprovalsListRefusesAnUnparseableTime(t *testing.T) {
	resetPresentation(t)
	seen := listServer(t, emptySettlementPage)
	_, err := runApprovalsList(t, "--decided-after", "yesterday")
	if err == nil || !strings.Contains(err.Error(), "RFC 3339") || !strings.Contains(err.Error(), "24h") {
		t.Errorf("err = %v, want a local refusal naming the accepted formats", err)
	}
	if len(*seen) != 0 {
		t.Errorf("made %d requests; an unparseable time must be refused before calling the platform", len(*seen))
	}
}

func TestApprovalsListPrintsTheResumeToken(t *testing.T) {
	resetPresentation(t)
	listServer(t, emptySettlementPage)
	out, err := runApprovalsList(t, "--decided-after", "1h")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "No approvals match.") || !strings.Contains(out, "--page-token RESUME-1") {
		t.Errorf("empty settlement page output lacks the resume note:\n%s", out)
	}

	// The last non-empty page also ends with the note.
	resetPresentation(t)
	listServer(t, `{"approvals":[{"approvalId":"a-1","status":"APPROVAL_STATUS_CANCELLED"}],"resumeToken":"RESUME-2"}`)
	out, err = runApprovalsList(t, "--page-token", "RESUME-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, "a-1") || !strings.Contains(out, "--page-token RESUME-2") {
		t.Errorf("last settlement page output lacks the resume note:\n%s", out)
	}

	// JSON carries the token as resume_token's JSON name.
	resetPresentation(t)
	pres.format = FormatJSON
	listServer(t, emptySettlementPage)
	out, err = runApprovalsList(t, "--decided-after", "1h")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(out, `"resumeToken"`) || !strings.Contains(out, "RESUME-1") {
		t.Errorf("-o json output lacks the resume token:\n%s", out)
	}
}
