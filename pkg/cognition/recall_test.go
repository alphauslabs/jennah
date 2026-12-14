package cognition

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// nFacts is an extraction answer carrying facts "fact 0" .. "fact n-1", and the
// reconcile answer that calls every one of them new.
func nFacts(n int) (extract, reconcile string) {
	facts := make([]string, n)
	decisions := make([]string, n)
	for i := range facts {
		facts[i] = `{"text":"fact ` + itoa(i) + `"}`
		decisions[i] = `{"candidate":"c` + itoa(i) + `","decision":"new"}`
	}
	return `{"facts":[` + strings.Join(facts, ",") + `],"relationships":[]}`,
		`{"decisions":[` + strings.Join(decisions, ",") + `]}`
}

// factIndex reads i back out of a recall query for "fact i". It runs on recall's
// goroutines, so it reports with Errorf (Fatalf may only be called from the test's
// own goroutine) and returns -1.
func factIndex(t *testing.T, in *agentpb.QueryMemoryRequest) int {
	t.Helper()
	s := strings.TrimPrefix(in.GetSemantic().GetQueryText(), "fact ")
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			t.Errorf("recall query text %q is not a test fact", in.GetSemantic().GetQueryText())
			return -1
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// Recall overlaps its queries, and never has more than the bound in flight. The
// fake holds every query until either the bound's worth are in flight or every
// query has started, so a serial recall shows up as a peak of 1 (after the fallback
// deadline) and an unbounded one as a peak above the bound.
func TestRecallRunsConcurrentlyUnderTheBound(t *testing.T) {
	const n = 20
	if n <= recallConcurrency {
		t.Fatalf("test needs more candidates (%d) than the bound (%d)", n, recallConcurrency)
	}
	ex, rec := nFacts(n)
	h := newHarness(t, ex, rec)

	var mu sync.Mutex
	inflight, peak, started := 0, 0, 0
	h.query = func(context.Context, *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
		mu.Lock()
		inflight++
		started++
		peak = max(peak, inflight)
		mu.Unlock()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			open := inflight >= recallConcurrency || started == n
			mu.Unlock()
			if open {
				break
			}
			time.Sleep(time.Millisecond)
		}
		mu.Lock()
		inflight--
		mu.Unlock()
		return &agentpb.QueryMemoryResponse{}, nil
	}

	form(t, h, turns("hello"))
	if peak <= 1 {
		t.Errorf("peak in-flight recall queries = %d, want more than 1: recall is still serial", peak)
	}
	if peak > recallConcurrency {
		t.Errorf("peak in-flight recall queries = %d, want at most the bound %d", peak, recallConcurrency)
	}
	if got := len(h.queries); got != n {
		t.Errorf("%d candidates issued %d recall queries, want exactly one each", n, got)
	}
}

// What reconciliation is shown does not depend on completion order. Two formations
// of the same conversation, one whose queries return in candidate order and one
// whose queries return in REVERSE, must render the same reconcile prompt, with
// references numbered in candidate order.
func TestRecallReferencesFollowCandidateOrderNotCompletionOrder(t *testing.T) {
	const n = 6 // under the bound, so every query is in flight together
	observed := timestamppb.New(time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC))

	run := func(delay func(i int) time.Duration) string {
		ex, rec := nFacts(n)
		h := newHarness(t, ex, rec)
		h.query = func(_ context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
			i := factIndex(t, in)
			time.Sleep(delay(i))
			return &agentpb.QueryMemoryResponse{Semantic: &agentpb.SemanticResult{Matches: []*agentpb.SemanticMatch{
				{ChunkId: "k" + itoa(i) + "a", RawContent: "memory A for fact " + itoa(i)},
				{ChunkId: "k" + itoa(i) + "b", RawContent: "memory B for fact " + itoa(i)},
			}}}, nil
		}
		if _, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{
			Turns: turns("hello"), ObservedAt: observed,
		}); err != nil {
			t.Fatalf("Form: %v", err)
		}
		if len(h.model.prompts) != 2 {
			t.Fatalf("got %d model calls, want extract and reconcile", len(h.model.prompts))
		}
		return h.model.prompts[1]
	}

	inOrder := run(func(i int) time.Duration { return time.Duration(i) * 5 * time.Millisecond })
	reversed := run(func(i int) time.Duration { return time.Duration(n-i) * 5 * time.Millisecond })
	if inOrder != reversed {
		t.Errorf("reconcile prompt depends on completion order.\nin order:\n%s\nreversed:\n%s", inOrder, reversed)
	}
	for i := 0; i < n; i++ {
		for j, which := range []string{"A", "B"} {
			want := "    m" + itoa(2*i+j) + " [valid since not recorded]: memory " + which + " for fact " + itoa(i) + "\n"
			if !strings.Contains(reversed, want) {
				t.Errorf("reconcile prompt lacks %q: references are not assigned in candidate order", want)
			}
		}
	}
}

// One failed recall query fails the formation before reconciliation, commits
// nothing, and names the candidate whose query failed rather than one of the
// queries cancelled because of it.
func TestRecallFailureFailsTheFormation(t *testing.T) {
	const n = 6
	ex, rec := nFacts(n)
	h := newHarness(t, ex, rec)
	boom := errors.New("scan failed")
	h.query = func(ctx context.Context, in *agentpb.QueryMemoryRequest) (*agentpb.QueryMemoryResponse, error) {
		if factIndex(t, in) == 3 {
			return nil, boom
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
			return &agentpb.QueryMemoryResponse{}, nil
		}
	}

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("hello")})
	if !errors.Is(err, boom) {
		t.Fatalf("Form error = %v, want the failing query's own error", err)
	}
	if !strings.Contains(err.Error(), "recall for candidate c3") {
		t.Errorf("error %q does not name the failing candidate c3", err)
	}
	if got := h.model.calls.Load(); got != 1 {
		t.Errorf("model called %d times, want 1 (extract only; no reconciliation on a partial recall)", got)
	}
	if len(h.commits) != 0 {
		t.Errorf("a failed recall still committed %d time(s)", len(h.commits))
	}
}
