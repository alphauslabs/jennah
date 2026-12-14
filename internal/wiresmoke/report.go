package wiresmoke

// The machine-readable result.
//
// Verification that runs after a rollout is read by a machine first and a person
// second. An exit status alone cannot say WHICH case regressed, and requiring
// someone to open the log to find out means nobody does.
//
// This is the harness's own object rather than anything borrowed from `jnh`. That
// CLI's output package carries table rendering and diff-stability rules because it
// is a product surface people read; this is one object a script parses, and it
// owes nothing to those rules.

import (
	"encoding/json"
	"fmt"
	"io"
)

// jsonReport is the shape written by WriteJSON. It is a separate type from Summary
// on purpose: the field names and their spelling are a contract with whatever
// parses them, and deriving them from struct tags on Summary would make renaming an
// internal field a breaking change to that contract without anyone noticing.
type jsonReport struct {
	RunID      string     `json:"run_id"`
	Endpoint   string     `json:"endpoint"`
	Categories []string   `json:"categories"`
	Passed     int        `json:"passed"`
	Failed     int        `json:"failed"`
	Skipped    int        `json:"skipped"`
	ExitCode   int        `json:"exit_code"`
	Cases      []jsonCase `json:"cases"`
	Leftovers  []string   `json:"leftovers"`
}

type jsonCase struct {
	ID       string `json:"id"`
	Category string `json:"category"`

	// Covers is the fully qualified RPCs the case drives. It is in the object
	// because the first question asked of a failure is what stopped working, and the
	// case id alone does not answer it.
	Covers []string `json:"covers"`

	// Outcome is PASS, FAIL or SKIP. Three values, never two: a run with legitimate
	// skips must not be parseable as full coverage.
	Outcome string `json:"outcome"`

	// Reason is the skip reason for a SKIP and the failure message for a FAIL, and
	// empty for a PASS.
	Reason string `json:"reason"`

	// DurationMs is milliseconds. A number rather than a Go duration string, so a
	// consumer can compare it without parsing.
	DurationMs int64 `json:"duration_ms"`
}

// ExitCode is the process status this run deserves: non-zero if and only if at
// least one case FAILED. A skipped case never affects it, and neither does a
// leftover: cleanup that could not remove something is reported, but the assertion
// under test still held.
//
// It lives here rather than in the command so the rule is stated once, next to the
// counts it reads, and can be asserted by a test without starting a process.
func (s *Summary) ExitCode() int {
	if s.Failed > 0 {
		return 1
	}
	return 0
}

// WriteJSON writes the run's machine-readable result.
//
// Leftovers and cases are always arrays, never null, so a consumer can iterate
// without a nil check. That is the one piece of JSON hygiene worth spending a line
// on here: everything else in the object is a scalar.
func (s *Summary) WriteJSON(w io.Writer) error {
	report := jsonReport{
		RunID:      s.RunID,
		Endpoint:   s.Endpoint,
		Categories: []string{},
		Passed:     s.Passed,
		Failed:     s.Failed,
		Skipped:    s.Skipped,
		ExitCode:   s.ExitCode(),
		Cases:      []jsonCase{},
		Leftovers:  []string{},
	}
	for _, c := range s.Categories {
		report.Categories = append(report.Categories, string(c))
	}
	for _, r := range s.Results {
		covers := r.Covers
		if covers == nil {
			covers = []string{}
		}
		report.Cases = append(report.Cases, jsonCase{
			ID:         r.ID,
			Category:   string(r.Category),
			Covers:     covers,
			Outcome:    string(r.Outcome),
			Reason:     r.Reason,
			DurationMs: r.Duration.Milliseconds(),
		})
	}
	report.Leftovers = append(report.Leftovers, s.Leftovers...)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return fmt.Errorf("write the json result: %w", err)
	}
	return nil
}
