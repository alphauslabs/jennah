// Pure, framework-neutral domain types, wire normalizers, and display helpers
// for the LLM proxy governance console (GatewayService).

export type GatewayEffect = "allow" | "deny";
export type GatewayBudgetScope = "enterprise" | "api_key";
export type GatewayBudgetPeriod = "daily" | "monthly";
export type GatewayOutcome = "allow" | "deny" | "error";
export type GatewayPricingStatus = "priced" | "unpriced" | "na";
export type GatewayWindowRange = "24h" | "7d" | "30d";

export interface GatewayPolicy {
  policyId: string;
  priority: number;
  enabled: boolean;
  effect: GatewayEffect;
  description: string;
  roles: string[];
  keyIds: string[];
  models: string[];
  mcpTools: string[];
  paths: string[];
  requireApproval: boolean;
  captureDataset: string;
  captureBodies: boolean;
  operatorEnforced: boolean;
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

export interface GatewayStatus {
  enabled: boolean;
  otlpEnabled: boolean;
  defaultEffect: GatewayEffect;
  maxRequestsPerMinute: number;
  operatorPolicyCount: number;
  eventRetentionDays: number;
  bodyRedactionActive: boolean;
  operatorPolicies: GatewayPolicy[];
  // Address remote gateways connect to, or "" when the deployment sets none.
  controlPlaneEndpoint: string;
}

// A remote gateway's credential, as metadata. revokedAt and lastUsedAt are ""
// when unset.
export interface GatewayToken {
  tokenId: string;
  name: string;
  last4: string;
  createdBy: string;
  createdAt: string;
  lastUsedAt: string;
  revokedAt: string;
}

export interface GatewayBudgetUsage {
  windowStart: string;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  totalTokens: number;
  usdMicros: number;
  requestCount: number;
  updatedAt: string;
}

export interface GatewayBudget {
  budgetId: string;
  scopeKind: GatewayBudgetScope;
  scopeId: string;
  period: GatewayBudgetPeriod;
  maxTokens: number;
  maxUsdMicros: number;
  enabled: boolean;
  currentUsage: GatewayBudgetUsage;
  createdAt: string;
  updatedAt: string;
}

export interface GatewayEvent {
  eventId: string;
  occurredAt: string;
  traceId: string;
  spanId: string;
  actorId: string;
  authType: string;
  keyId: string;
  role: string;
  method: string;
  path: string;
  model: string;
  mcpMethod: string;
  mcpTool: string;
  policyId: string;
  outcome: GatewayOutcome;
  reason: string;
  httpStatus: number;
  latencyMs: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  usdMicros: number;
  pricingStatus: GatewayPricingStatus;
  captureDataset: string;
  gatewayTokenId: string;
}

export interface GatewayModelUsage {
  model: string;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayKeyUsage {
  keyId: string;
  requestCount: number;
  totalTokens: number;
  usdMicros: number;
}

export interface GatewayUsage {
  since: string;
  until: string;
  totalRequests: number;
  allowedRequests: number;
  deniedRequests: number;
  errorRequests: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  totalTokens: number;
  usdMicros: number;
  unpricedRequests: number;
  byModel: GatewayModelUsage[];
  byKey: GatewayKeyUsage[];
}

export interface GatewayPolicyList {
  policies: GatewayPolicy[];
  operatorPolicies: GatewayPolicy[];
  defaultEffect: GatewayEffect;
}

export interface GatewayEventPage {
  events: GatewayEvent[];
  nextPageToken: string;
}

function asObj(v: unknown): Record<string, unknown> {
  return v && typeof v === "object" ? (v as Record<string, unknown>) : {};
}

function asStr(v: unknown): string {
  return typeof v === "string" ? v : "";
}

function asNum(v: unknown): number {
  if (typeof v === "number" && Number.isFinite(v)) return v;
  if (typeof v === "string" && v.trim() !== "") {
    const n = Number(v);
    if (Number.isFinite(n)) return n;
  }
  return 0;
}

function asBool(v: unknown): boolean {
  return v === true;
}

function asStrList(v: unknown): string[] {
  if (!Array.isArray(v)) return [];
  return v.filter((x): x is string => typeof x === "string" && x.length > 0);
}

export function normalizeEffect(v: unknown): GatewayEffect {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_EFFECT_DENY" || s === "DENY") return "deny";
  return "allow";
}

export function effectToProtoEnum(e: GatewayEffect): string {
  return e === "deny" ? "GATEWAY_EFFECT_DENY" : "GATEWAY_EFFECT_ALLOW";
}

export function normalizeScope(v: unknown): GatewayBudgetScope {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_BUDGET_SCOPE_API_KEY" || s === "API_KEY") return "api_key";
  return "enterprise";
}

export function scopeToProtoEnum(s: GatewayBudgetScope): string {
  return s === "api_key" ? "GATEWAY_BUDGET_SCOPE_API_KEY" : "GATEWAY_BUDGET_SCOPE_ENTERPRISE";
}

export function normalizePeriod(v: unknown): GatewayBudgetPeriod {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_BUDGET_PERIOD_MONTHLY" || s === "MONTHLY") return "monthly";
  return "daily";
}

export function periodToProtoEnum(p: GatewayBudgetPeriod): string {
  return p === "monthly" ? "GATEWAY_BUDGET_PERIOD_MONTHLY" : "GATEWAY_BUDGET_PERIOD_DAILY";
}

export function normalizeOutcome(v: unknown): GatewayOutcome {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_OUTCOME_DENY" || s === "DENY") return "deny";
  if (s === "GATEWAY_OUTCOME_ERROR" || s === "ERROR") return "error";
  return "allow";
}

export function outcomeToProtoEnum(o: string): string {
  const s = o.trim().toLowerCase();
  if (s === "allow") return "GATEWAY_OUTCOME_ALLOW";
  if (s === "deny") return "GATEWAY_OUTCOME_DENY";
  if (s === "error") return "GATEWAY_OUTCOME_ERROR";
  return "GATEWAY_OUTCOME_UNSPECIFIED";
}

export function normalizePricingStatus(v: unknown): GatewayPricingStatus {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_PRICING_STATUS_PRICED" || s === "PRICED") return "priced";
  if (s === "GATEWAY_PRICING_STATUS_UNPRICED" || s === "UNPRICED") return "unpriced";
  return "na";
}

export function normalizePolicy(raw: unknown): GatewayPolicy {
  const o = asObj(raw);
  return {
    policyId: asStr(o.policyId),
    priority: asNum(o.priority),
    enabled: asBool(o.enabled),
    effect: normalizeEffect(o.effect),
    description: asStr(o.description),
    roles: asStrList(o.roles),
    keyIds: asStrList(o.keyIds),
    models: asStrList(o.models),
    mcpTools: asStrList(o.mcpTools),
    paths: asStrList(o.paths),
    requireApproval: asBool(o.requireApproval),
    captureDataset: asStr(o.captureDataset),
    captureBodies: asBool(o.captureBodies),
    operatorEnforced: asBool(o.operatorEnforced),
    createdBy: asStr(o.createdBy),
    createdAt: asStr(o.createdAt),
    updatedAt: asStr(o.updatedAt),
  };
}

export function normalizeStatus(raw: unknown): GatewayStatus {
  const o = asObj(raw);
  const ops = Array.isArray(o.operatorPolicies) ? o.operatorPolicies.map(normalizePolicy) : [];
  return {
    enabled: asBool(o.enabled),
    otlpEnabled: asBool(o.otlpEnabled),
    defaultEffect: normalizeEffect(o.defaultEffect),
    maxRequestsPerMinute: asNum(o.maxRequestsPerMinute),
    operatorPolicyCount: asNum(o.operatorPolicyCount),
    eventRetentionDays: asNum(o.eventRetentionDays) || 90,
    bodyRedactionActive: asBool(o.bodyRedactionActive),
    operatorPolicies: ops,
    controlPlaneEndpoint: asStr(o.controlPlaneEndpoint),
  };
}

export function normalizeToken(raw: unknown): GatewayToken {
  const o = asObj(raw);
  return {
    tokenId: asStr(o.tokenId),
    name: asStr(o.name),
    last4: asStr(o.last4),
    createdBy: asStr(o.createdBy),
    createdAt: asStr(o.createdAt),
    lastUsedAt: asStr(o.lastUsedAt),
    revokedAt: asStr(o.revokedAt),
  };
}

export function normalizeBudget(raw: unknown): GatewayBudget {
  const o = asObj(raw);
  const u = asObj(o.currentUsage);
  return {
    budgetId: asStr(o.budgetId),
    scopeKind: normalizeScope(o.scopeKind),
    scopeId: asStr(o.scopeId),
    period: normalizePeriod(o.period),
    maxTokens: asNum(o.maxTokens),
    maxUsdMicros: asNum(o.maxUsdMicros),
    enabled: asBool(o.enabled),
    currentUsage: {
      windowStart: asStr(u.windowStart),
      inputTokens: asNum(u.inputTokens),
      outputTokens: asNum(u.outputTokens),
      cachedTokens: asNum(u.cachedTokens),
      totalTokens: asNum(u.totalTokens),
      usdMicros: asNum(u.usdMicros),
      requestCount: asNum(u.requestCount),
      updatedAt: asStr(u.updatedAt),
    },
    createdAt: asStr(o.createdAt),
    updatedAt: asStr(o.updatedAt),
  };
}

export function normalizeEvent(raw: unknown): GatewayEvent {
  const o = asObj(raw);
  return {
    eventId: asStr(o.eventId),
    occurredAt: asStr(o.occurredAt),
    traceId: asStr(o.traceId),
    spanId: asStr(o.spanId),
    actorId: asStr(o.actorId),
    authType: asStr(o.authType),
    keyId: asStr(o.keyId),
    role: asStr(o.role),
    method: asStr(o.method),
    path: asStr(o.path),
    model: asStr(o.model),
    mcpMethod: asStr(o.mcpMethod),
    mcpTool: asStr(o.mcpTool),
    policyId: asStr(o.policyId),
    outcome: normalizeOutcome(o.outcome),
    reason: asStr(o.reason),
    httpStatus: asNum(o.httpStatus),
    latencyMs: asNum(o.latencyMs),
    inputTokens: asNum(o.inputTokens),
    outputTokens: asNum(o.outputTokens),
    cachedTokens: asNum(o.cachedTokens),
    usdMicros: asNum(o.usdMicros),
    pricingStatus: normalizePricingStatus(o.pricingStatus),
    captureDataset: asStr(o.captureDataset),
    gatewayTokenId: asStr(o.gatewayTokenId),
  };
}

export function normalizeUsage(raw: unknown): GatewayUsage {
  const o = asObj(raw);
  const byModel: GatewayModelUsage[] = Array.isArray(o.byModel)
    ? o.byModel.map((item) => {
        const m = asObj(item);
        return {
          model: asStr(m.model),
          requestCount: asNum(m.requestCount),
          inputTokens: asNum(m.inputTokens),
          outputTokens: asNum(m.outputTokens),
          cachedTokens: asNum(m.cachedTokens),
          usdMicros: asNum(m.usdMicros),
          hasUnpriced: asBool(m.hasUnpriced),
        };
      })
    : [];
  const byKey: GatewayKeyUsage[] = Array.isArray(o.byKey)
    ? o.byKey.map((item) => {
        const k = asObj(item);
        return {
          keyId: asStr(k.keyId),
          requestCount: asNum(k.requestCount),
          totalTokens: asNum(k.totalTokens),
          usdMicros: asNum(k.usdMicros),
        };
      })
    : [];
  return {
    since: asStr(o.since),
    until: asStr(o.until),
    totalRequests: asNum(o.totalRequests),
    allowedRequests: asNum(o.allowedRequests),
    deniedRequests: asNum(o.deniedRequests),
    errorRequests: asNum(o.errorRequests),
    inputTokens: asNum(o.inputTokens),
    outputTokens: asNum(o.outputTokens),
    cachedTokens: asNum(o.cachedTokens),
    totalTokens: asNum(o.totalTokens),
    usdMicros: asNum(o.usdMicros),
    unpricedRequests: asNum(o.unpricedRequests),
    byModel,
    byKey,
  };
}

// Display helpers.

// gatewayName names the gateway a request came through: its token's name, the
// token id when that token is not in the list, or "local" for a gateway that
// uses no token.
export function gatewayName(tokenId: string, tokens: GatewayToken[]): string {
  if (!tokenId) return "local";
  return tokens.find((t) => t.tokenId === tokenId)?.name || tokenId;
}

// The plans that include gateway governance. The backend enforces this; here it
// only decides whether to offer the forms. An empty tier is an older backend that
// does not report one, so nothing is hidden there.
export function planIncludesGateway(tier: string): boolean {
  return tier === "" || ["pro", "scale", "team", "enterprise"].includes(tier);
}

// remoteGatewayConfig is the agentgateway v1.8.1 config for a gateway in the
// customer's own network. It has no includeRequestBody: the gateway reads the
// body itself and sends Jennah only the facts under jennah.request, so prompts do
// not leave that network. Nothing in it is secret: agentgateway fills in the
// $VARIABLES from its environment, and does not start when one is unset.
export function remoteGatewayConfig(controlPlaneEndpoint: string): string {
  const url = new URL(controlPlaneEndpoint || "http://jennah:8085");
  const tls = url.protocol === "https:";
  const host = `${url.hostname}:${url.port || (tls ? "443" : "80")}`;
  // Sign-in for one connection to Jennah, indented to sit under its host.
  const signIn = (pad: string) =>
    [
      "policies:",
      ...(tls ? ["  backendTLS: {}"] : []),
      "  requestHeaderModifier:",
      "    set:",
      '      x-jennah-gateway-secret: "$JENNAH_GATEWAY_TOKEN"',
    ]
      .map((l) => pad + l)
      .join("\n");
  return `frontendPolicies:
  http:
    # Longest request the gateway can check. A longer one is refused.
    maxBufferSize: 4194304
  tracing:
    host: ${host}
${signIn("    ")}
    protocol: grpc
    randomSampling: true
    attributes:
      x-jennah-org-id: "extauthz.org_id"
      x-jennah-actor-id: "extauthz.actor_id"
      x-jennah-auth-type: "extauthz.auth_type"
      x-jennah-key-id: "extauthz.key_id"
      x-jennah-role: "extauthz.role"
      x-jennah-policy-id: "extauthz.policy_id"
      x-jennah-model: "extauthz.model"
      x-jennah-mcp-tool: "extauthz.mcp_tool"
      x-jennah-capture-dataset: "extauthz.capture_dataset"
      x-jennah-capture-bodies: "extauthz.capture_bodies"

binds:
- port: 3000
  listeners:
  - routes:
    - name: llm
      matches:
      - path:
          pathPrefix: /v1/
      policies:
        # Give every route you add this same extAuthz block.
        extAuthz:
          host: ${host}
${signIn("          ")}
          protocol:
            grpc:
              context:
                jennah.request_source: metadata
              metadata:
                # Do not wrap this in default(...): it would hide a body the
                # gateway could not read, and the request would go unchecked.
                jennah.request: |
                  size(request.body) == 0 ? {"body": "empty"} :
                  type(json(request.body)) != map ? {"body": "other"} : {
                    "body": "object",
                    "model": has(json(request.body).model) ? json(request.body).model : "",
                    "jsonrpc": has(json(request.body).jsonrpc) ? json(request.body).jsonrpc : "",
                    "method": has(json(request.body).method) ? json(request.body).method : "",
                    "tool": has(json(request.body).params) && has(json(request.body).params.name) ? json(request.body).params.name : ""
                  }
          failureMode: deny
        backendAuth:
          key: "$OPENAI_API_KEY"
      backends:
      - ai:
          name: openai
          provider:
            openAI: {}
`;
}

export function formatUsdMicros(micros: number): string {
  if (micros === 0) return "$0.00";
  const usd = micros / 1_000_000;
  if (Math.abs(micros) < 10_000) {
    const rounded = Math.round(micros / 100) / 10_000;
    return `$${rounded.toFixed(4)}`;
  }
  return `$${usd.toFixed(2)}`;
}

export function formatTokenCount(tokens: number): string {
  if (tokens >= 1_000_000) return `${(tokens / 1_000_000).toFixed(2)}M`;
  if (tokens >= 10_000) return `${(tokens / 1_000).toFixed(1)}k`;
  return tokens.toLocaleString("en-US");
}

export function budgetPercent(used: number, max: number): number {
  if (max <= 0) return 0;
  const pct = Math.round((used / max) * 100);
  return Math.max(0, Math.min(100, pct));
}

export function budgetState(used: number, max: number): "ok" | "warn" | "exceeded" {
  if (max <= 0) return "ok";
  if (used >= max) return "exceeded";
  if (used / max >= 0.8) return "warn";
  return "ok";
}

export function parseCommaPatterns(raw: string): string[] {
  return raw
    .split(",")
    .map((s) => s.trim())
    .filter((s) => s.length > 0);
}

export function windowSinceIso(range: GatewayWindowRange, now: Date = new Date()): string {
  const hours = range === "30d" ? 30 * 24 : range === "7d" ? 7 * 24 : 24;
  return new Date(now.getTime() - hours * 3600 * 1000).toISOString();
}
