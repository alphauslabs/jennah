package wiresmoke

// What must hold of the registry itself, whatever cases are in it.
//
// Register panics on a duplicate id or an unknown category, so in principle these
// cannot be violated by a binary that starts. That is exactly why they are worth
// asserting here: the panic fires the first time someone RUNS the suite, and these
// fire in CI on the commit that introduced the problem. The category check in
// particular is the one that would have caught removing a category from
// `Categories` while cases still named it.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestNoTwoCasesShareAnID(t *testing.T) {
	seen := map[string]Category{}
	for _, c := range AllCases() {
		if where, dup := seen[c.ID]; dup {
			t.Errorf("case id %q is registered twice, in %s and %s; the id names the case in the summary "+
				"and in the machine-readable result, so two cases sharing one are indistinguishable there",
				c.ID, where, c.Category)
			continue
		}
		seen[c.ID] = c.Category
	}
	if len(seen) == 0 {
		t.Fatal("no cases are registered, so this guarantee is vacuous")
	}
	t.Logf("%d cases registered across %d categories", len(seen), len(Categories))
}

func TestEveryCaseBelongsToARegisteredCategory(t *testing.T) {
	known := map[Category]bool{}
	for _, c := range Categories {
		known[c] = true
	}
	for _, c := range AllCases() {
		if !known[c.Category] {
			t.Errorf("case %q names category %q, which is not in Categories; it would run under no "+
				"subcommand and be absent from `all`, which is a case that exists and never executes",
				c.ID, c.Category)
		}
	}
	// The other direction: a category declared with no cases would be offered as a
	// subcommand that reports a clean pass having run nothing. Category.Implemented
	// keeps it out of the command, and this says so out loud.
	for _, c := range Categories {
		if len(Cases(c)) == 0 {
			t.Errorf("category %q has no cases; either register one or remove it from Categories, because a "+
				"category that runs nothing must never be able to report a pass", c)
		}
	}
}

func TestEveryCaseIsUsableByTheRunner(t *testing.T) {
	for _, c := range AllCases() {
		if strings.TrimSpace(c.ID) == "" {
			t.Error("a case is registered with no id")
		}
		if c.Run == nil {
			t.Errorf("case %q has no body", c.ID)
		}
		if strings.TrimSpace(c.Title) == "" {
			// The title is what an operator reads while the run is in progress; the id
			// alone is a slug.
			t.Errorf("case %q has no title, so the run log announces it by slug", c.ID)
		}
		if len(c.Covers) == 0 {
			// A case claiming nothing contributes no coverage, and the guard in
			// jennah/subcmds counts only what is claimed.
			t.Errorf("case %q claims no RPC; if it genuinely drives none, it does not belong in a suite "+
				"whose coverage is the point", c.ID)
		}
		for _, m := range c.Covers {
			if !strings.HasPrefix(m, "/") || strings.Count(m, "/") != 2 {
				t.Errorf("case %q claims %q, which is not a /pkg.Service/Method name; Covers must hold the "+
					"generated *_FullMethodName constants so a renamed RPC breaks the build", c.ID, m)
			}
		}
	}
}

// TestJSONReportShape pins the machine-readable contract.
//
// The object is parsed by whatever runs the suite after a rollout, so its field
// names are an interface rather than an implementation detail. This asserts the
// two things a consumer cannot defend itself against: a field quietly renamed, and
// a list arriving as null where the consumer iterates.
func TestJSONReportShape(t *testing.T) {
	summary := &Summary{
		RunID:      "wsm-0123456789",
		Endpoint:   "https://example.invalid",
		Categories: []Category{CategoryMemory},
		Passed:     1,
		Failed:     1,
		Skipped:    1,
		Results: []Result{
			{ID: "a", Category: CategoryMemory, Covers: []string{"/pkg.Svc/One"}, Outcome: OutcomePass},
			{ID: "b", Category: CategoryMemory, Outcome: OutcomeFail, Reason: "it did not hold"},
			{ID: "c", Category: CategoryMemory, Outcome: OutcomeSkip, Reason: "requires something"},
		},
	}
	var buf bytes.Buffer
	if err := summary.WriteJSON(&buf); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("the report is not valid JSON: %v\n%s", err, buf.String())
	}
	for _, field := range []string{"run_id", "endpoint", "categories", "passed", "failed", "skipped",
		"exit_code", "cases", "leftovers"} {
		if _, ok := got[field]; !ok {
			t.Errorf("the report has no %q field", field)
		}
	}
	if got["exit_code"] != float64(1) {
		t.Errorf("exit_code is %v with a failed case, want 1", got["exit_code"])
	}
	cases, _ := got["cases"].([]any)
	if len(cases) != 3 {
		t.Fatalf("the report holds %d cases, want 3", len(cases))
	}
	first, _ := cases[0].(map[string]any)
	for _, field := range []string{"id", "category", "covers", "outcome", "reason", "duration_ms"} {
		if _, ok := first[field]; !ok {
			t.Errorf("a case in the report has no %q field", field)
		}
	}
	// A case claiming nothing must still carry an empty array, not null: a consumer
	// iterating `covers` should not have to check first.
	second, _ := cases[1].(map[string]any)
	if covers, ok := second["covers"].([]any); !ok || covers == nil {
		t.Errorf("covers for a case claiming no RPC is %v, want an empty array", second["covers"])
	}
	if leftovers, ok := got["leftovers"].([]any); !ok || leftovers == nil {
		t.Errorf("leftovers on a run with none is %v, want an empty array", got["leftovers"])
	}
	// A SKIP has to be distinguishable from a PASS in the object, or the whole
	// three-outcome contract stops at the human-readable output.
	third, _ := cases[2].(map[string]any)
	if third["outcome"] != string(OutcomeSkip) || third["reason"] == "" {
		t.Errorf("a skipped case reports outcome=%v reason=%v; a skip without its reason reads as a pass",
			third["outcome"], third["reason"])
	}
}
