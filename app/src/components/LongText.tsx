"use client";

import { useLayoutEffect, useRef, useState } from "react";
import { isLongText } from "@/lib/approvals";
import Markdown from "./Markdown";

// LongText shows caller-written text, such as an approval's summary, collapsed to a
// few lines when it is long and expandable in place. With `markdown` it renders the
// text as markdown; without it, as plain text with its line breaks kept.
//
// Agents asking a person something tend to write a lot. Shown whole, that text
// pushes what is actually being asked off the screen; cut short, it loses the
// context the person needs. So nothing is dropped: the full text is one click
// away, and the collapsed view is only a starting point.
export default function LongText({
  text,
  lines,
  className = "",
  markdown = false,
}: {
  text: string;
  // lines is how many lines show while collapsed.
  lines: number;
  className?: string;
  markdown?: boolean;
}) {
  if (!text) return null;
  return markdown ? (
    <MarkdownText text={text} lines={lines} className={className} />
  ) : (
    <PlainText text={text} lines={lines} className={className} />
  );
}

function PlainText({ text, lines, className }: { text: string; lines: number; className: string }) {
  const [open, setOpen] = useState(false);
  const long = isLongText(text, lines);
  return (
    <div className={className}>
      <div
        className={`longtext${long && !open ? " longtext-clamped" : ""}`}
        style={{ WebkitLineClamp: long && !open ? lines : undefined }}
      >
        {text}
      </div>
      {long && <Toggle open={open} setOpen={setOpen} />}
    </div>
  );
}

// MarkdownText collapses by measured height rather than by line clamp. Rendered
// markdown is nested blocks (lists, tables, code), which -webkit-line-clamp does
// not reliably clamp, and its height is not proportional to its source lines: a
// five-line table can render twenty rows. So the collapsed view is a fixed
// max-height of `lines` lines, and it counts as long when its content overflows
// that. isLongText is only the first-paint guess, before the first measurement.
function MarkdownText({ text, lines, className }: { text: string; lines: number; className: string }) {
  const [open, setOpen] = useState(false);
  const [long, setLong] = useState(() => isLongText(text, lines));
  const box = useRef<HTMLDivElement>(null);

  useLayoutEffect(() => {
    const el = box.current;
    if (!el || open) return;
    const measure = () => setLong(el.scrollHeight > el.clientHeight + 1);
    measure();
    // Re-measure when the width changes the wrapping, or the content's own height
    // changes (fonts loading), which the clamped box alone would not report.
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    if (el.firstElementChild) ro.observe(el.firstElementChild);
    return () => ro.disconnect();
  }, [text, lines, open]);

  return (
    <div className={className}>
      <div
        ref={box}
        className={`longtext-md${long && !open ? " longtext-md-faded" : ""}`}
        // 1.5em matches the body line-height.
        style={{ maxHeight: open ? undefined : `${lines * 1.5}em` }}
      >
        <Markdown source={text} />
      </div>
      {long && <Toggle open={open} setOpen={setOpen} />}
    </div>
  );
}

function Toggle({ open, setOpen }: { open: boolean; setOpen: (open: boolean) => void }) {
  return (
    <button type="button" className="text-button" onClick={() => setOpen(!open)} aria-expanded={open}>
      {open ? "Show less" : "Show all"}
    </button>
  );
}
