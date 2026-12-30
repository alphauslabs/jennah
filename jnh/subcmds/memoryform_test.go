package subcmds

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"github.com/alphauslabs/jennah/jnh/params"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// formFake is a platform stand-in for the formation route: it records every
// request it receives and answers with a configured receipt or status.
type formFake struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	bodies []*agentpb.FormMemoryRequest
	status int
	body   string
	delay  time.Duration
	resp   *agentpb.FormMemoryResponse
}

func newFormFake(t *testing.T) *formFake {
	t.Helper()
	f := &formFake{resp: &agentpb.FormMemoryResponse{}}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var in agentpb.FormMemoryRequest
		_ = protojsonUnmarshal.Unmarshal(b, &in)
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.bodies = append(f.bodies, &in)
		f.mu.Unlock()
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.body)
			return
		}
		writeProto(w, f.resp)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *formFake) sent() []*agentpb.FormMemoryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*agentpb.FormMemoryRequest(nil), f.bodies...)
}

// runForm runs `jnh agents memory form` against the fake with stdin, returning
// what it printed and its error.
func runForm(t *testing.T, f *formFake, stdin string, args ...string) (string, error) {
	t.Helper()
	resetPresentation(t)
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, f.URL)
	defer restore()
	var err error
	out := captureStdout(t, func() {
		cmd := memoryFormCmd(agentMemoryFamily())
		cmd.SetArgs(args)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
	})
	return out, err
}

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const twoTurns = `{"turns":[{"role":"TURN_ROLE_USER","content":"I moved to Osaka."},{"role":"TURN_ROLE_ASSISTANT","content":"Noted."}]}`

// A file and a pipe submit the same request, to the agent's formation route.
func TestFormFromFileAndFromStdinSendTheSame(t *testing.T) {
	f := newFormFake(t)
	if _, err := runForm(t, f, "", "bot-1", "--from-file", writeFile(t, "t.json", twoTurns)); err != nil {
		t.Fatalf("from file: %v", err)
	}
	if _, err := runForm(t, f, twoTurns, "bot-1", "--from-file", "-"); err != nil {
		t.Fatalf("from stdin: %v", err)
	}
	got := f.sent()
	if len(got) != 2 {
		t.Fatalf("sent %d requests, want 2", len(got))
	}
	if f.paths[0] != "/v1/agents/bot-1/memory:form" {
		t.Errorf("path = %q, want the agent formation route", f.paths[0])
	}
	if len(got[0].GetTurns()) != 2 || got[0].GetTurns()[0].GetContent() != "I moved to Osaka." {
		t.Errorf("turns = %v", got[0].GetTurns())
	}
	if got[0].GetFormationKey() != got[1].GetFormationKey() || len(got[1].GetTurns()) != 2 {
		t.Errorf("a pipe and a file sent different requests: %v vs %v", got[0], got[1])
	}
	// YAML reads the same way.
	yaml := "turns:\n  - role: TURN_ROLE_USER\n    content: I moved to Osaka.\n  - role: TURN_ROLE_ASSISTANT\n    content: Noted.\n"
	if _, err := runForm(t, f, yaml, "bot-1", "--from-file", "-"); err != nil {
		t.Fatalf("yaml: %v", err)
	}
	if got := f.sent(); got[2].GetFormationKey() != got[0].GetFormationKey() {
		t.Error("the same conversation as YAML derived a different key than as JSON")
	}
}

// A file naming another scope is refused before anything is sent; one naming the
// same agent is fine.
func TestFormRefusesAFileNamingAnotherScope(t *testing.T) {
	f := newFormFake(t)
	other := `{"scopeId":"bot-2","turns":[{"role":"TURN_ROLE_USER","content":"hi"}]}`
	_, err := runForm(t, f, "", "bot-1", "--from-file", writeFile(t, "o.json", other))
	var ce *cliError
	if !errors.As(err, &ce) || ce.reason != ReasonConflictingFlags || !strings.Contains(ce.msg, "bot-2") || !strings.Contains(ce.msg, "bot-1") {
		t.Fatalf("err = %v, want a refusal naming both scopes", err)
	}
	if len(f.sent()) != 0 {
		t.Fatal("a refused formation was sent")
	}
	same := `{"scopeId":"bot-1","turns":[{"role":"TURN_ROLE_USER","content":"hi"}]}`
	if _, err := runForm(t, f, "", "bot-1", "--from-file", writeFile(t, "s.json", same)); err != nil {
		t.Fatalf("a file naming the same agent: %v", err)
	}
}

// Formation exists only on the agent route, so only the agent family has form and formation.
func TestFormIsAgentOnly(t *testing.T) {
	has := func(fam memoryFamily, name string) bool {
		for _, c := range memoryCmd(fam).Commands() {
			if c.Name() == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"form", "formation"} {
		if !has(agentMemoryFamily(), name) {
			t.Errorf("jnh agents memory has no %s command", name)
		}
		if has(scopeMemoryFamily(), name) {
			t.Errorf("jnh scopes memory has a %s command, but the platform has no scope formation route", name)
		}
	}
}

// --observed-at overrides the file's anchor.
func TestFormObservedAtFlagWins(t *testing.T) {
	f := newFormFake(t)
	file := `{"observedAt":"2020-01-01T00:00:00Z","turns":[{"role":"TURN_ROLE_USER","content":"hi"}]}`
	if _, err := runForm(t, f, "", "bot-1", "--from-file", writeFile(t, "a.json", file), "--observed-at", "2026-09-01T10:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if got := f.sent()[0].GetObservedAt().AsTime(); !got.Equal(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("observedAt = %v, want the flag's 2026-09-01T10:00:00Z", got)
	}
}

// The derived key follows the request's content only; explicit and absent keys
// are honored; the two key flags conflict.
func TestFormFormationKey(t *testing.T) {
	base := &agentpb.FormMemoryRequest{Turns: []*agentpb.ConversationTurn{{Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "hi"}}}
	k1, _ := cliFormationKey("bot-1", base)
	k2, _ := cliFormationKey("bot-1", base)
	if k1 != k2 || !strings.HasPrefix(k1, cliFormationKeyPrefix) {
		t.Fatalf("the same request derived %q then %q", k1, k2)
	}
	anchored := &agentpb.FormMemoryRequest{Turns: base.Turns, ObservedAt: timestamppb.New(time.Unix(1700000000, 0))}
	if k, _ := cliFormationKey("bot-1", anchored); k == k1 {
		t.Error("changing the anchor did not change the key")
	}
	traced := &agentpb.FormMemoryRequest{Turns: []*agentpb.ConversationTurn{{
		Role: agentpb.TurnRole_TURN_ROLE_USER, Content: "hi", Tools: []*agentpb.ToolTrace{{ToolUsed: "lookup"}},
	}}}
	if k, _ := cliFormationKey("bot-1", traced); k == k1 {
		t.Error("changing a tool trace did not change the key")
	}
	if k, _ := cliFormationKey("bot-2", base); k == k1 {
		t.Error("the same conversation in another workspace derived the same key")
	}

	f := newFormFake(t)
	file := writeFile(t, "k.json", twoTurns)
	if _, err := runForm(t, f, "", "bot-1", "--from-file", file, "--formation-key", "mine-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := runForm(t, f, "", "bot-1", "--from-file", file, "--no-formation-key"); err != nil {
		t.Fatal(err)
	}
	sent := f.sent()
	if sent[0].GetFormationKey() != "mine-1" {
		t.Errorf("explicit key = %q, want mine-1", sent[0].GetFormationKey())
	}
	if sent[1].GetFormationKey() != "" {
		t.Errorf("--no-formation-key sent %q", sent[1].GetFormationKey())
	}
	_, err := runForm(t, f, "", "bot-1", "--from-file", file, "--formation-key", "x", "--no-formation-key")
	var ce *cliError
	if !errors.As(err, &ce) || ce.reason != ReasonConflictingFlags {
		t.Fatalf("both key flags = %v, want a conflicting-flags refusal", err)
	}
}

// A --timeout shorter than the formation gives up with CLI_TIMED_OUT and says a
// rerun with the same key is safe.
func TestFormTimeoutSaysARerunIsSafe(t *testing.T) {
	f := newFormFake(t)
	f.delay = 500 * time.Millisecond
	_, err := runForm(t, f, "", "bot-1", "--from-file", writeFile(t, "t.json", twoTurns), "--timeout", "50ms")
	var ce *cliError
	if !errors.As(err, &ce) || ce.reason != ReasonTimedOut {
		t.Fatalf("err = %v, want CLI_TIMED_OUT", err)
	}
	if !strings.Contains(ce.hint, "same formation key") || !strings.Contains(ce.hint, "--timeout") {
		t.Errorf("hint = %q, want the resend advice and the --timeout remedy", ce.hint)
	}
	if !strings.Contains(ce.msg, "still counts toward your formation allowance") {
		t.Errorf("message = %q, want it to say a cancelled formation still counts", ce.msg)
	}
}

// The rendered receipt: a committed formation, and one that stored nothing.
func TestFormReceiptRendering(t *testing.T) {
	committed := &agentpb.FormMemoryResponse{
		CommitTimestamp: timestamppb.New(time.Date(2026, 9, 30, 1, 2, 3, 0, time.UTC)),
		ScopeId:         "bot-1", VectorRows: 1, GraphEdgeRows: 1,
		Candidates: []*agentpb.FormedCandidate{
			{Kind: agentpb.CandidateKind_CANDIDATE_KIND_FACT, Text: "Lives in Osaka", Decision: agentpb.MemoryDecision_MEMORY_DECISION_NEW},
			{Kind: agentpb.CandidateKind_CANDIDATE_KIND_RELATIONSHIP, SourceEntity: "user", RelationshipType: "LIVES_IN", TargetEntity: "Osaka", Decision: agentpb.MemoryDecision_MEMORY_DECISION_NEW},
		},
		CandidatesDropped: 2, CandidateCap: 64,
	}
	out := captureStdout(t, func() { printFormReceipt(committed, "jnh-abc") })
	for _, want := range []string{"Formed and committed at", "Scope bot-1", "vectors", "new", "Lives in Osaka", "user -[LIVES_IN]-> Osaka", "2 candidate(s) were DROPPED past the cap of 64", "Formation key jnh-abc"} {
		if !strings.Contains(out, want) {
			t.Errorf("committed receipt lacks %q:\n%s", want, out)
		}
	}
	nothing := captureStdout(t, func() { printFormReceipt(&agentpb.FormMemoryResponse{ScopeId: "bot-1"}, "") })
	for _, want := range []string{"Stored nothing (this formation still counted toward your formation allowance)", "No formation key was sent"} {
		if !strings.Contains(nothing, want) {
			t.Errorf("stored-nothing receipt lacks %q:\n%s", want, nothing)
		}
	}
	if strings.Contains(nothing, "DECISION") {
		t.Error("an empty receipt printed a candidate table")
	}
	for _, absent := range []string{"Formation units", "WARNING", "Notice"} {
		if strings.Contains(nothing, absent) {
			t.Errorf("empty receipt unexpectedly printed %q:\n%s", absent, nothing)
		}
	}
}

// TestFormReceiptUnitsWarningsAndRedactions verifies formation units,
// summarized-structure warnings, and egress redaction notices appear in table
// receipts (for both form and finished formation) while structured output keeps
// the response verbatim.
func TestFormReceiptUnitsWarningsAndRedactions(t *testing.T) {
	ts := timestamppb.New(time.Date(2026, 9, 30, 1, 2, 3, 0, time.UTC))
	resp := &agentpb.FormMemoryResponse{
		CommitTimestamp: ts,
		ScopeId:         "bot-1",
		VectorRows:      1,
		FormationUnits:  3,
		SummarizedStructures: []*agentpb.SummarizedStructure{
			{TurnIndex: 2, Description: "1 table", SummarizedCount: 1},
		},
		Redactions: []*agentpb.RedactionRecord{
			{TurnIndex: 0, MaskedCount: 2},
		},
	}

	out := captureStdout(t, func() { printFormReceipt(resp, "jnh-abc") })
	for _, want := range []string{
		"Formation units: 3",
		"WARNING:",
		"turn 2: 1 structure(s) summarized (1 table)",
		"memory commit",
		"Notice:",
		"turn 0: 2 masked replacement(s)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("receipt missing %q:\n%s", want, out)
		}
	}

	// Finished async formation receipts render the same sections in table mode.
	resetPresentation(t)
	finOut := captureStdout(t, func() {
		err := printFormation(&agentpb.GetFormationResponse{
			Formation: &agentpb.Formation{
				FormationId: "fmt-1",
				ScopeId:     "bot-1",
				State:       agentpb.FormationState_FORMATION_STATE_FINISHED,
				AcceptedAt:  ts,
				FinishedAt:  ts,
				Receipt:     resp,
			},
		})
		if err != nil {
			t.Fatalf("printFormation: %v", err)
		}
	})
	for _, want := range []string{"Formation units: 3", "turn 2: 1 structure(s) summarized (1 table)", "turn 0: 2 masked replacement(s)"} {
		if !strings.Contains(finOut, want) {
			t.Errorf("finished formation receipt missing %q:\n%s", want, finOut)
		}
	}

	// Structured JSON output preserves the proto fields verbatim without human prose.
	resetPresentation(t)
	pres = presentation{format: FormatJSON}
	jsonOut := captureStdout(t, func() {
		if err := printReceipt(resp, func() { printFormReceipt(resp, "jnh-abc") }); err != nil {
			t.Fatalf("printReceipt: %v", err)
		}
	})
	for _, want := range []string{`"formationUnits"`, `"summarizedStructures"`, `"1 table"`, `"redactions"`, `"maskedCount": 2`} {
		if !strings.Contains(jsonOut, want) {
			t.Errorf("json receipt missing %q:\n%s", want, jsonOut)
		}
	}
	if strings.Contains(jsonOut, "WARNING:") {
		t.Errorf("json receipt leaked table warning:\n%s", jsonOut)
	}
}

// The failures a rerun can recover from carry the resend hint; a plan refusal
// carries the platform's own words and no invented advice.
func TestFormFailureHints(t *testing.T) {
	file := writeFile(t, "t.json", twoTurns)
	for _, tc := range []struct {
		status   int
		wantHint bool
	}{
		{http.StatusGatewayTimeout, true},
		{http.StatusConflict, true},
		{http.StatusTooManyRequests, false},
		{http.StatusBadRequest, false},
	} {
		f := newFormFake(t)
		f.status = tc.status
		f.body = `{"code":8,"message":"Your plan allows 10 memory formations today (resets at the next UTC midnight) and you have used 10. Upgrade your plan, or wait until the allowance resets."}`
		_, err := runForm(t, f, "", "bot-1", "--from-file", file)
		var ae *apiError
		if !errors.As(err, &ae) {
			t.Fatalf("%d: err = %v, want the platform's rejection", tc.status, err)
		}
		if got := strings.Contains(ae.hint, "same formation key"); got != tc.wantHint {
			t.Errorf("%d: resend hint present = %v, want %v (hint %q)", tc.status, got, tc.wantHint, ae.hint)
		}
		if !strings.Contains(ae.Error(), "resets at the next UTC midnight") {
			t.Errorf("%d: the platform's message was not kept: %q", tc.status, ae.Error())
		}
	}
}

// setEndpoint points the CLI at url for one test and returns the restore.
func setEndpoint(t *testing.T, url string) func() {
	t.Helper()
	saved := params.Endpoint
	params.Endpoint = url
	return func() { params.Endpoint = saved }
}

func runFormation(t *testing.T, srvURL string, args ...string) (string, error) {
	t.Helper()
	resetPresentation(t)
	t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
	restore := setEndpoint(t, srvURL)
	defer restore()
	var err error
	out := captureStdout(t, func() {
		cmd := memoryFormationCmd(agentMemoryFamily())
		cmd.SetArgs(args)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err = cmd.Execute()
	})
	return out, err
}

func TestFormAsync(t *testing.T) {
	accepted := timestamppb.New(time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC))
	var mu sync.Mutex
	var gotMethod, gotPath string
	var gotReq agentpb.SubmitFormationRequest
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls++
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = protojsonUnmarshal.Unmarshal(b, &gotReq)
		mu.Unlock()
		writeProto(w, &agentpb.SubmitFormationResponse{
			Formation: &agentpb.Formation{
				FormationId: "fmt-123",
				ScopeId:     "bot-1",
				State:       agentpb.FormationState_FORMATION_STATE_ACCEPTED,
				AcceptedAt:  accepted,
			},
		})
	}))
	t.Cleanup(srv.Close)

	file := writeFile(t, "turns.json", twoTurns)

	t.Run("submit async table output and polling hint", func(t *testing.T) {
		resetPresentation(t)
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		restore := setEndpoint(t, srv.URL)
		defer restore()
		var err error
		out := captureStdout(t, func() {
			cmd := memoryFormCmd(agentMemoryFamily())
			cmd.SetArgs([]string{"bot-1", "--from-file", file, "--async", "--observed-at", "2026-12-19T12:00:00Z", "--formation-key", "k-async"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if err != nil {
			t.Fatalf("async submit: %v", err)
		}
		if gotMethod != http.MethodPost || gotPath != "/v1/agents/bot-1/formations" {
			t.Fatalf("got %s %s, want POST /v1/agents/bot-1/formations", gotMethod, gotPath)
		}
		if gotReq.GetFormationKey() != "k-async" || len(gotReq.GetTurns()) != 2 || gotReq.GetObservedAt() == nil {
			t.Errorf("request = %+v", &gotReq)
		}
		for _, want := range []string{"FORMATION", "fmt-123", "SCOPE", "bot-1", "STATE", "accepted", "ACCEPTED", "2026-12-20T01:02:03Z", "jnh agents memory formation bot-1 fmt-123"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("submit async json verbatim", func(t *testing.T) {
		resetPresentation(t)
		pres = presentation{format: FormatJSON}
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		restore := setEndpoint(t, srv.URL)
		defer restore()
		var err error
		out := captureStdout(t, func() {
			cmd := memoryFormCmd(agentMemoryFamily())
			cmd.SetArgs([]string{"bot-1", "--from-file", file, "--async", "--no-formation-key"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if err != nil {
			t.Fatalf("async json: %v", err)
		}
		for _, want := range []string{`"formation"`, `"formationId": "fmt-123"`, `"FORMATION_STATE_ACCEPTED"`} {
			if !strings.Contains(out, want) {
				t.Errorf("json output missing %q:\n%s", want, out)
			}
		}
		if gotReq.GetFormationKey() != "" {
			t.Errorf("--no-formation-key sent %q", gotReq.GetFormationKey())
		}
	})

	t.Run("async rejects explicit timeout", func(t *testing.T) {
		before := calls
		resetPresentation(t)
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		restore := setEndpoint(t, srv.URL)
		defer restore()
		cmd := memoryFormCmd(agentMemoryFamily())
		cmd.SetArgs([]string{"bot-1", "--from-file", file, "--async", "--timeout", "5m"})
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.Execute()
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonConflictingFlags {
			t.Fatalf("err = %v, want %s", err, ReasonConflictingFlags)
		}
		if calls != before {
			t.Fatal("refused async call sent an HTTP request")
		}
	})

	t.Run("async dry-run prints POST without sending", func(t *testing.T) {
		before := calls
		resetPresentation(t)
		savedDry := params.DryRun
		params.DryRun = true
		t.Cleanup(func() { params.DryRun = savedDry })
		t.Setenv("JENNAH_API_KEY", "jennah_sk_l_test")
		restore := setEndpoint(t, srv.URL)
		defer restore()
		var err error
		out := captureStdout(t, func() {
			cmd := memoryFormCmd(agentMemoryFamily())
			cmd.SetArgs([]string{"bot-1", "--from-file", file, "--async"})
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			err = cmd.Execute()
		})
		if !errors.Is(err, ErrDryRun) {
			t.Fatalf("err = %v, want ErrDryRun", err)
		}
		if calls != before {
			t.Fatal("dry-run sent an HTTP request")
		}
		if !strings.Contains(out, "POST /v1/agents/bot-1/formations") {
			t.Errorf("dry-run output = %q, want POST /v1/agents/bot-1/formations", out)
		}
	})
}

func TestFormationGetAndWait(t *testing.T) {
	accepted := timestamppb.New(time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC))
	finished := timestamppb.New(time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC))

	t.Run("read finished formation renders receipt", func(t *testing.T) {
		var gotPath string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			writeProto(w, &agentpb.GetFormationResponse{
				Formation: &agentpb.Formation{
					FormationId: "fmt-123",
					ScopeId:     "bot-1",
					State:       agentpb.FormationState_FORMATION_STATE_FINISHED,
					AcceptedAt:  accepted,
					FinishedAt:  finished,
					Receipt: &agentpb.FormMemoryResponse{
						CommitTimestamp: finished,
						ScopeId:         "bot-1",
						VectorRows:      2,
					},
				},
			})
		}))
		defer srv.Close()

		out, err := runFormation(t, srv.URL, "bot-1", "fmt-123")
		if err != nil {
			t.Fatalf("get finished: %v", err)
		}
		if gotPath != "/v1/agents/bot-1/formations/fmt-123" {
			t.Errorf("path = %q", gotPath)
		}
		for _, want := range []string{"fmt-123", "finished", "Formed and committed at", "vectors"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("read failed without wait exits 0", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeProto(w, &agentpb.GetFormationResponse{
				Formation: &agentpb.Formation{
					FormationId:    "fmt-456",
					ScopeId:        "bot-1",
					State:          agentpb.FormationState_FORMATION_STATE_FAILED,
					AcceptedAt:     accepted,
					FinishedAt:     finished,
					FailureReason:  "MODEL_UNAVAILABLE",
					FailureMessage: "upstream timed out",
				},
			})
		}))
		defer srv.Close()

		out, err := runFormation(t, srv.URL, "bot-1", "fmt-456")
		if err != nil {
			t.Fatalf("expected exit 0 without --wait, got %v", err)
		}
		for _, want := range []string{"failed", "MODEL_UNAVAILABLE", "upstream timed out"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q:\n%s", want, out)
			}
		}
	})

	t.Run("wait polls until finished", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		states := []agentpb.FormationState{
			agentpb.FormationState_FORMATION_STATE_ACCEPTED,
			agentpb.FormationState_FORMATION_STATE_RUNNING,
			agentpb.FormationState_FORMATION_STATE_FINISHED,
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			st := states[n]
			if n < len(states)-1 {
				n++
			}
			mu.Unlock()
			f := &agentpb.Formation{FormationId: "fmt-789", ScopeId: "bot-1", State: st, AcceptedAt: accepted}
			if st == agentpb.FormationState_FORMATION_STATE_FINISHED {
				f.FinishedAt = finished
				f.Receipt = &agentpb.FormMemoryResponse{CommitTimestamp: finished, ScopeId: "bot-1", VectorRows: 1}
			}
			writeProto(w, &agentpb.GetFormationResponse{Formation: f})
		}))
		defer srv.Close()

		out, err := runFormation(t, srv.URL, "bot-1", "fmt-789", "--wait", "--interval", "5ms", "--wait-timeout", "2s")
		if err != nil {
			t.Fatalf("wait finished: %v", err)
		}
		if !strings.Contains(out, "finished") || !strings.Contains(out, "Formed and committed at") {
			t.Errorf("output = %s", out)
		}
	})

	t.Run("wait fails non-zero when formation fails", func(t *testing.T) {
		var mu sync.Mutex
		n := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			n++
			cur := n
			mu.Unlock()
			f := &agentpb.Formation{FormationId: "fmt-456", ScopeId: "bot-1", AcceptedAt: accepted}
			if cur == 1 {
				f.State = agentpb.FormationState_FORMATION_STATE_RUNNING
			} else {
				f.State = agentpb.FormationState_FORMATION_STATE_FAILED
				f.FinishedAt = finished
				f.FailureReason = "AUTH_REVOKED"
				f.FailureMessage = "key revoked"
			}
			writeProto(w, &agentpb.GetFormationResponse{Formation: f})
		}))
		defer srv.Close()

		out, err := runFormation(t, srv.URL, "bot-1", "fmt-456", "--wait", "--interval", "5ms", "--wait-timeout", "2s")
		if err == nil {
			t.Fatal("expected non-zero error on FAILED with --wait")
		}
		for _, want := range []string{"AUTH_REVOKED", "key revoked"} {
			if !strings.Contains(out, want) || !strings.Contains(err.Error(), want) {
				t.Errorf("missing %q in out=%q or err=%q", want, out, err.Error())
			}
		}
	})

	t.Run("wait times out", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeProto(w, &agentpb.GetFormationResponse{
				Formation: &agentpb.Formation{
					FormationId: "fmt-slow",
					ScopeId:     "bot-1",
					State:       agentpb.FormationState_FORMATION_STATE_RUNNING,
					AcceptedAt:  accepted,
				},
			})
		}))
		defer srv.Close()

		_, err := runFormation(t, srv.URL, "bot-1", "fmt-slow", "--wait", "--interval", "5ms", "--wait-timeout", "35ms")
		var ce *cliError
		if !errors.As(err, &ce) || ce.Reason() != ReasonTimedOut {
			t.Fatalf("err = %v, want %s", err, ReasonTimedOut)
		}
	})

	t.Run("wait returns 404 immediately", func(t *testing.T) {
		var calls int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":5,"message":"formation not found"}`)
		}))
		defer srv.Close()

		_, err := runFormation(t, srv.URL, "bot-1", "missing", "--wait", "--interval", "5ms", "--wait-timeout", "1s")
		if err == nil {
			t.Fatal("expected error on 404")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (404 should not loop)", calls)
		}
	})
}
