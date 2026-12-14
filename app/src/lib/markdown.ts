// A small markdown parser for caller-written text, such as an approval's summary.
//
// It covers a subset of CommonMark plus GFM tables and strikethrough, and outputs a
// typed AST that components/Markdown.tsx turns into React elements. It never builds
// HTML. The safety rules follow from what the AST cannot hold:
//
//   - There is no HTML node, so raw HTML (block or inline, comments included) can
//     only become text, which React escapes.
//   - There is no image node. Image syntax becomes a link flagged `image`, so
//     rendering a summary fetches nothing.
//   - A link is kept only when its destination is an absolute http, https, or
//     mailto URL. Anything else, a relative URL included (on the decision page it
//     would resolve against the console's own origin), leaves its source as text.
//
// Anything outside the subset (reference definitions, footnotes, setext headings,
// autolinks, entities) is emitted as literal text, so rendering never hides any of
// the source except the syntax that produced visible formatting. The rendered
// digest is computed over the source, and this is what keeps it truthful.
//
// The input is bounded (16000 characters) and every scan is linear or bounded, so
// a hostile summary cannot hang the page. Nesting of lists and quotes is capped at
// MAX_DEPTH; deeper markers are shown as text.

export type Inline =
  | { t: "text"; v: string }
  | { t: "em" | "strong" | "del"; c: Inline[] }
  | { t: "code"; v: string }
  // src is the destination as written, href the parsed URL, host what the
  // renderer shows next to the link text (the host, or the mailto address).
  | { t: "link"; href: string; src: string; host: string; image: boolean; c: Inline[] }
  | { t: "br" };

export type Align = "" | "left" | "center" | "right";

export type Block =
  | { t: "paragraph"; c: Inline[] }
  | { t: "heading"; level: number; c: Inline[] }
  | { t: "code"; v: string; info: string }
  | { t: "list"; ordered: boolean; start: number; tight: boolean; items: Block[][] }
  | { t: "quote"; c: Block[] }
  | { t: "table"; align: Align[]; head: Inline[][]; rows: Inline[][][] }
  | { t: "hr" }
  // text is source shown exactly as written, line breaks kept: a block that
  // looks like raw HTML.
  | { t: "text"; v: string };

export const MAX_DEPTH = 8;

export function parseMarkdown(src: string): Block[] {
  const lines = src.replace(/\r\n?/g, "\n").split("\n").map(expandIndentTabs);
  return parseBlocks(lines, 0, { blankBetween: false });
}

// ── Block pass ─────────────────────────────────────────────────────────────

function expandIndentTabs(line: string): string {
  if (!line.includes("\t")) return line;
  let i = 0;
  let out = "";
  while (i < line.length && (line[i] === " " || line[i] === "\t")) {
    out += line[i] === "\t" ? " ".repeat(4 - (out.length % 4)) : " ";
    i++;
  }
  return out + line.slice(i);
}

function indentOf(line: string): number {
  let i = 0;
  while (i < line.length && line[i] === " ") i++;
  return i;
}

function isBlank(line: string): boolean {
  return line.trim() === "";
}

type Fence = { indent: number; ch: string; len: number; info: string };

function fenceOpen(line: string): Fence | null {
  const indent = indentOf(line);
  if (indent > 3) return null;
  const ch = line[indent];
  if (ch !== "`" && ch !== "~") return null;
  let k = indent;
  while (line[k] === ch) k++;
  const len = k - indent;
  if (len < 3) return null;
  const info = line.slice(k).trim();
  if (ch === "`" && info.includes("`")) return null;
  return { indent, ch, len, info };
}

function fenceCloses(line: string, f: Fence): boolean {
  const indent = indentOf(line);
  if (indent > 3) return false;
  let k = indent;
  while (line[k] === f.ch) k++;
  return k - indent >= f.len && line.slice(k).trim() === "";
}

function atxHeading(line: string): { level: number; text: string } | null {
  const indent = indentOf(line);
  if (indent > 3) return null;
  let k = indent;
  while (line[k] === "#") k++;
  const level = k - indent;
  if (level < 1 || level > 6) return null;
  if (k < line.length && line[k] !== " " && line[k] !== "\t") return null;
  let text = line.slice(k).trim();
  // An optional closing run of #, preceded by a space, is syntax.
  let e = text.length;
  while (e > 0 && text[e - 1] === "#") e--;
  if (e === 0) text = "";
  else if (e < text.length && text[e - 1] === " ") text = text.slice(0, e).trimEnd();
  return { level, text };
}

function isThematicBreak(line: string): boolean {
  const indent = indentOf(line);
  if (indent > 3) return false;
  const ch = line[indent];
  if (ch !== "-" && ch !== "*" && ch !== "_") return false;
  let count = 0;
  for (let i = indent; i < line.length; i++) {
    if (line[i] === ch) count++;
    else if (line[i] !== " " && line[i] !== "\t") return false;
  }
  return count >= 3;
}

function isQuote(line: string): boolean {
  const indent = indentOf(line);
  return indent <= 3 && line[indent] === ">";
}

function stripQuote(line: string): string {
  const rest = line.slice(indentOf(line) + 1);
  return rest.startsWith(" ") ? rest.slice(1) : rest;
}

// Raw HTML is not interpreted. A block that starts like a tag or a comment is
// kept as one literal text block, so nothing inside it (such as `**` in a
// comment) is consumed as syntax.
function isHtmlStart(line: string): boolean {
  return /^ {0,3}<[A-Za-z/!?]/.test(line);
}

type Marker = {
  ordered: boolean;
  // ch is the bullet character, or the delimiter after an ordered number.
  ch: string;
  start: number;
  contentIndent: number;
  rest: string;
};

function listMarker(line: string): Marker | null {
  const m = /^( {0,3})([-+*]|\d{1,9}[.)])(?:( +)(.*))?$/.exec(line);
  if (!m) return null;
  const indent = m[1].length;
  const marker = m[2];
  const spaces = m[3] ?? "";
  let rest = m[4] ?? "";
  const ordered = marker.length > 1 || (marker >= "0" && marker <= "9");
  let contentIndent = indent + marker.length + spaces.length;
  if (rest === "") {
    contentIndent = indent + marker.length + 1;
  } else if (spaces.length >= 5) {
    // The content is an indented code block; the marker takes one space.
    contentIndent = indent + marker.length + 1;
    rest = spaces.slice(1) + rest;
  }
  return {
    ordered,
    ch: ordered ? marker[marker.length - 1] : marker,
    start: ordered ? parseInt(marker.slice(0, -1), 10) : 1,
    contentIndent,
    rest,
  };
}

function splitRow(line: string): string[] {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|") && !s.endsWith("\\|")) s = s.slice(0, -1);
  const cells: string[] = [];
  let cur = "";
  for (let i = 0; i < s.length; i++) {
    if (s[i] === "\\" && s[i + 1] === "|") {
      // Left escaped: the inline pass turns \| into |.
      cur += "\\|";
      i++;
    } else if (s[i] === "|") {
      cells.push(cur.trim());
      cur = "";
    } else {
      cur += s[i];
    }
  }
  cells.push(cur.trim());
  return cells;
}

function delimiterRow(line: string): Align[] | null {
  if (!line.includes("|") || !line.includes("-") || indentOf(line) > 3) return null;
  const out: Align[] = [];
  for (const cell of splitRow(line)) {
    if (!/^:?-+:?$/.test(cell)) return null;
    const left = cell.startsWith(":");
    const right = cell.endsWith(":");
    out.push(left && right ? "center" : right ? "right" : left ? "left" : "");
  }
  return out;
}

function tableAt(lines: string[], i: number): Align[] | null {
  const head = lines[i];
  if (!head.includes("|") || indentOf(head) > 3 || i + 1 >= lines.length) return null;
  const align = delimiterRow(lines[i + 1]);
  if (!align || splitRow(head).length !== align.length) return null;
  return align;
}

// interrupts reports whether lines[i] starts a block that ends a paragraph.
function interrupts(lines: string[], i: number, depth: number): boolean {
  const line = lines[i];
  if (indentOf(line) > 3) return false;
  if (fenceOpen(line) || atxHeading(line) || isThematicBreak(line) || isHtmlStart(line)) return true;
  if (depth < MAX_DEPTH) {
    if (isQuote(line)) return true;
    const m = listMarker(line);
    // An empty item, or an ordered list not starting at 1, cannot interrupt a
    // paragraph, so "since 2019. it" mid-sentence wrap is not a list.
    if (m && m.rest.trim() !== "" && (!m.ordered || m.start === 1)) return true;
  }
  return tableAt(lines, i) !== null;
}

function parseBlocks(lines: string[], depth: number, info: { blankBetween: boolean }): Block[] {
  const blocks: Block[] = [];
  const n = lines.length;
  let sawBlank = false;
  const push = (b: Block) => {
    if (sawBlank && blocks.length > 0) info.blankBetween = true;
    sawBlank = false;
    blocks.push(b);
  };
  let i = 0;
  while (i < n) {
    const line = lines[i];

    if (isBlank(line)) {
      sawBlank = true;
      i++;
      continue;
    }

    const fence = fenceOpen(line);
    if (fence) {
      const body: string[] = [];
      let j = i + 1;
      // An unclosed fence runs to the end, as in CommonMark.
      while (j < n && !fenceCloses(lines[j], fence)) {
        const l = lines[j];
        body.push(l.slice(Math.min(fence.indent, indentOf(l))));
        j++;
      }
      push({ t: "code", v: body.join("\n"), info: fence.info });
      i = j + 1;
      continue;
    }

    if (indentOf(line) >= 4) {
      const body: string[] = [];
      let j = i;
      while (j < n && (isBlank(lines[j]) || indentOf(lines[j]) >= 4)) {
        body.push(lines[j].slice(Math.min(4, indentOf(lines[j]))));
        j++;
      }
      while (body.length > 0 && isBlank(body[body.length - 1])) body.pop();
      push({ t: "code", v: body.join("\n"), info: "" });
      i = j;
      continue;
    }

    const heading = atxHeading(line);
    if (heading) {
      push({ t: "heading", level: heading.level, c: parseInline(heading.text) });
      i++;
      continue;
    }

    if (isThematicBreak(line)) {
      push({ t: "hr" });
      i++;
      continue;
    }

    if (isHtmlStart(line)) {
      let j = i;
      while (j < n && !isBlank(lines[j])) j++;
      push({ t: "text", v: lines.slice(i, j).join("\n") });
      i = j;
      continue;
    }

    if (depth < MAX_DEPTH && isQuote(line)) {
      const inner: string[] = [];
      let j = i;
      while (j < n) {
        const l = lines[j];
        if (isQuote(l)) inner.push(stripQuote(l));
        // Lazy continuation: an unmarked line continues the quoted paragraph.
        else if (!isBlank(l) && !isBlank(inner[inner.length - 1]) && !interrupts(lines, j, depth)) inner.push(l);
        else break;
        j++;
      }
      push({ t: "quote", c: parseBlocks(inner, depth + 1, { blankBetween: false }) });
      i = j;
      continue;
    }

    const first = depth < MAX_DEPTH ? listMarker(line) : null;
    if (first) {
      const items: Block[][] = [];
      let tight = true;
      let j = i;
      let m: Marker | null = first;
      while (m) {
        const itemLines = [m.rest];
        j++;
        while (j < n) {
          const l = lines[j];
          if (isBlank(l)) {
            let k = j;
            while (k < n && isBlank(lines[k])) k++;
            if (k < n && indentOf(lines[k]) >= m.contentIndent) {
              for (; j < k; j++) itemLines.push("");
              continue;
            }
            break;
          }
          if (indentOf(l) >= m.contentIndent) {
            itemLines.push(l.slice(m.contentIndent));
          } else if (!isBlank(itemLines[itemLines.length - 1]) && !interrupts(lines, j, depth) && !listMarker(l)) {
            // Lazy continuation of the item's paragraph.
            itemLines.push(l.trimStart());
          } else {
            break;
          }
          j++;
        }
        const itemInfo = { blankBetween: false };
        items.push(parseBlocks(itemLines, depth + 1, itemInfo));
        if (itemInfo.blankBetween) tight = false;

        let k = j;
        while (k < n && isBlank(lines[k])) k++;
        const next: Marker | null = k < n ? listMarker(lines[k]) : null;
        if (next && next.ordered === first.ordered && next.ch === first.ch && !isThematicBreak(lines[k])) {
          if (k > j) tight = false;
          j = k;
          m = next;
        } else {
          m = null;
        }
      }
      push({ t: "list", ordered: first.ordered, start: first.start, tight, items });
      i = j;
      continue;
    }

    const align = tableAt(lines, i);
    if (align) {
      const cols = align.length;
      const cells = (l: string) => {
        const raw = splitRow(l);
        // Extra cells are folded into the last one rather than dropped, so a
        // malformed row still shows all of its text.
        if (raw.length > cols) raw.splice(cols - 1, raw.length, raw.slice(cols - 1).join(" | "));
        while (raw.length < cols) raw.push("");
        return raw.map(parseInline);
      };
      const head = cells(line);
      const rows: Inline[][][] = [];
      let j = i + 2;
      while (j < n && !isBlank(lines[j]) && !interrupts(lines, j, depth)) {
        rows.push(cells(lines[j]));
        j++;
      }
      push({ t: "table", align, head, rows });
      i = j;
      continue;
    }

    const para = [line.trimStart()];
    let j = i + 1;
    while (j < n && !isBlank(lines[j]) && !interrupts(lines, j, depth)) {
      para.push(lines[j].trimStart());
      j++;
    }
    push({ t: "paragraph", c: parseInline(para.join("\n").trimEnd()) });
    i = j;
  }
  return blocks;
}

// ── Inline pass ────────────────────────────────────────────────────────────
//
// A delimiter-stack scanner after the CommonMark reference algorithm: code spans
// first, then links and images through a bracket stack, then emphasis and
// strikethrough through a delimiter stack. Inline content lives in a doubly linked
// list while it is being built, so wrapping a range in emphasis or a link is cheap.

type Node = {
  v: Inline | null;
  // d is set while the node is a run of delimiter characters; its text is
  // d.ch repeated d.count times.
  d: Delim | null;
  prev: Node | null;
  next: Node | null;
};

type Delim = {
  ch: string;
  count: number;
  orig: number;
  canOpen: boolean;
  canClose: boolean;
  node: Node;
  prev: Delim | null;
  next: Delim | null;
};

type Bracket = {
  node: Node;
  image: boolean;
  active: boolean;
  delimBefore: Delim | null;
  prev: Bracket | null;
};

const ASCII_PUNCT = "!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~";

function isPunct(ch: string): boolean {
  return ASCII_PUNCT.includes(ch) || /[\p{P}\p{S}]/u.test(ch);
}

function isSpace(ch: string): boolean {
  return ch === "" || /\s/.test(ch);
}

// safeHref returns the URL a link may point at, or null when the destination is
// not an absolute http, https, or mailto URL.
export function safeHref(raw: string): { href: string; host: string } | null {
  const lower = raw.slice(0, 8).toLowerCase();
  if (!lower.startsWith("http://") && !lower.startsWith("https://") && !lower.startsWith("mailto:")) {
    return null;
  }
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    return null;
  }
  if (u.protocol === "mailto:") {
    const addr = decodeSafe(u.pathname);
    return addr ? { href: u.href, host: addr } : null;
  }
  if ((u.protocol === "http:" || u.protocol === "https:") && u.hostname) {
    return { href: u.href, host: u.host };
  }
  return null;
}

function decodeSafe(s: string): string {
  try {
    return decodeURIComponent(s);
  } catch {
    return s;
  }
}

function unescapePunct(s: string): string {
  let out = "";
  for (let i = 0; i < s.length; i++) {
    if (s[i] === "\\" && i + 1 < s.length && ASCII_PUNCT.includes(s[i + 1])) {
      out += s[i + 1];
      i++;
    } else {
      out += s[i];
    }
  }
  return out;
}

// linkDestination parses `(dest)` at src[p]. Titles are not supported (a title
// would be text the approver never sees), so anything after the destination other
// than spaces makes it not a link.
function linkDestination(src: string, p: number): { url: string; end: number } | null {
  if (src[p] !== "(") return null;
  const n = src.length;
  let q = p + 1;
  while (q < n && (src[q] === " " || src[q] === "\t" || src[q] === "\n")) q++;
  let url: string;
  if (src[q] === "<") {
    let r = q + 1;
    while (r < n && src[r] !== ">" && src[r] !== "<" && src[r] !== "\n") r++;
    if (src[r] !== ">") return null;
    url = unescapePunct(src.slice(q + 1, r));
    q = r + 1;
  } else {
    const s = q;
    let depth = 0;
    while (q < n) {
      const ch = src[q];
      if (ch === "\\" && q + 1 < n && ASCII_PUNCT.includes(src[q + 1])) {
        q += 2;
        continue;
      }
      if (ch <= " ") break;
      if (ch === "(") {
        if (++depth > 32) return null;
      } else if (ch === ")") {
        if (depth === 0) break;
        depth--;
      }
      q++;
    }
    url = unescapePunct(src.slice(s, q));
  }
  while (q < n && (src[q] === " " || src[q] === "\t" || src[q] === "\n")) q++;
  if (src[q] !== ")") return null;
  return { url, end: q + 1 };
}

export function parseInline(src: string): Inline[] {
  let head: Node | null = null;
  let tail: Node | null = null;
  let delims: Delim | null = null;
  let brackets: Bracket | null = null;
  let text = "";

  const append = (v: Inline | null): Node => {
    const node: Node = { v, d: null, prev: tail, next: null };
    if (tail) tail.next = node;
    else head = node;
    tail = node;
    return node;
  };
  const flush = () => {
    if (text) {
      append({ t: "text", v: text });
      text = "";
    }
  };
  const unlink = (node: Node) => {
    if (node.prev) node.prev.next = node.next;
    else head = node.next;
    if (node.next) node.next.prev = node.prev;
    else tail = node.prev;
  };
  const removeDelim = (d: Delim) => {
    if (d.prev) d.prev.next = d.next;
    if (d.next) d.next.prev = d.prev;
    else delims = d.prev;
  };
  const toInline = (node: Node): Inline =>
    node.d ? { t: "text", v: node.d.ch.repeat(node.d.count) } : (node.v as Inline);
  // takeAfter unlinks every node after `from` up to (not including) `to`, or to
  // the end when `to` is null, and returns them as inline content.
  const takeAfter = (from: Node, to: Node | null): Inline[] => {
    const out: Inline[] = [];
    let cur = from.next;
    while (cur && cur !== to) {
      out.push(toInline(cur));
      cur = cur.next;
    }
    from.next = to;
    if (to) to.prev = from;
    else tail = from;
    return out;
  };

  const processEmphasis = (bottom: Delim | null) => {
    const openersBottom = new Map<string, Delim | null>();
    let closer: Delim | null = null;
    for (let d = delims; d && d !== bottom; d = d.prev) closer = d;
    while (closer) {
      if (!closer.canClose) {
        closer = closer.next;
        continue;
      }
      const key = closer.ch + (closer.canOpen ? "1" : "0") + (closer.orig % 3);
      const floor = openersBottom.has(key) ? openersBottom.get(key)! : bottom;
      let opener = closer.prev;
      let found = false;
      while (opener && opener !== bottom && opener !== floor) {
        const odd =
          (closer.canOpen || opener.canClose) && closer.orig % 3 !== 0 && (opener.orig + closer.orig) % 3 === 0;
        if (opener.ch === closer.ch && opener.canOpen && !odd) {
          found = true;
          break;
        }
        opener = opener.prev;
      }
      const old: Delim = closer;
      if (found && opener) {
        const use = closer.ch === "~" ? 2 : closer.count >= 2 && opener.count >= 2 ? 2 : 1;
        opener.count -= use;
        closer.count -= use;
        const kids = takeAfter(opener.node, closer.node);
        const wrapped: Inline = { t: closer.ch === "~" ? "del" : use === 2 ? "strong" : "em", c: kids };
        const node: Node = { v: wrapped, d: null, prev: opener.node, next: closer.node };
        opener.node.next = node;
        closer.node.prev = node;
        // Delimiters between the two are now plain text inside the wrapper.
        opener.next = closer;
        closer.prev = opener;
        if (opener.count === 0) {
          unlink(opener.node);
          removeDelim(opener);
        }
        if (closer.count === 0) {
          const next: Delim | null = closer.next;
          unlink(closer.node);
          removeDelim(closer);
          closer = next;
        }
      } else {
        closer = closer.next;
        openersBottom.set(key, old.prev);
        if (!old.canOpen) removeDelim(old);
      }
    }
    while (delims && delims !== bottom) removeDelim(delims);
  };

  const n = src.length;
  // noCloser[k] records that no backtick run of length k follows the scan
  // position, so an unmatched run is searched for at most once per length.
  const noCloser: boolean[] = [];
  let i = 0;
  while (i < n) {
    const c = src[i];

    if (c === "\\") {
      if (i + 1 < n && ASCII_PUNCT.includes(src[i + 1])) {
        text += src[i + 1];
        i += 2;
      } else if (src[i + 1] === "\n") {
        // A backslash at the end of a line is a hard break.
        flush();
        append({ t: "br" });
        i += 2;
        while (i < n && src[i] === " ") i++;
      } else {
        text += c;
        i++;
      }
      continue;
    }

    if (c === "\n") {
      let e = text.length;
      while (e > 0 && text[e - 1] === " ") e--;
      text = text.slice(0, e);
      flush();
      append({ t: "br" });
      i++;
      while (i < n && src[i] === " ") i++;
      continue;
    }

    if (c === "`") {
      let k = i;
      while (src[k] === "`") k++;
      const len = k - i;
      let close = -1;
      if (!noCloser[len]) {
        let p = k;
        while (p < n) {
          if (src[p] !== "`") {
            p++;
            continue;
          }
          let q = p;
          while (src[q] === "`") q++;
          if (q - p === len) {
            close = p;
            break;
          }
          p = q;
        }
        if (close < 0) noCloser[len] = true;
      }
      if (close < 0) {
        text += src.slice(i, k);
        i = k;
        continue;
      }
      let code = src.slice(k, close).replace(/\n/g, " ");
      if (code.length >= 2 && code[0] === " " && code[code.length - 1] === " " && code.trim() !== "") {
        code = code.slice(1, -1);
      }
      flush();
      append({ t: "code", v: code });
      i = close + len;
      continue;
    }

    if (c === "[" || (c === "!" && src[i + 1] === "[")) {
      const image = c === "!";
      flush();
      const node = append({ t: "text", v: image ? "![" : "[" });
      brackets = { node, image, active: true, delimBefore: delims, prev: brackets };
      i += image ? 2 : 1;
      continue;
    }

    if (c === "]") {
      flush();
      const op: Bracket | null = brackets;
      if (op && op.active) {
        const dest = linkDestination(src, i + 1);
        const safe = dest ? safeHref(dest.url) : null;
        if (dest && safe) {
          processEmphasis(op.delimBefore);
          const kids = takeAfter(op.node, null);
          op.node.v = { t: "link", href: safe.href, src: dest.url, host: safe.host, image: op.image, c: kids };
          brackets = op.prev;
          // No links inside links: earlier openers can no longer make one.
          if (!op.image) for (let b = brackets; b; b = b.prev) if (!b.image) b.active = false;
          i = dest.end;
          continue;
        }
      }
      if (op) brackets = op.prev;
      // Not a link: the brackets and anything after them stay as text.
      text += "]";
      i++;
      continue;
    }

    if (c === "*" || c === "_" || c === "~") {
      let k = i;
      while (src[k] === c) k++;
      const count = k - i;
      if (c === "~" && count !== 2) {
        text += src.slice(i, k);
        i = k;
        continue;
      }
      const before = i > 0 ? src[i - 1] : "";
      const after = k < n ? src[k] : "";
      const left = !isSpace(after) && (!isPunct(after) || isSpace(before) || isPunct(before));
      const right = !isSpace(before) && (!isPunct(before) || isSpace(after) || isPunct(after));
      let canOpen = left;
      let canClose = right;
      if (c === "_") {
        canOpen = left && (!right || isPunct(before));
        canClose = right && (!left || isPunct(after));
      }
      flush();
      const node = append(null);
      const d: Delim = { ch: c, count, orig: count, canOpen, canClose, node, prev: delims, next: null };
      node.d = d;
      if (delims) delims.next = d;
      delims = d;
      i = k;
      continue;
    }

    let k = i + 1;
    while (k < n && !"\\\n`[]!*_~".includes(src[k])) k++;
    text += src.slice(i, k);
    i = k;
  }
  flush();
  processEmphasis(null);

  const out: Inline[] = [];
  // head is assigned inside the closures above, which TypeScript does not track.
  for (let node = head as Node | null; node; node = node.next) {
    const v = toInline(node);
    const last = out[out.length - 1];
    if (v.t === "text" && last && last.t === "text") last.v += v.v;
    else if (v.t !== "text" || v.v !== "") out.push(v);
  }
  return out;
}
