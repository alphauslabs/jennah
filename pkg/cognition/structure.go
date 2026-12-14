package cognition

import (
	"strconv"
	"strings"

	agentpb "github.com/alphauslabs/jennah-sdk-go/jennah/agent/v1"
)

// Structure detection: the platform-side half of the preservation decision.
//
// THE PLATFORM DECIDES WHAT IS ELIGIBLE; THE MODEL DECIDES WHAT TO DO WITH IT.
// Content is scanned here, deterministically, before the model is called. A turn
// containing nothing this file recognises can have nothing preserved verbatim,
// whatever the extractor later claims, so eligibility is a property of the input the
// platform computed rather than a judgement the model volunteered.
//
// That matters because the errors are asymmetric. Under-firing costs one summarised
// structure, which is today's behavior and is disclosed. Over-firing spends the
// compression formation exists to provide, and it is invisible in any test that only
// asks whether an answer was found. A prompt saying "preserve structure when
// summarising would lose it" is a judgement a model will sometimes make backwards
// and puts no ceiling on that; a detector prose cannot pass does.
//
// SO THE RULES ARE NARROW AND SYNTACTIC. Markdown pipe tables and fenced code
// blocks, both syntactically unmistakable, and both what an agent emits when it
// produces something structured. Bulleted lists, numbered lists, and colon-separated
// key-value blocks are deliberately excluded: ordinary prose uses all three
// constantly, so including them makes the detector fire on ordinary conversation.
// Widening this later is a contained change with the same measurement behind it;
// starting wide and narrowing means shipping the regression first.
//
// What the detector does NOT recognise is summarised exactly as it is today. The
// platform cannot report what it did not notice, and the documentation says so
// rather than implying the disclosure is exhaustive.

// StructureKind names a form of content whose value is its structure.
type StructureKind int

const (
	// StructureTable is a markdown pipe table: a header row, a delimiter row, and
	// at least one body row.
	StructureTable StructureKind = iota + 1
	// StructureCodeBlock is a fenced block delimited by ``` or ~~~.
	StructureCodeBlock
)

func (k StructureKind) String() string {
	switch k {
	case StructureTable:
		return "table"
	case StructureCodeBlock:
		return "code block"
	}
	return "unknown"
}

// Structure is one structure-bearing region found in a piece of content.
//
// It carries WHERE as well as WHAT so that counting and describing a turn's
// structures is exact. The receipt reports per TURN rather than per structure, for
// a reason stated on the wire type: a candidate records the turn it preserved from,
// so in a turn holding three tables of which one was preserved the platform knows
// two were lost and does not know which two.
type Structure struct {
	Kind StructureKind

	// FirstLine and LastLine bound the region within the content, zero-based and
	// inclusive. Lines rather than byte offsets, because both forms are line
	// oriented and a line number is what a caller can act on.
	FirstLine int
	LastLine  int
}

// DetectStructures returns the structure-bearing regions of one piece of content,
// in the order they appear, or nil when there are none.
//
// Fences are resolved BEFORE tables, so a table drawn inside a fenced block is the
// one structure it looks like rather than two overlapping ones.
func DetectStructures(content string) []Structure {
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	var found []Structure
	for i := 0; i < len(lines); {
		if marker, ok := openingFence(lines[i]); ok {
			last, body := fenceExtent(lines, i, marker)
			// A fence with no content encloses no entries, so there is nothing to
			// preserve and nothing whose loss is worth disclosing. Conservative in
			// the direction that fires less, which is the direction that is safe.
			if body > 0 {
				found = append(found, Structure{Kind: StructureCodeBlock, FirstLine: i, LastLine: last})
			}
			i = last + 1
			continue
		}
		if last, ok := tableExtent(lines, i); ok {
			found = append(found, Structure{Kind: StructureTable, FirstLine: i, LastLine: last})
			i = last + 1
			continue
		}
		i++
	}
	return found
}

// fenceMarker is an opening fence's character and run length. A closing fence must
// use the same character and be at least as long, which is what stops a ``` inside a
// ~~~ block from ending it.
type fenceMarker struct {
	char byte
	run  int
}

// openingFence reports whether a line opens a fenced block.
//
// The info string ("```json") is allowed and ignored, except that a backtick fence's
// info string may not itself contain a backtick, which is the rule that keeps an
// inline code span from reading as a fence.
func openingFence(line string) (fenceMarker, bool) {
	s := strings.TrimLeft(line, " \t")
	var char byte
	switch {
	case strings.HasPrefix(s, "```"):
		char = '`'
	case strings.HasPrefix(s, "~~~"):
		char = '~'
	default:
		return fenceMarker{}, false
	}
	run := 0
	for run < len(s) && s[run] == char {
		run++
	}
	info := s[run:]
	if char == '`' && strings.ContainsRune(info, '`') {
		return fenceMarker{}, false
	}
	return fenceMarker{char: char, run: run}, true
}

// fenceExtent finds where a fence opened at start ends, and how many non-blank
// content lines it holds.
//
// An UNTERMINATED fence runs to the end of the content, which is what a markdown
// renderer does with one. Treating it as unopened instead would mean a truncated
// conversation silently loses the eligibility of the block it ends inside.
func fenceExtent(lines []string, start int, marker fenceMarker) (last, body int) {
	for i := start + 1; i < len(lines); i++ {
		if closesFence(lines[i], marker) {
			return i, body
		}
		if strings.TrimSpace(lines[i]) != "" {
			body++
		}
	}
	return len(lines) - 1, body
}

// closesFence reports whether a line is a closing fence for the given marker: the
// same character, at least as long, and nothing else on the line.
func closesFence(line string, marker fenceMarker) bool {
	s := strings.TrimSpace(line)
	if len(s) < marker.run {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != marker.char {
			return false
		}
	}
	return true
}

// tableExtent reports whether a markdown pipe table starts at the given line and
// where it ends.
//
// THREE CONDITIONS, ALL REQUIRED, and together they are what prose cannot satisfy by
// accident:
//
//   - a delimiter row whose every cell is dashes with optional colons. A sentence
//     containing a pipe has no such row beneath it, which is the single most likely
//     false positive and the one this rule closes.
//   - a header and delimiter agreeing on cell count, at least two. A one-column
//     table maps nothing to anything, so it is a list by another name and is not
//     what this change is about.
//   - at least one body row. A header with no rows under it has no entries to lose.
func tableExtent(lines []string, start int) (last int, ok bool) {
	if start+2 >= len(lines) {
		return 0, false
	}
	cols := rowCells(lines[start])
	if cols < 2 {
		return 0, false
	}
	if !isDelimiterRow(lines[start+1], cols) {
		return 0, false
	}
	last = start + 1
	for i := start + 2; i < len(lines); i++ {
		if !strings.Contains(lines[i], "|") || strings.TrimSpace(lines[i]) == "" {
			break
		}
		last = i
	}
	if last == start+1 {
		return 0, false
	}
	return last, true
}

// rowCells counts the cells in a pipe-delimited row, tolerating the optional
// leading and trailing pipes, and returns 0 for a line that is not one.
func rowCells(line string) int {
	s := strings.TrimSpace(line)
	if !strings.Contains(s, "|") {
		return 0
	}
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	if s == "" {
		return 0
	}
	return len(strings.Split(s, "|"))
}

// isDelimiterRow reports whether a line is a table's delimiter row with the expected
// number of cells. Every cell must be one or more dashes with an optional leading or
// trailing colon, and nothing else.
func isDelimiterRow(line string, cols int) bool {
	s := strings.TrimSpace(line)
	if !strings.Contains(s, "|") {
		return false
	}
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	cells := strings.Split(s, "|")
	if len(cells) != cols {
		return false
	}
	for _, cell := range cells {
		if !isDelimiterCell(cell) {
			return false
		}
	}
	return true
}

// eligibleTurn is a turn detection found structure-bearing, and the structures it
// holds in the order they appear.
//
// ELIGIBILITY IS THE PLATFORM'S ANSWER, computed from the turn text before the model
// is called, and nothing the model returns can add to this list. A candidate
// claiming to preserve a structure from a turn that is not here is treated as an
// ordinary summary, which is why the extractor cannot talk the platform into
// preserving prose.
type eligibleTurn struct {
	index      int
	structures []Structure
}

// describe renders what a turn held, for the prompt and for the disclosure. Written
// for a reader rather than a parser, because both consumers are prose.
func (e eligibleTurn) describe() string {
	tables, fences := 0, 0
	for _, s := range e.structures {
		switch s.Kind {
		case StructureTable:
			tables++
		case StructureCodeBlock:
			fences++
		}
	}
	var parts []string
	if tables > 0 {
		parts = append(parts, plural(tables, "table", "tables"))
	}
	if fences > 0 {
		parts = append(parts, plural(fences, "code block", "code blocks"))
	}
	return strings.Join(parts, " and ")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// eligibleTurns finds the structure-bearing turns among rendered turn contents.
//
// SCANS THE TURN'S CONTENT AND NOT ITS TOOL TRACES, which is a real gap and is
// recorded rather than papered over. A tool that returns a fenced payload is
// structured content by any reading of the requirement, and formation will summarise
// it today with no disclosure. It is left out because the LongMemEval corpus carries
// no tool traces, so including it would ship an unmeasured firing rate on the one
// input class most likely to contain a fence on every single call, and because a
// structure the platform did not scan is the case the documentation already has to
// cover for structures written without markdown. Widening to tool traces is the same
// contained change as widening the syntax rules, with the same measurement owed
// first.
func eligibleTurns(contents []string) []eligibleTurn {
	var out []eligibleTurn
	for i, c := range contents {
		if found := DetectStructures(c); len(found) > 0 {
			out = append(out, eligibleTurn{index: i, structures: found})
		}
	}
	return out
}

// summarizedStructure is one turn whose structures were not all preserved: the
// disclosure, before it is rendered onto the receipt.
type summarizedStructure struct {
	turnIndex int
	// description is what the turn HELD, not only what was lost. Read with count.
	description string
	// count is how many of the turn's structures no stored candidate preserved.
	count int
}

// summarize computes the disclosure as the GAP between what the platform found and
// what a verified candidate preserved.
//
// BY SUBTRACTION, NEVER BY SELF-REPORT. Asking the extractor to volunteer what it
// failed to keep is asking a model to notice its own absence, which is the least
// reliable thing a model does. Both inputs here are things the platform established
// on its own: the eligible set was scanned from the turn text before the model was
// called, and a candidate counts as preserving only after its claim survived being
// checked against that set and against its own stored text.
//
// COUNTED PER TURN, because that is the granularity the evidence supports. A
// candidate records the turn it preserved from, so a turn holding three tables of
// which one was preserved yields "2 of 3 not preserved" and not a naming of which
// two. Reporting a specific one would be inventing precision the receipt does not
// have.
//
// Candidates that were REJECTED or judged KNOWN are the caller's to read from the
// candidate list; this is computed over what extraction produced, so a preserved
// structure that reconciliation later judged already known does not resurface here
// as a loss. It is not lost: the entries are in memory under the earlier candidate.
func summarize(eligible []eligibleTurn, cands []Candidate) []summarizedStructure {
	if len(eligible) == 0 {
		return nil
	}
	preserved := map[int]int{}
	for _, c := range cands {
		if c.Preserves {
			preserved[c.SourceTurn]++
		}
	}
	var out []summarizedStructure
	for _, e := range eligible {
		lost := len(e.structures) - preserved[e.index]
		if lost <= 0 {
			continue
		}
		out = append(out, summarizedStructure{
			turnIndex:   e.index,
			description: e.describe(),
			count:       lost,
		})
	}
	return out
}

// summarizedPB renders the disclosure onto the wire. Nil for the ordinary case, so
// a receipt for a prose-only conversation carries no empty list.
func summarizedPB(in []summarizedStructure) []*agentpb.SummarizedStructure {
	if len(in) == 0 {
		return nil
	}
	out := make([]*agentpb.SummarizedStructure, 0, len(in))
	for _, s := range in {
		out = append(out, &agentpb.SummarizedStructure{
			TurnIndex:       int32(s.turnIndex),
			Description:     s.description,
			SummarizedCount: int32(s.count),
		})
	}
	return out
}

func isDelimiterCell(cell string) bool {
	s := strings.TrimSpace(cell)
	s = strings.TrimPrefix(s, ":")
	s = strings.TrimSuffix(s, ":")
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '-' {
			return false
		}
	}
	return true
}
