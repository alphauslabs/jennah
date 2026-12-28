// Pure, deterministic SVG layout builder for the Remote Gateways topology
// visualizer. Renders a 3-column data-plane flow (Callers -> Remote gateways
// -> Models & MCP tools) inside the customer's network boundary above the
// Jennah control plane box.

import {
  callerLabel,
  remoteGatewayHost,
  visibleGatewayTokens,
  type GatewayApiKeyRef,
  type GatewayEffect,
  type GatewayToken,
  type GatewayTokenActorRef,
  type GatewayTokenKind,
  type GatewayTokenUsage,
} from "./gateway";

export type GatewayNodeState = "active" | "idle" | "never" | "revoked" | "preview";

export interface TopologyGatewayNode {
  id: string;
  tokenId: string;
  name: string;
  last4: string;
  kind: GatewayTokenKind;
  state: GatewayNodeState;
  isLocal: boolean;
  lastUsedAt: string;
  revokedAt: string;
  lastSeenVersion: string;
  requestCount: number;
  allowedRequests: number;
  deniedRequests: number;
  errorRequests: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
  models: string[];
  mcpTools: string[];
  keyIds: string[];
  actors: GatewayTokenActorRef[];
  x: number;
  y: number;
  w: number;
  h: number;
  cx: number;
  cy: number;
}

export interface TopologyEndpointNode {
  id: string;
  kind: "caller" | "model" | "mcp" | "overflow" | "placeholder";
  label: string;
  revoked: boolean;
  clickable?: boolean;
  gatewayIds: string[];
  x: number;
  y: number;
  w: number;
  h: number;
  cx: number;
  cy: number;
}

export interface TopologyEndpointSummary {
  id: string;
  kind: "caller" | "model" | "mcp";
  label: string;
  revoked: boolean;
  gatewayIds: string[];
}

export interface TopologyEdge {
  id: string;
  gatewayId: string;
  endpointId: string;
  side: "caller" | "target";
  path: string;
  muted: boolean;
  dashed: boolean;
}

export interface TopologyBox {
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface TopologyControlPlane extends TopologyBox {
  host: string;
  tls: boolean;
  otlpEnabled: boolean;
  defaultEffect: GatewayEffect;
  policyCount: number;
  budgetCount: number;
  activeTokens: number;
  maxTokens: number;
  activeOtlpTokens: number;
  maxOtlpTokens: number;
  hasInlineGateways: boolean;
  hasOtlpSinks: boolean;
  trunkX: number;
  trunkTopY: number;
  trunkBottomY: number;
  inlineTrunkPath: string;
  otlpTrunkPath: string;
  authArrowX: number;
  authArrowTopY: number;
  authArrowBottomY: number;
  otlpArrowX: number;
  otlpArrowTopY: number;
  otlpArrowBottomY: number;
}

export interface GatewayTopologyInput {
  tokens: readonly GatewayToken[];
  showRevoked: boolean;
  byGateway: readonly GatewayTokenUsage[];
  apiKeys: readonly GatewayApiKeyRef[];
  controlPlaneEndpoint: string;
  otlpEnabled: boolean;
  defaultEffect: GatewayEffect;
  policyCount: number;
  budgetCount: number;
  maxTokens: number;
  maxOtlpTokens?: number;
  filterText?: string;
  maxVisibleGateways?: number;
  width?: number;
}

export interface GatewayTopologyLayout {
  width: number;
  height: number;
  preview: boolean;
  colX: { callers: number; gateways: number; targets: number };
  networkBox: TopologyBox;
  controlPlane: TopologyControlPlane;
  callers: TopologyEndpointNode[];
  gateways: TopologyGatewayNode[];
  targets: TopologyEndpointNode[];
  allCallers: TopologyEndpointSummary[];
  allModels: TopologyEndpointSummary[];
  allMcpTools: TopologyEndpointSummary[];
  callerEdges: TopologyEdge[];
  targetEdges: TopologyEdge[];
  otlpGroupHeaderY: number | null;
  hiddenGateways: number;
  totalGateways: number;
}

const DEFAULT_VIEW_W = 860;
const MIN_VIEW_W = 680;
const BOX_X = 12;
const NET_PAD_X = 20;
const NET_Y = 12;
const CONTENT_Y = 78;
const NET_PAD_BOTTOM = 26;
const CHANNEL_H = 74;
const CP_H = 92;
const VIEW_PAD_BOTTOM = 12;

const CALLER_H = 34;
const CALLER_GAP = 10;

const GW_H = 64;
const GW_GAP = 12;

const TARGET_H = 32;
const TARGET_GAP = 10;

const DEFAULT_MAX_GATEWAYS = 50;
const MAX_CALLERS = 8;
const MAX_TARGETS = 10;
const MAX_INLINE_MCP_TOOLS = 3;

const LOCAL_GW_ID = "gw:local";

function cubicPath(x1: number, y1: number, x2: number, y2: number): string {
  const mx = (x1 + x2) / 2;
  return `M ${x1} ${y1} C ${mx} ${y1}, ${mx} ${y2}, ${x2} ${y2}`;
}

export function truncateLabel(text: string, maxChars: number): string {
  if (text.length <= maxChars) return text;
  if (maxChars <= 3) return text.slice(0, maxChars);
  return `${text.slice(0, maxChars - 3)}...`;
}

export function formatCompactRequests(count: number): string {
  if (count >= 1_000_000) return `${(count / 1_000_000).toFixed(1)}M req`;
  if (count >= 1_000) return `${(count / 1_000).toFixed(1)}k req`;
  return `${count} req`;
}

function stackHeight(count: number, itemH: number, gap: number): number {
  if (count <= 0) return 0;
  return count * itemH + (count - 1) * gap;
}

interface RawGatewayEntry {
  id: string;
  tokenId: string;
  name: string;
  last4: string;
  kind: GatewayTokenKind;
  state: GatewayNodeState;
  isLocal: boolean;
  lastUsedAt: string;
  revokedAt: string;
  lastSeenVersion: string;
  usage: GatewayTokenUsage | undefined;
}

function buildGatewayNode(entry: RawGatewayEntry, x: number, w: number, y: number): TopologyGatewayNode {
  const u = entry.usage;
  return {
    id: entry.id,
    tokenId: entry.tokenId,
    name: entry.name,
    last4: entry.last4,
    kind: entry.kind,
    state: entry.state,
    isLocal: entry.isLocal,
    lastUsedAt: entry.lastUsedAt,
    revokedAt: entry.revokedAt,
    lastSeenVersion: entry.kind === "otlp" ? "" : entry.lastSeenVersion,
    requestCount: u?.requestCount ?? 0,
    allowedRequests: u?.allowedRequests ?? 0,
    deniedRequests: u?.deniedRequests ?? 0,
    errorRequests: u?.errorRequests ?? 0,
    totalTokens: u?.totalTokens ?? 0,
    usdMicros: u?.usdMicros ?? 0,
    hasUnpriced: u?.hasUnpriced ?? false,
    models: u?.models ?? [],
    mcpTools: u?.mcpTools ?? [],
    keyIds: u?.keyIds ?? [],
    actors: u?.actors ?? [],
    x,
    y,
    w,
    h: GW_H,
    cx: x + w / 2,
    cy: y + GW_H / 2,
  };
}

function compareRawGateways(a: RawGatewayEntry, b: RawGatewayEntry): number {
  const aReq = a.usage?.requestCount ?? 0;
  const bReq = b.usage?.requestCount ?? 0;
  if (aReq !== bReq) return bReq - aReq;
  const aUsd = a.usage?.usdMicros ?? 0;
  const bUsd = b.usage?.usdMicros ?? 0;
  if (aUsd !== bUsd) return bUsd - aUsd;
  const aUsed = a.lastUsedAt ? Date.parse(a.lastUsedAt) || 0 : 0;
  const bUsed = b.lastUsedAt ? Date.parse(b.lastUsedAt) || 0 : 0;
  if (aUsed !== bUsed) return bUsed - aUsed;
  return a.name.localeCompare(b.name);
}

interface RawEndpoint {
  id: string;
  kind: "caller" | "model" | "mcp";
  label: string;
  revoked: boolean;
  gatewayIds: Set<string>;
}

function finalizeColumn(
  raw: RawEndpoint[],
  maxItems: number,
  x: number,
  w: number,
  itemH: number,
  gap: number,
  overflowKindLabel: string,
  placeholderId: string,
  placeholderLabel: string,
  overflowId: string,
): { items: Array<Omit<TopologyEndpointNode, "y" | "cy">>; height: number } {
  if (raw.length === 0) {
    return {
      items: [
        {
          id: placeholderId,
          kind: "placeholder",
          label: placeholderLabel,
          revoked: false,
          gatewayIds: [],
          x,
          w,
          h: itemH,
          cx: x + w / 2,
        },
      ],
      height: itemH,
    };
  }
  const visible = raw.slice(0, maxItems);
  const overflow = raw.slice(maxItems);
  const items: Array<Omit<TopologyEndpointNode, "y" | "cy">> = visible.map((r) => ({
    id: r.id,
    kind: r.kind,
    label: r.label,
    revoked: r.revoked,
    gatewayIds: Array.from(r.gatewayIds),
    x,
    w,
    h: itemH,
    cx: x + w / 2,
  }));
  if (overflow.length > 0) {
    const gwSet = new Set<string>();
    for (const o of overflow) {
      for (const gid of o.gatewayIds) gwSet.add(gid);
    }
    items.push({
      id: overflowId,
      kind: "overflow",
      label: `+${overflow.length} more ${overflowKindLabel}`,
      revoked: false,
      clickable: true,
      gatewayIds: Array.from(gwSet),
      x,
      w,
      h: itemH,
      cx: x + w / 2,
    });
  }
  return { items, height: stackHeight(items.length, itemH, gap) };
}

function finalizeTargetsColumn(
  models: RawEndpoint[],
  mcpTools: RawEndpoint[],
  x: number,
  w: number,
  itemH: number,
  gap: number,
  placeholderLabel: string,
  isPreview: boolean,
): { items: Array<Omit<TopologyEndpointNode, "y" | "cy">>; height: number } {
  if (models.length === 0 && mcpTools.length === 0) {
    return {
      items: [
        {
          id: "target:placeholder",
          kind: "placeholder",
          label: placeholderLabel,
          revoked: false,
          gatewayIds: [],
          x,
          w,
          h: itemH,
          cx: x + w / 2,
        },
      ],
      height: itemH,
    };
  }

  const items: Array<Omit<TopologyEndpointNode, "y" | "cy">> = [];
  const collapseMcp =
    mcpTools.length > MAX_INLINE_MCP_TOOLS ||
    (mcpTools.length > 1 && models.length + mcpTools.length > MAX_TARGETS);

  const visibleModels = models.slice(0, MAX_TARGETS);
  const overflowModels = models.slice(MAX_TARGETS);
  for (const r of visibleModels) {
    items.push({
      id: r.id,
      kind: "model",
      label: r.label,
      revoked: false,
      clickable: false,
      gatewayIds: Array.from(r.gatewayIds),
      x,
      w,
      h: itemH,
      cx: x + w / 2,
    });
  }
  if (overflowModels.length > 0) {
    const gwSet = new Set<string>();
    for (const o of overflowModels) {
      for (const gid of o.gatewayIds) gwSet.add(gid);
    }
    items.push({
      id: "target:overflow:models",
      kind: "overflow",
      label: `+${overflowModels.length} more models`,
      revoked: false,
      clickable: true,
      gatewayIds: Array.from(gwSet),
      x,
      w,
      h: itemH,
      cx: x + w / 2,
    });
  }

  if (collapseMcp) {
    const gwSet = new Set<string>();
    for (const t of mcpTools) {
      for (const gid of t.gatewayIds) gwSet.add(gid);
    }
    items.push({
      id: "target:mcp-summary",
      kind: "mcp",
      label: `MCP tools (${mcpTools.length})`,
      revoked: false,
      clickable: true,
      gatewayIds: Array.from(gwSet),
      x,
      w,
      h: itemH,
      cx: x + w / 2,
    });
  } else {
    for (const r of mcpTools) {
      items.push({
        id: r.id,
        kind: "mcp",
        label: isPreview ? r.label : `mcp:${r.label}`,
        revoked: false,
        clickable: false,
        gatewayIds: Array.from(r.gatewayIds),
        x,
        w,
        h: itemH,
        cx: x + w / 2,
      });
    }
  }

  return { items, height: stackHeight(items.length, itemH, gap) };
}

export function buildGatewayTopology(input: GatewayTopologyInput): GatewayTopologyLayout {
  const viewW = Math.max(MIN_VIEW_W, Math.round(input.width ?? DEFAULT_VIEW_W));
  const boxW = viewW - BOX_X * 2;
  const innerW = boxW - NET_PAD_X * 2;
  const colGap = Math.max(48, Math.min(96, Math.round(innerW * 0.09)));
  const colsW = innerW - colGap * 2;
  const colW = Math.floor(colsW / 3);
  const callerW = colW;
  const gwW = colsW - colW * 2;
  const targetW = colW;
  const callerX = BOX_X + NET_PAD_X;
  const gwX = callerX + callerW + colGap;
  const targetX = gwX + gwW + colGap;

  const maxVisible = Math.max(1, input.maxVisibleGateways ?? DEFAULT_MAX_GATEWAYS);
  const usageByToken = new Map<string, GatewayTokenUsage>();
  for (const u of input.byGateway) {
    usageByToken.set(u.gatewayTokenId, u);
  }

  const activeTokens = input.tokens.filter((t) => !t.revokedAt && t.kind !== "otlp").length;
  const activeOtlpTokens = input.tokens.filter((t) => !t.revokedAt && t.kind === "otlp").length;
  const visibleTokens = visibleGatewayTokens(input.tokens, input.showRevoked);
  const localUsage = usageByToken.get("");
  const hasLocal = Boolean(localUsage && localUsage.requestCount > 0);

  const allRaw: RawGatewayEntry[] = visibleTokens.map((t) => {
    const u = usageByToken.get(t.tokenId);
    let state: GatewayNodeState;
    if (t.revokedAt) {
      state = "revoked";
    } else if (u && u.requestCount > 0) {
      state = "active";
    } else if (t.lastUsedAt) {
      state = "idle";
    } else {
      state = "never";
    }
    const kind: GatewayTokenKind = t.kind === "otlp" ? "otlp" : "gateway";
    return {
      id: `gw:${t.tokenId}`,
      tokenId: t.tokenId,
      name: t.name,
      last4: t.last4,
      kind,
      state,
      isLocal: false,
      lastUsedAt: t.lastUsedAt,
      revokedAt: t.revokedAt,
      lastSeenVersion: kind === "otlp" ? "" : t.lastSeenVersion,
      usage: u,
    };
  });

  if (hasLocal && localUsage) {
    allRaw.push({
      id: LOCAL_GW_ID,
      tokenId: "",
      name: "local",
      last4: "",
      kind: "gateway",
      state: "active",
      isLocal: true,
      lastUsedAt: "",
      revokedAt: "",
      lastSeenVersion: "",
      usage: localUsage,
    });
  }

  allRaw.sort(compareRawGateways);

  const preview = allRaw.length === 0;
  const query = (input.filterText ?? "").trim().toLowerCase();
  const filteredRaw = query
    ? allRaw.filter(
        (g) =>
          g.name.toLowerCase().includes(query) ||
          g.last4.toLowerCase().includes(query) ||
          g.tokenId.toLowerCase().includes(query),
      )
    : allRaw;

  const shownRaw: RawGatewayEntry[] = preview
    ? [
        {
          id: "gw:preview",
          tokenId: "",
          name: "your-gateway",
          last4: "",
          kind: "gateway",
          state: "preview",
          isLocal: false,
          lastUsedAt: "",
          revokedAt: "",
          lastSeenVersion: "",
          usage: undefined,
        },
      ]
    : filteredRaw.slice(0, maxVisible);

  const hiddenGateways = preview ? 0 : Math.max(0, filteredRaw.length - shownRaw.length);
  const totalGateways = preview ? 0 : allRaw.length;

  // Build deduplicated callers and targets from the displayed gateways.
  const callerMap = new Map<string, RawEndpoint>();
  const modelMap = new Map<string, RawEndpoint>();
  const mcpMap = new Map<string, RawEndpoint>();

  if (preview) {
    callerMap.set("caller:preview", {
      id: "caller:preview",
      kind: "caller",
      label: "Agents & MCP clients",
      revoked: false,
      gatewayIds: new Set(["gw:preview"]),
    });
    modelMap.set("target:preview-models", {
      id: "target:preview-models",
      kind: "model",
      label: "Model providers",
      revoked: false,
      gatewayIds: new Set(["gw:preview"]),
    });
    mcpMap.set("target:preview-mcp", {
      id: "target:preview-mcp",
      kind: "mcp",
      label: "MCP servers",
      revoked: false,
      gatewayIds: new Set(["gw:preview"]),
    });
  } else {
    const keyById = new Map<string, GatewayApiKeyRef>();
    for (const k of input.apiKeys) keyById.set(k.keyId, k);

    for (const g of shownRaw) {
      const u = g.usage;
      if (!u) continue;
      for (const keyId of u.keyIds) {
        const id = `caller:${keyId}`;
        let ep = callerMap.get(id);
        if (!ep) {
          const ref = keyById.get(keyId);
          const label = callerLabel({ keyId, actorId: "", authType: "api_key" }, input.apiKeys);
          ep = {
            id,
            kind: "caller",
            label,
            revoked: Boolean(ref?.revokedAt),
            gatewayIds: new Set(),
          };
          callerMap.set(id, ep);
        }
        ep.gatewayIds.add(g.id);
      }
      for (const actor of u.actors ?? []) {
        if (!actor.actorId) continue;
        const id = `caller:actor:${actor.authType}:${actor.actorId}`;
        let ep = callerMap.get(id);
        if (!ep) {
          const label = callerLabel({ keyId: "", actorId: actor.actorId, authType: actor.authType }, input.apiKeys);
          ep = {
            id,
            kind: "caller",
            label,
            revoked: false,
            gatewayIds: new Set(),
          };
          callerMap.set(id, ep);
        }
        ep.gatewayIds.add(g.id);
      }
      for (const model of u.models) {
        const id = `model:${model}`;
        let ep = modelMap.get(id);
        if (!ep) {
          ep = {
            id,
            kind: "model",
            label: model,
            revoked: false,
            gatewayIds: new Set(),
          };
          modelMap.set(id, ep);
        }
        ep.gatewayIds.add(g.id);
      }
      for (const tool of u.mcpTools) {
        const id = `mcp:${tool}`;
        let ep = mcpMap.get(id);
        if (!ep) {
          ep = {
            id,
            kind: "mcp",
            label: tool,
            revoked: false,
            gatewayIds: new Set(),
          };
          mcpMap.set(id, ep);
        }
        ep.gatewayIds.add(g.id);
      }
    }
  }

  const callerList = Array.from(callerMap.values()).sort((a, b) => a.label.localeCompare(b.label));
  const modelList = Array.from(modelMap.values()).sort((a, b) => a.label.localeCompare(b.label));
  const mcpList = Array.from(mcpMap.values()).sort((a, b) => a.label.localeCompare(b.label));

  const emptyPlaceholder = query && shownRaw.length === 0 ? "No matching gateways" : "No traffic in window";
  const callerCol = finalizeColumn(
    callerList,
    MAX_CALLERS,
    callerX,
    callerW,
    CALLER_H,
    CALLER_GAP,
    "callers",
    "caller:placeholder",
    emptyPlaceholder,
    "caller:overflow",
  );
  const targetCol = finalizeTargetsColumn(
    modelList,
    mcpList,
    targetX,
    targetW,
    TARGET_H,
    TARGET_GAP,
    emptyPlaceholder,
    preview,
  );

  const toSummary = (r: RawEndpoint, kind: "caller" | "model" | "mcp"): TopologyEndpointSummary => ({
    id: r.id,
    kind,
    label: r.label,
    revoked: r.revoked,
    gatewayIds: Array.from(r.gatewayIds),
  });
  const allCallers: TopologyEndpointSummary[] = preview ? [] : callerList.map((r) => toSummary(r, "caller"));
  const allModels: TopologyEndpointSummary[] = preview ? [] : modelList.map((r) => toSummary(r, "model"));
  const allMcpTools: TopologyEndpointSummary[] = preview ? [] : mcpList.map((r) => toSummary(r, "mcp"));

  const inlineEntries = shownRaw.filter((g) => g.kind !== "otlp");
  const otlpEntries = shownRaw.filter((g) => g.kind === "otlp");
  const hasInlineGateways = inlineEntries.length > 0;
  const hasOtlpSinks = otlpEntries.length > 0;

  const OTLP_BOTH_GAP = 56;
  const OTLP_ONLY_HEADER = 20;
  const inlineColH = stackHeight(inlineEntries.length, GW_H, GW_GAP);
  const otlpColH = stackHeight(otlpEntries.length, GW_H, GW_GAP);
  const gwColH = hasInlineGateways && hasOtlpSinks
    ? inlineColH + OTLP_BOTH_GAP + otlpColH
    : hasOtlpSinks
      ? OTLP_ONLY_HEADER + otlpColH
      : inlineColH;

  const maxColH = Math.max(callerCol.height, gwColH, targetCol.height, GW_H);

  const callerStartY = CONTENT_Y + Math.round((maxColH - callerCol.height) / 2);
  const gwStartY = CONTENT_Y + Math.round((maxColH - gwColH) / 2);
  const targetStartY = CONTENT_Y + Math.round((maxColH - targetCol.height) / 2);

  const callers: TopologyEndpointNode[] = callerCol.items.map((item, idx) => {
    const y = callerStartY + idx * (CALLER_H + CALLER_GAP);
    return { ...item, y, cy: y + item.h / 2 };
  });

  const inlineNodes: TopologyGatewayNode[] = inlineEntries.map((entry, idx) =>
    buildGatewayNode(entry, gwX, gwW, gwStartY + idx * (GW_H + GW_GAP)),
  );
  const otlpStartY = hasOtlpSinks
    ? hasInlineGateways
      ? gwStartY + inlineColH + OTLP_BOTH_GAP
      : gwStartY + OTLP_ONLY_HEADER
    : null;
  const otlpGroupHeaderY = otlpStartY === null ? null : otlpStartY - 9;
  const otlpNodes: TopologyGatewayNode[] = otlpStartY === null
    ? []
    : otlpEntries.map((entry, idx) =>
        buildGatewayNode(entry, gwX, gwW, otlpStartY + idx * (GW_H + GW_GAP)),
      );
  const gateways: TopologyGatewayNode[] = [...inlineNodes, ...otlpNodes];

  const targets: TopologyEndpointNode[] = targetCol.items.map((item, idx) => {
    const y = targetStartY + idx * (TARGET_H + TARGET_GAP);
    return { ...item, y, cy: y + item.h / 2 };
  });

  const gwById = new Map<string, TopologyGatewayNode>();
  for (const g of gateways) gwById.set(g.id, g);

  const callerEdges: TopologyEdge[] = [];
  for (const c of callers) {
    if (c.kind === "placeholder") continue;
    for (const gid of c.gatewayIds) {
      const g = gwById.get(gid);
      if (!g) continue;
      callerEdges.push({
        id: `e:${c.id}->${g.id}`,
        gatewayId: g.id,
        endpointId: c.id,
        side: "caller",
        path: cubicPath(c.x + c.w, c.cy, g.x, g.cy),
        muted: preview || g.state === "revoked",
        dashed: false,
      });
    }
  }

  const targetEdges: TopologyEdge[] = [];
  for (const t of targets) {
    if (t.kind === "placeholder") continue;
    for (const gid of t.gatewayIds) {
      const g = gwById.get(gid);
      if (!g) continue;
      targetEdges.push({
        id: `e:${g.id}->${t.id}`,
        gatewayId: g.id,
        endpointId: t.id,
        side: "target",
        path: cubicPath(g.x + g.w, g.cy, t.x, t.cy),
        muted: preview || g.state === "revoked",
        dashed: false,
      });
    }
  }

  const networkBox: TopologyBox = {
    x: BOX_X,
    y: NET_Y,
    w: boxW,
    h: CONTENT_Y - NET_Y + maxColH + NET_PAD_BOTTOM,
  };

  const netBottom = networkBox.y + networkBox.h;
  const cpY = netBottom + CHANNEL_H;
  const { host, tls } = remoteGatewayHost(input.controlPlaneEndpoint);
  const trunkX = gwX + gwW / 2;
  const trunkTopY = gateways.length > 0 ? gateways[0].cy : CONTENT_Y;
  const trunkBottomY = netBottom;

  const showDualChannel = hasInlineGateways && (input.otlpEnabled || hasOtlpSinks);
  const authArrowX = showDualChannel ? trunkX - 24 : trunkX;
  const otlpArrowX = hasInlineGateways ? trunkX + 24 : trunkX;

  let inlineTrunkPath = "";
  let otlpTrunkPath = "";
  if (hasInlineGateways && hasOtlpSinks) {
    const inlineLast = inlineNodes[inlineNodes.length - 1];
    const inlineExitY = inlineLast.y + GW_H + 10;
    const bypassX = gwX - 18;
    const channelRailY = netBottom + 10;
    inlineTrunkPath = `M ${trunkX} ${inlineLast.y + GW_H} L ${trunkX} ${inlineExitY} L ${bypassX} ${inlineExitY} L ${bypassX} ${channelRailY} L ${authArrowX} ${channelRailY}`;

    const otlpFirst = otlpNodes[0];
    otlpTrunkPath = `M ${otlpArrowX} ${otlpFirst.cy} L ${otlpArrowX} ${netBottom}`;
  } else if (hasOtlpSinks) {
    const otlpFirst = otlpNodes[0];
    otlpTrunkPath = `M ${otlpArrowX} ${otlpFirst.cy} L ${otlpArrowX} ${netBottom}`;
  }

  const controlPlane: TopologyControlPlane = {
    x: BOX_X,
    y: cpY,
    w: boxW,
    h: CP_H,
    host,
    tls,
    otlpEnabled: input.otlpEnabled,
    defaultEffect: input.defaultEffect,
    policyCount: input.policyCount,
    budgetCount: input.budgetCount,
    activeTokens,
    maxTokens: input.maxTokens,
    activeOtlpTokens,
    maxOtlpTokens: input.maxOtlpTokens ?? 0,
    hasInlineGateways,
    hasOtlpSinks,
    trunkX,
    trunkTopY,
    trunkBottomY,
    inlineTrunkPath,
    otlpTrunkPath,
    authArrowX,
    authArrowTopY: showDualChannel ? netBottom + 10 : netBottom,
    authArrowBottomY: cpY - 2,
    otlpArrowX,
    otlpArrowTopY: hasInlineGateways && !hasOtlpSinks ? netBottom + 2 : netBottom,
    otlpArrowBottomY: hasInlineGateways && !hasOtlpSinks ? cpY - 10 : cpY - 2,
  };

  return {
    width: viewW,
    height: cpY + CP_H + VIEW_PAD_BOTTOM,
    preview,
    colX: { callers: callerX, gateways: gwX, targets: targetX },
    networkBox,
    controlPlane,
    callers,
    gateways,
    targets,
    allCallers,
    allModels,
    allMcpTools,
    callerEdges,
    targetEdges,
    otlpGroupHeaderY,
    hiddenGateways,
    totalGateways,
  };
}
