package subcmds

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/encoding/protojson"
)

// sampleApproval is one pending request with two approvers, one of whom could
// not be reached. The failed one is what most of these tests are about: it is the
// case the rendering exists for.
func sampleApproval() *approvalpb.Approval {
	return &approvalpb.Approval{
		ApprovalId: "ap-1",
		Title:      "Refund 4,200 USD",
		Status:     approvalpb.ApprovalStatus_APPROVAL_STATUS_PENDING,
		Approvers: []*approvalpb.Approver{
			{
				ApproverId:    "apr-1",
				Email:         "boss@example.com",
				DeliveryState: approvalpb.DeliveryState_DELIVERY_STATE_DELIVERED,
			},
			{
				ApproverId:        "apr-2",
				Email:             "client@partner.com",
				IsExternal:        true,
				DeliveryState:     approvalpb.DeliveryState_DELIVERY_STATE_FAILED,
				DeliveryAttempts:  3,
				LastDeliveryError: "550 5.1.1 recipient rejected",
			},
		},
	}
}

// TestApprovalRenderingShowsDeliveryState verifies the default rendering carries
// the per-approver state.
//
// `jnh approvals create` succeeds when the request is DURABLY RECORDED, not when
// anybody was reached, so delivery state is the only thing separating the two. A
// caller who had to ask for -o json to see it would be told to read back
// something the default view had silently dropped.
func TestApprovalRenderingShowsDeliveryState(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		if err := printApproval(sampleApproval(), &approvalpb.GetApprovalResponse{Approval: sampleApproval()}); err != nil {
			t.Fatalf("printApproval: %v", err)
		}
	})

	for _, want := range []string{
		"ap-1",                         // the approval section
		"Refund 4,200 USD",             //
		"client@partner.com",           // the approver section
		"failed",                       // and the state that matters
		"550 5.1.1 recipient rejected", // with the reason
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output = %q, want it to contain %q", out, want)
		}
	}
}

// TestApprovalProjectionKeepsTheApprovalVocabulary verifies a projection selects
// the APPROVAL and drops the approver section, rather than being refused.
//
// The approval and its approvers are record-and-detail, not the peer sections
// `jnh billing` refuses across. Refusing here would break --fields on EVERY
// approval, since every approval has at least one approver.
func TestApprovalProjectionKeepsTheApprovalVocabulary(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatTable, fields: []string{"approvalId", "title"}}
	out := captureStdout(t, func() {
		if err := printApproval(sampleApproval(), &approvalpb.GetApprovalResponse{}); err != nil {
			t.Fatalf("printApproval: %v", err)
		}
	})
	if !strings.Contains(out, "ap-1") {
		t.Errorf("output = %q, want the projected approval", out)
	}
	if strings.Contains(out, "client@partner.com") {
		t.Errorf("output = %q, want the approver section dropped under a projection", out)
	}

	// -o name reduces to the APPROVAL id: that is what the other approval
	// commands take as an argument. An approver id piped into `jnh approvals
	// get` is not something any command accepts.
	pres = presentation{format: FormatName}
	out = captureStdout(t, func() {
		if err := printApproval(sampleApproval(), &approvalpb.GetApprovalResponse{}); err != nil {
			t.Fatalf("printApproval: %v", err)
		}
	})
	if strings.TrimSpace(out) != "ap-1" {
		t.Errorf("output = %q, want only the approval id", out)
	}
}

// TestApprovalStreamTagsEachSection verifies the streaming format emits one
// complete record per line, each naming the section it came from, and that the
// approval record does not also nest the approvers.
//
// Nesting them would deliver each approver twice: once where a reader is looking
// for it, and once where they are not.
func TestApprovalStreamTagsEachSection(t *testing.T) {
	resetPresentation(t)
	pres = presentation{format: FormatNDJSON}
	out := captureStdout(t, func() {
		if err := printApproval(sampleApproval(), &approvalpb.GetApprovalResponse{}); err != nil {
			t.Fatalf("printApproval: %v", err)
		}
	})

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want one approval and two approvers: %q", len(lines), out)
	}
	var sections []string
	for i, line := range lines {
		var rec struct {
			Section string          `json:"section"`
			Record  json.RawMessage `json:"record"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d does not parse on its own: %v", i, err)
		}
		sections = append(sections, rec.Section)
		if rec.Section == "approval" && strings.Contains(string(rec.Record), "approvers") {
			t.Errorf("the approval record nests its approvers: %s", rec.Record)
		}
	}
	want := []string{"approval", "approver", "approver"}
	for i := range want {
		if sections[i] != want[i] {
			t.Errorf("section[%d] = %q, want %q", i, sections[i], want[i])
		}
	}
}

// runGet runs `jnh approvals get` against a server answering with body.
func runGet(t *testing.T, p presentation, body string) string {
	t.Helper()
	resetPresentation(t)
	pres = p
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/approvals/ap-1" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	var err error
	out := captureStdout(t, func() {
		cmd := ApprovalsCmd()
		cmd.SetArgs([]string{"get", "ap-1"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
	})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	return out
}

const undecidedGet = `{"approval":{"approvalId":"ap-1","kind":"APPROVAL_KIND_APPROVAL","title":"Refund","status":"APPROVAL_STATUS_PENDING",
	"approvers":[{"approverId":"apr-1","email":"boss@example.com"},{"approverId":"apr-2","email":"client@partner.com","isExternal":true}]}}`

// The long comment runs past the cell limit, and its tail must survive in the
// structured formats.
var decidedGet = strings.TrimSuffix(undecidedGet, "}") + `,"decisions":[
	{"decisionId":"dec-1","approverId":"apr-1","decision":"DECISION_VALUE_APPROVE","actorUserId":"user-7","decidedAt":"2026-12-01T10:00:00Z",
	 "comment":"Checked against the invoice and the original order, all of it matches"},
	{"decisionId":"dec-2","approverId":"apr-2","decision":"DECISION_VALUE_REJECT","viaToken":true,"decidedAt":"2026-12-01T11:00:00Z"}]}`

// rowFields returns the fields of the table row that starts with id.
func rowFields(t *testing.T, out, id string) []string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, id+" ") {
			return strings.Fields(line)
		}
	}
	t.Fatalf("no row for %s:\n%s", id, out)
	return nil
}

func TestApprovalGetRendersDecisions(t *testing.T) {
	out := runGet(t, presentation{format: FormatTable}, decidedGet)
	if strings.Index(out, "DECISION ID") < strings.Index(out, "client@partner.com") {
		t.Errorf("decisions are not below the approvers:\n%s", out)
	}
	if got := strings.Join(rowFields(t, out, "dec-1")[1:6], " "); got != "apr-1 approve user-7 session 2026-12-01T10:00:00Z" {
		t.Errorf("dec-1 = %q", got)
	}
	if got := strings.Join(rowFields(t, out, "dec-2")[1:6], " "); got != "apr-2 reject - token 2026-12-01T11:00:00Z" {
		t.Errorf("dec-2 = %q", got)
	}
	if !strings.Contains(out, "Checked against the invoice") || strings.Contains(out, "all of it matches") {
		t.Errorf("the comment is not truncated:\n%s", out)
	}
	if strings.Contains(out, "ANSWER") {
		t.Errorf("an approval shows an answer column:\n%s", out)
	}

	// An internal approver deciding via emailed link also has an empty
	// actorUserId; ACTOR must show "-", not mislabel them as "external".
	internalViaToken := strings.TrimSuffix(undecidedGet, "}") + `,"decisions":[
		{"decisionId":"dec-3","approverId":"apr-1","decision":"DECISION_VALUE_APPROVE","viaToken":true,"decidedAt":"2026-12-01T12:00:00Z"}]}`
	out = runGet(t, presentation{format: FormatTable}, internalViaToken)
	if got := strings.Join(rowFields(t, out, "dec-3")[1:6], " "); got != "apr-1 approve - token 2026-12-01T12:00:00Z" {
		t.Errorf("dec-3 = %q", got)
	}
}

func TestApprovalGetRendersQuestionAnswer(t *testing.T) {
	out := runGet(t, presentation{format: FormatTable}, `{"approval":{"approvalId":"ap-1","kind":"APPROVAL_KIND_QUESTION","status":"APPROVAL_STATUS_ANSWERED"},
		"decisions":[{"decisionId":"dec-1","approverId":"apr-1","decision":"DECISION_VALUE_ANSWER","actorUserId":"user-7",
		"answer":{"choiceIds":["canary"],"choiceLabels":["Canary first"],"text":"ship monday"}}]}`)
	row := strings.Join(rowFields(t, out, "dec-1"), " ")
	if !strings.Contains(row, "answer user-7") || !strings.HasSuffix(row, `Canary first (canary); "ship monday"`) {
		t.Errorf("row = %q, want the answer", row)
	}
}

// With nobody having decided, get prints what create prints.
func TestApprovalGetWithoutDecisionsIsUnchanged(t *testing.T) {
	var resp approvalpb.GetApprovalResponse
	if err := protojson.Unmarshal([]byte(undecidedGet), &resp); err != nil {
		t.Fatal(err)
	}
	for _, format := range []Format{FormatTable, FormatNDJSON} {
		got := runGet(t, presentation{format: format}, undecidedGet)
		want := captureStdout(t, func() {
			if err := printApproval(resp.GetApproval(), &resp); err != nil {
				t.Fatal(err)
			}
		})
		if got != want {
			t.Errorf("%s output = %q, want %q", format, got, want)
		}
	}
}

func TestApprovalGetStructuredDecisions(t *testing.T) {
	out := runGet(t, presentation{format: FormatNDJSON}, decidedGet)
	var sections []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var rec struct {
			Section string `json:"section"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line does not parse on its own: %v", err)
		}
		sections = append(sections, rec.Section)
	}
	if got := strings.Join(sections, " "); got != "approval approver approver decision decision" {
		t.Errorf("sections = %q", got)
	}
	if !strings.Contains(out, "all of it matches") {
		t.Errorf("the streamed comment is truncated:\n%s", out)
	}

	// One JSON document, with the decisions in it once.
	out = runGet(t, presentation{format: FormatJSON}, decidedGet)
	var doc approvalpb.GetApprovalResponse
	if err := protojson.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("json output is not the response: %v\n%s", err, out)
	}
	if len(doc.GetDecisions()) != 2 {
		t.Errorf("json carries %d decisions, want 2", len(doc.GetDecisions()))
	}
}

func TestApprovalGetProjectionLeavesOutDecisions(t *testing.T) {
	for _, format := range []Format{FormatTable, FormatJSON, FormatNDJSON} {
		out := runGet(t, presentation{format: format, fields: []string{"approvalId", "status"}}, decidedGet)
		if !strings.Contains(out, "ap-1") || strings.Contains(out, "dec-1") {
			t.Errorf("%s projection = %q, want approval fields alone", format, out)
		}
	}
	if out := runGet(t, presentation{format: FormatName}, decidedGet); strings.TrimSpace(out) != "ap-1" {
		t.Errorf("-o name = %q, want only the approval id", out)
	}
}

// TestApproverViewPublishesNoToken verifies no output format can present a
// decision token. The platform stores tokens as hashes and returns none, so a
// column that looked like one would teach a caller to look where nothing is.
func TestApproverViewPublishesNoToken(t *testing.T) {
	for _, c := range approverView.cols {
		if strings.Contains(strings.ToLower(c.name), "token") {
			t.Errorf("the approver view publishes a %q column", c.name)
		}
	}
}

// TestParseAllowlistKindRefusesAGuess verifies the kind is never inferred.
//
// `user@example.com` and `example.com` differ by one character and by an
// enormous amount of authority, so a missing --kind is a refusal rather than a
// default.
func TestParseAllowlistKindRefusesAGuess(t *testing.T) {
	if _, err := parseAllowlistKind(""); err == nil {
		t.Error("want a refusal when --kind is absent")
	} else if !strings.Contains(err.Error(), "email or domain") {
		t.Errorf("error = %v, want it to name both choices", err)
	}
	if _, err := parseAllowlistKind("everyone"); err == nil {
		t.Error("want a refusal for an unrecognised kind")
	}
	if got, err := parseAllowlistKind("EMAIL"); err != nil || got != approvalpb.AllowlistKind_ALLOWLIST_KIND_EMAIL {
		t.Errorf("email = %v, %v", got, err)
	}
	if got, err := parseAllowlistKind("domain"); err != nil || got != approvalpb.AllowlistKind_ALLOWLIST_KIND_DOMAIN {
		t.Errorf("domain = %v, %v", got, err)
	}
}

// TestConfirmAllowlistRemoveStatesTheLimitOfTheAct verifies the guard refuses
// when stdin cannot answer, and that the prompt says what removal does NOT do.
//
// An operator reaching for this because an outstanding request went to the wrong
// person has taken the wrong action, and the moment to say so is before it is
// sent.
func TestConfirmAllowlistRemoveStatesTheLimitOfTheAct(t *testing.T) {
	var err error
	captureStderr(t, func() { err = confirmAllowlistRemove("e-1") })
	if err == nil {
		t.Fatal("want a refusal: the test's stdin is not a terminal")
	}
	var refusal *cliError
	if !errors.As(err, &refusal) || refusal.Reason() != ReasonConfirmationRequired {
		t.Fatalf("reason = %v, want %s", err, ReasonConfirmationRequired)
	}
	if !strings.Contains(err.Error(), `withdraw entry "e-1"`) {
		t.Errorf("error = %q, want it to name the entry", err)
	}
}

// TestAllowlistPromptSaysApprovalsAreUnaffected checks the wording of the
// preamble itself, which is the half that carries the information.
func TestAllowlistPromptSaysApprovalsAreUnaffected(t *testing.T) {
	out := captureStderr(t, func() { _ = confirmAllowlistRemove("e-1") })
	for _, want := range []string{"FUTURE addressing only", "keep their approvers", "Cancel the approval"} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt = %q, want it to contain %q", out, want)
		}
	}
}

// TestApprovalsAPIKeyRefusalFollowsPermissionClass verifies the local refusal
// tracks the permission's CLASS, not the verb.
//
// `allowlist add` and `remove` are gated on approval.approvers:manage, which is
// management-class and can appear in no key's scope, so no widening would make
// them succeed. `allowlist list` (approval.approvers:read) and `resend`
// (approval.requests:create) are data-plane, so a key may legitimately hold
// them and the platform, not the CLI, decides.
func TestApprovalsAPIKeyRefusalFollowsPermissionClass(t *testing.T) {
	resetPresentation(t)
	// An unreachable endpoint: a command that gets past the local guard fails on
	// transport, which is how the test tells "refused locally" from "sent".
	params.APIKey = "jennah_sk_test"
	params.Endpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })

	cases := []struct {
		name        string
		args        []string
		wantRefusal bool
	}{
		{"allowlist add", []string{"allowlist", "add", "a@b.com", "--kind", "email"}, true},
		{"allowlist remove", []string{"allowlist", "remove", "e-1", "--yes"}, true},
		{"allowlist list", []string{"allowlist", "list"}, false},
		{"resend", []string{"resend", "ap-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := ApprovalsCmd()
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err := cmd.Execute()
			if err == nil {
				t.Fatal("want an error (nothing here can reach the endpoint)")
			}
			var refusal *cliError
			got := errors.As(err, &refusal) && refusal.Reason() == ReasonManagementByKey
			if got != tc.wantRefusal {
				t.Fatalf("management-by-key refusal = %v, want %v (err: %v)", got, tc.wantRefusal, err)
			}
		})
	}
}

// TestResolveApproverIDMapsAnEmail verifies --approver accepts the address a
// human actually knows, and that an address on no approver is refused HERE,
// naming the ones that are.
//
// The platform's answer to an id it never saw is NotFound, which is true and
// tells the caller nothing about what they should have typed.
func TestResolveApproverIDMapsAnEmail(t *testing.T) {
	var reads int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads++
		fmt.Fprint(w, `{"approval":{"approvalId":"ap-1","approvers":[
			{"approverId":"apr-1","email":"boss@example.com"},
			{"approverId":"apr-2","email":"client@partner.com"}]}}`)
	}))
	defer srv.Close()
	cl, creds, ctx := newClient(srv.URL), testSession(srv.URL), context.Background()

	got, err := resolveApproverID(ctx, cl, creds, "ap-1", "CLIENT@partner.com")
	if err != nil {
		t.Fatalf("resolveApproverID: %v", err)
	}
	if got != "apr-2" {
		t.Errorf("approver = %q, want apr-2 resolved case-insensitively", got)
	}

	// An id goes straight through, with no read at all.
	before := reads
	got, err = resolveApproverID(ctx, cl, creds, "ap-1", "apr-9")
	if err != nil || got != "apr-9" {
		t.Fatalf("id passthrough = %q, %v", got, err)
	}
	if reads != before {
		t.Errorf("made %d reads for an id, want none", reads-before)
	}

	// An unknown address is refused locally, and the refusal names the addresses
	// the request actually carries.
	if _, err = resolveApproverID(ctx, cl, creds, "ap-1", "nobody@example.com"); err == nil {
		t.Fatal("want a refusal for an address on no approver")
	}
	var refusal *cliError
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want a local refusal, not a server rejection", err)
	}
	if !strings.Contains(refusal.hint, "client@partner.com") {
		t.Errorf("hint = %q, want it to name the approvers that are on the request", refusal.hint)
	}
}

// TestResendReportsNothingReArmedAsSuccess verifies the benign outcome stays
// benign. Every approver having already answered is what a retry script finds
// most often, and turning it into an error would fail on the good case.
func TestResendReportsNothingReArmedAsSuccess(t *testing.T) {
	resetPresentation(t)
	out := captureStdout(t, func() {
		err := printListing(approverView, nil, &approvalpb.ResendApprovalNotificationResponse{}, listNotes{
			empty: "Nothing was re-armed: no approver on this request is still waiting to be reached.",
		})
		if err != nil {
			t.Fatalf("printListing: %v", err)
		}
	})
	if !strings.Contains(out, "Nothing was re-armed") {
		t.Errorf("output = %q, want the empty case stated plainly", out)
	}
}

// TestWalkApproversReportsAnEarlyStop verifies a bounded allowlist listing comes
// back with the continuation token that marks it incomplete, and an exhausted one
// does not.
func TestWalkApproversReportsAnEarlyStop(t *testing.T) {
	pages := []string{
		`{"entries":[{"entryId":"e-1"},{"entryId":"e-2"}],"nextPageToken":"p2"}`,
		`{"entries":[{"entryId":"e-3"}]}`,
	}
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n < len(pages) {
			fmt.Fprint(w, pages[n])
		}
		n++
	}))
	defer srv.Close()

	got, token, err := walkApprovers(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 0)
	if err != nil {
		t.Fatalf("walkApprovers: %v", err)
	}
	if len(got) != 3 || token != "" {
		t.Fatalf("exhaustive walk = %d entries, token %q; want 3 and empty", len(got), token)
	}

	n = 0
	got, token, err = walkApprovers(context.Background(), newClient(srv.URL), testSession(srv.URL), 100, 2)
	if err != nil {
		t.Fatalf("bounded walk: %v", err)
	}
	if len(got) != 2 || token == "" {
		t.Fatalf("bounded walk = %d entries, token %q; want 2 and a token marking it incomplete", len(got), token)
	}
}

// TestApproverRoutes pins each call to its published path and verb. A remove sent
// to the collection path would be an add.
func TestApproverRoutes(t *testing.T) {
	type call struct{ method, path string }
	var seen []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, call{r.Method, r.URL.Path})
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	cl, ctx := newClient(srv.URL), context.Background()

	if _, err := cl.listApprovers(ctx, "at", nil, &approvalpb.ListApproversResponse{}); err != nil {
		t.Fatalf("listApprovers: %v", err)
	}
	if _, err := cl.addApprover(ctx, "at", &approvalpb.AddApproverRequest{}, &approvalpb.AddApproverResponse{}); err != nil {
		t.Fatalf("addApprover: %v", err)
	}
	if _, err := cl.removeApprover(ctx, "at", "e 1", &approvalpb.RemoveApproverResponse{}); err != nil {
		t.Fatalf("removeApprover: %v", err)
	}
	if _, err := cl.resendApproval(ctx, "at", "ap 1", &approvalpb.ResendApprovalNotificationRequest{}, &approvalpb.ResendApprovalNotificationResponse{}); err != nil {
		t.Fatalf("resendApproval: %v", err)
	}

	want := []call{
		{http.MethodGet, "/v1/approvers"},
		{http.MethodPost, "/v1/approvers"},
		{http.MethodDelete, "/v1/approvers/e 1"},
		{http.MethodPost, "/v1/approvals/ap 1:resend"},
	}
	for i, w := range want {
		if seen[i] != w {
			t.Errorf("call[%d] = %v, want %v", i, seen[i], w)
		}
	}
}

func TestParseChoice(t *testing.T) {
	for in, want := range map[string][3]string{
		"a=Alpha":                    {"a", "Alpha", ""},
		" a = Alpha ":                {"a", "Alpha", ""},
		"canary=Canary first: 5% 1h": {"canary", "Canary first", "5% 1h"},
		"x=k=v: and: more":           {"x", "k=v", "and: more"},
		"t=12:30 slot":               {"t", "12:30 slot", ""},
	} {
		c, err := parseChoice(in)
		if err != nil {
			t.Errorf("parseChoice(%q): %v", in, err)
			continue
		}
		if got := [3]string{c.GetId(), c.GetLabel(), c.GetDescription()}; got != want {
			t.Errorf("parseChoice(%q) = %q, want %q", in, got, want)
		}
	}
	for _, in := range []string{"Alpha", "=Alpha", " =Alpha", "a=", "a= : desc"} {
		if _, err := parseChoice(in); err == nil || !strings.Contains(err.Error(), "id=label") {
			t.Errorf("parseChoice(%q) = %v, want a refusal naming the expected form", in, err)
		}
	}
}

// askServer answers a create with a pending question and a wait with outcome.
func askServer(t *testing.T, outcome string) (*httptest.Server, *approvalpb.CreateApprovalRequest) {
	t.Helper()
	sent := &approvalpb.CreateApprovalRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/approvals":
			var raw json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				t.Errorf("decode create: %v", err)
			}
			if err := protojson.Unmarshal(raw, sent); err != nil {
				t.Errorf("create body: %v", err)
			}
			fmt.Fprint(w, `{"approval":{"approvalId":"q-1","kind":"APPROVAL_KIND_QUESTION","status":"APPROVAL_STATUS_PENDING"}}`)
		case strings.HasSuffix(r.URL.Path, ":wait"):
			fmt.Fprint(w, outcome)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(srv.Close)
	params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })
	return srv, sent
}

const answeredWait = `{"approval":{"approvalId":"q-1","kind":"APPROVAL_KIND_QUESTION","status":"APPROVAL_STATUS_ANSWERED",
	"question":{"choices":[{"id":"canary","label":"Canary first"},{"id":"all","label":"All at once"}],"allowFreeText":true},
	"answer":{"choiceIds":["canary"],"choiceLabels":["Canary first"],"text":"ship monday","approverId":"apr-1"}}}`

const declinedWait = `{"approval":{"approvalId":"q-1","kind":"APPROVAL_KIND_QUESTION","status":"APPROVAL_STATUS_REJECTED",
	"question":{"choices":[{"id":"canary","label":"Canary first"}]}}}`

func runAsk(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var err error
	out := captureStdout(t, func() {
		cmd := ApprovalsCmd()
		cmd.SetArgs(append([]string{"ask"}, args...))
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
	})
	return out, err
}

// A question is sent with its choices in the order given, no rule, and no
// expiry disposition; the platform selects the only ones a question takes.
func TestAskSendsTheQuestion(t *testing.T) {
	resetPresentation(t)
	_, sent := askServer(t, answeredWait)
	if _, err := runAsk(t, "--request-key", "k-1", "--title", "Which plan?", "--approver", "dana@example.com",
		"--choice", "canary=Canary first: 5% for an hour", "--choice", "all=All at once",
		"--choice", "skip=Skip it", "--free-text"); err != nil {
		t.Fatalf("ask: %v", err)
	}
	if sent.GetKind() != approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION {
		t.Errorf("kind = %v", sent.GetKind())
	}
	var ids []string
	for _, c := range sent.GetQuestion().GetChoices() {
		ids = append(ids, c.GetId())
	}
	if strings.Join(ids, ",") != "canary,all,skip" || sent.GetQuestion().GetChoices()[0].GetDescription() != "5% for an hour" {
		t.Errorf("choices = %v", sent.GetQuestion().GetChoices())
	}
	if !sent.GetQuestion().GetAllowFreeText() || sent.GetQuestion().GetMultiSelect() {
		t.Errorf("flags = %v", sent.GetQuestion())
	}
	if sent.GetQuorum() != approvalpb.Quorum_QUORUM_UNSPECIFIED || sent.GetOnExpire() != approvalpb.OnExpire_ON_EXPIRE_UNSPECIFIED {
		t.Errorf("rule/on-expire = %v/%v, want both left for the platform", sent.GetQuorum(), sent.GetOnExpire())
	}
	if flags := ApprovalsCmd(); flags != nil {
		for _, c := range flags.Commands() {
			if c.Name() == "ask" && (c.Flags().Lookup("quorum") != nil || c.Flags().Lookup("on-expire") != nil) {
				t.Error("ask offers --quorum or --on-expire, which a question would only refuse")
			}
		}
	}
}

func TestAskRefusesLocally(t *testing.T) {
	resetPresentation(t)
	params.APIKey, params.Endpoint = "jennah_sk_test", "http://127.0.0.1:1"
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no request key":    {[]string{"--approver", "a@b.com", "--choice", "a=A"}, "--request-key is required"},
		"choice without id": {[]string{"--request-key", "k", "--approver", "a@b.com", "--choice", "Alpha"}, "id=label"},
		"nothing to answer": {[]string{"--request-key", "k", "--approver", "a@b.com"}, "--choice, --free-text"},
	} {
		_, err := runAsk(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a local refusal mentioning %q", name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: the request was sent; the refusal must be local", name)
		}
	}
}

// Waiting on a question: the human rendering leads with the answer; JSON and
// NDJSON carry it on the approval; a declined question carries none anywhere.
func TestAskWaitRendersTheAnswer(t *testing.T) {
	args := []string{"--request-key", "k-1", "--approver", "dana@example.com", "--choice", "canary=Canary first", "--wait"}

	resetPresentation(t)
	askServer(t, answeredWait)
	out, err := runAsk(t, args...)
	if err != nil {
		t.Fatalf("ask --wait: %v", err)
	}
	first := strings.SplitN(out, "\n", 2)[0]
	if !strings.HasPrefix(first, "CHOSEN") || !strings.Contains(first, "canary") || !strings.Contains(first, "Canary first") {
		t.Errorf("table output does not lead with the answer:\n%s", out)
	}
	for _, want := range []string{"ANSWER", "ship monday", "question", "answered", "CHOSEN"} {
		if !strings.Contains(out, want) {
			t.Errorf("table output missing %q:\n%s", want, out)
		}
	}

	for _, format := range []Format{FormatJSON, FormatNDJSON} {
		resetPresentation(t)
		pres.format = format
		askServer(t, answeredWait)
		out, err := runAsk(t, args...)
		if err != nil {
			t.Fatalf("%s ask --wait: %v", format, err)
		}
		if strings.Contains(out, "CHOSEN") {
			t.Errorf("%s output carries the human answer block:\n%s", format, out)
		}
		compact := strings.Join(strings.Fields(out), "")
		for _, want := range []string{`"APPROVAL_STATUS_ANSWERED"`, `"choiceIds":["canary"]`, `"choiceLabels":["CanaryFirst"]`, `"text":"shipmonday"`} {
			if !strings.Contains(strings.ToLower(compact), strings.ToLower(want)) {
				t.Errorf("%s output missing %s:\n%s", format, want, out)
			}
		}
	}

	for _, format := range []Format{FormatTable, FormatJSON, FormatNDJSON} {
		resetPresentation(t)
		pres.format = format
		askServer(t, declinedWait)
		out, err := runAsk(t, args...)
		if err != nil {
			t.Fatalf("%s declined: %v", format, err)
		}
		carries := strings.Contains(out, `"answer"`)
		for _, line := range strings.Split(out, "\n") {
			// The choices table has a CHOSEN column; the answer block's rows START
			// with CHOSEN or ANSWER, and a chosen choice reads "yes".
			if strings.HasPrefix(line, "CHOSEN ") || strings.HasPrefix(line, "ANSWER ") || strings.HasSuffix(strings.TrimSpace(line), " yes") {
				carries = true
			}
		}
		if carries {
			t.Errorf("%s output for a declined question carries an answer:\n%s", format, out)
		}
		if !strings.Contains(out, "REJECTED") && !strings.Contains(out, "rejected") {
			t.Errorf("%s output does not report the status:\n%s", format, out)
		}
	}
}

// Reading back: the listing shows each row's kind, and get shows the choices
// with which one the answer chose, and the answer itself.
func TestQuestionReadRendering(t *testing.T) {
	resetPresentation(t)
	q := &approvalpb.Approval{
		ApprovalId: "q-1", Kind: approvalpb.ApprovalKind_APPROVAL_KIND_QUESTION, Title: "Which plan?",
		Status: approvalpb.ApprovalStatus_APPROVAL_STATUS_ANSWERED,
		Question: &approvalpb.Question{Choices: []*approvalpb.QuestionChoice{
			{Id: "canary", Label: "Canary first", Description: "5% for an hour"}, {Id: "all", Label: "All at once"}}},
		Answer: &approvalpb.Answer{ChoiceIds: []string{"all"}, ChoiceLabels: []string{"All at once"}, Text: "no time"},
	}
	ap := sampleApproval()
	ap.Kind = approvalpb.ApprovalKind_APPROVAL_KIND_APPROVAL

	list := captureStdout(t, func() {
		if err := printListing(approvalListView, []*approvalpb.Approval{ap, q}, &approvalpb.ListApprovalsResponse{}, listNotes{}); err != nil {
			t.Fatalf("list: %v", err)
		}
	})
	if !strings.Contains(list, "KIND") || !strings.Contains(list, "approval") || !strings.Contains(list, "question") {
		t.Errorf("listing does not show kinds:\n%s", list)
	}

	got := captureStdout(t, func() {
		if err := printApproval(q, &approvalpb.GetApprovalResponse{Approval: q}); err != nil {
			t.Fatalf("get: %v", err)
		}
	})
	for _, want := range []string{"Canary first", "5% for an hour", "CHOSEN", `All at once (all); "no time"`} {
		if !strings.Contains(got, want) {
			t.Errorf("get output missing %q:\n%s", want, got)
		}
	}
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "all ") && !strings.HasSuffix(strings.TrimSpace(line), "yes") {
			t.Errorf("the chosen row is not marked: %q", line)
		}
		if strings.HasPrefix(line, "canary ") && !strings.HasSuffix(strings.TrimSpace(line), "no") {
			t.Errorf("an unchosen row is marked: %q", line)
		}
	}
}

// A wait that outlasts one poll keeps polling. Each call asks the platform to hold
// for less than the client's own HTTP timeout, or the client gives up on a reply
// that is about to arrive and the whole wait fails.
func TestWaitAsksForLessThanTheClientTimeout(t *testing.T) {
	if approvalWaitPerCall >= generalTimeout {
		t.Fatalf("per-call wait %v is not under the client timeout %v", approvalWaitPerCall, generalTimeout)
	}
	for _, remaining := range []time.Duration{time.Hour, 10 * time.Minute, generalTimeout} {
		if got := waitPerCall(remaining); got >= generalTimeout {
			t.Errorf("waitPerCall(%v) = %v, not under the client timeout", remaining, got)
		}
	}
	if got := waitPerCall(3 * time.Second); got != 3*time.Second {
		t.Errorf("waitPerCall(3s) = %v, want the remaining budget", got)
	}
	if got := waitPerCall(200 * time.Millisecond); got != time.Second {
		t.Errorf("waitPerCall(200ms) = %v, want the 1s floor", got)
	}

	// And the loop polls again after a timed-out call, sending the bounded value.
	resetPresentation(t)
	var asked []int32
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in approvalpb.WaitApprovalRequest
		b, _ := io.ReadAll(r.Body)
		_ = protojson.Unmarshal(b, &in)
		asked = append(asked, in.GetTimeoutSeconds())
		calls++
		if calls == 1 {
			fmt.Fprint(w, `{"approval":{"approvalId":"q-1","status":"APPROVAL_STATUS_PENDING"},"timedOut":true}`)
			return
		}
		fmt.Fprint(w, answeredWait)
	}))
	defer srv.Close()
	params.APIKey, params.Endpoint = "jennah_sk_test", srv.URL
	t.Cleanup(func() { params.APIKey, params.Endpoint = "", "" })
	out := captureStdout(t, func() {
		cmd := ApprovalsCmd()
		cmd.SetArgs([]string{"wait", "q-1", "--timeout", "1h"})
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		if err := cmd.Execute(); err != nil {
			t.Fatalf("wait: %v", err)
		}
	})
	if calls != 2 || !strings.Contains(out, "ship monday") {
		t.Fatalf("calls = %d, output:\n%s", calls, out)
	}
	for _, s := range asked {
		if time.Duration(s)*time.Second >= generalTimeout {
			t.Errorf("a call asked the platform to hold %ds, not under the %v client timeout", s, generalTimeout)
		}
	}
}
