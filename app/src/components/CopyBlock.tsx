"use client";

import { useEffect, useRef, useState } from "react";

// CopyBlock renders a command/snippet in a monospace box with a copy button.
// Client component: the copy uses the clipboard API in the browser. With
// `wrap`, long lines soft-wrap onto multiple lines instead of scrolling
// horizontally (see the .codeblock--wrap rules in globals.css).
export default function CopyBlock({
  code,
  wrap = false,
}: {
  code: string;
  wrap?: boolean;
}) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) clearTimeout(timerRef.current);
    };
  }, []);

  async function copy() {
    try {
      await navigator.clipboard.writeText(code);
      setCopied(true);
      if (timerRef.current !== null) clearTimeout(timerRef.current);
      timerRef.current = setTimeout(() => {
        timerRef.current = null;
        setCopied(false);
      }, 1500);
    } catch {
      // Clipboard blocked (e.g. insecure origin): no-op; the text is selectable.
    }
  }

  return (
    <div className={wrap ? "codeblock codeblock--wrap" : "codeblock"}>
      <pre>
        <code>{code}</code>
      </pre>
      <button className="copy-btn" type="button" onClick={copy} aria-label="Copy to clipboard">
        {copied ? "Copied" : "Copy"}
      </button>
    </div>
  );
}
