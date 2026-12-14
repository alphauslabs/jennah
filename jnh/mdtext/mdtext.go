// Package mdtext renders markdown as plain text for a terminal.
//
// Agents write an approval's summary in markdown, and printed as written it
// reaches the reader as syntax: `## Context`, `**urgent**`, `|---|`. Render turns
// a defined subset of it into text that reads as formatting without using any
// terminal styling, so the CLI's output stays the same bytes in a terminal, a
// pipe, or a file.
//
// TWO RULES shape it:
//
//   - NOTHING IS HIDDEN. Only the syntax of a construct that is rendered is
//     removed. Anything outside the subset (raw HTML, an HTML comment, a link
//     reference definition, a footnote, an unmatched delimiter) prints as it was
//     written, and a link prints its destination. The reader of a request sees
//     every word of it.
//   - IT ADDS NO CONTROL CHARACTERS. The output is the source's own characters
//     plus spaces, line feeds, and ASCII punctuation, and never a tab, so it can
//     sit inside an aligned table. Control characters in the source pass through
//     unchanged: escaping them is the output writer's job, done once for every
//     value the CLI prints.
//
// It is the terminal counterpart of the console's summary renderer and shares
// its subset, so a summary reads the same in both places.
package mdtext

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/width"
)

// maxDepth bounds how deeply lists and block quotes nest. Deeper markers print
// as written, which keeps a hostile summary from recursing without bound.
const maxDepth = 8

// maxDestination bounds a link destination. A longer one is not a link, which
// keeps a run of unterminated `[x](` from scanning to the end once per bracket.
const maxDestination = 2048

// ruleWidth is the length of a rendered thematic break.
const ruleWidth = 40

// Render returns src rendered as plain text. A blank line separates blocks, and
// the result has no trailing newline.
func Render(src string) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	lines := strings.Split(src, "\n")
	for i, l := range lines {
		lines[i] = expandTabs(l)
	}
	return strings.Join(renderBlocks(lines, 0, false), "\n")
}

// expandTabs replaces each tab with spaces to the next multiple of four, so
// indentation keeps its meaning and no tab reaches the output.
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var b strings.Builder
	col := 0
	for _, r := range s {
		if r == '\t' {
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
			continue
		}
		b.WriteRune(r)
		col++
	}
	return b.String()
}

// renderBlocks renders a sequence of source lines as blocks, returning output
// lines with one blank line between blocks, or none when tight is set: the
// content of a list item written without blank lines stays without them, so a
// nested list sits directly under its parent.
func renderBlocks(lines []string, depth int, tight bool) []string {
	var out []string
	emit := func(block []string) {
		if len(block) == 0 {
			return
		}
		if len(out) > 0 && !tight {
			out = append(out, "")
		}
		out = append(out, block...)
	}

	for i := 0; i < len(lines); {
		line := lines[i]
		if isBlank(line) {
			i++
			continue
		}
		if fence, info, ok := openFence(line); ok {
			block, next := renderFenced(lines, i, fence, info)
			emit(block)
			i = next
			continue
		}
		if indentOf(line) >= 4 {
			block, next := renderIndented(lines, i)
			emit(block)
			i = next
			continue
		}
		if level, text, ok := atxHeading(line); ok {
			emit(renderHeading(level, text))
			i++
			continue
		}
		if isThematicBreak(line) {
			emit([]string{strings.Repeat("-", ruleWidth)})
			i++
			continue
		}
		if _, ok := quoteLine(line); ok {
			block, next := renderQuote(lines, i, depth)
			emit(block)
			i = next
			continue
		}
		if _, ok := listMarker(line); ok {
			block, next := renderList(lines, i, depth)
			emit(block)
			i = next
			continue
		}
		if i+1 < len(lines) && isTableStart(line, lines[i+1]) {
			block, next := renderTable(lines, i)
			emit(block)
			i = next
			continue
		}
		block, next := renderParagraph(lines, i)
		emit(block)
		i = next
	}
	return out
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

// indentOf counts leading spaces.
func indentOf(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

// startsBlock reports whether a line would begin a block other than a
// paragraph, which is what ends a paragraph.
func startsBlock(lines []string, i int) bool {
	line := lines[i]
	if _, _, ok := openFence(line); ok {
		return true
	}
	if _, _, ok := atxHeading(line); ok {
		return true
	}
	if isThematicBreak(line) {
		return true
	}
	if _, ok := quoteLine(line); ok {
		return true
	}
	if _, ok := listMarker(line); ok {
		return true
	}
	return i+1 < len(lines) && isTableStart(line, lines[i+1])
}

// --- code ---

// openFence reports a fence opening: three or more backticks or tildes, indented
// at most three spaces. It returns the fence and the info string after it.
func openFence(line string) (fence, info string, ok bool) {
	if indentOf(line) > 3 {
		return "", "", false
	}
	t := strings.TrimLeft(line, " ")
	if t == "" || (t[0] != '`' && t[0] != '~') {
		return "", "", false
	}
	n := 0
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 {
		return "", "", false
	}
	info = strings.TrimSpace(t[n:])
	// A backtick fence's info string cannot contain a backtick, or it would be an
	// inline code span on a paragraph line.
	if t[0] == '`' && strings.Contains(info, "`") {
		return "", "", false
	}
	return t[:n], info, true
}

// renderFenced renders a fenced block from its opening line: the content lines
// indented four spaces and otherwise untouched. An unclosed fence runs to the end.
//
// An info string that is one word (a language) is dropped with the fences. Any
// longer one is shown as the block's first line, since a sentence there would
// otherwise be text the reader never sees.
func renderFenced(lines []string, start int, fence, info string) ([]string, int) {
	var out []string
	if info != "" && strings.ContainsAny(info, " ") {
		out = append(out, "    "+info)
	}
	i := start + 1
	for ; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if indentOf(lines[i]) <= 3 && len(t) >= len(fence) && strings.Trim(t, fence[:1]) == "" {
			i++
			break
		}
		out = append(out, indentLine(lines[i]))
	}
	return out, i
}

// renderIndented renders an indented code block: the lines as written, with
// interior blank lines kept and trailing ones dropped.
func renderIndented(lines []string, start int) ([]string, int) {
	var out []string
	i := start
	for ; i < len(lines); i++ {
		if isBlank(lines[i]) {
			out = append(out, "")
			continue
		}
		if indentOf(lines[i]) < 4 {
			break
		}
		out = append(out, indentLine(lines[i][4:]))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out, i
}

func indentLine(s string) string {
	if s == "" {
		return ""
	}
	return "    " + s
}

// --- headings and breaks ---

// atxHeading reports a `#` heading and its text, without the closing hashes.
func atxHeading(line string) (int, string, bool) {
	if indentOf(line) > 3 {
		return 0, "", false
	}
	t := strings.TrimLeft(line, " ")
	n := 0
	for n < len(t) && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (n < len(t) && t[n] != ' ') {
		return 0, "", false
	}
	text := strings.TrimSpace(t[n:])
	// A closing sequence is hashes preceded by a space, or the whole text.
	if j := strings.TrimRight(text, "#"); j != text && (j == "" || strings.HasSuffix(j, " ")) {
		text = strings.TrimSpace(j)
	}
	return n, text, true
}

// renderHeading sets a heading apart: underlined with `=` or `-` for the first
// two levels, on a line of its own below that.
func renderHeading(level int, text string) []string {
	t := renderInline(text)
	switch level {
	case 1:
		return []string{t, strings.Repeat("=", max(displayWidth(t), 1))}
	case 2:
		return []string{t, strings.Repeat("-", max(displayWidth(t), 1))}
	}
	return []string{t}
}

// isThematicBreak reports a line of three or more `-`, `*`, or `_`, optionally
// spaced.
func isThematicBreak(line string) bool {
	if indentOf(line) > 3 {
		return false
	}
	t := strings.TrimSpace(line)
	if t == "" || (t[0] != '-' && t[0] != '*' && t[0] != '_') {
		return false
	}
	n := 0
	for _, r := range t {
		switch {
		case r == rune(t[0]):
			n++
		case r == ' ':
		default:
			return false
		}
	}
	return n >= 3
}

// --- block quotes ---

// quoteLine reports a `>` line and its content.
func quoteLine(line string) (string, bool) {
	if indentOf(line) > 3 {
		return "", false
	}
	t := strings.TrimLeft(line, " ")
	if !strings.HasPrefix(t, ">") {
		return "", false
	}
	t = t[1:]
	if strings.HasPrefix(t, " ") {
		t = t[1:]
	}
	return t, true
}

// renderQuote renders consecutive `>` lines as their content, rendered as
// blocks, with each line prefixed `> `.
func renderQuote(lines []string, start, depth int) ([]string, int) {
	var inner []string
	i := start
	for ; i < len(lines); i++ {
		c, ok := quoteLine(lines[i])
		if !ok {
			break
		}
		inner = append(inner, c)
	}
	if depth >= maxDepth {
		return lines[start:i], i
	}
	var out []string
	for _, l := range renderBlocks(inner, depth+1, false) {
		out = append(out, strings.TrimRight("> "+l, " "))
	}
	return out, i
}

// --- lists ---

// marker is a list item's marker: the spaces before it, the marker as it will
// print, and the column its content starts at.
type marker struct {
	indent  int
	text    string
	content int
	ordered bool
}

// listMarker reports a list item line: `-`, `*`, or `+`, or one to nine digits
// and `.` or `)`, followed by a space or the end of the line.
func listMarker(line string) (marker, bool) {
	ind := indentOf(line)
	if ind > 3 {
		return marker{}, false
	}
	t := line[ind:]
	var m marker
	m.indent = ind
	switch {
	case t != "" && (t[0] == '-' || t[0] == '*' || t[0] == '+'):
		if isThematicBreak(line) {
			return marker{}, false
		}
		m.text = "-"
		t = t[1:]
	default:
		n := 0
		for n < len(t) && n < 9 && t[n] >= '0' && t[n] <= '9' {
			n++
		}
		if n == 0 || n >= len(t) || (t[n] != '.' && t[n] != ')') {
			return marker{}, false
		}
		m.text = t[:n+1]
		m.ordered = true
		t = t[n+1:]
	}
	if t != "" && t[0] != ' ' {
		return marker{}, false
	}
	gap := indentOf(t)
	if gap == 0 || gap > 4 || strings.TrimSpace(t) == "" {
		gap = 1
	}
	m.content = ind + len(line[ind:]) - len(t) + gap
	return m, true
}

// renderList renders consecutive items of one list. Each item's content is
// rendered as blocks, so an item can hold paragraphs, code, and nested lists;
// its first line carries the marker and the rest are indented to match.
func renderList(lines []string, start, depth int) ([]string, int) {
	first, _ := listMarker(lines[start])
	var out []string
	i := start
	for i < len(lines) {
		m, ok := listMarker(lines[i])
		if !ok || m.ordered != first.ordered || m.indent >= first.content {
			break
		}
		body := []string{sliceFrom(lines[i], m.content)}
		j := i + 1
		for j < len(lines) {
			l := lines[j]
			if isBlank(l) {
				// A blank line stays in the item only if the item continues after it.
				k := j
				for k < len(lines) && isBlank(lines[k]) {
					k++
				}
				if k < len(lines) && indentOf(lines[k]) >= m.content {
					body = append(body, make([]string, k-j)...)
					j = k
					continue
				}
				break
			}
			if indentOf(l) >= m.content {
				body = append(body, l[m.content:])
				j++
				continue
			}
			// A lazy continuation line: unindented text right after text in the
			// item continues its paragraph.
			if !isBlank(lines[j-1]) && !startsBlock(lines, j) {
				body = append(body, strings.TrimLeft(l, " "))
				j++
				continue
			}
			break
		}

		var rendered []string
		if depth >= maxDepth {
			rendered = append([]string(nil), lines[i:j]...)
		} else {
			tight := true
			for _, l := range body {
				if isBlank(l) {
					tight = false
					break
				}
			}
			rendered = renderBlocks(body, depth+1, tight)
		}
		label := m.text + " "
		pad := strings.Repeat(" ", len(label))
		if len(rendered) == 0 {
			out = append(out, strings.TrimRight(label, " "))
		}
		for k, l := range rendered {
			switch {
			case depth >= maxDepth:
				out = append(out, l)
			case k == 0:
				out = append(out, label+l)
			case l == "":
				out = append(out, "")
			default:
				out = append(out, pad+l)
			}
		}

		// Keep a blank line between items when the source had one.
		k := j
		for k < len(lines) && isBlank(lines[k]) {
			k++
		}
		if k < len(lines) {
			if next, ok := listMarker(lines[k]); ok && next.ordered == first.ordered && next.indent < first.content {
				if k > j {
					out = append(out, "")
				}
				i = k
				continue
			}
		}
		i = j
		break
	}
	return out, i
}

// sliceFrom returns s from column col, or "" when s is shorter.
func sliceFrom(s string, col int) string {
	if col >= len(s) {
		return ""
	}
	return s[col:]
}

// --- tables ---

// isTableStart reports a header row followed by a delimiter row with the same
// number of cells.
func isTableStart(header, delim string) bool {
	if !strings.Contains(header, "|") || indentOf(header) > 3 {
		return false
	}
	d := splitRow(delim)
	if len(d) == 0 || len(d) != len(splitRow(header)) {
		return false
	}
	for _, c := range d {
		c = strings.TrimSpace(c)
		c = strings.TrimPrefix(strings.TrimSuffix(c, ":"), ":")
		if c == "" || strings.Trim(c, "-") != "" {
			return false
		}
	}
	return true
}

// splitRow splits a table row on unescaped pipes, dropping one leading and one
// trailing pipe.
func splitRow(line string) []string {
	t := strings.TrimSpace(line)
	if !strings.Contains(t, "|") {
		return nil
	}
	t = strings.TrimPrefix(t, "|")
	if strings.HasSuffix(t, "|") && !strings.HasSuffix(t, `\|`) {
		t = t[:len(t)-1]
	}
	var cells []string
	var cur strings.Builder
	for i := 0; i < len(t); i++ {
		if t[i] == '\\' && i+1 < len(t) && t[i+1] == '|' {
			cur.WriteByte('|')
			i++
			continue
		}
		if t[i] == '|' {
			cells = append(cells, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(t[i])
	}
	return append(cells, cur.String())
}

type align int

const (
	alignLeft align = iota
	alignRight
	alignCenter
)

// renderTable renders a table with its columns padded to a common display width
// and joined by two spaces, the header separated from the body by dashes.
//
// A row with more cells than the header widens the table rather than losing the
// extra cells: dropping them, as a strict reading of the syntax would, hides text.
func renderTable(lines []string, start int) ([]string, int) {
	var aligns []align
	for _, c := range splitRow(lines[start+1]) {
		c = strings.TrimSpace(c)
		switch {
		case strings.HasPrefix(c, ":") && strings.HasSuffix(c, ":"):
			aligns = append(aligns, alignCenter)
		case strings.HasSuffix(c, ":"):
			aligns = append(aligns, alignRight)
		default:
			aligns = append(aligns, alignLeft)
		}
	}
	rows := [][]string{renderCells(lines[start])}
	i := start + 2
	for ; i < len(lines); i++ {
		if isBlank(lines[i]) || !strings.Contains(lines[i], "|") {
			break
		}
		rows = append(rows, renderCells(lines[i]))
	}

	cols := 0
	for _, r := range rows {
		cols = max(cols, len(r))
	}
	widths := make([]int, cols)
	for _, r := range rows {
		for c, v := range r {
			widths[c] = max(widths[c], displayWidth(v))
		}
	}

	var out []string
	for n, r := range rows {
		cells := make([]string, cols)
		for c := range cells {
			v := ""
			if c < len(r) {
				v = r[c]
			}
			a := alignLeft
			if c < len(aligns) {
				a = aligns[c]
			}
			cells[c] = pad(v, widths[c], a)
		}
		out = append(out, strings.TrimRight(strings.Join(cells, "  "), " "))
		if n == 0 {
			seps := make([]string, cols)
			for c := range seps {
				seps[c] = strings.Repeat("-", max(widths[c], 1))
			}
			out = append(out, strings.Join(seps, "  "))
		}
	}
	return out, i
}

func renderCells(line string) []string {
	cells := splitRow(line)
	for i, c := range cells {
		cells[i] = renderInline(strings.TrimSpace(c))
	}
	return cells
}

func pad(s string, w int, a align) string {
	gap := w - displayWidth(s)
	if gap <= 0 {
		return s
	}
	switch a {
	case alignRight:
		return strings.Repeat(" ", gap) + s
	case alignCenter:
		left := gap / 2
		return strings.Repeat(" ", left) + s + strings.Repeat(" ", gap-left)
	}
	return s + strings.Repeat(" ", gap)
}

// displayWidth is the number of terminal cells s occupies: two for a wide or
// fullwidth character (most CJK), none for a combining mark, one otherwise.
func displayWidth(s string) int {
	n := 0
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r):
		default:
			switch width.LookupRune(r).Kind() {
			case width.EastAsianWide, width.EastAsianFullwidth:
				n += 2
			default:
				n++
			}
		}
	}
	return n
}

// --- paragraphs ---

// renderParagraph renders lines up to the next blank line or block. Each source
// line stays its own line, so plain text keeps the line breaks it was written
// with.
func renderParagraph(lines []string, start int) ([]string, int) {
	i := start + 1
	for i < len(lines) && !isBlank(lines[i]) && !startsBlock(lines, i) {
		i++
	}
	text := make([]string, 0, i-start)
	for _, l := range lines[start:i] {
		text = append(text, strings.TrimSpace(l))
	}
	return strings.Split(renderInline(strings.Join(text, "\n")), "\n"), i
}

// --- inline ---

// renderInline renders code spans, links, images, and emphasis. Emphasis markers
// are removed; code keeps its backticks and strikethrough its tildes, because
// without styling to replace them, removing those would make code read as prose
// and struck text read as live.
func renderInline(s string) string {
	return renderInlineIn(s, false)
}

// renderInlineIn renders inline text, and inside a link's text renders no
// further links. CommonMark does not nest links either, and it is what keeps a
// label from being parsed again at every level of a deeply nested one.
func renderInlineIn(s string, inLink bool) string {
	p := inlineParser{src: s, inLink: inLink}
	p.parse()
	return p.emit()
}

// token is a piece of rendered inline text, or a run of `*` or `_` that may
// turn out to be emphasis.
type token struct {
	text string
	// For a delimiter run: its character, how many of it remain unmatched, how
	// many it started with, and whether it may open or close emphasis.
	delim    byte
	count    int
	orig     int
	canOpen  bool
	canClose bool
}

type inlineParser struct {
	src    string
	inLink bool
	tokens []token
	// closeBracket maps the index of each `[` to its matching `]`, found once so
	// that every bracket is not a scan to the end of the text.
	closeBracket map[int]int
	// ticks maps a backtick run's length to the start of each run of that length,
	// in order, for the same reason.
	ticks map[int][]int
}

func (p *inlineParser) parse() {
	p.indexBrackets()
	p.indexTicks()
	s := p.src
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			p.tokens = append(p.tokens, token{text: text.String()})
			text.Reset()
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]):
			// An escaped character prints as itself, without the backslash.
			text.WriteByte(s[i+1])
			i += 2
		case c == '`':
			n := runLen(s, i, '`')
			if end, ok := p.closeTicks(i, n); ok {
				text.WriteString("`" + codeContent(s[i+n:end]) + "`")
				i = end + n
				continue
			}
			text.WriteString(s[i : i+n])
			i += n
		case c == '!' && i+1 < len(s) && s[i+1] == '[' && !p.inLink:
			if label, dest, title, end, ok := p.link(i + 1); ok {
				text.WriteString(formatImage(label, dest, title))
				i = end
				continue
			}
			text.WriteByte('!')
			i++
		case c == '[' && !p.inLink:
			if label, dest, title, end, ok := p.link(i); ok {
				text.WriteString(formatLink(renderInlineIn(label, true), dest, title))
				i = end
				continue
			}
			text.WriteByte('[')
			i++
		case c == '*' || c == '_':
			flush()
			n := runLen(s, i, c)
			before, after := prevRune(s, i), nextRune(s, i+n)
			left := !isSpace(after) && (!isPunct(after) || isSpace(before) || isPunct(before))
			right := !isSpace(before) && (!isPunct(before) || isSpace(after) || isPunct(after))
			t := token{text: s[i : i+n], delim: c, count: n, orig: n}
			if c == '*' {
				t.canOpen, t.canClose = left, right
			} else {
				// An underscore inside a word (snake_case) is not emphasis.
				t.canOpen = left && (!right || isPunct(before))
				t.canClose = right && (!left || isPunct(after))
			}
			p.tokens = append(p.tokens, t)
			i += n
		default:
			text.WriteByte(c)
			i++
		}
	}
	flush()
}

// indexBrackets pairs each unescaped `[` with its `]`.
func (p *inlineParser) indexBrackets() {
	p.closeBracket = map[int]int{}
	var open []int
	s := p.src
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '[':
			open = append(open, i)
		case ']':
			if len(open) > 0 {
				p.closeBracket[open[len(open)-1]] = i
				open = open[:len(open)-1]
			}
		}
	}
}

func (p *inlineParser) indexTicks() {
	p.ticks = map[int][]int{}
	s := p.src
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		n := runLen(s, i, '`')
		p.ticks[n] = append(p.ticks[n], i)
		i += n
	}
}

// closeTicks finds the next backtick run of exactly n after the one at start.
func (p *inlineParser) closeTicks(start, n int) (int, bool) {
	runs := p.ticks[n]
	lo, hi := 0, len(runs)
	for lo < hi {
		m := (lo + hi) / 2
		if runs[m] <= start {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo < len(runs) {
		return runs[lo], true
	}
	return 0, false
}

// codeContent strips one space from each side of a code span that has both,
// and turns line breaks inside it into spaces.
func codeContent(c string) string {
	c = strings.ReplaceAll(c, "\n", " ")
	if len(c) >= 2 && c[0] == ' ' && c[len(c)-1] == ' ' && strings.Trim(c, " ") != "" {
		c = c[1 : len(c)-1]
	}
	return c
}

// link parses `[label](destination "title")` from the `[` at i. It returns the
// label's source, the destination, the title, and the index after the `)`.
func (p *inlineParser) link(i int) (label, dest, title string, end int, ok bool) {
	s := p.src
	closeAt, found := p.closeBracket[i]
	if !found || closeAt+1 >= len(s) || s[closeAt+1] != '(' {
		return "", "", "", 0, false
	}
	label = s[i+1 : closeAt]
	j := closeAt + 2
	j = skipSpaces(s, j)
	start := j
	if j < len(s) && s[j] == '<' {
		k := strings.IndexAny(s[j+1:], ">\n")
		if k < 0 || s[j+1+k] != '>' || k > maxDestination {
			return "", "", "", 0, false
		}
		dest = s[j+1 : j+1+k]
		j += k + 2
	} else {
		depth := 0
		for j < len(s) && j-start <= maxDestination {
			c := s[j]
			if c == '\\' && j+1 < len(s) {
				j += 2
				continue
			}
			if c == ' ' || c == '\n' || c < 0x20 {
				break
			}
			if c == '(' {
				depth++
			} else if c == ')' {
				if depth == 0 {
					break
				}
				depth--
			}
			j++
		}
		if j-start > maxDestination {
			return "", "", "", 0, false
		}
		dest = s[start:j]
	}
	j = skipSpaces(s, j)
	if j < len(s) && (s[j] == '"' || s[j] == '\'' || s[j] == '(') {
		closer := s[j]
		if closer == '(' {
			closer = ')'
		}
		k := strings.IndexByte(s[j+1:], closer)
		if k < 0 {
			return "", "", "", 0, false
		}
		title = s[j+1 : j+1+k]
		j = skipSpaces(s, j+k+2)
	}
	if j >= len(s) || s[j] != ')' {
		return "", "", "", 0, false
	}
	return label, dest, title, j + 1, true
}

// formatLink shows a link's text followed by its destination, or the
// destination alone when the text is the destination. A title, which a browser
// shows only on hover, is shown after it.
func formatLink(text, dest, title string) string {
	var out string
	if text == dest || "mailto:"+text == dest || text == "" {
		out = "<" + dest + ">"
	} else {
		out = text + " <" + dest + ">"
	}
	if title != "" {
		out += ` "` + title + `"`
	}
	return out
}

// formatImage shows an image as its alt text and destination. A terminal shows
// no image, and the alt text is the part written for a reader.
func formatImage(alt, dest, title string) string {
	out := "[image: " + renderInlineIn(alt, true) + "] <" + dest + ">"
	if title != "" {
		out += ` "` + title + `"`
	}
	return out
}

// emit matches emphasis delimiters and writes the result. A matched pair's
// markers are dropped; whatever is left of a run prints as written.
func (p *inlineParser) emit() string {
	// openersBottom records, per delimiter kind, how far back a search for an
	// opener has already been shown to fail, so each closer does not rescan from
	// the start: the same bound CommonMark uses to keep this linear.
	type kind struct {
		c       byte
		mod     int
		canOpen bool
	}
	openersBottom := map[kind]int{}
	ts := p.tokens
	for j := range ts {
		closer := &ts[j]
		if closer.delim == 0 || !closer.canClose {
			continue
		}
		for closer.count > 0 {
			k := kind{closer.delim, closer.orig % 3, closer.canOpen}
			bottom, seen := openersBottom[k]
			if !seen {
				bottom = -1
			}
			matched := -1
			for o := j - 1; o > bottom; o-- {
				op := &ts[o]
				if op.delim != closer.delim || op.count == 0 || !op.canOpen {
					continue
				}
				if (op.canClose || closer.canOpen) && (op.orig+closer.orig)%3 == 0 && (op.orig%3 != 0 || closer.orig%3 != 0) {
					continue
				}
				matched = o
				break
			}
			if matched < 0 {
				openersBottom[k] = j - 1
				break
			}
			op := &ts[matched]
			n := 1
			if op.count >= 2 && closer.count >= 2 {
				n = 2
			}
			op.count -= n
			closer.count -= n
			// Delimiters between a matched pair can no longer match outside it.
			for m := matched + 1; m < j; m++ {
				if ts[m].delim != 0 {
					ts[m].canOpen, ts[m].canClose = false, false
				}
			}
		}
	}

	var b strings.Builder
	for _, t := range ts {
		if t.delim == 0 {
			b.WriteString(t.text)
			continue
		}
		b.WriteString(strings.Repeat(string(t.delim), t.count))
	}
	return b.String()
}

func runLen(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\n') {
		i++
	}
	return i
}

// prevRune and nextRune return the character on either side of a delimiter run,
// or a space at the edge of the text, which is how CommonMark treats an edge.
func prevRune(s string, i int) rune {
	if i == 0 {
		return ' '
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

func nextRune(s string, i int) rune {
	if i >= len(s) {
		return ' '
	}
	r, _ := utf8.DecodeRuneInString(s[i:])
	return r
}

func isSpace(r rune) bool { return unicode.IsSpace(r) }

func isPunct(r rune) bool { return unicode.IsPunct(r) || unicode.IsSymbol(r) }

func isASCIIPunct(c byte) bool {
	return strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", c) >= 0
}
