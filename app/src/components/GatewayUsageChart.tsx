"use client";

import { useState } from "react";
import {
  computeUsageChartLayout,
  formatTokenCount,
  formatUsageAxisTick,
  formatUsdMicros,
  type GatewayUsageGranularity,
  type GatewayUsageMetric,
  type GatewayUsageSeries,
} from "@/lib/gateway";

interface Props {
  series: GatewayUsageSeries;
  granularity: GatewayUsageGranularity;
  loading: boolean;
  onGranularityChange: (g: GatewayUsageGranularity) => void;
}

const SVG_WIDTH = 720;
const SVG_HEIGHT = 220;
const PAD_LEFT = 56;
const PAD_RIGHT = 14;
const PAD_TOP = 14;
const PAD_BOTTOM = 30;
const PLOT_W = SVG_WIDTH - PAD_LEFT - PAD_RIGHT;
const PLOT_H = SVG_HEIGHT - PAD_TOP - PAD_BOTTOM;

export default function GatewayUsageChart({
  series,
  granularity,
  loading,
  onGranularityChange,
}: Props) {
  const [metric, setMetric] = useState<GatewayUsageMetric>("usd");
  const [activeIdx, setActiveIdx] = useState<number | null>(null);

  const layout = computeUsageChartLayout(series, metric);
  const count = layout.bars.length;
  const slotW = count > 0 ? PLOT_W / count : PLOT_W;
  const barW = Math.max(3, Math.min(28, slotW * 0.72));
  const labelEvery = count > 18 ? Math.ceil(count / 6) : count > 12 ? 2 : 1;

  const activeBar = activeIdx !== null && activeIdx >= 0 && activeIdx < count ? layout.bars[activeIdx] : null;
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
                onClick={() => setMetric(m)}
              >
                {label}
              </button>
            ))}
          </div>
        </div>
      </div>

      <div className="gw-chart-body">
        <svg
          className="gw-chart-svg"
          viewBox={`0 0 ${SVG_WIDTH} ${SVG_HEIGHT}`}
          role="img"
          aria-label={summaryLabel}
        >
          {layout.ticks.map((tick) => {
            const ratio = layout.maxValue > 0 ? tick / layout.maxValue : 0;
            const y = PAD_TOP + PLOT_H * (1 - ratio);
            return (
              <g key={tick}>
                <line
                  x1={PAD_LEFT}
                  x2={SVG_WIDTH - PAD_RIGHT}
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
            const showLabel = idx % labelEvery === 0 || idx === count - 1;
            const isActive = activeIdx === idx;
            const barClass = bar.isCurrent ? "gw-chart-bar-current" : "";

            const allowedH = PLOT_H * bar.allowedRatio;
            const deniedH = PLOT_H * bar.deniedRatio;
            const errorH = PLOT_H * bar.errorRatio;
            const singleH = PLOT_H * bar.heightRatio;
            const baselineY = PAD_TOP + PLOT_H;

            return (
              <g
                key={bar.bucket.bucketStart || idx}
                className={`gw-chart-bar-group${isActive ? " is-active" : ""}`}
                tabIndex={0}
                role="graphics-symbol"
                aria-label={`${bar.heading}: ${formatUsdMicros(bar.bucket.usdMicros)}, ${formatTokenCount(bar.bucket.totalTokens)} tokens, ${bar.bucket.allowedRequests} allowed, ${bar.bucket.deniedRequests} denied, ${bar.bucket.errorRequests} errors`}
                onMouseEnter={() => setActiveIdx(idx)}
                onMouseLeave={() => setActiveIdx(null)}
                onFocus={() => setActiveIdx(idx)}
                onBlur={() => setActiveIdx(null)}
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

      <div className="gw-chart-footer">
        <div className="gw-chart-tooltip" role="status" aria-live="polite">
          {activeBar ? (
            <>
              <strong>{activeBar.heading}</strong>
              <span> &middot; {formatUsdMicros(activeBar.bucket.usdMicros)}</span>
              <span> &middot; {formatTokenCount(activeBar.bucket.totalTokens)} tokens</span>
              <span>
                {" "}
                &middot; {activeBar.bucket.allowedRequests.toLocaleString("en-US")} allowed,{" "}
                {activeBar.bucket.deniedRequests.toLocaleString("en-US")} denied,{" "}
                {activeBar.bucket.errorRequests.toLocaleString("en-US")} errors
                {activeBar.bucket.unpricedRequests > 0
                  ? `, ${activeBar.bucket.unpricedRequests.toLocaleString("en-US")} unpriced`
                  : ""}
              </span>
            </>
          ) : (
            <span className="muted">Hover or focus a bar to inspect exact UTC bucket metrics.</span>
          )}
        </div>
        {metric === "requests" && (
          <div className="gw-chart-legend" aria-label="Request outcome legend">
            <span><i className="gw-chart-swatch gw-chart-bar-allow" /> Allowed</span>
            <span><i className="gw-chart-swatch gw-chart-bar-deny" /> Denied</span>
            <span><i className="gw-chart-swatch gw-chart-bar-error" /> Errors</span>
          </div>
        )}
      </div>
    </section>
  );
}
