package wiresmoke

// The runner's own contract, checked without a deployment.
//
// Every other test of this suite is a case that talks to a live platform. These
// four are about the harness that runs them, and they are worth having separately
// because each one guards a property whose failure is INVISIBLE in a green run: a
// failing case that did not set the exit status, a skipped case that did, cleanup
// that was skipped after a failure, and a body that ran despite an unmet
// precondition. A suite that got any of these wrong would keep reporting results,
// and the results would be wrong in the direction of looking fine.

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// quiet sends the run log nowhere for the duration of a test. The runner writes
// progress as it goes, and a unit test's output is not the place for it.
func quiet(t *testing.T) {
	t.Helper()
	SetProgressWriter(io.Discard)
	t.Cleanup(func() { SetProgressWriter(defaultProgressWriter()) })
}

// testEnv is an environment with no credential and no deployment behind it. The
// cases below never issue a request, so the client is never used.
func testEnv() *Env { return NewEnv(Config{Endpoint: "http://127.0.0.1:0", Token: "test"}) }

func TestFailingCaseSetsANonZeroExitStatus(t *testing.T) {
	quiet(t)
	env := testEnv()
	summary := &Summary{}

	res, _ := runCase(context.Background(), env, Case{
		ID:       "failing",
		Category: CategoryMemory,
		Run:      func(context.Context, *Env) error { return errors.New("FAIL: the platform did something else") },
	})
	summary.add(res)

	if res.Outcome != OutcomeFail {
		t.Errorf("outcome is %s, want FAIL", res.Outcome)
	}
	if !strings.Contains(res.Reason, "something else") {
		t.Errorf("the failure message is %q, and does not carry what the case said", res.Reason)
	}
	if summary.Failed != 1 || summary.Passed != 0 {
		t.Errorf("counts are passed=%d failed=%d, want 0 and 1", summary.Passed, summary.Failed)
	}
	if got := summary.ExitCode(); got == 0 {
		t.Error("a run with a failed case exits 0, so an automated run reads a FAIL as a success")
	}
}

func TestSkippedCaseDoesNotSetAnExitStatus(t *testing.T) {
	quiet(t)
	env := testEnv()
	summary := &Summary{}

	res, _ := runCase(context.Background(), env, Case{
		ID:           "skipped",
		Category:     CategoryMemory,
		Precondition: func(context.Context, *Env) (bool, string) { return true, "requires something absent" },
		Run:          func(context.Context, *Env) error { return errors.New("must never run") },
	})
	summary.add(res)

	if res.Outcome != OutcomeSkip {
		t.Fatalf("outcome is %s, want SKIP", res.Outcome)
	}
	if res.Reason != "requires something absent" {
		t.Errorf("the skip reason is %q, and a skip without its reason is indistinguishable from a pass "+
			"in the summary", res.Reason)
	}
	if summary.Skipped != 1 || summary.Failed != 0 {
		t.Errorf("counts are failed=%d skipped=%d, want 0 and 1", summary.Failed, summary.Skipped)
	}
	if got := summary.ExitCode(); got != 0 {
		t.Errorf("a run whose only case skipped exits %d; an unmet precondition is not a failure", got)
	}
}

func TestPreconditionUnmetNeverInvokesTheBody(t *testing.T) {
	quiet(t)
	ran := false
	res, _ := runCase(context.Background(), testEnv(), Case{
		ID:           "not-invoked",
		Category:     CategoryMemory,
		Precondition: func(context.Context, *Env) (bool, string) { return true, "unmet" },
		Run: func(context.Context, *Env) error {
			ran = true
			return nil
		},
	})
	if ran {
		// The whole reason a body cannot skip itself: a precondition that ran the body
		// anyway would let a case reach its assertions in a deployment it was told not
		// to run in, and report whatever it found there.
		t.Error("the body ran despite an unmet precondition")
	}
	if res.Outcome != OutcomeSkip {
		t.Errorf("outcome is %s, want SKIP", res.Outcome)
	}
	if res.Duration != 0 {
		t.Errorf("a skipped case reports a duration of %s; it did nothing to spend time on", res.Duration)
	}
}

func TestCleanupRunsAfterAMidCaseFailure(t *testing.T) {
	quiet(t)
	env := testEnv()
	removed := []string{}

	res, leftovers := runCase(context.Background(), env, Case{
		ID:       "fails-after-creating",
		Category: CategoryMemory,
		Run: func(ctx context.Context, e *Env) error {
			e.Defer("first", func(context.Context) error {
				removed = append(removed, "first")
				return nil
			})
			e.Defer("second", func(context.Context) error {
				removed = append(removed, "second")
				return nil
			})
			return errors.New("FAIL: gave up half way")
		},
	})

	if res.Outcome != OutcomeFail {
		t.Fatalf("outcome is %s, want FAIL", res.Outcome)
	}
	// Reverse registration order: a resource created second may depend on the one
	// created first, so it is removed first.
	if len(removed) != 2 || removed[0] != "second" || removed[1] != "first" {
		t.Errorf("cleanup ran %v, want [second first]: a case that dies after creating resources must not "+
			"leave them behind, and it must unwind in reverse", removed)
	}
	if len(leftovers) != 0 {
		t.Errorf("cleanup that succeeded reported leftovers %v", leftovers)
	}
}

func TestCleanupThatCannotRemoveIsReportedAsALeftover(t *testing.T) {
	quiet(t)
	env := testEnv()

	res, leftovers := runCase(context.Background(), env, Case{
		ID:       "cleanup-fails",
		Category: CategoryMemory,
		Run: func(ctx context.Context, e *Env) error {
			e.Defer("a thing", func(context.Context) error { return errors.New("the platform refused") })
			e.Defer("a thing a case already removed", func(context.Context) error { return ErrAlreadyGone })
			return nil
		},
	})

	// The assertion held, so the case PASSED. Cleanup is reported, never conflated
	// with the result: a leftover is untidy, and a failed assertion is a defect.
	if res.Outcome != OutcomePass {
		t.Errorf("outcome is %s; a case whose cleanup failed still passed its assertions", res.Outcome)
	}
	if len(leftovers) != 1 {
		t.Fatalf("leftovers are %v, want exactly the one that could not be removed", leftovers)
	}
	if !strings.Contains(leftovers[0], "a thing") || !strings.Contains(leftovers[0], "refused") {
		t.Errorf("the leftover reads %q, and does not name both the resource and why it is still there", leftovers[0])
	}
	// ErrAlreadyGone is neither a removal nor a leftover, so it must not appear.
	for _, l := range leftovers {
		if strings.Contains(l, "already removed") {
			t.Errorf("a cleanup whose resource a case had already removed was reported as a leftover: %q", l)
		}
	}
}

func TestSummaryExitCodeIsFailuresOnly(t *testing.T) {
	for _, tc := range []struct {
		name    string
		summary Summary
		want    int
	}{
		{"nothing ran", Summary{}, 0},
		{"all passed", Summary{Passed: 3}, 0},
		{"passed with skips", Summary{Passed: 2, Skipped: 5}, 0},
		{"only skips", Summary{Skipped: 5}, 0},
		{"one failure", Summary{Passed: 9, Failed: 1}, 1},
		{"failure with skips", Summary{Failed: 1, Skipped: 2}, 1},
		// A leftover is reported, not failed: the resource is untidy and the
		// assertion held.
		{"leftovers only", Summary{Passed: 1, Leftovers: []string{"a dataset"}}, 0},
	} {
		if got := tc.summary.ExitCode(); got != tc.want {
			t.Errorf("%s: exit code %d, want %d", tc.name, got, tc.want)
		}
	}
}
