package wiresmoke

import (
	"fmt"
	"io"
	"os"
	"sort"
)

// The progress vocabulary, kept glyph-for-glyph identical to what the single
// wire-smoke command printed before it was split: a run's output is the artifact
// an operator reads after a rollout, and the refactor that produced this package
// is verified by diffing that output against the command it replaced.
//
//	→ a step starting
//	  ✓ something held
//	  - a note (a skip, a cleanup, an auto-picked value)
//	  ! a warning (cleanup that did not manage it)

// progress is where the human-readable run log goes.
//
// It is a variable rather than stdout directly because of --output json: the
// machine-readable object has to be the ONLY thing on stdout, or a parser has to
// separate the two streams itself. In json mode the log moves to stderr rather
// than being discarded, so an automated run that fails still has the narrative
// beside the object that says which case it was.
var progress io.Writer = os.Stdout

// SetProgressWriter redirects the run log. Called before a run starts, never
// during one.
func SetProgressWriter(w io.Writer) { progress = w }

// defaultProgressWriter is where the log goes unless something moved it. Named so
// a caller that moved it can put it back.
func defaultProgressWriter() io.Writer { return os.Stdout }

// Printf writes to the run log, for the per-case detail lines that are not one of
// the four vocabulary shapes below.
func Printf(format string, a ...any) { fmt.Fprintf(progress, format, a...) }

// Step announces work starting.
func Step(s string) { fmt.Fprintf(progress, "→ %s\n", s) }

// OK reports that something held.
func OK(s string) { fmt.Fprintf(progress, "  ✓ %s\n", s) }

// Note reports something an operator should read but that decides nothing.
func Note(s string) { fmt.Fprintf(progress, "  - %s\n", s) }

// Warn reports something that went wrong beside the assertion under test, most
// often cleanup that did not manage it.
func Warn(s string) { fmt.Fprintf(progress, "  ! %s\n", s) }

// Fail wraps an operation's error as the case's failure message.
func Fail(op string, err error) error {
	return fmt.Errorf("FAIL: %s: %w", op, err)
}

// keysOfSet renders a set for a failure message, so a FAIL line says what came
// back rather than only what did not.
func keysOfSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// contains reports whether ids holds id.
func contains(ids []string, id string) bool {
	for _, got := range ids {
		if got == id {
			return true
		}
	}
	return false
}
