package wiresmoke

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Outcome is what became of one case. There are three of them, not two: a run
// with legitimate skips (a region with no embedding endpoint, a single-region
// deployment, an unbound marketplace account) must never be readable as full
// coverage.
type Outcome string

const (
	OutcomePass Outcome = "PASS"
	OutcomeFail Outcome = "FAIL"
	OutcomeSkip Outcome = "SKIP"
)

// Result is one case's outcome.
type Result struct {
	ID       string
	Category Category
	Covers   []string
	Outcome  Outcome

	// Reason is the skip reason for a SKIP and the failure message for a FAIL, and
	// empty for a PASS.
	Reason string

	Duration time.Duration
}

// Summary is what a run amounted to.
type Summary struct {
	// Categories is the categories the run was asked for, in the order it ran them.
	Categories []Category

	// RunID is the prefix every resource the run created is named under, so an
	// operator reading a failure knows what to look for.
	RunID string

	// Endpoint is the deployment the run was pointed at. In the machine-readable
	// result it is what tells two otherwise identical reports apart.
	Endpoint string

	Results []Result
	Passed  int
	Failed  int
	Skipped int

	// Leftovers names what the run created and could not remove. A case is not
	// failed by its cleanup: the assertion held. But a resource left behind on a
	// live database has to be named, with enough of the error to act on.
	Leftovers []string
}

// Run executes the cases of the named categories against the deployment cfg
// points at, and reports what happened. It returns an error only when the run
// could not be attempted at all; a failing case is reported through the summary,
// which is what decides the process's exit status.
func Run(ctx context.Context, cfg Config, categories []Category) (*Summary, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("--token is required (a JWT access token or a jennah_sk_ API key for an entitled enterprise)")
	}
	env := NewEnv(cfg)
	summary := &Summary{Categories: categories, RunID: env.RunID, Endpoint: env.Client.Endpoint()}

	hasMemory := false
	for _, c := range categories {
		if c == CategoryMemory {
			hasMemory = true
			break
		}
	}
	if hasMemory {
		Printf("wire-smoke: endpoint=%s region=%q run=%s semantic=%s\n",
			env.Client.Endpoint(), cfg.Region, env.RunID, cfg.SemanticMode())
	} else {
		Printf("wire-smoke: endpoint=%s run=%s\n", env.Client.Endpoint(), env.RunID)
	}

	// Cleanup for the fixtures the cases of a category share outlives every case,
	// so it is drained once at the end, and it is drained even when a case failed
	// part-way through: a case that dies after creating a resource must not leave
	// it behind. The deferred call is the backstop for a panic; drain empties the
	// stack, so the ordinary path below drains it before the summary is printed
	// and anything left behind can be named there.
	defer func() {
		summary.Leftovers = append(summary.Leftovers, drain(env, &env.runCleanups)...)
	}()

	for _, category := range categories {
		cases := Cases(category)
		if len(cases) == 0 {
			continue
		}
		Printf("\n== %s (%d cases) ==\n", category, len(cases))
		for _, c := range cases {
			res, leftovers := runCase(ctx, env, c)
			summary.add(res)
			summary.Leftovers = append(summary.Leftovers, leftovers...)
		}
	}
	summary.Leftovers = append(summary.Leftovers, drain(env, &env.runCleanups)...)

	summary.print()
	return summary, nil
}

// runCase evaluates one case's precondition, then its body, and drains the
// cleanup the body registered whichever way it went. It returns the case's result
// and whatever its cleanup could not remove.
func runCase(ctx context.Context, env *Env, c Case) (Result, []string) {
	res := Result{ID: c.ID, Category: c.Category, Covers: c.Covers}

	// The precondition runs BEFORE the body, and the body cannot skip itself. See
	// Case.Precondition for why that separation is the point.
	if c.Precondition != nil {
		if skip, reason := c.Precondition(ctx, env); skip {
			res.Outcome, res.Reason = OutcomeSkip, reason
			Note(fmt.Sprintf("SKIP %s: %s", c.ID, reason))
			return res, nil
		}
	}

	title := c.Title
	if title == "" {
		title = c.ID
	}
	Step(fmt.Sprintf("[%s] %s", c.ID, title))

	env.caseCleanups = nil
	start := time.Now()
	err := c.Run(ctx, env)
	res.Duration = time.Since(start)
	leftovers := drain(env, &env.caseCleanups)

	if err != nil {
		res.Outcome, res.Reason = OutcomeFail, err.Error()
		Printf("  ✗ FAIL %s: %v\n", c.ID, err)
		return res, leftovers
	}
	res.Outcome = OutcomePass
	return res, leftovers
}

// drain runs a cleanup stack in reverse registration order and empties it,
// returning what it could not remove. Under --keep, cleanup that is not marked
// always is named rather than run.
func drain(env *Env, stack *[]cleanup) []string {
	pending := *stack
	*stack = nil
	var leftovers []string
	for i := len(pending) - 1; i >= 0; i-- {
		cl := pending[i]
		if env.Cfg.Keep && !cl.always {
			Note("--keep set: " + cl.desc + " left in place")
			leftovers = append(leftovers, cl.desc+" (--keep)")
			continue
		}
		// A fresh context: the run's may already be cancelled, and cleanup that
		// skipped itself because the run was interrupted is how resources are left
		// behind. Its bound is the longest a single cleanup call can legitimately
		// take rather than the ordinary request bound: dropping a dataset issues DDL,
		// and a cleanup cut short by its own deadline leaves exactly the resource it
		// was there to remove.
		cctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		switch err := cl.fn(cctx); {
		case errors.Is(err, ErrAlreadyGone):
			// A case removed it, and said so in its own output. Nothing to report.
		case err != nil:
			Warn(fmt.Sprintf("cleanup of %s failed (LEFT BEHIND, remove it): %v", cl.desc, err))
			leftovers = append(leftovers, fmt.Sprintf("%s: %v", cl.desc, err))
		default:
			Note("cleanup: removed " + cl.desc)
		}
		cancel()
	}
	return leftovers
}

func (s *Summary) add(r Result) {
	s.Results = append(s.Results, r)
	switch r.Outcome {
	case OutcomePass:
		s.Passed++
	case OutcomeFail:
		s.Failed++
	case OutcomeSkip:
		s.Skipped++
	}
}

// print writes the summary: the three counts separately, and every skipped case
// named with its reason, so a partial run cannot read as a clean pass.
func (s *Summary) print() {
	Printf("\nwire-smoke summary: %d passed, %d failed, %d skipped (run=%s)\n",
		s.Passed, s.Failed, s.Skipped, s.RunID)

	if s.Skipped > 0 {
		Printf("  skipped:\n")
		for _, r := range s.Results {
			if r.Outcome == OutcomeSkip {
				Printf("    - %s: %s\n", r.ID, r.Reason)
			}
		}
	}
	if len(s.Leftovers) > 0 {
		Printf("  left behind (remove these):\n")
		for _, l := range s.Leftovers {
			Printf("    - %s\n", l)
		}
	}
	if s.Failed > 0 {
		Printf("  failed:\n")
		for _, r := range s.Results {
			if r.Outcome == OutcomeFail {
				Printf("    - %s (%s): %s\n", r.ID, joinCovers(r.Covers), r.Reason)
			}
		}
		Printf("\nwire-smoke: FAIL\n")
		return
	}
	switch {
	case s.Passed == 0:
		Printf("\nwire-smoke: NOTHING RAN — every case was skipped, so this run proves nothing.\n")
	case s.Skipped > 0:
		Printf("\nwire-smoke: PASS with %d skipped — the skipped cases are NOT covered by this run.\n", s.Skipped)
	default:
		Printf("\nwire-smoke: PASS\n")
	}
}

func joinCovers(covers []string) string {
	if len(covers) == 0 {
		return "no RPC claimed"
	}
	return strings.Join(covers, ", ")
}
