"use client";

import { useEffect, useState } from "react";
import { fmtDate, fmtDateLocal } from "@/lib/format";

// LocalTime shows a timestamp in the viewer's local timezone. The server can't
// know the visitor's zone, so it renders the deterministic UTC value first
// (matching the SSR HTML, so hydration is clean) and then swaps to local time
// in an effect once mounted on the client. The brief UTC→local flip on first
// paint is expected.
export default function LocalTime({ iso, seconds = false }: { iso: string; seconds?: boolean }) {
  const [text, setText] = useState(() => fmtDate(iso, seconds));
  useEffect(() => {
    setText(fmtDateLocal(iso, seconds));
  }, [iso, seconds]);
  return <span>{text}</span>;
}
