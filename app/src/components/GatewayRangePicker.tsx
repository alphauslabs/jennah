"use client";

import { useEffect, useRef, useState } from "react";
import {
  clampPopoverLeft,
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
  const [popoverLeft, setPopoverLeft] = useState<number | null>(null);
  const [draftStart, setDraftStart] = useState("");
  const [draftEnd, setDraftEnd] = useState("");
  const wrapRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popoverRef = useRef<HTMLDivElement>(null);

  const today = todayUtcDate();

  function measurePopoverLeft(fallbackWidth = 280): number | null {
    const wrap = wrapRef.current;
    if (!wrap || typeof window === "undefined") return null;
    const rect = wrap.getBoundingClientRect();
    const measuredWidth = popoverRef.current?.getBoundingClientRect().width;
    const width = measuredWidth && measuredWidth > 0 ? measuredWidth : fallbackWidth;
    return clampPopoverLeft(rect.left, rect.right, width, window.innerWidth, 16);
  }

  function openPicker() {
    const seed = custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end)
      ? custom
      : defaultCustomRange();
    setDraftStart(seed.start);
    setDraftEnd(seed.end);
    setPopoverLeft(measurePopoverLeft());
    setOpen(true);
  }

  function closeAndFocusTrigger() {
    setOpen(false);
    triggerRef.current?.focus();
  }

  useEffect(() => {
    if (!open) return;
    function syncPosition() {
      setPopoverLeft(measurePopoverLeft());
    }
    syncPosition();
    const popover = popoverRef.current;
    if (popover) {
      const initial =
        popover.querySelector<HTMLElement>("button.is-on") ??
        popover.querySelector<HTMLElement>("button, input");
      initial?.focus();
    }
    function onDocMouseDown(e: MouseEvent) {
      if (wrapRef.current && !wrapRef.current.contains(e.target as Node)) {
        setOpen(false);
      }
    }
    function onKeyDown(e: KeyboardEvent) {
      if (e.key === "Escape") {
        closeAndFocusTrigger();
      }
    }
    document.addEventListener("mousedown", onDocMouseDown);
    document.addEventListener("keydown", onKeyDown);
    window.addEventListener("resize", syncPosition);
    return () => {
      document.removeEventListener("mousedown", onDocMouseDown);
      document.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("resize", syncPosition);
    };
  }, [open]);

  const customValid =
    isValidUtcDate(draftStart) &&
    isValidUtcDate(draftEnd) &&
    draftStart <= draftEnd;

  return (
    <div className="gw-range-picker" ref={wrapRef}>
      <button
        ref={triggerRef}
        type="button"
        className={`btn small gw-range-trigger${open ? " is-open" : ""}`}
        aria-haspopup="dialog"
        aria-expanded={open}
        title="Select UTC time range"
        disabled={disabled}
        onClick={() => (open ? setOpen(false) : openPicker())}
      >
        <svg
          className="gw-range-icon"
          width="14"
          height="14"
          viewBox="0 0 16 16"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <rect x="2" y="3" width="12" height="11" rx="2" />
          <path d="M5 1.75v2.5M11 1.75v2.5M2 6.5h12" />
        </svg>
        <span className="gw-range-label">{gatewayWindowLabel(range, custom)}</span>
        <svg
          className={`gw-range-chevron${open ? " is-open" : ""}`}
          width="14"
          height="14"
          viewBox="0 0 16 16"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <polyline points="4 6 8 10 12 6" />
        </svg>
      </button>

      {open && (
        <div
          ref={popoverRef}
          className="gw-range-popover"
          style={popoverLeft !== null ? { left: popoverLeft, right: "auto" } : undefined}
          role="dialog"
          aria-label="Select UTC time range"
        >
          <div className="gw-range-presets">
            {PRESETS.map((p) => (
              <button
                key={p}
                type="button"
                className={`btn small${range === p ? " is-on" : ""}`}
                onClick={() => {
                  closeAndFocusTrigger();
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
                  closeAndFocusTrigger();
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
