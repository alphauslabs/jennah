package cognition

import "testing"

// TestDetectStructuresIgnoresProse is the test that matters for this detector.
//
// Under-firing costs one summarised structure, which is today's behavior. OVER-FIRING
// SPENDS THE COMPRESSION FORMATION EXISTS TO PROVIDE, has no natural upper bound, and
// is invisible in any test that only asks whether an answer was found. Every case
// here is content that resembles a structure and is not one, so a rule loosened later
// has to come past this list first.
func TestDetectStructuresIgnoresProse(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"plain prose", "I moved to Berlin in March and started at the new job the week after."},
		{"sentence containing a pipe", "I compared the Pro | Max tiers and went with Pro."},
		{
			"several lines with pipes and no delimiter row",
			"Options I looked at | notes\nPro | cheaper\nMax | faster",
		},
		{
			"indented paragraph",
			"Here is what we agreed:\n\n    the deploy happens on Tuesday, and the rollback\n    window stays open until Thursday morning.",
		},
		{
			"colon-separated key-value block",
			"Name: Priya Raman\nRole: staff engineer\nLocation: Bengaluru\nStart date: 2023-04-03",
		},
		{
			"bulleted list",
			"Shortlist:\n- the Kreuzberg flat\n- the Neukolln flat\n- the one near the park",
		},
		{
			"numbered list",
			"Plan:\n1. book the flights\n2. confirm the hotel\n3. tell the team",
		},
		{
			"setext heading over prose",
			"Trip notes\n----------\nWe land on the 3rd and leave on the 9th.",
		},
		{
			"horizontal rule between paragraphs",
			"That settles the venue.\n\n---\n\nNext is catering, which is still open.",
		},
		{
			"table header and delimiter with no body rows",
			"| agent | shift |\n|-------|-------|",
		},
		{
			"single-column pipe column",
			"| agent |\n|-------|\n| Admon |\n| Magdy |",
		},
		{
			"header and delimiter disagree on cell count",
			"| agent | shift | day |\n|-------|-------|\n| Admon | early | Sun |",
		},
		{
			"dashes under a pipe line but no pipes in the delimiter",
			"agent | shift\n------------\nAdmon | early",
		},
		{"empty fenced block", "Here it is:\n```\n```\nthat is all."},
		{"fenced block holding only blank lines", "```go\n\n\n```"},
		{"inline code span with a pipe", "Run `grep a | wc -l` and paste the count."},
		{"single-line triple backticks", "Use ```make docs``` to regenerate the mirror."},
		{"empty content", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DetectStructures(tc.content); len(got) != 0 {
				t.Fatalf("detector fired on prose: got %d structures %v, want none", len(got), got)
			}
		})
	}
}

func TestDetectStructuresFindsTables(t *testing.T) {
	cases := []struct {
		name              string
		content           string
		first, last, want int
	}{
		{
			name:    "pipe table with leading and trailing pipes",
			content: "| agent | shift |\n|-------|-------|\n| Admon | early |\n| Magdy | late  |",
			first:   0, last: 3, want: 1,
		},
		{
			name:    "pipe table without outer pipes",
			content: "agent | shift\n------|------\nAdmon | early",
			first:   0, last: 2, want: 1,
		},
		{
			name:    "alignment colons",
			content: "| agent | shift |\n| :---- | ----: |\n| Admon | early |",
			first:   0, last: 2, want: 1,
		},
		{
			name:    "table after a prose lead-in",
			content: "Here is the rotation:\n\n| agent | sun | mon |\n| ----- | --- | --- |\n| Admon | off | early |\n| Magdy | late | off |\n\nLet me know if that works.",
			first:   2, last: 5, want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectStructures(tc.content)
			if len(got) != tc.want {
				t.Fatalf("got %d structures %v, want %d", len(got), got, tc.want)
			}
			if got[0].Kind != StructureTable {
				t.Fatalf("got kind %v, want a table", got[0].Kind)
			}
			if got[0].FirstLine != tc.first || got[0].LastLine != tc.last {
				t.Fatalf("got lines %d-%d, want %d-%d", got[0].FirstLine, got[0].LastLine, tc.first, tc.last)
			}
		})
	}
}

func TestDetectStructuresFindsFencedBlocks(t *testing.T) {
	cases := []struct {
		name              string
		content           string
		first, last, want int
	}{
		{
			name:    "backtick fence with an info string",
			content: "Try this:\n```yaml\nregion: ap-northeast-1\ntopK: 30\n```\nThat should do it.",
			first:   1, last: 4, want: 1,
		},
		{
			name:    "tilde fence",
			content: "~~~\nSELECT 1\n~~~",
			first:   0, last: 2, want: 1,
		},
		{
			name: "unterminated fence runs to the end",
			// A renderer treats an unclosed fence as running to the end, and so does
			// this: a truncated conversation should not silently lose the eligibility
			// of the block it ends inside.
			content: "```\nfunc main() {\n\tprintln(\"hi\")",
			first:   0, last: 2, want: 1,
		},
		{
			name: "a longer fence is not closed by a shorter one",
			// The inner ``` belongs to the block rather than ending it, which is what
			// keeps a fenced example of fenced markdown from splitting in two.
			content: "````\n```\nnested\n```\n````",
			first:   0, last: 4, want: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DetectStructures(tc.content)
			if len(got) != tc.want {
				t.Fatalf("got %d structures %v, want %d", len(got), got, tc.want)
			}
			if got[0].Kind != StructureCodeBlock {
				t.Fatalf("got kind %v, want a code block", got[0].Kind)
			}
			if got[0].FirstLine != tc.first || got[0].LastLine != tc.last {
				t.Fatalf("got lines %d-%d, want %d-%d", got[0].FirstLine, got[0].LastLine, tc.first, tc.last)
			}
		})
	}
}

// TestDetectStructuresResolvesFencesBeforeTables keeps a table drawn inside a code
// block from being counted twice, once as the fence it is in and once as the table it
// looks like.
func TestDetectStructuresResolvesFencesBeforeTables(t *testing.T) {
	content := "```markdown\n| agent | shift |\n|-------|-------|\n| Admon | early |\n```"
	got := DetectStructures(content)
	if len(got) != 1 {
		t.Fatalf("got %d structures %v, want 1", len(got), got)
	}
	if got[0].Kind != StructureCodeBlock {
		t.Fatalf("got kind %v, want a code block", got[0].Kind)
	}
}

// TestDetectStructuresFindsSeveral covers the turn that carries more than one, since
// the disclosure names structures individually and a count of one would under-report.
func TestDetectStructuresFindsSeveral(t *testing.T) {
	content := "Rotation:\n\n| agent | shift |\n|-------|-------|\n| Admon | early |\n\nAnd the config:\n\n```yaml\nshifts: 4\n```\n"
	got := DetectStructures(content)
	if len(got) != 2 {
		t.Fatalf("got %d structures %v, want 2", len(got), got)
	}
	if got[0].Kind != StructureTable || got[1].Kind != StructureCodeBlock {
		t.Fatalf("got kinds %v and %v, want a table then a code block", got[0].Kind, got[1].Kind)
	}
}

// TestDetectStructuresOnTheDiagnosedTurn is the shape the defect was found on: the
// 7-agent shift sheet whose cells extraction dropped while keeping its schema
// (`add-memory-cognition` task 12.2, question 7161e7e2).
func TestDetectStructuresOnTheDiagnosedTurn(t *testing.T) {
	content := `The GM social media team operates across 4 shifts. Here is the rotation:

| Agent  | Sun   | Mon   | Tue   | Wed   | Thu   | Fri   | Sat   |
|--------|-------|-------|-------|-------|-------|-------|-------|
| Admon  | 08-16 | off   | 16-00 | 16-00 | 00-08 | off   | 08-16 |
| Magdy  | off   | 08-16 | 08-16 | off   | 16-00 | 16-00 | 00-08 |
| Ehab   | 16-00 | 16-00 | off   | 08-16 | 08-16 | 00-08 | off   |

Let me know if you want it as a calendar instead.`
	got := DetectStructures(content)
	if len(got) != 1 || got[0].Kind != StructureTable {
		t.Fatalf("got %v, want exactly one table", got)
	}
	if got[0].FirstLine != 2 || got[0].LastLine != 6 {
		t.Fatalf("got lines %d-%d, want 2-6", got[0].FirstLine, got[0].LastLine)
	}
}
