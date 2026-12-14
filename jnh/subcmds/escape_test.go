package subcmds

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
	approvalpb "github.com/alphauslabs/jennah-sdk-go/jennah/approval/v1"
)

// These tests read platform text containing terminal controls back through real
// renderings, and check that none of it reaches the terminal raw. See
// humanWriter for why.

// assertEscaped fails when out carries a raw control character, and when it
// lacks any of the visible escapes in want.
func assertEscaped(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, r := range out {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) || isBidiControl(r) {
			t.Fatalf("raw control character %U reached the terminal in %q", r, out)
		}
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("output %q lacks the visible escape %q", out, w)
		}
	}
}

func TestEscapeApprovalRendering(t *testing.T) {
	resetPresentation(t)
	a := sampleApproval()
	a.Title = "Refund RLO\u202eDSU 0024"
	a.Summary = "first\x1b]0;x\x07\nsafe\rDANGER"
	out := captureStdout(t, func() {
		if err := printApproval(a, &approvalpb.GetApprovalResponse{Approval: a}); err != nil {
			t.Fatal(err)
		}
		FlushOutput()
	})
	assertEscaped(t, out, `RLO\u202eDSU`, `first\x1b]0;x\x07`, `safe\rDANGER`)
}

func TestEscapeKeepsWindowsLineEndingsAsLines(t *testing.T) {
	resetPresentation(t)
	a := sampleApproval()
	a.Summary = "line one\r\nline two\r\n"
	out := captureStdout(t, func() {
		if err := printApproval(a, &approvalpb.GetApprovalResponse{Approval: a}); err != nil {
			t.Fatal(err)
		}
		FlushOutput()
	})
	assertEscaped(t, out)
	if strings.Contains(out, `\r`) {
		t.Errorf("a CR LF line ending was shown as an escape: %q", out)
	}
	if !strings.Contains(out, "line one\n") || !strings.Contains(out, "line two") {
		t.Errorf("summary lines missing: %q", out)
	}
}

func TestEscapeMemoryContent(t *testing.T) {
	resetPresentation(t)
	rows := []*agentpb.VectorChunkInfo{{ChunkId: "c-1", RawContent: "moved to Osaka\x1b[2J and 大阪に引っ越した"}}
	out := captureStdout(t, func() {
		if err := printListing(chunkView, rows, nil, listNotes{}); err != nil {
			t.Fatal(err)
		}
		FlushOutput()
	})
	assertEscaped(t, out, `Osaka\x1b[2J`)
}

func TestEscapeFailureLine(t *testing.T) {
	resetPresentation(t)
	out := captureStderr(t, func() {
		PrintFailure(ErrorOutput(), errors.New("title \"\x1b[2Jx\" is too long"))
		FlushOutput()
	})
	assertEscaped(t, out, `\x1b[2Jx`)
}

func TestTruncateCellCutsOnACharacterBoundary(t *testing.T) {
	s := strings.Repeat("大", 30) // 3 bytes each
	got := truncateCell(s, 20)
	if !strings.HasSuffix(got, "...") || !utf8.ValidString(got) {
		t.Errorf("truncateCell(%d bytes, 20) = %q, want valid UTF-8 ending in ...", len(s), got)
	}
}
