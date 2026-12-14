import { Fragment, type ReactNode } from "react";
import { parseMarkdown, type Block, type Inline } from "@/lib/markdown";

// Markdown renders caller-written markdown, such as an approval's summary or an
// execution-log step's thought, as React elements built from the AST in
// lib/markdown.ts. HTML is never built as a string: every piece of source text reaches
// the page as a React text node, which React escapes, so the source cannot add an
// element, attribute, or script to the page.
//
// If parsing or rendering throws, the source is shown as it is written, line breaks
// kept. A summary that does not render is a decision that cannot be made.
//
// headingLevel is the element level a `#` becomes. The default 3 suits the decision
// page (h1 for itself, h2 for the request title); the memory inspector passes 4 so a
// thought sits below its own h3 subheadings. Deeper headings clamp to h6.
export default function Markdown({
  source,
  headingLevel = 3,
}: {
  source: string;
  headingLevel?: 3 | 4;
}) {
  let content: ReactNode;
  try {
    content = renderBlocks(parseMarkdown(source), false, headingLevel);
  } catch {
    return <div className="longtext">{source}</div>;
  }
  return <div className="md">{content}</div>;
}

const HEADINGS = ["h1", "h2", "h3", "h4", "h5", "h6"] as const;

function renderBlocks(blocks: Block[], tight: boolean, headingLevel: number): ReactNode[] {
  return blocks.map((b, i) => {
    switch (b.t) {
      case "paragraph":
        // In a tight list an item's text is not its own paragraph.
        return tight ? <Fragment key={i}>{renderInline(b.c)}</Fragment> : <p key={i}>{renderInline(b.c)}</p>;
      case "heading": {
        const H = HEADINGS[Math.min(headingLevel + b.level - 1, HEADINGS.length) - 1];
        return <H key={i}>{renderInline(b.c)}</H>;
      }
      case "code":
        // Same dark container as the payload block, with the same load-bearing
        // <pre><code> nesting: the light text colour lives on `code`.
        return (
          <div key={i} className="codeblock codeblock--wrap">
            {b.info && <div className="md-codeinfo">{b.info}</div>}
            <pre>
              <code>{b.v}</code>
            </pre>
          </div>
        );
      case "list": {
        const items = b.items.map((item, j) => <li key={j}>{renderBlocks(item, b.tight, headingLevel)}</li>);
        return b.ordered ? (
          <ol key={i} start={b.start === 1 ? undefined : b.start}>
            {items}
          </ol>
        ) : (
          <ul key={i}>{items}</ul>
        );
      }
      case "quote":
        return <blockquote key={i}>{renderBlocks(b.c, false, headingLevel)}</blockquote>;
      case "table":
        // The wrapper scrolls, so a wide table cannot widen a narrow card.
        return (
          <div key={i} className="md-table">
            <table>
              <thead>
                <tr>
                  {b.head.map((cell, j) => (
                    <th key={j} style={{ textAlign: b.align[j] || undefined }}>
                      {renderInline(cell)}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody>
                {b.rows.map((row, j) => (
                  <tr key={j}>
                    {row.map((cell, k) => (
                      <td key={k} style={{ textAlign: b.align[k] || undefined }}>
                        {renderInline(cell)}
                      </td>
                    ))}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        );
      case "hr":
        return <hr key={i} />;
      case "text":
        return (
          <p key={i} className="md-literal">
            {b.v}
          </p>
        );
    }
  });
}

function renderInline(nodes: Inline[]): ReactNode[] {
  return nodes.map((n, i) => {
    switch (n.t) {
      case "text":
        return <Fragment key={i}>{n.v}</Fragment>;
      case "br":
        return <br key={i} />;
      case "em":
        return <em key={i}>{renderInline(n.c)}</em>;
      case "strong":
        return <strong key={i}>{renderInline(n.c)}</strong>;
      case "del":
        return <del key={i}>{renderInline(n.c)}</del>;
      case "code":
        return (
          <code key={i} className="md-code">
            {n.v}
          </code>
        );
      case "link": {
        // The host is always shown, even when the link text looks like a URL:
        // that is exactly when text and destination can disagree. No referrer, so
        // the destination never learns the decision page's address.
        const label = n.c.length > 0 ? renderInline(n.c) : n.host;
        return (
          <Fragment key={i}>
            <a href={n.href} target="_blank" rel="noopener noreferrer nofollow" referrerPolicy="no-referrer">
              {n.image ? <>image: {label}</> : label}
            </a>
            <span className="md-host"> ({n.host})</span>
          </Fragment>
        );
      }
    }
  });
}
