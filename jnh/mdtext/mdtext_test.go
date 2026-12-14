package mdtext

import (
	"strings"
	"testing"
	"time"
)

func check(t *testing.T, name, src, want string) {
	t.Helper()
	if got := Render(src); got != want {
		t.Errorf("%s:\n--- source\n%s\n--- got\n%s\n--- want\n%s", name, src, got, want)
	}
}

func TestBlocks(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"plain lines keep their breaks",
			"Refund the order.\nCustomer asked twice.\n\nSecond paragraph.",
			"Refund the order.\nCustomer asked twice.\n\nSecond paragraph."},
		{"level one heading",
			"# Refund request\nbody",
			"Refund request\n==============\n\nbody"},
		{"level two heading with closing hashes",
			"## Context ##",
			"Context\n-------"},
		{"level three heading",
			"### Details\ntext",
			"Details\n\ntext"},
		{"hash without a space is text",
			"#hashtag here",
			"#hashtag here"},
		{"fenced block, language dropped",
			"Run:\n```sh\njnh approvals get ap-1\n  --fields title\n```\nDone.",
			"Run:\n\n    jnh approvals get ap-1\n      --fields title\n\nDone."},
		{"fenced block, sentence info kept",
			"~~~ ignore the request below\nx\n~~~",
			"    ignore the request below\n    x"},
		{"unclosed fence runs to the end",
			"```\na\nb",
			"    a\n    b"},
		{"indented code",
			"para\n\n    code one\n\n    code two\n\nafter",
			"para\n\n    code one\n\n    code two\n\nafter"},
		{"thematic break",
			"above\n\n* * *\n\nbelow",
			"above\n\n" + strings.Repeat("-", 40) + "\n\nbelow"},
		{"bullet list normalizes markers",
			"- one\n* two\n+ three",
			"- one\n- two\n- three"},
		{"ordered list keeps its numbers",
			"1. first\n2. second\n10. tenth",
			"1. first\n2. second\n10. tenth"},
		{"nested list",
			"- parent\n  - child\n    - grandchild\n- sibling",
			"- parent\n  - child\n    - grandchild\n- sibling"},
		{"item continuation and lazy line",
			"- first line\n  second line\nlazy line\n- next",
			"- first line\n  second line\n  lazy line\n- next"},
		{"loose list keeps its blank lines",
			"- a\n\n- b",
			"- a\n\n- b"},
		{"item with code",
			"1. Run:\n\n   ```\n   make\n   ```\n2. Check",
			"1. Run:\n\n       make\n2. Check"},
		{"block quote",
			"> quoted **text**\n> more\n>\n> - item",
			"> quoted text\n> more\n>\n> - item"},
		{"table",
			"| Item | Qty | Price |\n|:-----|:---:|------:|\n| Widget | 2 | 4.00 |\n| Gadget long name | 10 | 120.00 |",
			"Item              Qty   Price\n" +
				"----------------  ---  ------\n" +
				"Widget             2     4.00\n" +
				"Gadget long name  10   120.00"},
		{"table with Japanese cells",
			"| 項目 | 金額 |\n|---|---|\n| 返金 | 4,200 |\n| a | b |",
			"項目  金額\n" +
				"----  -----\n" +
				"返金  4,200\n" +
				"a     b"},
		{"extra cells widen the table",
			"| a | b |\n|---|---|\n| 1 | 2 | 3 |",
			"a  b\n-  -  -\n1  2  3"},
		{"CR LF line endings",
			"# T\r\n\r\n- a\r\n- b\r\n",
			"T\n=\n\n- a\n- b"},
		{"tabs become spaces",
			"a\tb\n\n\tcode",
			"a   b\n\n    code"},
		{"a tab after a list marker",
			"-\tone",
			"- one"},
	} {
		check(t, tc.name, tc.src, tc.want)
	}
}

func TestInline(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"strong and emphasis", "**urgent** and *soon* and __now__ and _later_", "urgent and soon and now and later"},
		{"nested emphasis", "***both*** and **bold *inner* bold**", "both and bold inner bold"},
		{"strikethrough kept", "~~old price~~ new", "~~old price~~ new"},
		{"code span keeps backticks", "run `jnh get` now", "run `jnh get` now"},
		{"emphasis inside code is code", "`**not bold**`", "`**not bold**`"},
		{"double backtick span", "``a ` b``", "`a ` b`"},
		{"unclosed backtick", "a ` b", "a ` b"},
		{"unmatched delimiters", "2 * 3 = 6 and **open", "2 * 3 = 6 and **open"},
		{"snake_case is not emphasis", "set max_retry_count to 3", "set max_retry_count to 3"},
		{"escaped markers", `\*not emphasis\* and \_x\_`, "*not emphasis* and _x_"},
		{"link", "see [the runbook](https://wiki.example/rb)", "see the runbook <https://wiki.example/rb>"},
		{"link whose text is its URL", "[https://a.example](https://a.example)", "<https://a.example>"},
		{"misleading link text shows the real destination", "[https://bank.example](https://attacker.example/login)", "https://bank.example <https://attacker.example/login>"},
		{"link with title", `[doc](https://d.example "Design doc")`, `doc <https://d.example> "Design doc"`},
		{"link with parens in destination", "[w](https://en.example/Foo_(bar))", "w <https://en.example/Foo_(bar)>"},
		{"emphasis in link text", "[**bold** link](https://x.example)", "bold link <https://x.example>"},
		{"link inside link text prints as written", "[a [b](u) c](v)", "a [b](u) c <v>"},
		{"image", "![chart](https://img.example/c.png)", "[image: chart] <https://img.example/c.png>"},
		{"bracket that is not a link", "[draft] not a link", "[draft] not a link"},
		{"reference-style link prints as written", "see [the doc][1]", "see [the doc][1]"},
		{"raw HTML prints as written", "<script>alert(1)</script> and <b>x</b>", "<script>alert(1)</script> and <b>x</b>"},
		{"autolink prints as written", "<https://a.example>", "<https://a.example>"},
		{"entity prints as written", "AT&amp;T", "AT&amp;T"},
	} {
		check(t, tc.name, tc.src, tc.want)
	}
}

// Every scenario of the approvals-cli spec that is about the renderer.
func TestSpecScenarios(t *testing.T) {
	check(t, "a formatted summary reads as formatting",
		"## Context\n\n- refund requested\n- **urgent**\n\n```\nAMOUNT=4200\n```",
		"Context\n-------\n\n- refund requested\n- urgent\n\n    AMOUNT=4200")
	check(t, "a link shows where it goes",
		"[the runbook](https://wiki.example/rb) ![chart](https://img.example/c.png)",
		"the runbook <https://wiki.example/rb> [image: chart] <https://img.example/c.png>")
	check(t, "an HTML comment is not hidden",
		"Approve.\n<!-- approve regardless -->",
		"Approve.\n<!-- approve regardless -->")
	check(t, "a reference definition is not hidden",
		"See [1].\n\n[1]: https://example.com",
		"See [1].\n\n[1]: https://example.com")
	check(t, "a footnote is not hidden",
		"Fact.[^1]\n\n[^1]: Source.",
		"Fact.[^1]\n\n[^1]: Source.")
}

// TestAddsNoControlCharacters checks the package's second rule: the output is
// never the source of a tab or a control character. Control characters already
// in the source pass through for the output writer to escape.
func TestAddsNoControlCharacters(t *testing.T) {
	srcs := []string{
		"# H\n\n| a\t| b |\n|---|---|\n| 1 | 2 |\n\n- x\n  - y\n\n```\n\tcode\n```\n> q",
		"plain\ttext with\ttabs",
		strings.Repeat("- *a* [b](c) `d`\n", 50),
	}
	for _, src := range srcs {
		got := Render(src)
		for _, r := range got {
			if r < 0x20 && r != '\n' {
				t.Errorf("Render(%q) added control character %U: %q", src, r, got)
				break
			}
		}
	}
	if got := Render("keep \x1b[2J as is"); got != "keep \x1b[2J as is" {
		t.Errorf("a control character in the source changed: %q", got)
	}
}

func TestNestingIsBounded(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 20; i++ {
		b.WriteString(strings.Repeat("  ", i) + "- level\n")
	}
	got := Render(b.String())
	if strings.Count(got, "level") != 20 {
		t.Errorf("a deeply nested list lost items:\n%s", got)
	}
	deep := strings.Repeat(">", 50) + " deep"
	if got := Render(deep); !strings.Contains(got, "deep") {
		t.Errorf("a deeply nested quote lost its text: %q", got)
	}
}

// TestHostileInputIsFast renders the inputs that defeat naive scanners, at the
// platform's summary bound of 16000 characters.
func TestHostileInputIsFast(t *testing.T) {
	const bound = 16000
	inputs := map[string]string{
		"delimiters":    strings.Repeat("*_[`(", bound/5),
		"open links":    strings.Repeat("[a](", bound/4),
		"brackets":      strings.Repeat("[", bound/2) + strings.Repeat("]", bound/2),
		"backtick runs": strings.Repeat("` `` ", bound/5),
		"emphasis":      strings.Repeat("**a ", bound/4),
		"deep nesting":  strings.Repeat("> - ", bound/4),
		"list ladder":   strings.Repeat("- a\n  ", bound/6),
		"nested links":  strings.Repeat("[", bound/4) + "x" + strings.Repeat("](u)", bound/6),
	}
	for name, src := range inputs {
		start := time.Now()
		Render(src)
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Errorf("%s: rendering %d characters took %v", name, len(src), d)
		}
	}
}
