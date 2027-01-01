"use client";

import { useLayoutEffect, useMemo, useRef, useState } from "react";
import LocalTime from "@/components/LocalTime";
import Tooltip from "@/components/Tooltip";
import { searchEscapeAction } from "@/lib/shortcuts";
import {
  callerLabel,
  formatGatewayVersion,
  formatTokenCount,
  formatUsdMicros,
  gatewayWindowLabel,
  isRangeWithinRetention,
  type GatewayApiKeyRef,
  type GatewayCustomRange,
  type GatewayEffect,
  type GatewayToken,
  type GatewayTokenUsage,
  type GatewayWindowRange,
} from "@/lib/gateway";
import {
  buildGatewayTopology,
  formatCompactRequests,
  truncateLabel,
  type TopologyGatewayNode,
} from "@/lib/gatewayTopology";

const BOUNDED_RANGES: readonly GatewayWindowRange[] = ["24h", "mtd", "last_month"];
const DEFAULT_SVG_WIDTH = 860;
const MIN_SVG_WIDTH = 680;

interface Props {
  tokens: GatewayToken[];
  showRevoked: boolean;
  byGateway: GatewayTokenUsage[];
  apiKeys: GatewayApiKeyRef[];
  controlPlaneEndpoint: string;
  otlpEnabled: boolean;
  defaultEffect: GatewayEffect;
  policyCount: number;
  budgetCount: number;
  maxTokens: number;
  maxOtlpTokens?: number;
  range: GatewayWindowRange;
  customRange?: GatewayCustomRange;
  eventRetentionDays?: number;
  rangeLoading: boolean;
  onRangeChange?: (r: GatewayWindowRange) => void;
  canReadEvents: boolean;
  onViewEvents?: (tokenId: string) => void;
}

function gatewaySummaryLine(g: TopologyGatewayNode): string {
  if (g.state === "preview") return g.kind === "otlp" ? "OTLP telemetry sink" : "agentgateway v1.9.0";
  if (g.state === "revoked") {
    return g.requestCount > 0
      ? `revoked | ${formatCompactRequests(g.requestCount)}`
      : "revoked";
  }
  if (g.state === "never") return "never used";
  if (g.state === "idle") return "no traffic in window";
  return `${formatCompactRequests(g.requestCount)} | ${formatUsdMicros(g.usdMicros)}`;
}

function stateDotColor(state: TopologyGatewayNode["state"]): string {
  switch (state) {
    case "active":
      return "#16a34a";
    case "idle":
      return "#d97706";
    case "revoked":
      return "#9ca3af";
    case "never":
    case "preview":
      return "var(--card)";
  }
}

function stateDotStroke(state: TopologyGatewayNode["state"]): string {
  switch (state) {
    case "active":
      return "#15803d";
    case "idle":
      return "#b45309";
    case "revoked":
      return "#6b7280";
    case "never":
    case "preview":
      return "var(--muted)";
  }
}

function statePillClass(state: TopologyGatewayNode["state"]): string {
  switch (state) {
    case "active":
      return "gw-pill-allow";
    case "idle":
      return "gw-pill-error";
    case "revoked":
    case "never":
    case "preview":
      return "gw-pill-muted";
  }
}

export default function GatewayTopology(props: Props) {
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [hoveredId, setHoveredId] = useState<string | null>(null);
  const [filterText, setFilterText] = useState("");
  const stageRef = useRef<HTMLDivElement>(null);
  const [svgWidth, setSvgWidth] = useState(DEFAULT_SVG_WIDTH);

  useLayoutEffect(() => {
    const el = stageRef.current;
    if (!el) return;
    const obs = new ResizeObserver(([entry]) => {
      const w = Math.max(MIN_SVG_WIDTH, Math.round(entry.contentRect.width));
      setSvgWidth((prev) => (Math.abs(prev - w) > 1 ? w : prev));
    });
    obs.observe(el);
    return () => obs.disconnect();
  }, []);

  const layout = useMemo(
    () =>
      buildGatewayTopology({
        tokens: props.tokens,
        showRevoked: props.showRevoked,
        byGateway: props.range === "all" ? [] : props.byGateway,
        apiKeys: props.apiKeys,
        controlPlaneEndpoint: props.controlPlaneEndpoint,
        otlpEnabled: props.otlpEnabled,
        defaultEffect: props.defaultEffect,
        policyCount: props.policyCount,
        budgetCount: props.budgetCount,
        maxTokens: props.maxTokens,
        maxOtlpTokens: props.maxOtlpTokens ?? 0,
        filterText,
        width: svgWidth,
      }),
    [
      props.tokens,
      props.showRevoked,
      props.range,
      props.byGateway,
      props.apiKeys,
      props.controlPlaneEndpoint,
      props.otlpEnabled,
      props.defaultEffect,
      props.policyCount,
      props.budgetCount,
      props.maxTokens,
      props.maxOtlpTokens,
      filterText,
      svgWidth,
    ],
  );

  const activeId = hoveredId ?? selectedId;

  const focus = useMemo(() => {
    if (!activeId) return null;
    const gwIds = new Set<string>();
    const epIds = new Set<string>();
    if (activeId.startsWith("gw:")) {
      gwIds.add(activeId);
      for (const e of layout.callerEdges) {
        if (e.gatewayId === activeId) epIds.add(e.endpointId);
      }
      for (const e of layout.targetEdges) {
        if (e.gatewayId === activeId) epIds.add(e.endpointId);
      }
    } else {
      epIds.add(activeId);
      for (const e of layout.callerEdges) {
        if (e.endpointId === activeId) gwIds.add(e.gatewayId);
      }
      for (const e of layout.targetEdges) {
        if (e.endpointId === activeId) gwIds.add(e.gatewayId);
      }
    }
    return { gwIds, epIds };
  }, [activeId, layout.callerEdges, layout.targetEdges]);

  const selectedGw = useMemo(
    () => (selectedId ? layout.gateways.find((g) => g.id === selectedId) ?? null : null),
    [selectedId, layout.gateways],
  );

  const gwNameById = useMemo(
    () => new Map(layout.gateways.map((g) => [g.id, g.name])),
    [layout.gateways],
  );

  const summaryDrawer = useMemo(() => {
    if (selectedId === "target:mcp-summary" && layout.allMcpTools.length > 0) {
      return { title: `MCP tools (${layout.allMcpTools.length})`, items: layout.allMcpTools };
    }
    if (selectedId === "target:overflow:models" && layout.allModels.length > 0) {
      return { title: `All models (${layout.allModels.length})`, items: layout.allModels };
    }
    if (selectedId === "caller:overflow" && layout.allCallers.length > 0) {
      return { title: `All callers (${layout.allCallers.length})`, items: layout.allCallers };
    }
    return null;
  }, [selectedId, layout.allMcpTools, layout.allModels, layout.allCallers]);

  const cp = layout.controlPlane;
  const net = layout.networkBox;
  const netBottom = net.y + net.h;

  const tokenQuotaChip =
    cp.maxTokens > 0
      ? `${cp.activeTokens} / ${cp.maxTokens} gateways`
      : `${cp.activeTokens} active gateway${cp.activeTokens === 1 ? "" : "s"}`;
  const otlpQuotaChip =
    cp.maxOtlpTokens > 0
      ? `${cp.activeOtlpTokens} / ${cp.maxOtlpTokens} OTLP sinks`
      : cp.activeOtlpTokens > 0
        ? `${cp.activeOtlpTokens} OTLP sink${cp.activeOtlpTokens === 1 ? "" : "s"}`
        : "";

  const cpChips = [
    `${cp.policyCount} ${cp.policyCount === 1 ? "policy" : "policies"}`,
    `${cp.budgetCount} ${cp.budgetCount === 1 ? "budget" : "budgets"}`,
    `default: ${cp.defaultEffect}`,
    `OTLP: ${cp.otlpEnabled ? "on" : "off"}`,
    tokenQuotaChip,
    ...(otlpQuotaChip ? [otlpQuotaChip] : []),
  ];

  const showFilter = layout.totalGateways > 8;

  return (
    <section className="card gw-topo-card">
      <div className="gw-topo-head">
        <div>
          <h2 style={{ marginBottom: 2 }}>Gateway topology</h2>
          <p className="muted" style={{ margin: 0, fontSize: 12.5 }}>
            {layout.preview
              ? "Preview of how remote agentgateway instances connect to Jennah."
              : !isRangeWithinRetention(props.range, props.customRange, props.eventRetentionDays ?? 90)
                ? `Per-gateway traffic overlays apply to windows within the ${props.eventRetentionDays ?? 90}d event retention. Select 24h, MTD, or Last month.`
                : "Click a gateway or summary pill to inspect observed traffic, callers, models, and MCP tools."}
          </p>
        </div>
        {props.canReadEvents && props.onRangeChange && (
          <div className="gw-chart-toggle" role="group" aria-label="Topology time window">
            {BOUNDED_RANGES.map((r) => (
              <button
                key={r}
                type="button"
                className={`btn small${props.range === r ? " is-on" : ""}`}
                aria-pressed={props.range === r}
                disabled={props.rangeLoading}
                onClick={() => props.onRangeChange?.(r)}
              >
                {gatewayWindowLabel(r)}
              </button>
            ))}
          </div>
        )}
      </div>

      {showFilter && (
        <div className="gw-topo-filter-bar">
          <input
            type="search"
            className="gw-input"
            aria-label="Filter gateways in topology"
            placeholder="Filter gateways by name or suffix..."
            value={filterText}
            onChange={(e) => setFilterText(e.target.value)}
            onKeyDown={(e) => {
              if (e.key !== "Escape") return;
              e.preventDefault();
              if (searchEscapeAction(filterText) === "clear") {
                setFilterText("");
              } else {
                e.currentTarget.blur();
              }
            }}
          />
          {layout.hiddenGateways > 0 && (
            <span className="muted" style={{ fontSize: 12.5 }}>
              Showing top {layout.gateways.length} of {layout.gateways.length + layout.hiddenGateways} gateways (sorted by traffic, then last used).
            </span>
          )}
        </div>
      )}

      <div className="gw-topo-stage" ref={stageRef}>
        <svg
          className="gw-topo-svg"
          width={layout.width}
          height={layout.height}
          role="graphics-document"
          aria-label={
            layout.preview
              ? `Preview topology: your-gateway connects to Jennah control plane at ${cp.host}`
              : `Gateway topology: ${layout.gateways.length} gateway node${layout.gateways.length === 1 ? "" : "s"} connected to Jennah control plane at ${cp.host}`
          }
          onClick={() => setSelectedId(null)}
        >
          <defs>
            <marker
              id="gw-topo-arrow-auth"
              viewBox="0 0 10 10"
              refX="8.5"
              refY="5"
              markerWidth="6"
              markerHeight="6"
              orient="auto"
            >
              <path d="M 0 1 L 10 5 L 0 9 z" style={{ fill: "var(--accent-strong)" }} />
            </marker>
            <marker
              id="gw-topo-arrow-otlp"
              viewBox="0 0 10 10"
              refX="8.5"
              refY="5"
              markerWidth="6"
              markerHeight="6"
              orient="auto"
            >
              <path d="M 0 1 L 10 5 L 0 9 z" style={{ fill: "var(--info-ink)" }} />
            </marker>
          </defs>

          {/* Customer network boundary */}
          <rect
            x={net.x}
            y={net.y}
            width={net.w}
            height={net.h}
            rx={12}
            className="gw-topo-net-box"
          />
          <text x={net.x + 18} y={net.y + 24} className="gw-topo-box-title">
            Your network
          </text>
          <text x={net.x + 114} y={net.y + 24} className="gw-topo-box-sub">
            prompts, replies, and provider keys stay here
          </text>

          {/* Column headings */}
          <text x={layout.colX.callers} y={net.y + 50} className="gw-topo-col-label">
            CALLERS
          </text>
          <text x={layout.colX.gateways} y={net.y + 50} className="gw-topo-col-label">
            {cp.hasOtlpSinks ? "GATEWAYS & OTLP SINKS" : "REMOTE GATEWAYS"}
          </text>
          <text x={layout.colX.targets} y={net.y + 50} className="gw-topo-col-label">
            MODELS &amp; MCP TOOLS
          </text>

          {/* OTLP sink group heading when passive OTLP sinks are present */}
          {layout.otlpGroupHeaderY !== null && (
            <text x={layout.colX.gateways} y={layout.otlpGroupHeaderY} className="gw-topo-group-label">
              OTLP SINKS (OBSERVE-ONLY)
            </text>
          )}

          {/* Control-plane trunk behind gateway cards */}
          {cp.hasInlineGateways && cp.hasOtlpSinks ? (
            <>
              <path d={cp.inlineTrunkPath} className="gw-topo-trunk-inline" />
              <path d={cp.otlpTrunkPath} className="gw-topo-trunk-otlp" />
            </>
          ) : cp.hasOtlpSinks ? (
            <path d={cp.otlpTrunkPath} className="gw-topo-trunk-otlp" />
          ) : (
            <line
              x1={cp.trunkX}
              y1={cp.trunkTopY}
              x2={cp.trunkX}
              y2={cp.trunkBottomY}
              className="gw-topo-trunk"
            />
          )}

          {/* Data-plane edges drawn behind cards */}
          {layout.callerEdges.map((e) => {
            const on = focus ? focus.gwIds.has(e.gatewayId) && focus.epIds.has(e.endpointId) : false;
            const dim = Boolean(focus) && !on;
            return (
              <path
                key={e.id}
                d={e.path}
                className={`gw-topo-edge${e.muted ? " is-muted" : ""}${e.dashed ? " is-dashed" : ""}${on ? " is-on" : ""}${dim ? " is-dim" : ""}`}
              />
            );
          })}
          {layout.targetEdges.map((e) => {
            const on = focus ? focus.gwIds.has(e.gatewayId) && focus.epIds.has(e.endpointId) : false;
            const dim = Boolean(focus) && !on;
            return (
              <path
                key={e.id}
                d={e.path}
                className={`gw-topo-edge${e.muted ? " is-muted" : ""}${e.dashed ? " is-dashed" : ""}${on ? " is-on" : ""}${dim ? " is-dim" : ""}`}
              />
            );
          })}

          {/* Caller nodes */}
          {layout.callers.map((c) => {
            const isDim = Boolean(focus) && !focus!.epIds.has(c.id);
            const isClickable = Boolean(c.clickable);
            const isSel = isClickable && selectedId === c.id;
            const isOn = isSel || (Boolean(focus) && focus!.epIds.has(c.id));
            const interactive = c.kind !== "placeholder";
            const maxChars = Math.max(18, Math.floor((c.w - 24) / 7.2));
            const titleText = isClickable
              ? `${c.label} (click to view all)`
              : c.revoked
                ? `${c.label} (revoked API key)`
                : c.label;
            return (
              <Tooltip key={c.id} content={titleText} side="top" disabled={!interactive}>
                <g
                  className={`gw-topo-ep is-caller${isDim ? " is-dim" : ""}${isOn ? " is-on" : ""}${isClickable ? " is-clickable" : ""}${isSel ? " is-sel" : ""}${c.kind === "placeholder" || c.kind === "overflow" ? " is-soft" : ""}`}
                  tabIndex={isClickable ? 0 : undefined}
                  role={isClickable ? "button" : undefined}
                  aria-label={isClickable ? titleText : undefined}
                  aria-pressed={isClickable ? isSel : undefined}
                  onPointerEnter={interactive ? () => setHoveredId(c.id) : undefined}
                  onPointerLeave={interactive ? () => setHoveredId((h) => (h === c.id ? null : h)) : undefined}
                  onClick={
                    isClickable
                      ? (ev) => {
                          ev.stopPropagation();
                          setSelectedId((cur) => (cur === c.id ? null : c.id));
                        }
                      : undefined
                  }
                  onKeyDown={
                    isClickable
                      ? (ev) => {
                          if (ev.key === "Enter" || ev.key === " ") {
                            ev.preventDefault();
                            setSelectedId((cur) => (cur === c.id ? null : c.id));
                          }
                        }
                      : undefined
                  }
                >
                  <rect x={c.x} y={c.y} width={c.w} height={c.h} rx={7} className="gw-topo-ep-rect" />
                  <text x={c.x + 12} y={c.cy + 4} className="gw-topo-ep-text">
                    {truncateLabel(c.revoked ? `${c.label} (revoked)` : c.label, maxChars)}
                  </text>
                </g>
              </Tooltip>
            );
          })}

          {/* Target nodes (models and MCP tools) */}
          {layout.targets.map((t) => {
            const isDim = Boolean(focus) && !focus!.epIds.has(t.id);
            const isClickable = Boolean(t.clickable);
            const isSel = isClickable && selectedId === t.id;
            const isOn = isSel || (Boolean(focus) && focus!.epIds.has(t.id));
            const interactive = t.kind !== "placeholder";
            const maxChars = Math.max(18, Math.floor((t.w - 24) / 7.2));
            const titleText = isClickable ? `${t.label} (click to view all)` : t.label;
            return (
              <Tooltip key={t.id} content={titleText} side="top" disabled={!interactive}>
                <g
                  className={`gw-topo-ep${isDim ? " is-dim" : ""}${isOn ? " is-on" : ""}${isClickable ? " is-clickable" : ""}${isSel ? " is-sel" : ""}${t.kind === "mcp" ? " is-mcp" : ""}${t.kind === "placeholder" || t.kind === "overflow" ? " is-soft" : ""}`}
                  tabIndex={isClickable ? 0 : undefined}
                  role={isClickable ? "button" : undefined}
                  aria-label={isClickable ? titleText : undefined}
                  aria-pressed={isClickable ? isSel : undefined}
                  onPointerEnter={interactive ? () => setHoveredId(t.id) : undefined}
                  onPointerLeave={interactive ? () => setHoveredId((h) => (h === t.id ? null : h)) : undefined}
                  onClick={
                    isClickable
                      ? (ev) => {
                          ev.stopPropagation();
                          setSelectedId((cur) => (cur === t.id ? null : t.id));
                        }
                      : undefined
                  }
                  onKeyDown={
                    isClickable
                      ? (ev) => {
                          if (ev.key === "Enter" || ev.key === " ") {
                            ev.preventDefault();
                            setSelectedId((cur) => (cur === t.id ? null : t.id));
                          }
                        }
                      : undefined
                  }
                >
                  <rect x={t.x} y={t.y} width={t.w} height={t.h} rx={7} className="gw-topo-ep-rect" />
                  <text x={t.x + 12} y={t.cy + 4} className="gw-topo-ep-text">
                    {truncateLabel(t.label, maxChars)}
                  </text>
                </g>
              </Tooltip>
            );
          })}

          {/* Gateway and OTLP sink nodes */}
          {layout.gateways.map((g) => {
            const isDim = Boolean(focus) && !focus!.gwIds.has(g.id);
            const isSel = selectedId === g.id;
            const isOn = isSel || (Boolean(focus) && focus!.gwIds.has(g.id));
            const issueCount = g.deniedRequests + g.errorRequests;
            const isOtlp = g.kind === "otlp";
            const maxNameChars = Math.max(8, Math.floor((g.w - 118) / 7.2));
            const badgeText = isOtlp ? "OTLP only" : "enforced";
            const badgeW = isOtlp ? 58 : 54;
            const badgeX = g.x + g.w - badgeW - 10;
            const tooltipText = `${g.name}${g.last4 ? ` (...${g.last4})` : ""}${!isOtlp && g.lastSeenVersion ? ` (${formatGatewayVersion(g.lastSeenVersion)})` : ""} - ${badgeText}, ${g.state}`;
            return (
              <Tooltip key={g.id} content={tooltipText} side="top">
                <g
                  className={`gw-topo-gw is-${g.state}${isOtlp ? " is-otlp" : ""}${isDim ? " is-dim" : ""}${isOn ? " is-on" : ""}${isSel ? " is-sel" : ""}`}
                  tabIndex={0}
                  role="button"
                  aria-label={`${g.name} ${isOtlp ? "OTLP sink" : "gateway"}, ${g.state}, ${gatewaySummaryLine(g)}`}
                  aria-pressed={isSel}
                  onPointerEnter={() => setHoveredId(g.id)}
                  onPointerLeave={() => setHoveredId((h) => (h === g.id ? null : h))}
                  onClick={(ev) => {
                    ev.stopPropagation();
                    setSelectedId((cur) => (cur === g.id ? null : g.id));
                  }}
                  onKeyDown={(ev) => {
                    if (ev.key === "Enter" || ev.key === " ") {
                      ev.preventDefault();
                      setSelectedId((cur) => (cur === g.id ? null : g.id));
                    }
                  }}
                >
                  <rect x={g.x} y={g.y} width={g.w} height={g.h} rx={9} className="gw-topo-gw-rect" />
                  <circle
                    cx={g.x + 16}
                    cy={g.y + 22}
                    r={4.5}
                    style={{
                      fill: stateDotColor(g.state),
                      stroke: stateDotStroke(g.state),
                    }}
                    strokeWidth={1.5}
                  />
                  <text x={g.x + 28} y={g.y + 26} className="gw-topo-gw-name">
                    {truncateLabel(g.name, maxNameChars)}
                  </text>
                  <rect
                    x={badgeX}
                    y={g.y + 12}
                    width={badgeW}
                    height={16}
                    rx={8}
                    className={`gw-topo-kind-bg${isOtlp ? " is-otlp" : ""}`}
                  />
                  <text
                    x={badgeX + badgeW / 2}
                    y={g.y + 23}
                    textAnchor="middle"
                    className={`gw-topo-kind-pill${isOtlp ? " is-otlp" : ""}`}
                  >
                    {badgeText}
                  </text>
                  <text x={g.x + 14} y={g.y + 49} className="gw-topo-gw-meta">
                    {gatewaySummaryLine(g)}
                  </text>
                  {issueCount > 0 && g.state === "active" ? (
                    <text x={g.x + g.w - 12} y={g.y + 49} textAnchor="end" className="gw-topo-gw-alert">
                      {g.deniedRequests > 0 ? `${g.deniedRequests} denied` : `${g.errorRequests} err`}
                    </text>
                  ) : g.last4 ? (
                    <text x={g.x + g.w - 12} y={g.y + 49} textAnchor="end" className="gw-topo-gw-suffix">
                      ...{g.last4}
                    </text>
                  ) : g.isLocal ? (
                    <text x={g.x + g.w - 12} y={g.y + 49} textAnchor="end" className="gw-topo-gw-suffix">
                      shared
                    </text>
                  ) : null}
                </g>
              </Tooltip>
            );
          })}

          {/* Control-plane channel arrows */}
          {cp.hasInlineGateways && cp.hasOtlpSinks ? (
            <>
              <line
                x1={cp.authArrowX}
                y1={cp.authArrowTopY}
                x2={cp.authArrowX}
                y2={cp.authArrowBottomY}
                className="gw-topo-cp-arrow-auth"
                markerEnd="url(#gw-topo-arrow-auth)"
              />
              <line
                x1={cp.otlpArrowX}
                y1={cp.otlpArrowTopY}
                x2={cp.otlpArrowX}
                y2={cp.otlpArrowBottomY}
                className="gw-topo-cp-arrow-otlp"
                markerEnd="url(#gw-topo-arrow-otlp)"
              />
              <text x={cp.authArrowX - 14} y={netBottom + 34} textAnchor="end" className="gw-topo-arrow-label">
                {cp.tls ? "ext_authz (gRPC / TLS)" : "ext_authz (gRPC)"}
              </text>
              <text x={cp.authArrowX - 14} y={netBottom + 49} textAnchor="end" className="gw-topo-arrow-sub">
                policies, approvals, and budgets
              </text>
              <text x={cp.otlpArrowX + 14} y={netBottom + 34} textAnchor="start" className="gw-topo-arrow-label">
                OTLP telemetry (one-way)
              </text>
              <text x={cp.otlpArrowX + 14} y={netBottom + 49} textAnchor="start" className="gw-topo-arrow-sub">
                observe-only from sinks
              </text>
            </>
          ) : !cp.hasInlineGateways && cp.hasOtlpSinks ? (
            <>
              <line
                x1={cp.otlpArrowX}
                y1={cp.otlpArrowTopY}
                x2={cp.otlpArrowX}
                y2={cp.otlpArrowBottomY}
                className="gw-topo-cp-arrow-otlp"
                markerEnd="url(#gw-topo-arrow-otlp)"
              />
              <text x={cp.otlpArrowX + 14} y={netBottom + 34} textAnchor="start" className="gw-topo-arrow-label">
                OTLP telemetry (one-way)
              </text>
              <text x={cp.otlpArrowX + 14} y={netBottom + 49} textAnchor="start" className="gw-topo-arrow-sub">
                observe-only, no ext_authz
              </text>
            </>
          ) : cp.otlpEnabled ? (
            <>
              <line x1={cp.authArrowX} y1={netBottom + 10} x2={cp.otlpArrowX} y2={netBottom + 10} className="gw-topo-trunk" />
              <line x1={cp.authArrowX} y1={cp.y - 10} x2={cp.otlpArrowX} y2={cp.y - 10} className="gw-topo-trunk" />
              <line
                x1={cp.authArrowX}
                y1={cp.authArrowTopY}
                x2={cp.authArrowX}
                y2={cp.authArrowBottomY}
                className="gw-topo-cp-arrow-auth"
                markerEnd="url(#gw-topo-arrow-auth)"
              />
              <line
                x1={cp.otlpArrowX}
                y1={cp.otlpArrowBottomY}
                x2={cp.otlpArrowX}
                y2={cp.otlpArrowTopY}
                className="gw-topo-cp-arrow-otlp"
                markerEnd="url(#gw-topo-arrow-otlp)"
              />
              <text x={cp.authArrowX - 14} y={netBottom + 34} textAnchor="end" className="gw-topo-arrow-label">
                {cp.tls ? "ext_authz (gRPC / TLS)" : "ext_authz (gRPC)"}
              </text>
              <text x={cp.authArrowX - 14} y={netBottom + 49} textAnchor="end" className="gw-topo-arrow-sub">
                policies, approvals, and budgets
              </text>
              <text x={cp.otlpArrowX + 14} y={netBottom + 34} textAnchor="start" className="gw-topo-arrow-label">
                OTLP usage
              </text>
              <text x={cp.otlpArrowX + 14} y={netBottom + 49} textAnchor="start" className="gw-topo-arrow-sub">
                metadata only
              </text>
            </>
          ) : (
            <>
              <line
                x1={cp.authArrowX}
                y1={cp.authArrowTopY}
                x2={cp.authArrowX}
                y2={cp.authArrowBottomY}
                className="gw-topo-cp-arrow-auth"
                markerEnd="url(#gw-topo-arrow-auth)"
              />
              <text x={cp.authArrowX - 14} y={netBottom + 34} textAnchor="end" className="gw-topo-arrow-label">
                {cp.tls ? "ext_authz (gRPC / TLS)" : "ext_authz (gRPC)"}
              </text>
              <text x={cp.authArrowX - 14} y={netBottom + 49} textAnchor="end" className="gw-topo-arrow-sub">
                policies, approvals, and budgets
              </text>
            </>
          )}

          {/* Jennah control plane box */}
          <rect
            x={cp.x}
            y={cp.y}
            width={cp.w}
            height={cp.h}
            rx={12}
            className="gw-topo-cp-box"
          />
          <text x={cp.x + cp.w / 2} y={cp.y + 28} textAnchor="middle" className="gw-topo-cp-title">
            Jennah control plane
          </text>
          <text x={cp.x + cp.w / 2} y={cp.y + 46} textAnchor="middle" className="gw-topo-cp-host">
            {cp.host} ({cp.tls ? "TLS" : "plaintext gRPC"})
          </text>
          <text x={cp.x + cp.w / 2} y={cp.y + 68} textAnchor="middle" className="gw-topo-cp-meta">
            {cpChips.join("   |   ")}
          </text>
        </svg>
      </div>

      <div className="gw-topo-legend muted">
        <span><i className="gw-topo-dot is-active" /> Active in window</span>
        <span><i className="gw-topo-dot is-idle" /> Idle in window</span>
        <span><i className="gw-topo-dot is-never" /> Never used</span>
        {props.showRevoked && <span><i className="gw-topo-dot is-revoked" /> Revoked</span>}
      </div>

      {summaryDrawer && (
        <div className="gw-topo-detail">
          <div className="gw-topo-detail-head">
            <div className="gw-topo-detail-title">
              <strong>{summaryDrawer.title}</strong>
            </div>
            <div className="gw-topo-detail-actions">
              <button
                type="button"
                className="btn small"
                onClick={() => setSelectedId(null)}
              >
                Close
              </button>
            </div>
          </div>
          <div className="gw-topo-chip-list">
            {summaryDrawer.items.map((item) => {
              const sourceNames = item.gatewayIds
                .map((gid) => gwNameById.get(gid) ?? gid)
                .join(", ");
              const text = item.revoked ? `${item.label} (revoked)` : item.label;
              return (
                <Tooltip key={item.id} content={sourceNames || undefined} side="top">
                  <span
                    className={`gw-topo-chip${item.kind === "mcp" ? " is-mcp" : ""}${item.revoked ? " muted" : ""}`}
                  >
                    {text}
                  </span>
                </Tooltip>
              );
            })}
          </div>
        </div>
      )}

      {selectedGw && (
        <div className="gw-topo-detail">
          <div className="gw-topo-detail-head">
            <div className="gw-topo-detail-title">
              <strong>{selectedGw.name}</strong>
              {selectedGw.last4 ? (
                <code>jennah_gw_...{selectedGw.last4}</code>
              ) : selectedGw.isLocal ? (
                <span className="muted" style={{ fontSize: 12.5 }}>shared secret / local</span>
              ) : null}
              {selectedGw.kind !== "otlp" && selectedGw.lastSeenVersion && <code>{formatGatewayVersion(selectedGw.lastSeenVersion)}</code>}
              <span className={`gw-pill ${selectedGw.kind === "otlp" ? "gw-pill-muted" : "gw-pill-allow"}`}>
                {selectedGw.kind === "otlp" ? "OTLP only" : "enforced"}
              </span>
              <span className={`gw-pill ${statePillClass(selectedGw.state)}`}>{selectedGw.state}</span>
            </div>
            <div className="gw-topo-detail-actions">
              <span className="muted" style={{ fontSize: 12.5 }}>
                Last used:{" "}
                {selectedGw.lastUsedAt ? <LocalTime iso={selectedGw.lastUsedAt} /> : selectedGw.isLocal ? "see events" : "never"}
              </span>
              {props.canReadEvents && props.onViewEvents && selectedGw.state !== "preview" && (
                <button
                  type="button"
                  className="btn small"
                  onClick={() => props.onViewEvents?.(selectedGw.tokenId)}
                >
                  View events
                </button>
              )}
            </div>
          </div>

          {selectedGw.state === "preview" ? (
            <p className="muted" style={{ margin: "6px 0 0", fontSize: 13 }}>
              Create a gateway token below, configure <code>agentgateway</code> with <code>{cp.host}</code>, and live traffic will appear here automatically.
            </p>
          ) : (
            <>
              <div className="gw-topo-detail-grid">
                <div>
                  <span className="gw-topo-detail-label">Allow / Deny / Error</span>
                  <span className="gw-topo-detail-val">
                    {selectedGw.allowedRequests} / {selectedGw.deniedRequests} / {selectedGw.errorRequests}
                  </span>
                </div>
                <div>
                  <span className="gw-topo-detail-label">Tokens</span>
                  <span className="gw-topo-detail-val">{formatTokenCount(selectedGw.totalTokens)}</span>
                </div>
                <div>
                  <span className="gw-topo-detail-label">Estimated USD</span>
                  <span className="gw-topo-detail-val">
                    {formatUsdMicros(selectedGw.usdMicros)}
                    {selectedGw.hasUnpriced && (
                      <>
                        {" "}
                        <span className="gw-pill gw-pill-error">unpriced</span>
                      </>
                    )}
                  </span>
                </div>
              </div>
              <div className="gw-topo-detail-lists">
                <div>
                  <span className="gw-topo-detail-label">Callers ({selectedGw.keyIds.length + selectedGw.actors.length})</span>
                  {selectedGw.keyIds.length === 0 && selectedGw.actors.length === 0 ? (
                    <span className="gw-topo-detail-val">-</span>
                  ) : (
                    <div className="gw-topo-chip-list">
                      {selectedGw.keyIds.map((keyId) => {
                        const ref = props.apiKeys.find((k) => k.keyId === keyId);
                        const label = callerLabel({ keyId, actorId: "", authType: "api_key" }, props.apiKeys);
                        const isRevoked = Boolean(ref?.revokedAt);
                        return (
                          <span
                            key={`key:${keyId}`}
                            className={`gw-topo-chip${isRevoked ? " muted" : ""}`}
                          >
                            {isRevoked ? `${label} (revoked)` : label}
                          </span>
                        );
                      })}
                      {selectedGw.actors.map((actor) => {
                        const label = callerLabel({ keyId: "", actorId: actor.actorId, authType: actor.authType }, props.apiKeys);
                        return (
                          <span
                            key={`actor:${actor.authType}:${actor.actorId}`}
                            className="gw-topo-chip"
                          >
                            {label}
                          </span>
                        );
                      })}
                    </div>
                  )}
                </div>
                <div>
                  <span className="gw-topo-detail-label">Models ({selectedGw.models.length})</span>
                  {selectedGw.models.length === 0 ? (
                    <span className="gw-topo-detail-val">-</span>
                  ) : (
                    <div className="gw-topo-chip-list">
                      {selectedGw.models.map((model) => (
                        <span key={model} className="gw-topo-chip">
                          {model}
                        </span>
                      ))}
                    </div>
                  )}
                </div>
                <div>
                  <span className="gw-topo-detail-label">MCP tools ({selectedGw.mcpTools.length})</span>
                  {selectedGw.mcpTools.length === 0 ? (
                    <span className="gw-topo-detail-val">-</span>
                  ) : (
                    <div className="gw-topo-chip-list">
                      {selectedGw.mcpTools.map((tool) => (
                        <span key={tool} className="gw-topo-chip is-mcp">
                          {tool}
                        </span>
                      ))}
                    </div>
                  )}
                </div>
              </div>
            </>
          )}
        </div>
      )}
    </section>
  );
}
