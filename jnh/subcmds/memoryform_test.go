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

// Formation exists only on the agent route, so only the agent family has it.
func TestFormIsAgentOnly(t *testing.T) {
	has := func(fam memoryFamily) bool {
		for _, c := range memoryCmd(fam).Commands() {
			if c.Name() == "form" {
				return true
			}
		}
		return false
	}
	if !has(agentMemoryFamily()) {
		t.Error("jnh agents memory has no form command")
	}
	if has(scopeMemoryFamily()) {
		t.Error("jnh scopes memory has a form command, but the platform has no scope formation route")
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
