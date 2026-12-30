"use client";

import { useLayoutEffect, useRef, useState } from "react";
import {
  computeUsageChartLayout,
  formatTokenCount,
  formatUsageAxisTick,
  formatUsdMicros,
  serializeGatewaySeriesMetricCookie,
  showUsageAxisLabel,
  type GatewayUsageGranularity,
  type GatewayUsageMetric,
  type GatewayUsageSeries,
  type GatewayUserUsage,
} from "@/lib/gateway";

interface Props {
  series: GatewayUsageSeries;
  granularity: GatewayUsageGranularity;
  initialMetric?: GatewayUsageMetric;
  loading: boolean;
  onGranularityChange: (g: GatewayUsageGranularity) => void;
  users?: readonly GatewayUserUsage[];
  selectedUserKey?: string;
  onUserFilterChange?: (userKey: string) => void;
  onSelectMonth?: (month: string) => void;
  compact?: boolean;
  persistMetric?: boolean;
}

const DEFAULT_SVG_WIDTH = 720;
const MIN_SVG_WIDTH = 420;
const SVG_HEIGHT = 220;
const PAD_LEFT = 56;
const PAD_RIGHT = 22;
const PAD_TOP = 14;
const PAD_BOTTOM = 30;
const PLOT_H = SVG_HEIGHT - PAD_TOP - PAD_BOTTOM;

export default function GatewayUsageChart({
  series,
  granularity,
  initialMetric,
  loading,
  onGranularityChange,
  users,
  selectedUserKey = "",
  onUserFilterChange,
  onSelectMonth,
  compact = false,
  persistMetric = true,
}: Props) {
  const [metric, setMetric] = useState<GatewayUsageMetric>(initialMetric ?? "usd");

  function selectMetric(next: GatewayUsageMetric) {
    setMetric(next);
    if (persistMetric) {
      document.cookie = serializeGatewaySeriesMetricCookie(next, window.location.protocol === "https:");
    }
  }
  const [activeIdx, setActiveIdx] = useState<number | null>(null);
  const bodyRef = useRef<HTMLDivElement>(null);
  const [svgWidth, setSvgWidth] = useState(DEFAULT_SVG_WIDTH);
  const [containerWidth, setContainerWidth] = useState(DEFAULT_SVG_WIDTH);
  const [scrollLeft, setScrollLeft] = useState(0);

  useLayoutEffect(() => {
    const el = bodyRef.current;
    if (!el) return;
    const obs = new ResizeObserver(([entry]) => {
      const cw = Math.round(entry.contentRect.width);
      const w = Math.max(MIN_SVG_WIDTH, cw);
      setContainerWidth((prev) => (Math.abs(prev - cw) > 1 ? cw : prev));
      setSvgWidth((prev) => (Math.abs(prev - w) > 1 ? w : prev));
    });
    obs.observe(el);
    return () => obs.disconnect();
  }, []);

  const layout = computeUsageChartLayout(series, metric);
  const count = layout.bars.length;
  const plotW = svgWidth - PAD_LEFT - PAD_RIGHT;
  const slotW = count > 0 ? plotW / count : plotW;
  const barW = Math.max(3, Math.min(28, slotW * 0.72));
  const labelEvery = count > 0 ? Math.max(1, Math.ceil(64 / Math.max(slotW, 1))) : 1;

  const activeBar = activeIdx !== null && activeIdx >= 0 && activeIdx < count ? layout.bars[activeIdx] : null;
  let popoverStyle: { left?: number; right?: number; top: number } | null = null;
  if (activeBar && activeIdx !== null) {
    const containerW = containerWidth || svgWidth;
    const activeXCenter = PAD_LEFT + slotW * activeIdx + slotW / 2 - scrollLeft;
    const offset = Math.max(barW / 2, 10) + 8;
    popoverStyle =
      activeXCenter <= containerW / 2
        ? { left: Math.max(8, Math.round(activeXCenter + offset)), top: 8 }
        : { right: Math.max(8, Math.round(containerW - activeXCenter + offset)), top: 8 };
  }
  const summaryLabel = `${granularity === "monthly" ? "Monthly" : "Daily"} Agent Gateway ${
    metric === "usd" ? "USD spend" : metric === "tokens" ? "token usage" : "request counts"
  } in UTC`;

  return (
    <section className="card gw-chart-card">
      <div className="gw-chart-head">
        <div>
          <h2 style={{ marginBottom: 2 }}>Usage over time</h2>
          <span className="muted" style={{ fontSize: 12.5 }}>
            {granularity === "monthly" ? "Last 12 UTC months" : "Last 30 UTC days"}
            {loading ? " (updating...)" : ""}
          </span>
        </div>
        <div className="gw-chart-controls">
          {!compact && users && users.length > 0 && onUserFilterChange && (
            <select
              className="input gw-users-select"
              aria-label="Filter chart by user"
              value={selectedUserKey}
              disabled={loading}
              onChange={(e) => onUserFilterChange(e.target.value)}
            >
              <option value="">All users</option>
              {users.map((u) => (
                <option key={u.userKey} value={u.userKey}>
                  {u.displayName}
                </option>
              ))}
            </select>
          )}
          <div className="gw-chart-toggle" role="group" aria-label="Chart granularity">
            {(["daily", "monthly"] as const).map((g) => (
              <button
                key={g}
                type="button"
                className={`btn small${granularity === g ? " is-on" : ""}`}
                aria-pressed={granularity === g}
                disabled={loading}
                onClick={() => {
                  setActiveIdx(null);
                  onGranularityChange(g);
                }}
              >
                {g === "daily" ? "Daily" : "Monthly"}
              </button>
            ))}
          </div>
          <span className="gw-tabs-sep" aria-hidden="true" />
          <div className="gw-chart-toggle" role="group" aria-label="Chart metric">
            {(
              [
                ["usd", "USD"],
                ["tokens", "Tokens"],
                ["requests", "Requests"],
              ] as const
            ).map(([m, label]) => (
              <button
                key={m}
                type="button"
                className={`btn small${metric === m ? " is-on" : ""}`}
                aria-pressed={metric === m}
                onClick={() => selectMetric(m)}
              >
                {label}
              </button>
            ))}
          </div>
        </div>
      </div>

      <div className="gw-chart-stage">
        <div
          className="gw-chart-body"
          ref={bodyRef}
          onScroll={(e) => setScrollLeft(e.currentTarget.scrollLeft)}
        >
          <svg
            className="gw-chart-svg"
            width={svgWidth}
            height={SVG_HEIGHT}
            viewBox={`0 0 ${svgWidth} ${SVG_HEIGHT}`}
            role="graphics-document"
            aria-label={summaryLabel}
            onMouseLeave={() => setActiveIdx(null)}
          >
          {layout.ticks.map((tick) => {
            const ratio = layout.maxValue > 0 ? tick / layout.maxValue : 0;
            const y = PAD_TOP + PLOT_H * (1 - ratio);
            return (
              <g key={tick}>
                <line
                  x1={PAD_LEFT}
                  x2={svgWidth - PAD_RIGHT}
                  y1={y}
                  y2={y}
                  className="gw-chart-gridline"
                />
                <text
                  x={PAD_LEFT - 8}
                  y={y + 4}
                  textAnchor="end"
                  className="gw-chart-axis-text"
                >
                  {formatUsageAxisTick(tick, metric)}
                </text>
              </g>
            );
          })}

          {layout.bars.map((bar, idx) => {
            const xCenter = PAD_LEFT + slotW * idx + slotW / 2;
            const x = xCenter - barW / 2;
            const showLabel = showUsageAxisLabel(idx, count, labelEvery);
            const isActive = activeIdx === idx;
            const barClass = bar.isCurrent ? "gw-chart-bar-current" : "";

            const allowedH = PLOT_H * bar.allowedRatio;
            const deniedH = PLOT_H * bar.deniedRatio;
            const errorH = PLOT_H * bar.errorRatio;
            const singleH = PLOT_H * bar.heightRatio;
            const baselineY = PAD_TOP + PLOT_H;

            const barMonth = granularity === "monthly" && bar.bucket.bucketStart
              ? bar.bucket.bucketStart.slice(0, 7)
              : "";
            const canClickMonth = Boolean(onSelectMonth && /^\d{4}-\d{2}$/.test(barMonth));
            return (
              <g
                key={bar.bucket.bucketStart || idx}
                className={`gw-chart-bar-group${isActive ? " is-active" : ""}${canClickMonth ? " is-clickable" : ""}`}
                tabIndex={0}
                role={canClickMonth ? "button" : "graphics-symbol"}
                aria-label={`${bar.heading}: ${formatUsdMicros(bar.bucket.usdMicros)}, ${formatTokenCount(bar.bucket.totalTokens)} tokens, ${bar.bucket.allowedRequests} allowed, ${bar.bucket.deniedRequests} denied, ${bar.bucket.errorRequests} errors${canClickMonth ? ". Click to view users for this month" : ""}`}
                style={canClickMonth ? { cursor: "pointer" } : undefined}
                onMouseEnter={() => setActiveIdx(idx)}
                onMouseLeave={() => setActiveIdx(null)}
                onFocus={() => setActiveIdx(idx)}
                onBlur={() => setActiveIdx(null)}
                onClick={canClickMonth ? () => onSelectMonth?.(barMonth) : undefined}
                onKeyDown={canClickMonth ? (e) => {
                  if (e.key === "Enter" || e.key === " ") {
                    e.preventDefault();
                    onSelectMonth?.(barMonth);
                  }
                } : undefined}
              >
                <rect
                  x={PAD_LEFT + slotW * idx}
                  y={PAD_TOP}
                  width={slotW}
                  height={PLOT_H}
                  className="gw-chart-hit"
                />
                {metric === "requests" ? (
                  <>
                    {allowedH > 0 && (
                      <rect
                        x={x}
                        y={baselineY - allowedH}
                        width={barW}
                        height={allowedH}
                        rx={1}
                        className={`gw-chart-bar-allow ${barClass}`}
                      />
                    )}
                    {deniedH > 0 && (
                      <rect
                        x={x}
                        y={baselineY - allowedH - deniedH}
                        width={barW}
                        height={deniedH}
                        rx={1}
                        className={`gw-chart-bar-deny ${barClass}`}
                      />
                    )}
                    {errorH > 0 && (
                      <rect
                        x={x}
                        y={baselineY - allowedH - deniedH - errorH}
                        width={barW}
                        height={errorH}
                        rx={1}
                        className={`gw-chart-bar-error ${barClass}`}
                      />
                    )}
                  </>
                ) : (
                  singleH > 0 && (
                    <rect
                      x={x}
                      y={baselineY - singleH}
                      width={barW}
                      height={singleH}
                      rx={2}
                      className={`${metric === "usd" ? "gw-chart-bar-usd" : "gw-chart-bar-tokens"} ${barClass}`}
                    />
                  )
                )}
                {showLabel && (
                  <text
                    x={xCenter}
                    y={SVG_HEIGHT - 10}
                    textAnchor="middle"
                    className="gw-chart-axis-text"
                  >
                    {bar.label}
                  </text>
                )}
              </g>
            );
          })}
        </svg>
        </div>

        {activeBar && popoverStyle && (
          <div
            className="gw-chart-popover"
            style={popoverStyle}
            role="status"
            aria-live="polite"
          >
            <div className="gw-chart-popover-title">{activeBar.heading}</div>
            <div className="gw-chart-popover-row">
              <span className="muted">Spend</span>
              <span>{formatUsdMicros(activeBar.bucket.usdMicros)}</span>
            </div>
            <div className="gw-chart-popover-row">
              <span className="muted">Tokens</span>
              <span>{formatTokenCount(activeBar.bucket.totalTokens)}</span>
            </div>
            <div className="gw-chart-popover-row">
              <span className="muted">Allowed</span>
              <span>{activeBar.bucket.allowedRequests.toLocaleString("en-US")}</span>
            </div>
            <div className="gw-chart-popover-row">
              <span className="muted">Denied</span>
              <span>{activeBar.bucket.deniedRequests.toLocaleString("en-US")}</span>
            </div>
            <div className="gw-chart-popover-row">
              <span className="muted">Errors</span>
              <span>{activeBar.bucket.errorRequests.toLocaleString("en-US")}</span>
            </div>
            {activeBar.bucket.unpricedRequests > 0 && (
              <div className="gw-chart-popover-row">
                <span className="muted">Unpriced</span>
                <span>{activeBar.bucket.unpricedRequests.toLocaleString("en-US")}</span>
              </div>
            )}
          </div>
        )}
      </div>

      {metric === "requests" && (
        <div className="gw-chart-footer">
          <div className="gw-chart-legend" aria-label="Request outcome legend">
            <span><i className="gw-chart-swatch gw-chart-bar-allow" /> Allowed</span>
            <span><i className="gw-chart-swatch gw-chart-bar-deny" /> Denied</span>
            <span><i className="gw-chart-swatch gw-chart-bar-error" /> Errors</span>
          </div>
        </div>
      )}
    </section>
  );
}
