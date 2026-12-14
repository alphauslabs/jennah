package cognition

import "testing"

// fix-reform-step-conflict, the cognition half: forming one conversation again, or
// a variant differing only in case and whitespace, names the SAME step, and every
// fact it writes points at that step. The commit path keeping a step already
// recorded is verified where it lives (agentstore and services); this is what makes
// the step a re-form names the one an earlier formation recorded.
func TestReformNamesTheRecordedStep(t *testing.T) {
	conversations := map[string][]string{
		"first":    {"I moved to Osaka last spring.", "and I prefer green tea"},
		"repeat":   {"I moved to Osaka last spring.", "and I prefer green tea"},
		"variant":  {"i moved to  OSAKA last spring.", "and I prefer\tgreen tea "},
		"distinct": {"I moved to Kyoto last spring.", "and I prefer green tea"},
	}
	steps := map[string]string{}
	for name, texts := range conversations {
		// Each pass judges its fact new, so each one commits: the re-form that used to
		// fail was exactly a repeat that found something to write.
		h := newHarness(t,
			`{"facts":[{"text":"The user lives in Osaka.","source_turns":[0]}],"relationships":[]}`,
			`{"decisions":[{"candidate":"c0","decision":"new"}]}`)
		form(t, h, turns(texts...))
		if len(h.commits) != 1 {
			t.Fatalf("%s: issued %d commits, want 1", name, len(h.commits))
		}
		req := h.commits[0]
		step := req.GetLog().GetStepId()
		if step == "" {
			t.Fatalf("%s: commit carries no log step", name)
		}
		for _, v := range req.GetVectors() {
			if got := v.GetMetadata()[keySourceStep]; got != step {
				t.Errorf("%s: fact %s references step %q, want the commit's step %q", name, v.GetChunkId(), got, step)
			}
		}
		steps[name] = step
	}

	if steps["repeat"] != steps["first"] {
		t.Errorf("a repeat of the conversation named step %q, want the first's %q", steps["repeat"], steps["first"])
	}
	if steps["variant"] != steps["first"] {
		t.Errorf("a case-and-whitespace variant named step %q, want the first's %q (design D2)", steps["variant"], steps["first"])
	}
	if steps["distinct"] == steps["first"] {
		t.Error("a different conversation named the same step; the skip would hide its turns")
	}
}
