"use client";

import { useRef, useState } from "react";
import { Popover } from "@base-ui/react/popover";
import Tooltip from "@/components/Tooltip";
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
  const triggerRef = useRef<HTMLButtonElement>(null);
  const popupRef = useRef<HTMLDivElement>(null);

  const today = todayUtcDate();

  function handleOpenChange(nextOpen: boolean) {
    if (nextOpen) {
      const seed =
        custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end)
          ? custom
          : defaultCustomRange();
      setDraftStart(seed.start);
      setDraftEnd(seed.end);
    }
    setOpen(nextOpen);
  }

  const customValid =
    isValidUtcDate(draftStart) &&
    isValidUtcDate(draftEnd) &&
    draftStart <= draftEnd;

  return (
    <div className="gw-range-picker">
      <Popover.Root open={open} onOpenChange={handleOpenChange}>
        <Tooltip content="Select UTC time range" disabled={open}>
          <Popover.Trigger
            ref={triggerRef}
            className={`btn small gw-range-trigger${open ? " is-open" : ""}`}
            disabled={disabled}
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
          </Popover.Trigger>
        </Tooltip>

        <Popover.Portal>
          <Popover.Positioner
            anchor={triggerRef}
            className="popover-positioner"
            side="bottom"
            align="end"
            sideOffset={6}
            collisionPadding={16}
          >
            <Popover.Popup
              ref={popupRef}
              className="gw-range-popover"
              aria-label="Select UTC time range"
              initialFocus={() => {
                const popup = popupRef.current;
                if (!popup) return true;
                return (
                  popup.querySelector<HTMLElement>("button.is-on") ??
                  popup.querySelector<HTMLElement>("button, input") ??
                  true
                );
              }}
            >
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
            </Popover.Popup>
          </Popover.Positioner>
        </Popover.Portal>
      </Popover.Root>
    </div>
  );
}
