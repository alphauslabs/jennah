package cognition

import (
	"context"
	"errors"
	"testing"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// add-free-cost-bounds, design D1: a formation's output allowance bounds each call
// at what remains of it, so a formation in flight cannot spend past the budget.

const oneFactThenNew = `{"facts":[{"text":"the user lives in Osaka"}],"relationships":[]}`

// Allowance 6,000 and an extraction that reports 4,000: reconciliation is made with
// a bound of 2,000, and stopping there fails the formation as an output-bound stop
// that writes nothing.
func TestOutputAllowanceClampsTheSecondCall(t *testing.T) {
	h := newHarness(t, oneFactThenNew, `{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	h.f.Endpoint.MaxOutputTokens = 32768
	h.f.Limits.MaxOutputTokens = 6000
	h.model.tokens = [][2]int{{1000, 4000}, {1000, 2000}}
	h.model.errs = []error{nil, ErrOutputBound}

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I live in Osaka")})
	if !errors.Is(err, ErrOutputBound) {
		t.Fatalf("Form = %v, want ErrOutputBound", err)
	}
	if got := h.model.bounds; len(got) != 2 || got[0] != 6000 || got[1] != 2000 {
		t.Fatalf("call bounds = %v, want [6000 2000] (each the lower of 32768 and what remains)", got)
	}
	if h.f.OutputBound() != 2000 {
		t.Fatalf("OutputBound() = %d, want 2000, the bound the failing call was made under", h.f.OutputBound())
	}
	if len(h.commits) != 0 {
		t.Fatal("a formation stopped at its output allowance wrote memory")
	}
}

// With plenty of allowance the endpoint's own bound applies to both calls.
func TestOutputAllowanceAboveTheEndpointBoundChangesNothing(t *testing.T) {
	h := newHarness(t, oneFactThenNew, `{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	h.f.Endpoint.MaxOutputTokens = 32768
	h.f.Limits.MaxOutputTokens = 50000
	h.model.tokens = [][2]int{{1000, 1500}, {1000, 200}}

	form(t, h, turns("I live in Osaka"))
	if got := h.model.bounds; len(got) != 2 || got[0] != 32768 || got[1] != 32768 {
		t.Fatalf("call bounds = %v, want [32768 32768]", got)
	}
}

// No allowance means the endpoint's bound, exactly as before.
func TestNoOutputAllowanceKeepsTheEndpointBound(t *testing.T) {
	h := newHarness(t, oneFactThenNew, `{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	h.f.Endpoint.MaxOutputTokens = 65536
	form(t, h, turns("I live in Osaka"))
	if got := h.model.bounds; len(got) != 2 || got[0] != 65536 || got[1] != 65536 {
		t.Fatalf("call bounds = %v, want [65536 65536]", got)
	}
}

// An allowance spent exactly by the first call leaves nothing: the second call is
// not made, and the formation fails as an output-bound stop.
func TestSpentOutputAllowanceMakesNoFurtherCall(t *testing.T) {
	h := newHarness(t, oneFactThenNew, `{"decisions":[{"candidate":"c0","decision":"new"}]}`)
	h.f.Limits.MaxOutputTokens = 4000
	h.model.tokens = [][2]int{{1000, 4000}}

	_, err := h.f.Form(context.Background(), "agent-1", &agentpb.FormMemoryRequest{Turns: turns("I live in Osaka")})
	if !errors.Is(err, ErrOutputBound) {
		t.Fatalf("Form = %v, want ErrOutputBound", err)
	}
	if got := h.model.calls.Load(); got != 1 {
		t.Fatalf("model calls = %d, want 1 (nothing remained for the second)", got)
	}
	if u := h.f.Usage(); u.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1: a call not made is not an attempt", u.Attempts)
	}
}
