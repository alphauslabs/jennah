"use client";

import { useEffect, useRef, useState } from "react";
import Tooltip from "@/components/Tooltip";

const COPIED_MS = 1800;

export default function InlineCopy({
  value,
  display,
  label,
}: {
  value: string;
  display?: string;
  label?: string;
}) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current) clearTimeout(timerRef.current);
    };
  }, []);

  if (!value) {
    return <code>{display ?? "-"}</code>;
  }

  const copyLabel = label ? `Copy ${label}` : "Copy";
  const copiedLabel = label ? `Copied ${label}` : "Copied";

  async function onCopy() {
    try {
      await navigator.clipboard.writeText(value);
      setCopied(true);
      if (timerRef.current) clearTimeout(timerRef.current);
      timerRef.current = setTimeout(() => {
        timerRef.current = null;
        setCopied(false);
      }, COPIED_MS);
    } catch {
      // Clipboard API unavailable or permission denied; stay silent.
    }
  }

  return (
    <span className="inline-copy-wrap">
      <code>{display ?? value}</code>
      <Tooltip content={copied ? copiedLabel : copyLabel} side="top">
        <button
          type="button"
          className={`inline-copy${copied ? " is-copied" : ""}`}
          aria-label={copied ? copiedLabel : copyLabel}
          onClick={() => void onCopy()}
        >
          {copied ? (
            <svg
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="2.2"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <path d="M20 6L9 17l-5-5" />
            </svg>
          ) : (
            <svg
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.75"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <rect x="9" y="9" width="13" height="13" rx="2" />
              <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" />
            </svg>
          )}
        </button>
      </Tooltip>
    </span>
  );
}
