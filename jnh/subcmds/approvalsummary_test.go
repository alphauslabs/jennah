package subcmds

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
)

const markdownSummary = "## Context\n\n- refund requested\n- **urgent**\n\n| Item | Qty |\n|---|---|\n| Widget | 2 |\n\nSee [the runbook](https://wiki.example/rb)."

func markdownApproval() *approvalpb.Approval {
	a := sampleApproval()
	a.Summary = markdownSummary
	return a
}

func renderApproval(t *testing.T, a *approvalpb.Approval) string {
	t.Helper()
	return captureStdout(t, func() {
		if err := printApproval(a, &approvalpb.GetApprovalResponse{Approval: a}); err != nil {
			t.Fatalf("printApproval: %v", err)
		}
		FlushOutput()
	})
}

func TestApprovalSummaryRendersAsText(t *testing.T) {
	resetPresentation(t)
	out := renderApproval(t, markdownApproval())
	for _, want := range []string{
		"SUMMARY    Context\n",
		"           -------\n",
		"           - refund requested\n",
		"           - urgent\n",
		"           Item    Qty\n",
		"           ------  ---\n",
		"           Widget  2\n",
		"See the runbook <https://wiki.example/rb>.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendering lacks %q:\n%s", want, out)
		}
	}
	for _, syntax := range []string{"## ", "**", "|---|", "]("} {
		if strings.Contains(out, syntax) {
			t.Errorf("rendering still shows the syntax %q:\n%s", syntax, out)
		}
	}
	// The fields after the summary stay in the record's aligned block.
	if !strings.Contains(out, "\nCREATED    ") {
		t.Errorf("the record lost its alignment after the summary:\n%s", out)
	}
}

func TestApprovalSummaryIsVerbatimInStructuredFormats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pres   presentation
		decode func(t *testing.T, out string) string
	}{
		{"json", presentation{format: FormatJSON}, func(t *testing.T, out string) string {
			var r struct {
				Approval struct{ Summary string } `json:"approval"`
			}
			if err := json.Unmarshal([]byte(out), &r); err != nil {
				t.Fatalf("decode %q: %v", out, err)
			}
			return r.Approval.Summary
		}},
		{"ndjson", presentation{format: FormatNDJSON}, func(t *testing.T, out string) string {
			var r struct {
				Record struct{ Summary string } `json:"record"`
			}
			first := strings.SplitN(out, "\n", 2)[0]
			if err := json.Unmarshal([]byte(first), &r); err != nil {
				t.Fatalf("decode %q: %v", first, err)
			}
			return r.Record.Summary
		}},
		{"json --fields summary", presentation{format: FormatJSON, fields: []string{"summary"}}, func(t *testing.T, out string) string {
			var r []struct{ Summary string }
			if err := json.Unmarshal([]byte(out), &r); err != nil || len(r) != 1 {
				t.Fatalf("decode %q: %v", out, err)
			}
			return r[0].Summary
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetPresentation(t)
			pres = tc.pres
			if got := tc.decode(t, renderApproval(t, markdownApproval())); got != markdownSummary {
				t.Errorf("summary = %q, want the source %q", got, markdownSummary)
			}
		})
	}
}

// TestApprovalRenderingIsTheSameInAFile checks that the rendering does not
// depend on where the output goes, which cli-surface requires.
func TestApprovalRenderingIsTheSameInAFile(t *testing.T) {
	resetPresentation(t)
	piped := renderApproval(t, markdownApproval())

	path := filepath.Join(t.TempDir(), "out.txt")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = f
	a := markdownApproval()
	err = printApproval(a, &approvalpb.GetApprovalResponse{Approval: a})
	FlushOutput()
	os.Stdout = orig
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != piped {
		t.Errorf("a file got different bytes than a pipe:\nfile: %q\npipe: %q", written, piped)
	}
}
