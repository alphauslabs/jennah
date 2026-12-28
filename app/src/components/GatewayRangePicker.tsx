"use client";

import { useEffect, useRef, useState } from "react";
import {
  defaultCustomRange,
  gatewayWindowLabel,
  isValidUtcDate,
  todayUtcDate,
  type GatewayCustomRange,
  type GatewayWindowRange,
} from "@/lib/gateway";

const PRESETS: readonly GatewayWindowRange[] = ["24h", "mtd", "last_month", "last_3m", "all"];

interface Props {
  range: GatewayWindowRange;
  custom?: GatewayCustomRange;
  disabled?: boolean;
  minDate?: string;
  onChange: (nextRange: GatewayWindowRange, nextCustom?: GatewayCustomRange) => void;
}

export default function GatewayRangePicker({
  range,
  custom,
  disabled = false,
  minDate,
  onChange,
}: Props) {
  const [open, setOpen] = useState(false);
  const [draftStart, setDraftStart] = useState("");
  const [draftEnd, setDraftEnd] = useState("");
  const wrapRef = useRef<HTMLDivElement>(null);

  const today = todayUtcDate();

  function openPicker() {
    const seed = custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end)
      ? custom
      : defaultCustomRange();
    setDraftStart(seed.start);
    setDraftEnd(seed.end);
    setOpen(true);
  }

  useEffect(() => {
    if (!open) return;
    function onDocMouseDown(e: MouseEvent) {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    }
    function onKeyDown(e: KeyboardEvent) {
      if (e.key === "Escape") {
        setOpen(false);
      }
    }
    document.addEventListener("mousedown", onDocMouseDown);
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("mousedown", onDocMouseDown);
      document.removeEventListener("keydown", onKeyDown);
    };
  }, [open]);

  const customValid =
    isValidUtcDate(draftStart) &&
    isValidUtcDate(draftEnd) &&
    draftStart <= draftEnd;

  return (
    <div className="gw-range-picker" ref={wrapRef}>
      <button
        type="button"
        className="btn small gw-range-trigger"
        aria-haspopup="dialog"
        aria-expanded={open}
        disabled={disabled}
        onClick={() => (open ? setOpen(false) : openPicker())}
      >
        {gatewayWindowLabel(range, custom)}
      </button>

      {open && (
        <div className="gw-range-popover" role="dialog" aria-label="Select UTC time range">
          <div className="gw-range-presets">
            {PRESETS.map((p) => (
              <button
                key={p}
                type="button"
                className={`btn small${range === p ? " is-on" : ""}`}
                onClick={() => {
                  setOpen(false);
                  onChange(p);
                }}
              >
                {gatewayWindowLabel(p)}
              </button>
            ))}
          </div>

          <div className="gw-range-custom">
            <div className="muted" style={{ fontSize: 12, fontWeight: 600 }}>
              Custom range (UTC)
            </div>
            <div className="gw-range-dates">
              <label>
                <span>From</span>
                <input
                  type="date"
                  className="input"
                  value={draftStart}
                  min={minDate || undefined}
                  max={draftEnd && draftEnd <= today ? draftEnd : today}
                  onChange={(e) => setDraftStart(e.target.value)}
                />
              </label>
              <label>
                <span>To</span>
                <input
                  type="date"
                  className="input"
                  value={draftEnd}
                  min={draftStart || minDate || undefined}
                  max={today}
                  onChange={(e) => setDraftEnd(e.target.value)}
                />
              </label>
            </div>
            <div className="gw-range-actions">
              {!customValid && (draftStart || draftEnd) && (
                <span className="muted" style={{ fontSize: 11.5 }}>
                  Start date must be on or before end date.
                </span>
              )}
              <button
                type="button"
                className="btn small primary"
                disabled={!customValid}
                onClick={() => {
                  if (!customValid) return;
                  setOpen(false);
                  onChange("custom", { start: draftStart, end: draftEnd });
                }}
              >
                Apply
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
