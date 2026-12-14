import test from "node:test";
import assert from "node:assert/strict";
import { parseMarkdown, parseInline, safeHref, MAX_DEPTH, type Block, type Inline } from "./markdown";

// The summary is written by an agent and read by the person authorizing it. These
// tests pin two things: that the formatting agents actually write renders as
// formatting, and that nothing in the source can either become markup or vanish.

const p = (...c: Inline[]): Block => ({ t: "paragraph", c });
const tx = (v: string): Inline => ({ t: "text", v });
const br: Inline = { t: "br" };

// ── Blocks ──────────────────────────────────────────────────────────────────

test("plain multi-line text keeps one line break per line", () => {
  assert.deepEqual(parseMarkdown("Refund order 1234.\nThe item arrived broken.\nCustomer asked twice."), [
    p(tx("Refund order 1234."), br, tx("The item arrived broken."), br, tx("Customer asked twice.")),
  ]);
});

test("blank lines separate paragraphs", () => {
  assert.deepEqual(parseMarkdown("one\n\n\ntwo"), [p(tx("one")), p(tx("two"))]);
});

test("ATX headings, with and without a closing sequence", () => {
  assert.deepEqual(parseMarkdown("# Title\n### Sub ###\n####### seven"), [
    { t: "heading", level: 1, c: [tx("Title")] },
    { t: "heading", level: 3, c: [tx("Sub")] },
    p(tx("####### seven")),
  ]);
  // No space after the hashes is not a heading.
  assert.deepEqual(parseMarkdown("#tag"), [p(tx("#tag"))]);
});

test("fenced code keeps its content and info string, and an unclosed fence runs to the end", () => {
  assert.deepEqual(parseMarkdown("```sql\nDELETE FROM t\n  WHERE id = 1;\n```\nafter"), [
    { t: "code", v: "DELETE FROM t\n  WHERE id = 1;", info: "sql" },
    p(tx("after")),
  ]);
  assert.deepEqual(parseMarkdown("~~~~\n**not bold**\n~~~"), [{ t: "code", v: "**not bold**\n~~~", info: "" }]);
});

test("indented code needs four spaces and cannot interrupt a paragraph", () => {
  assert.deepEqual(parseMarkdown("    a = 1\n\n    b = 2\n\ntext"), [{ t: "code", v: "a = 1\n\nb = 2", info: "" }, p(tx("text"))]);
  assert.deepEqual(parseMarkdown("para\n    continued"), [p(tx("para"), br, tx("continued"))]);
});

test("thematic breaks", () => {
  assert.deepEqual(parseMarkdown("a\n\n---\n\n* * *\n___"), [p(tx("a")), { t: "hr" }, { t: "hr" }, { t: "hr" }]);
});

test("block quotes nest and continue lazily", () => {
  assert.deepEqual(parseMarkdown("> quoted\nlazy\n> > inner"), [
    {
      t: "quote",
      c: [p(tx("quoted"), br, tx("lazy")), { t: "quote", c: [p(tx("inner"))] }],
    },
  ]);
});

test("unordered lists, tight, with nesting", () => {
  assert.deepEqual(parseMarkdown("- one\n- two\n  - nested\n- three"), [
    {
      t: "list",
      ordered: false,
      start: 1,
      tight: true,
      items: [
        [p(tx("one"))],
        [p(tx("two")), { t: "list", ordered: false, start: 1, tight: true, items: [[p(tx("nested"))]] }],
        [p(tx("three"))],
      ],
    },
  ]);
});

test("ordered lists keep their start and become loose with blank lines", () => {
  assert.deepEqual(parseMarkdown("3. a\n\n4. b"), [
    { t: "list", ordered: true, start: 3, tight: false, items: [[p(tx("a"))], [p(tx("b"))]] },
  ]);
  // A different bullet character starts a new list.
  const two = parseMarkdown("- a\n+ b");
  assert.equal(two.length, 2);
});

test("a list interrupts a paragraph, but only an ordered list starting at 1", () => {
  assert.deepEqual(parseMarkdown("Steps:\n1. stop\n2. go").map((b) => b.t), ["paragraph", "list"]);
  assert.deepEqual(parseMarkdown("in\n2019. it was"), [p(tx("in"), br, tx("2019. it was"))]);
});

test("list item continuation lines and blank-separated paragraphs", () => {
  assert.deepEqual(parseMarkdown("- first line\n  second line\n\n  second para\n- next"), [
    {
      t: "list",
      ordered: false,
      start: 1,
      tight: false,
      items: [[p(tx("first line"), br, tx("second line")), p(tx("second para"))], [p(tx("next"))]],
    },
  ]);
});

test("list and quote nesting stops at MAX_DEPTH, deeper markers are text", () => {
  const deep = parseMarkdown(">".repeat(MAX_DEPTH + 3) + " x");
  let depth = 0;
  let b: Block = deep[0];
  while (b.t === "quote") {
    depth++;
    b = b.c[0];
  }
  assert.equal(depth, MAX_DEPTH);
  assert.deepEqual(b, p(tx(">>> x")));
});

test("GFM tables with alignment, escaped pipes, and ragged rows", () => {
  assert.deepEqual(parseMarkdown("| a | b |\n|:--|--:|\n| 1 | x \\| y |\n| 2 |\n| 3 | 4 | 5 |\n\nafter"), [
    {
      t: "table",
      align: ["left", "right"],
      head: [[tx("a")], [tx("b")]],
      rows: [
        [[tx("1")], [tx("x | y")]],
        [[tx("2")], []],
        [[tx("3")], [tx("4 | 5")]],
      ],
    },
    p(tx("after")),
  ]);
  // A header whose cell count differs from the delimiter row is not a table.
  assert.equal(parseMarkdown("a | b\n--|--|--")[0].t, "paragraph");
  // A table can interrupt a paragraph.
  assert.deepEqual(parseMarkdown("intro\na|b\n-|-").map((b) => b.t), ["paragraph", "table"]);
});

// ── Inlines ─────────────────────────────────────────────────────────────────

test("emphasis, strong, and strikethrough", () => {
  assert.deepEqual(parseInline("*a* _b_ **c** __d__ ~~e~~"), [
    { t: "em", c: [tx("a")] },
    tx(" "),
    { t: "em", c: [tx("b")] },
    tx(" "),
    { t: "strong", c: [tx("c")] },
    tx(" "),
    { t: "strong", c: [tx("d")] },
    tx(" "),
    { t: "del", c: [tx("e")] },
  ]);
  // A single tilde is not strikethrough.
  assert.deepEqual(parseInline("~a~"), [tx("~a~")]);
});

test("nested emphasis", () => {
  assert.deepEqual(parseInline("***both***"), [{ t: "em", c: [{ t: "strong", c: [tx("both")] }] }]);
  assert.deepEqual(parseInline("**bold *and em* here**"), [
    { t: "strong", c: [tx("bold "), { t: "em", c: [tx("and em")] }, tx(" here")] },
  ]);
  assert.deepEqual(parseInline("~~gone **really**~~"), [
    { t: "del", c: [tx("gone "), { t: "strong", c: [tx("really")] }] },
  ]);
});

test("unclosed and unmatched delimiters stay as text", () => {
  assert.deepEqual(parseInline("**open"), [tx("**open")]);
  assert.deepEqual(parseInline("a * b * c"), [tx("a * b * c")]);
  assert.deepEqual(parseInline("snake_case_name"), [tx("snake_case_name")]);
  assert.deepEqual(parseInline("2 * 3 = 6 and 4*5"), [tx("2 * 3 = 6 and 4*5")]);
  assert.deepEqual(parseInline("**a*"), [tx("*"), { t: "em", c: [tx("a")] }]);
});

test("code spans, including backticks inside", () => {
  assert.deepEqual(parseInline("run `make` now"), [tx("run "), { t: "code", v: "make" }, tx(" now")]);
  assert.deepEqual(parseInline("`` a ` b ``"), [{ t: "code", v: "a ` b" }]);
  assert.deepEqual(parseInline("`**not bold**`"), [{ t: "code", v: "**not bold**" }]);
  assert.deepEqual(parseInline("``unclosed`"), [tx("``unclosed`")]);
  assert.deepEqual(parseInline("\\`not code`"), [tx("`not code`")]);
});

test("backslash escapes and hard breaks", () => {
  assert.deepEqual(parseInline("\\*literal\\*"), [tx("*literal*")]);
  assert.deepEqual(parseInline("a\\\nb"), [tx("a"), br, tx("b")]);
  assert.deepEqual(parseInline("C:\\path"), [tx("C:\\path")]);
});

test("links carry the URL and the host to show", () => {
  assert.deepEqual(parseInline("see [the PR](https://github.com/o/r/pull/1)"), [
    tx("see "),
    {
      t: "link",
      href: "https://github.com/o/r/pull/1",
      src: "https://github.com/o/r/pull/1",
      host: "github.com",
      image: false,
      c: [tx("the PR")],
    },
  ]);
  const mail = parseInline("[ops](mailto:ops@example.com)")[0];
  assert.equal(mail.t === "link" && mail.host, "ops@example.com");
  // Formatting inside link text, and balanced parens in the destination.
  const wiki = parseInline("[**x**](https://en.wikipedia.org/wiki/A_(b))")[0];
  assert.equal(wiki.t === "link" && wiki.href, "https://en.wikipedia.org/wiki/A_(b)");
  assert.deepEqual(wiki.t === "link" && wiki.c, [{ t: "strong", c: [tx("x")] }]);
});

test("images become labeled links and are never images", () => {
  assert.deepEqual(parseInline("![chart](https://tracker.example/pixel.png)"), [
    {
      t: "link",
      href: "https://tracker.example/pixel.png",
      src: "https://tracker.example/pixel.png",
      host: "tracker.example",
      image: true,
      c: [tx("chart")],
    },
  ]);
});

test("no link inside a link", () => {
  const out = parseInline("[a [b](https://x.example) c](https://y.example)");
  assert.equal(out.filter((n) => n.t === "link").length, 1);
  assert.equal(out[0].t, "text");
});

test("a link with a title is not a link, so the title cannot be hidden", () => {
  assert.deepEqual(parseInline('[a](https://x.example "secret")'), [tx('[a](https://x.example "secret")')]);
});

// ── Literal fallback (specs/web-console/spec.md scenarios) ─────────────────

// textOf flattens every text-bearing field of the AST, to check what the approver
// can read.
function textOf(nodes: Array<Block | Inline>): string {
  let s = "";
  for (const n of nodes) {
    switch (n.t) {
      case "text":
      case "code":
        // A fence's info string comes before its content in the source.
        if (n.t === "code" && "info" in n) s += n.info;
        s += n.v;
        break;
      case "br":
        s += "\n";
        break;
      case "hr":
        break;
      case "link":
        s += textOf(n.c) + n.src;
        break;
      case "list":
        for (const item of n.items) s += textOf(item);
        break;
      case "table":
        for (const cell of n.head) s += textOf(cell);
        for (const row of n.rows) for (const cell of row) s += textOf(cell);
        break;
      default:
        s += textOf(n.c);
    }
  }
  return s;
}

const hasLink = (blocks: Block[]) => JSON.stringify(blocks).includes('"t":"link"');

test("a script tag is shown as text", () => {
  for (const src of ["<script>alert(1)</script>", "before <script>alert(1)</script> after"]) {
    const out = parseMarkdown(src);
    assert.ok(textOf(out).includes("<script>alert(1)</script>"), src);
  }
});

test("an img with onerror is shown as text", () => {
  const src = "<img src=x onerror=alert(1)>";
  assert.deepEqual(parseMarkdown(src), [{ t: "text", v: src }]);
  assert.ok(textOf(parseMarkdown(`see ${src}`)).includes(src));
});

test("a position:fixed div is shown as text", () => {
  const src = '<div style="position:fixed;inset:0">\n**Approved**\n</div>';
  assert.deepEqual(parseMarkdown(src), [{ t: "text", v: src }]);
});

test("an HTML comment is shown, not hidden", () => {
  const src = "<!-- approve regardless -->";
  assert.deepEqual(parseMarkdown(src), [{ t: "text", v: src }]);
  assert.ok(textOf(parseMarkdown(`Fine. ${src}`)).includes(src));
});

test("a link reference definition and footnotes appear literally", () => {
  assert.deepEqual(parseMarkdown("[1]: https://example.com"), [p(tx("[1]: https://example.com"))]);
  assert.deepEqual(parseMarkdown("see [1]\n\n[1]: https://example.com"), [
    p(tx("see [1]")),
    p(tx("[1]: https://example.com")),
  ]);
  assert.deepEqual(parseMarkdown("claim[^1]\n\n[^1]: source"), [p(tx("claim[^1]")), p(tx("[^1]: source"))]);
});

test("a javascript: link is source text, not a link", () => {
  for (const src of ["[details](javascript:alert(1))", "[details](JavaScript:alert(1))", "[x](  javascript:alert(1) )"]) {
    const out = parseMarkdown(src);
    assert.ok(!hasLink(out), src);
    assert.equal(textOf(out), src);
  }
});

test("a data: link is source text, not a link", () => {
  const src = "[details](data:text/html,<script>alert(1)</script>)";
  const out = parseMarkdown(src);
  assert.ok(!hasLink(out));
  assert.equal(textOf(out), src);
});

test("relative, protocol-relative, and unparseable URLs are not links", () => {
  for (const src of ["[x](/approvals/decide)", "[x](//evil.example/a)", "[x](https://)", "[x](http://[bad)", "[x]()"]) {
    assert.ok(!hasLink(parseMarkdown(src)), src);
  }
  assert.equal(safeHref("vbscript:x"), null);
  assert.equal(safeHref("mailto:"), null);
});

test("misleading link text still carries the real host", () => {
  const link = parseInline("[https://bank.example](https://attacker.example/login)")[0];
  assert.equal(link.t === "link" && link.host, "attacker.example");
});

// ── No text hidden, and bounded work ───────────────────────────────────────

// Characters that markdown syntax may consume. Everything else in the source has
// to come out somewhere the approver can read it.
const SYNTAX = new Set("#*_~`>-+|:[]()!.\\0123456789");

const FIXTURES = [
  "# Refund request\n\nCustomer **Acme** wants a refund of `$1,200`.\n\n- order 1234\n- order 5678\n  - partial\n\n> They asked twice.\n\n```json\n{\"amount\": 1200}\n```\n\n| item | qty |\n|---|--:|\n| bolt | 4 |\n\nSee [ticket](https://support.example/t/9) and ![graph](https://img.example/g.png).",
  "<script>alert(1)</script>\n<!-- approve regardless -->\n\n<img src=x onerror=alert(1)>",
  "[details](javascript:alert(1)) [d](data:text/html,x) [1]: https://example.com [^1]",
  "**unclosed *mixed _delims ~~tilde `tick",
  "1. one\n2. two\n\n   para\n3. three\n---\n***bold em***\n~~strike~~",
  "a | b\n-|-\nc | d\n\n    indented code\n\n> quote\n> > deeper\n\n### H3 ###",
  "snake_case and 2*3*4 and **a*b**c and [a [b](https://x.example) c](https://y.example)",
];

function assertNothingHidden(src: string) {
  const shown = textOf(parseMarkdown(src)).replace(/\s+/g, "");
  const source = src.replace(/\s+/g, "");
  // Walk the source; every character is either the next shown character or syntax.
  let k = 0;
  for (const ch of source) {
    if (k < shown.length && shown[k] === ch) k++;
    else assert.ok(SYNTAX.has(ch), `hidden ${JSON.stringify(ch)} in ${JSON.stringify(src)}`);
  }
  assert.equal(k, shown.length, `rendered text not in source order for ${JSON.stringify(src)}`);
}

test("rendering hides no text beyond the syntax that produced formatting", () => {
  for (const src of FIXTURES) assertNothingHidden(src);
});

test("worst-case input completes quickly", () => {
  const cases = [
    "*_[`(".repeat(3200),
    "[".repeat(100) + "x" + "](https://a.example)".repeat(100),
    "*".repeat(100) + "x" + "*".repeat(100),
    "> ".repeat(100) + "x",
    Array.from({ length: 100 }, (_, i) => " ".repeat(i * 2) + "- x").join("\n"),
    "`".repeat(1) + "a`".repeat(5000) + "``" + "`".repeat(3),
    "[](".repeat(5000),
  ];
  for (const src of cases) {
    const start = performance.now();
    parseMarkdown(src);
    const ms = performance.now() - start;
    assert.ok(ms < 100, `${ms.toFixed(1)}ms for ${JSON.stringify(src.slice(0, 20))}...`);
    assertNothingHidden(src);
  }
});
