package services

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Where a REACH refusal is built, and where it deliberately is not.
//
// The requirement is that a caller denied for reach cannot tell their refusal from the
// not-found an unknown identifier receives, because the difference answers "is this
// identifier real?" for free, and on the subject namespace an identifier is a person.
// One leaking site is a leaking platform: a caller meets whichever enforcement point
// answers first, so this scans the sources rather than trusting that the three sites
// known at the time stayed the only three.
//
// It reads source instead of exercising handlers because what is being pinned is which
// CODE PATH builds which refusal. A behavioral test would need a live store per path
// and would still pass if a fourth path were added tomorrow.

func packageSources(t *testing.T) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("reading the package directory: %v", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Clean(n))
		if err != nil {
			t.Fatalf("reading %s: %v", n, err)
		}
		out[n] = string(b)
	}
	if len(out) == 0 {
		t.Fatal("no sources found; the guarantee would be vacuous")
	}
	return out
}

// TestEveryAdmissionRefusesAsNotFound pins the sites that decide reach over a NAMED
// resource. authz.Admit is the decision, so every call of it is a place the refusal
// could leak, and the window after each call must build the not-found.
func TestEveryAdmissionRefusesAsNotFound(t *testing.T) {
	const window = 24 // lines: enough to cover the error branch under any call
	sites := 0
	for name, src := range packageSources(t) {
		lines := strings.Split(src, "\n")
		for i, ln := range lines {
			if !strings.Contains(ln, "authz.Admit(") {
				continue
			}
			sites++
			end := i + window
			if end > len(lines) {
				end = len(lines)
			}
			branch := strings.Join(lines[i:end], "\n")
			if !strings.Contains(branch, "scopeNotFound(") && !strings.Contains(branch, "authz.ReachRefusal(") {
				t.Errorf("%s:%d: an admission whose refusal does not go through scopeNotFound or "+
					"authz.ReachRefusal; a reach denial answered any other way tells the caller the "+
					"resource exists", name, i+1)
			}
			// A PermissionDenied may still appear, for the misconfigured-chain case only.
			// That one is not a reach outcome: nothing was decided about existence, so
			// dressing it as an absence would hide a broken deployment behind a plausible
			// answer.
			for _, bl := range strings.Split(branch, "\n") {
				if strings.Contains(bl, "codes.PermissionDenied") && !strings.Contains(bl, `"not permitted"`) {
					t.Errorf("%s:%d: a PermissionDenied under an admission that is not the "+
						"misconfigured-chain case: %s", name, i+1, strings.TrimSpace(bl))
				}
			}
		}
	}
	if sites == 0 {
		t.Fatal("no admission site found; the guarantee is vacuous")
	}
	t.Logf("%d admission site(s) refuse as not-found", sites)
}

// TestCreationReachRefusalsStayPermissionDenied is the other half, and it matters as
// much: the collapse above is only safe because creation verbs are exempt, and a
// well-meaning sweep of "all these should be not-found now" would break exactly the
// refusal a caller acts on to learn a grant is missing.
//
// A create's reach check is a pure selector match with no existence lookup
// (canReachAgent, visibleIn), so it answers identically whether the identifier is taken
// or free. That is why it discloses nothing and must NOT be converted.
func TestCreationReachRefusalsStayPermissionDenied(t *testing.T) {
	// file -> the create-path refusal that must remain a PermissionDenied.
	want := map[string]string{
		"agent.go":   "You do not have access to agents with that ID.",
		"scope.go":   "You do not have access to %s scopes with that ID.",
		"dataset.go": "You do not have access to datasets with that ID.",
		// An approval NAMES an agent and checks reach over it, in a field the selector
		// interceptor does not trigger on, so this handler is the only enforcement. It is
		// a create and the check consults no existence, so it stays as it is.
		"approval.go": "You do not have access to agents with that ID.",
	}
	srcs := packageSources(t)
	for file, msg := range want {
		src, ok := srcs[file]
		if !ok {
			t.Errorf("%s is gone; re-home this assertion rather than dropping it", file)
			continue
		}
		if !strings.Contains(src, msg) {
			t.Errorf("%s no longer refuses a create with %q; if the wording moved, move this "+
				"assertion, and if it became a not-found, that is a disclosure regression: a create "+
				"must not report an absence, and the caller loses the missing-grant signal", file, msg)
		}
	}
}

// TestGrantRefusalsAreNotSwept is the exclusion the design calls out by name. Conferring
// reach one does not hold is a statement about the caller's own grants: the identifier in
// it is a SELECTOR being granted, not a resource being read, so there is no existence to
// disclose and a not-found there would describe an absence nobody asked about.
//
// It is asserted positively because it is the obvious casualty of anyone grepping for
// PermissionDenied next to a namespace.
func TestGrantRefusalsAreNotSwept(t *testing.T) {
	src, ok := packageSources(t)["roles.go"]
	if !ok {
		t.Fatal("roles.go is gone; re-home this assertion")
	}
	i := strings.Index(src, "func checkGrantableSelectors")
	if i < 0 {
		t.Fatal("checkGrantableSelectors is gone; re-home this assertion")
	}
	body := src[i:]
	if j := strings.Index(body, "\nfunc "); j > 0 {
		body = body[:j]
	}
	if !strings.Contains(body, "codes.PermissionDenied") {
		t.Error("the anti-escalation refusal no longer denies with PermissionDenied; a grant refusal " +
			"must not be collapsed into a not-found, because it names a grant rather than a resource")
	}
	if strings.Contains(body, "scopeNotFound(") {
		t.Error("checkGrantableSelectors builds a scope not-found; a grant refusal discloses no " +
			"resource's existence and has nothing to collapse")
	}
}

// TestScopeNotFoundsComeFromTheSharedWording is what makes the interceptor's refusal and
// the handler's not-found equal BY CONSTRUCTION rather than by two strings happening to
// match today.
//
// Status parity is not the requirement: a reach refusal reading "The requested agent was
// not found." beside a handler's "No such agent." would leak exactly what the status
// stopped leaking. So the handlers on these routes must build their not-found from
// authz.NotFoundMessage, and a re-introduced literal is what this catches.
func TestScopeNotFoundsComeFromTheSharedWording(t *testing.T) {
	// The literals that used to live in these files, and must not come back. Each is the
	// wording a reach refusal is now required to match.
	banned := []string{
		`"The requested agent was not found."`,
		`"The requested scope was not found."`,
		`"The dataset was not found."`,
	}
	for name, src := range packageSources(t) {
		for _, lit := range banned {
			if strings.Contains(src, lit) {
				t.Errorf("%s contains the literal %s; build it from authz.NotFoundMessage instead, or the "+
					"interceptor's reach refusal and this handler's not-found can drift apart and the pair "+
					"starts disclosing existence again", name, lit)
			}
		}
	}
}
