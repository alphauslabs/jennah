// Pure, framework-neutral domain types, wire normalizers, and display helpers
// for the LLM proxy governance console (GatewayService).

export type GatewayEffect = "allow" | "deny";
export type GatewayBudgetScope = "enterprise" | "api_key";
export type GatewayBudgetPeriod = "daily" | "monthly";
export type GatewayOutcome = "allow" | "deny" | "error";
export type GatewayPricingStatus = "priced" | "unpriced" | "na";
export type GatewayWindowRange = "24h" | "mtd" | "last_month" | "last_3m" | "all" | "custom";
export interface GatewayCustomRange {
  start: string; // inclusive UTC YYYY-MM-DD
  end: string;   // inclusive UTC YYYY-MM-DD
}
export interface GatewayRangeSelection {
  range: GatewayWindowRange;
  custom?: GatewayCustomRange;
}
export type GatewayTokenKind = "gateway" | "otlp";

// any: one approver decides. all: every approver must approve.
export type GatewayApprovalQuorum = "any" | "all";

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
  approvers: string[];
  approvalQuorum: GatewayApprovalQuorum;
  approvalTtlSeconds: number; // 0 when the policy names no approvers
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
  // Public OTLP/HTTP base URL for /v1/traces, /v1/logs, and /v1/metrics, or "" when unset.
  otlpHttpEndpoint: string;
  // The most active gateway tokens the plan allows (0 when no limit applies),
  // and how many the enterprise has.
  maxGatewayTokens: number;
  activeGatewayTokens: number;
  // The most active OTLP sink tokens the plan allows (0 when no limit applies),
  // and how many the enterprise has.
  maxOtlpTokens: number;
  activeOtlpTokens: number;
  // Monthly governed gateway event allowance (0 when unlimited or unmetered),
  // current UTC-month governed event count, and whether audit event storage is paused.
  monthlyGatewayEventsLimit: number;
  monthlyGatewayEventsUsed: number;
  auditStoragePaused: boolean;
  fromCache?: boolean;
  cachedAt?: string;
}

// A remote gateway's credential, as metadata. revokedAt and lastUsedAt are ""
// when unset.
export interface GatewayToken {
  tokenId: string;
  name: string;
  last4: string;
  kind: GatewayTokenKind;
  createdBy: string;
  createdAt: string;
  lastUsedAt: string;
  revokedAt: string;
  lastSeenVersion: string;
}

// Minimal API key metadata used to label callers in gateway traffic views.
export interface GatewayApiKeyRef {
  keyId: string;
  label: string;
  revokedAt: string;
}

export interface GatewayBudgetUsage {
  windowStart: string;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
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
  cacheWriteTokens: number;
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
  cacheWriteTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayKeyUsage {
  keyId: string;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayActorUsage {
  actorId: string;
  authType: string;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayTokenActorRef {
  actorId: string;
  authType: string;
}

export interface TopCallerRow {
  id: string;
  kind: "key" | "actor";
  keyId: string;
  actorId: string;
  authType: string;
  label: string;
  isOtlp: boolean;
  revoked: boolean;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayTokenUsage {
  gatewayTokenId: string;
  requestCount: number;
  allowedRequests: number;
  deniedRequests: number;
  errorRequests: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
  models: string[];
  mcpTools: string[];
  keyIds: string[];
  actors: GatewayTokenActorRef[];
}

export type GatewayUserUsageKind = "member" | "former_member" | "external_actor" | "unattributed_key";

export interface GatewayUserUsageSource {
  kind: "api_key" | "actor";
  keyId: string;
  keyLabel: string;
  keyRevoked: boolean;
  actorId: string;
  authType: string;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  hasUnpriced: boolean;
}

export interface GatewayUserUsage {
  userKey: string;
  userId: string;
  displayName: string;
  kind: GatewayUserUsageKind;
  requestCount: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  unpricedRequests: number;
  hasUnpriced: boolean;
  sources: GatewayUserUsageSource[];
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
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
  unpricedRequests: number;
  byModel: GatewayModelUsage[];
  byKey: GatewayKeyUsage[];
  byActor: GatewayActorUsage[];
  byUser: GatewayUserUsage[];
  byGateway: GatewayTokenUsage[];
  earliestMonth: string;
  fromCache?: boolean;
  cachedAt?: string;
}

// Rates are micro-USD per 1M tokens. cachedInputMicros and cacheWriteInputMicros
// are 0 when charged at the input rate.
export interface GatewayPriceRates {
  inputMicros: number;
  outputMicros: number;
  cachedInputMicros: number;
  cacheWriteInputMicros: number;
}

// longRates replace rates for a request with more than longAboveTokens input
// tokens. null when the price has no such step.
export interface GatewayPriceTerms {
  rates: GatewayPriceRates;
  longRates: GatewayPriceRates | null;
  longAboveTokens: number;
}

export interface GatewayPrice {
  pattern: string;
  terms: GatewayPriceTerms;
  updatedBy: string;
  updatedAt: string;
}

// before is null for an added price, after for a deleted one.
export interface GatewayPriceChange {
  changeId: string;
  pattern: string;
  before: GatewayPriceTerms | null;
  after: GatewayPriceTerms | null;
  changedBy: string;
  changedAt: string;
}

export type GatewayPriceSource = "none" | "enterprise" | "server" | "built_in";

// serverTerms is the server's price that the enterprise's own price replaces.
export interface GatewayPriceResolution {
  source: GatewayPriceSource;
  pattern: string;
  terms: GatewayPriceTerms | null;
  serverTerms: GatewayPriceTerms | null;
}

export interface GatewayPolicyList {
  policies: GatewayPolicy[];
  operatorPolicies: GatewayPolicy[];
  defaultEffect: GatewayEffect;
}

export interface GatewayEventPage {
  events: GatewayEvent[];
  nextPageToken: string;
  fromCache?: boolean;
  cachedAt?: string;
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

export function normalizeQuorum(v: unknown): GatewayApprovalQuorum {
  const s = asStr(v).toUpperCase();
  return s === "GATEWAY_APPROVAL_QUORUM_ALL" || s === "ALL" ? "all" : "any";
}

// approvalTermsToProto returns the approval fields of a policy write. Terms without
// approvers are refused by the server, so they are sent only together.
export function approvalTermsToProto(p: {
  requireApproval?: boolean;
  approvers?: string[];
  approvalQuorum?: GatewayApprovalQuorum;
  approvalTtlSeconds?: number;
}): Record<string, unknown> {
  if (!p.requireApproval || !p.approvers?.length) return {};
  return {
    approvers: p.approvers,
    approvalQuorum: p.approvalQuorum === "all" ? "GATEWAY_APPROVAL_QUORUM_ALL" : "GATEWAY_APPROVAL_QUORUM_ANY_ONE",
    approvalTtlSeconds: Math.max(0, Math.round(p.approvalTtlSeconds ?? 0)),
  };
}

// needsApprovers reports a policy that blocks the tool calls it holds, because it
// has nobody to ask.
export function needsApprovers(p: Pick<GatewayPolicy, "requireApproval" | "approvers" | "effect" | "mcpTools" | "models">): boolean {
  if (!p.requireApproval || p.approvers.length > 0 || p.effect === "deny") return false;
  return p.mcpTools.length > 0 || p.models.length === 0;
}

// formatHours writes a lifetime for the policy table and form: 259200 is "72".
export function formatHours(seconds: number): string {
  return String(Number((seconds / 3600).toFixed(4)));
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
    approvers: asStrList(o.approvers),
    approvalQuorum: normalizeQuorum(o.approvalQuorum),
    approvalTtlSeconds: asNum(o.approvalTtlSeconds),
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
    otlpHttpEndpoint: asStr(o.otlpHttpEndpoint),
    maxGatewayTokens: asNum(o.maxGatewayTokens),
    activeGatewayTokens: asNum(o.activeGatewayTokens),
    maxOtlpTokens: asNum(o.maxOtlpTokens),
    activeOtlpTokens: asNum(o.activeOtlpTokens),
    monthlyGatewayEventsLimit: asNum(o.monthlyGatewayEventsLimit),
    monthlyGatewayEventsUsed: asNum(o.monthlyGatewayEventsUsed),
    auditStoragePaused: asBool(o.auditStoragePaused),
    fromCache: asBool(o.fromCache),
    cachedAt: asStr(o.cachedAt),
  };
}

// gatewayStop reads WhoAmI's gateway stop date at now: "grace" while the
// gateway still runs, "stopped" once it has stopped, or null when no stop applies.
export function gatewayStop(stopsAt: string, now: number): { state: "grace" | "stopped"; at: string } | null {
  if (!stopsAt) return null;
  const t = Date.parse(stopsAt);
  if (Number.isNaN(t)) return null;
  return { state: t > now ? "grace" : "stopped", at: stopsAt };
}

export function normalizeTokenKind(v: unknown): GatewayTokenKind {
  if (v === 2) return "otlp";
  const s = asStr(v).trim().toUpperCase();
  if (s === "GATEWAY_TOKEN_KIND_OTLP" || s === "OTLP") return "otlp";
  return "gateway";
}

export function tokenKindToProtoEnum(kind: GatewayTokenKind): string {
  return kind === "otlp" ? "GATEWAY_TOKEN_KIND_OTLP" : "GATEWAY_TOKEN_KIND_GATEWAY";
}

export function normalizeToken(raw: unknown): GatewayToken {
  const o = asObj(raw);
  return {
    tokenId: asStr(o.tokenId),
    name: asStr(o.name),
    last4: asStr(o.last4),
    kind: normalizeTokenKind(o.kind),
    createdBy: asStr(o.createdBy),
    createdAt: asStr(o.createdAt),
    lastUsedAt: asStr(o.lastUsedAt),
    revokedAt: asStr(o.revokedAt),
    lastSeenVersion: asStr(o.lastSeenVersion),
  };
}

// formatGatewayVersion adds a leading "v" to semver-like release strings (such
// as "1.8.1") while leaving git SHAs and already-prefixed strings unchanged.
export function formatGatewayVersion(version: string): string {
  const v = version.trim();
  if (!v) return "";
  return /^\d+\.\d+/.test(v) ? `v${v}` : v;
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
      cacheWriteTokens: asNum(u.cacheWriteTokens),
      totalTokens: asNum(u.totalTokens),
      usdMicros: asNum(u.usdMicros),
      requestCount: asNum(u.requestCount),
      updatedAt: asStr(u.updatedAt),
    },
    createdAt: asStr(o.createdAt),
    updatedAt: asStr(o.updatedAt),
  };
}

function normalizeRates(raw: unknown): GatewayPriceRates {
  const o = asObj(raw);
  return {
    inputMicros: asNum(o.inputMicrosPerMillion),
    outputMicros: asNum(o.outputMicrosPerMillion),
    cachedInputMicros: asNum(o.cachedInputMicrosPerMillion),
    cacheWriteInputMicros: asNum(o.cacheWriteInputMicrosPerMillion),
  };
}

function normalizeTerms(raw: unknown): GatewayPriceTerms | null {
  if (!raw || typeof raw !== "object") return null;
  const o = asObj(raw);
  return {
    rates: normalizeRates(o.rates),
    longRates: o.longContextRates ? normalizeRates(o.longContextRates) : null,
    longAboveTokens: asNum(o.longContextAboveTokens),
  };
}

export function termsToProto(t: GatewayPriceTerms): Record<string, unknown> {
  const rates = (r: GatewayPriceRates) => ({
    inputMicrosPerMillion: String(r.inputMicros),
    outputMicrosPerMillion: String(r.outputMicros),
    cachedInputMicrosPerMillion: String(r.cachedInputMicros),
    cacheWriteInputMicrosPerMillion: String(r.cacheWriteInputMicros),
  });
  return {
    rates: rates(t.rates),
    ...(t.longRates ? { longContextRates: rates(t.longRates), longContextAboveTokens: String(t.longAboveTokens) } : {}),
  };
}

export function normalizePrice(raw: unknown): GatewayPrice {
  const o = asObj(raw);
  return {
    pattern: asStr(o.pattern),
    terms: normalizeTerms(o.terms ?? {})!,
    updatedBy: asStr(o.updatedBy),
    updatedAt: asStr(o.updatedAt),
  };
}

export function normalizePriceChange(raw: unknown): GatewayPriceChange {
  const o = asObj(raw);
  return {
    changeId: asStr(o.changeId),
    pattern: asStr(o.pattern),
    before: normalizeTerms(o.before),
    after: normalizeTerms(o.after),
    changedBy: asStr(o.changedBy),
    changedAt: asStr(o.changedAt),
  };
}

export function normalizePriceResolution(raw: unknown): GatewayPriceResolution {
  const o = asObj(raw);
  const sources: Record<string, GatewayPriceSource> = {
    GATEWAY_PRICE_SOURCE_ENTERPRISE: "enterprise",
    GATEWAY_PRICE_SOURCE_SERVER: "server",
    GATEWAY_PRICE_SOURCE_BUILT_IN: "built_in",
  };
  return {
    source: (asBool(o.priced) && sources[asStr(o.source)]) || "none",
    pattern: asStr(o.pattern),
    terms: normalizeTerms(o.terms),
    serverTerms: normalizeTerms(o.serverTerms),
  };
}

// isPriceTerms checks terms that came from a browser. Nothing is filled in: a
// missing rate must not become 0, which would make the model free.
export function isPriceTerms(v: unknown): v is GatewayPriceTerms {
  const count = (n: unknown) => typeof n === "number" && Number.isSafeInteger(n) && n >= 0;
  const rates = (r: unknown) => {
    const o = asObj(r);
    return count(o.inputMicros) && count(o.outputMicros) && count(o.cachedInputMicros) &&
      (o.cacheWriteInputMicros === undefined || count(o.cacheWriteInputMicros));
  };
  const o = asObj(v);
  return rates(o.rates) && count(o.longAboveTokens) && (o.longRates === null || rates(o.longRates));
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
    cacheWriteTokens: asNum(o.cacheWriteTokens),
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
          cacheWriteTokens: asNum(m.cacheWriteTokens),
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
          inputTokens: asNum(k.inputTokens),
          outputTokens: asNum(k.outputTokens),
          cachedTokens: asNum(k.cachedTokens),
          cacheWriteTokens: asNum(k.cacheWriteTokens),
          totalTokens: asNum(k.totalTokens),
          usdMicros: asNum(k.usdMicros),
          hasUnpriced: asBool(k.hasUnpriced),
        };
      })
    : [];
  const byActor: GatewayActorUsage[] = Array.isArray(o.byActor)
    ? o.byActor.map((item) => {
        const a = asObj(item);
        return {
          actorId: asStr(a.actorId),
          authType: asStr(a.authType),
          requestCount: asNum(a.requestCount),
          inputTokens: asNum(a.inputTokens),
          outputTokens: asNum(a.outputTokens),
          cachedTokens: asNum(a.cachedTokens),
          cacheWriteTokens: asNum(a.cacheWriteTokens),
          totalTokens: asNum(a.totalTokens),
          usdMicros: asNum(a.usdMicros),
          hasUnpriced: asBool(a.hasUnpriced),
        };
      })
    : [];
  const byGateway: GatewayTokenUsage[] = Array.isArray(o.byGateway)
    ? o.byGateway.map((item) => {
        const g = asObj(item);
        const actors: GatewayTokenActorRef[] = Array.isArray(g.actors)
          ? g.actors
              .map((ref) => {
                const r = asObj(ref);
                return { actorId: asStr(r.actorId), authType: asStr(r.authType) };
              })
              .filter((r) => Boolean(r.actorId))
          : [];
        return {
          gatewayTokenId: asStr(g.gatewayTokenId),
          requestCount: asNum(g.requestCount),
          allowedRequests: asNum(g.allowedRequests),
          deniedRequests: asNum(g.deniedRequests),
          errorRequests: asNum(g.errorRequests),
          inputTokens: asNum(g.inputTokens),
          outputTokens: asNum(g.outputTokens),
          cachedTokens: asNum(g.cachedTokens),
          cacheWriteTokens: asNum(g.cacheWriteTokens),
          totalTokens: asNum(g.totalTokens),
          usdMicros: asNum(g.usdMicros),
          hasUnpriced: asBool(g.hasUnpriced),
          models: asStrList(g.models),
          mcpTools: asStrList(g.mcpTools),
          keyIds: asStrList(g.keyIds),
          actors,
        };
      })
    : [];
  const byUser: GatewayUserUsage[] = Array.isArray(o.byUser)
    ? o.byUser.map((item) => {
        const u = asObj(item);
        const rawKind = asStr(u.kind);
        const kind: GatewayUserUsageKind =
          rawKind === "member" || rawKind === "former_member" || rawKind === "external_actor" || rawKind === "unattributed_key"
            ? rawKind
            : "external_actor";
        const sources: GatewayUserUsageSource[] = Array.isArray(u.sources)
          ? u.sources.map((srcRaw) => {
              const s = asObj(srcRaw);
              return {
                kind: asStr(s.kind) === "api_key" ? "api_key" : "actor",
                keyId: asStr(s.keyId),
                keyLabel: asStr(s.keyLabel),
                keyRevoked: asBool(s.keyRevoked),
                actorId: asStr(s.actorId),
                authType: asStr(s.authType),
                requestCount: asNum(s.requestCount),
                inputTokens: asNum(s.inputTokens),
                outputTokens: asNum(s.outputTokens),
                cachedTokens: asNum(s.cachedTokens),
                cacheWriteTokens: asNum(s.cacheWriteTokens),
                totalTokens: asNum(s.totalTokens),
                usdMicros: asNum(s.usdMicros),
                hasUnpriced: asBool(s.hasUnpriced),
              };
            })
          : [];
        return {
          userKey: asStr(u.userKey),
          userId: asStr(u.userId),
          displayName: asStr(u.displayName),
          kind,
          requestCount: asNum(u.requestCount),
          inputTokens: asNum(u.inputTokens),
          outputTokens: asNum(u.outputTokens),
          cachedTokens: asNum(u.cachedTokens),
          cacheWriteTokens: asNum(u.cacheWriteTokens),
          totalTokens: asNum(u.totalTokens),
          usdMicros: asNum(u.usdMicros),
          unpricedRequests: asNum(u.unpricedRequests),
          hasUnpriced: asBool(u.hasUnpriced),
          sources,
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
    cacheWriteTokens: asNum(o.cacheWriteTokens),
    totalTokens: asNum(o.totalTokens),
    usdMicros: asNum(o.usdMicros),
    unpricedRequests: asNum(o.unpricedRequests),
    byModel,
    byKey,
    byActor,
    byUser,
    byGateway,
    earliestMonth: asStr(o.earliestMonth),
    fromCache: asBool(o.fromCache),
    cachedAt: asStr(o.cachedAt),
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

// isPassiveOtlpEvent reports whether an audit event originated from a passive
// OTLP telemetry sink (either a kind="otlp" token or an otlp* authType).
export function isPassiveOtlpEvent(
  ev: Pick<GatewayEvent, "gatewayTokenId" | "authType">,
  tokens: readonly GatewayToken[],
): boolean {
  if (ev.gatewayTokenId) {
    const tok = tokens.find((t) => t.tokenId === ev.gatewayTokenId);
    if (tok?.kind === "otlp") return true;
  }
  return ev.authType.trim().toLowerCase().startsWith("otlp");
}

// eventTotalTokens returns total tokens for one audit event, adding cache-read
// and cache-write counts when the sender reports them separately from inputTokens
// (matching PricingTable.ComputeWithCacheWrite on the server).
export function eventTotalTokens(
  ev: Pick<GatewayEvent, "inputTokens" | "outputTokens" | "cachedTokens" | "cacheWriteTokens">,
): number {
  const input = Math.max(ev.inputTokens || 0, 0);
  const output = Math.max(ev.outputTokens || 0, 0);
  const cached = Math.max(ev.cachedTokens || 0, 0);
  const cacheWrite = Math.max(ev.cacheWriteTokens || 0, 0);
  if (cached + cacheWrite > input) {
    return input + output + cached + cacheWrite;
  }
  return input + output;
}

// callerLabel names the caller behind a gateway event: the API key label when
// available, a shortened keyId or actorId fallback, or "-" when neither is set.
export function callerLabel(
  ev: Pick<GatewayEvent, "keyId" | "actorId" | "authType">,
  keys: readonly GatewayApiKeyRef[],
): string {
  if (ev.keyId) {
    const label = keys.find((k) => k.keyId === ev.keyId)?.label;
    if (label) return label;
    return ev.keyId.length > 8 ? ev.keyId.slice(0, 8) : ev.keyId;
  }
  if (ev.actorId) {
    const short = ev.actorId.includes("@")
      ? ev.actorId
      : ev.actorId.length > 8
        ? ev.actorId.slice(0, 8)
        : ev.actorId;
    if (ev.authType && ev.authType !== "api_key") {
      return `${ev.authType}:${short}`;
    }
    return short;
  }
  return "-";
}

export interface ObservedCaller {
  value: string;
  keyId: string;
  actorId: string;
  authType: string;
}

export interface CallerFilterOption {
  value: string;
  label: string;
}

export interface CallerFilterGroups {
  observed: CallerFilterOption[];
  otherApiKeys: CallerFilterOption[];
}

export interface ParsedCallerFilter {
  keyId?: string;
  actorId?: string;
}

export function parseCallerFilterValue(raw: string): ParsedCallerFilter {
  const trimmed = raw.trim();
  if (!trimmed) return {};
  if (trimmed.startsWith("key:")) {
    const keyId = trimmed.slice("key:".length).trim();
    return keyId ? { keyId } : {};
  }
  if (trimmed.startsWith("actor:")) {
    const actorId = trimmed.slice("actor:".length).trim();
    return actorId ? { actorId } : {};
  }
  return { keyId: trimmed };
}

// mergeTopCallers merges disjoint API-key and non-API-key actor usage rows
// into one ranked list sorted by USD DESC, totalTokens DESC, and label ASC.
export function mergeTopCallers(
  byKey: readonly GatewayKeyUsage[],
  byActor: readonly GatewayActorUsage[],
  apiKeys: readonly GatewayApiKeyRef[],
): TopCallerRow[] {
  const rows: TopCallerRow[] = [];
  for (const k of byKey) {
    rows.push({
      id: `key:${k.keyId}`,
      kind: "key",
      keyId: k.keyId,
      actorId: "",
      authType: "api_key",
      label: callerLabel({ keyId: k.keyId, actorId: "", authType: "api_key" }, apiKeys),
      isOtlp: false,
      revoked: Boolean(apiKeys.find((a) => a.keyId === k.keyId)?.revokedAt),
      requestCount: k.requestCount,
      inputTokens: k.inputTokens,
      outputTokens: k.outputTokens,
      cachedTokens: k.cachedTokens,
      cacheWriteTokens: k.cacheWriteTokens,
      totalTokens: k.totalTokens,
      usdMicros: k.usdMicros,
      hasUnpriced: k.hasUnpriced,
    });
  }
  for (const a of byActor) {
    rows.push({
      id: `actor:${a.authType}:${a.actorId}`,
      kind: "actor",
      keyId: "",
      actorId: a.actorId,
      authType: a.authType,
      label: callerLabel({ keyId: "", actorId: a.actorId, authType: a.authType }, apiKeys),
      isOtlp: a.authType.trim().toLowerCase().startsWith("otlp"),
      revoked: false,
      requestCount: a.requestCount,
      inputTokens: a.inputTokens,
      outputTokens: a.outputTokens,
      cachedTokens: a.cachedTokens,
      cacheWriteTokens: a.cacheWriteTokens,
      totalTokens: a.totalTokens,
      usdMicros: a.usdMicros,
      hasUnpriced: a.hasUnpriced,
    });
  }
  rows.sort((a, b) => {
    if (a.usdMicros !== b.usdMicros) return b.usdMicros - a.usdMicros;
    if (a.totalTokens !== b.totalTokens) return b.totalTokens - a.totalTokens;
    return a.label.localeCompare(b.label) || a.id.localeCompare(b.id);
  });
  return rows;
}

export function mergeObservedCallers(
  prev: ReadonlyMap<string, ObservedCaller>,
  events: readonly Pick<GatewayEvent, "keyId" | "actorId" | "authType">[],
  byKey: readonly Pick<GatewayKeyUsage, "keyId">[] = [],
  byActor: readonly Pick<GatewayActorUsage, "actorId" | "authType">[] = [],
): Map<string, ObservedCaller> {
  let next: Map<string, ObservedCaller> | null = null;
  const ensure = () => {
    if (!next) next = new Map(prev);
    return next;
  };

  for (const ev of events) {
    if (ev.keyId) {
      const value = `key:${ev.keyId}`;
      if (!(next ?? prev).has(value)) {
        ensure().set(value, { value, keyId: ev.keyId, actorId: "", authType: "api_key" });
      }
    } else if (ev.actorId) {
      const value = `actor:${ev.actorId}`;
      const existing = (next ?? prev).get(value);
      if (!existing) {
        ensure().set(value, { value, keyId: "", actorId: ev.actorId, authType: ev.authType });
      } else if (!existing.authType && ev.authType) {
        ensure().set(value, { ...existing, authType: ev.authType });
      }
    }
  }

  for (const k of byKey) {
    if (!k.keyId) continue;
    const value = `key:${k.keyId}`;
    if (!(next ?? prev).has(value)) {
      ensure().set(value, { value, keyId: k.keyId, actorId: "", authType: "api_key" });
    }
  }

  for (const a of byActor) {
    if (!a.actorId) continue;
    const value = `actor:${a.actorId}`;
    const existing = (next ?? prev).get(value);
    if (!existing) {
      ensure().set(value, { value, keyId: "", actorId: a.actorId, authType: a.authType });
    } else if (!existing.authType && a.authType) {
      ensure().set(value, { ...existing, authType: a.authType });
    }
  }

  return next ?? (prev as Map<string, ObservedCaller>);
}

function compareCallerOptions(a: CallerFilterOption, b: CallerFilterOption): number {
  return a.label.localeCompare(b.label) || a.value.localeCompare(b.value);
}

export function buildCallerFilterOptions(
  observed: Iterable<ObservedCaller>,
  apiKeys: readonly GatewayApiKeyRef[],
): CallerFilterGroups {
  const keyMap = new Map<string, GatewayApiKeyRef>();
  for (const k of apiKeys) {
    if (k.keyId) keyMap.set(k.keyId, k);
  }

  const observedKeyIds = new Set<string>();
  const observedOptions: CallerFilterOption[] = [];
  for (const entry of observed) {
    if (entry.keyId) {
      observedKeyIds.add(entry.keyId);
      const ref = keyMap.get(entry.keyId);
      const base = callerLabel({ keyId: entry.keyId, actorId: "", authType: "api_key" }, apiKeys);
      observedOptions.push({
        value: entry.value,
        label: ref?.revokedAt ? `${base} (revoked)` : base,
      });
    } else if (entry.actorId) {
      observedOptions.push({
        value: entry.value,
        label: callerLabel({ keyId: "", actorId: entry.actorId, authType: entry.authType }, apiKeys),
      });
    }
  }

  const otherApiKeys: CallerFilterOption[] = [];
  for (const k of apiKeys) {
    if (!k.keyId || observedKeyIds.has(k.keyId)) continue;
    const base = k.label || (k.keyId.length > 8 ? k.keyId.slice(0, 8) : k.keyId);
    otherApiKeys.push({
      value: `key:${k.keyId}`,
      label: k.revokedAt ? `${base} (revoked)` : base,
    });
  }

  observedOptions.sort(compareCallerOptions);
  otherApiKeys.sort(compareCallerOptions);
  return { observed: observedOptions, otherApiKeys };
}

// The plans that include gateway governance. The backend enforces this; here it
// only decides whether to offer the forms. An empty tier is an older backend that
// does not report one, so nothing is hidden there.
export function planIncludesGateway(tier: string): boolean {
  return tier === "" || ["trial", "pro", "scale", "team", "enterprise"].includes(tier);
}

// The agentgateway image the config is tested with. The AWS Terraform module
// pins the same version.
export const AGENTGATEWAY_IMAGE = "cr.agentgateway.dev/agentgateway:v1.9.0";

// The Jennah release whose Terraform modules the console points to. Keep it in
// step with the ?ref= in the module READMEs.
export const GATEWAY_MODULES_REF = "v0.33.0";

// The Terraform modules that run agentgateway in a customer's cloud.
export const GATEWAY_MODULES = [
  {
    cloud: "AWS",
    path: "deploy/agentgateway/aws-ecs",
    runs: "ECS on Fargate behind an internal Application Load Balancer",
  },
  {
    cloud: "Google Cloud",
    path: "deploy/agentgateway/gcp-cloud-run",
    runs: "Cloud Run with internal ingress",
  },
  {
    cloud: "Azure",
    path: "deploy/agentgateway/azure-container-apps",
    runs: "Container Apps with an internal load balancer",
  },
] as const;

export function gatewayModuleURL(path: string): string {
  return `https://github.com/alphauslabs/jennah/tree/${GATEWAY_MODULES_REF}/${path}`;
}

export const GATEWAY_GUIDE_URL =
  "https://getjennah.alphaus.cloud/docs/gateway/#remote-gateways-in-your-own-network";

export const GATEWAY_PRICING_DOCS_URL =
  "https://getjennah.alphaus.cloud/docs/gateway/#model-prices";

export const GATEWAY_PRICING_DEFAULTS_URL =
  "https://github.com/alphauslabs/jennah/blob/main/pkg/gateway/pricing_defaults.json";

// remoteGatewayHost formats the control-plane endpoint as the host:port pair
// agentgateway connects to, plus whether it uses TLS.
export function remoteGatewayHost(controlPlaneEndpoint: string): { host: string; tls: boolean } {
  const url = new URL(controlPlaneEndpoint || "http://jennah:8085");
  const tls = url.protocol === "https:";
  return {
    host: `${url.hostname}:${url.port || (tls ? "443" : "80")}`,
    tls,
  };
}

// showRemoteGatewayGuide decides whether the Remote gateways tab opens with its
// setup card: while no active remote gateway token exists and the list loaded.
export function showRemoteGatewayGuide(
  tokens: readonly Pick<GatewayToken, "revokedAt">[],
  loadFailed: boolean,
): boolean {
  return !loadFailed && tokens.every((t) => Boolean(t.revokedAt));
}

// visibleGatewayTokens filters remote gateway tokens for the Remote gateways
// listing: active tokens only by default, or all tokens (including revoked)
// when showRevoked is true.
export function visibleGatewayTokens<T extends Pick<GatewayToken, "revokedAt">>(
  tokens: readonly T[],
  showRevoked: boolean,
): T[] {
  return showRevoked ? [...tokens] : tokens.filter((t) => !t.revokedAt);
}

export function formatUsdMicros(micros: number): string {
  if (micros === 0) return "$0.00";
  const sign = micros < 0 ? "-" : "";
  const absMicros = Math.abs(micros);
  if (absMicros < 10_000) {
    const rounded = Math.round(absMicros / 100) / 10_000;
    return `${sign}$${rounded.toFixed(4)}`;
  }
  const usd = absMicros / 1_000_000;
  return `${sign}$${usd.toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}`;
}

// formatRate prints a rate exactly, with at least two decimals.
export function formatRate(micros: number): string {
  const [whole, frac] = (micros / 1_000_000).toFixed(6).split(".");
  return `$${whole}.${frac.replace(/0+$/, "").padEnd(2, "0")}`;
}

// The price form, as typed. Every field but the first two may be blank.
export interface PriceForm {
  input: string;
  output: string;
  cached: string;
  cacheWrite: string;
  longAbove: string;
  longInput: string;
  longOutput: string;
  longCached: string;
  longCacheWrite: string;
}

export const emptyPriceForm: PriceForm = {
  input: "", output: "", cached: "", cacheWrite: "", longAbove: "", longInput: "", longOutput: "", longCached: "", longCacheWrite: "",
};

export function priceFormFrom(t: GatewayPriceTerms): PriceForm {
  const usd = (micros: number) => formatRate(micros).slice(1);
  const cached = (r: GatewayPriceRates) => (r.cachedInputMicros > 0 ? usd(r.cachedInputMicros) : "");
  const cacheWrite = (r: GatewayPriceRates) => (r.cacheWriteInputMicros > 0 ? usd(r.cacheWriteInputMicros) : "");
  const l = t.longRates;
  return {
    input: usd(t.rates.inputMicros),
    output: usd(t.rates.outputMicros),
    cached: cached(t.rates),
    cacheWrite: cacheWrite(t.rates),
    longAbove: l ? String(t.longAboveTokens) : "",
    longInput: l ? usd(l.inputMicros) : "",
    longOutput: l ? usd(l.outputMicros) : "",
    longCached: l ? cached(l) : "",
    longCacheWrite: l ? cacheWrite(l) : "",
  };
}

// parsePriceForm returns the terms to save, or what is wrong with the form.
export function parsePriceForm(f: PriceForm): { terms: GatewayPriceTerms } | { error: string } {
  let error = "";
  const fail = (message: string) => {
    error ||= message;
    return 0;
  };
  const rate = (label: string, raw: string) => {
    const usd = raw.trim() === "" ? NaN : Number(raw);
    if (Number.isNaN(usd)) return fail(`${label} is required. Enter 0 if it is free.`);
    if (usd < 0 || usd > 1000) return fail(`${label} must be between 0 and 1000 USD per 1M tokens.`);
    const micros = Math.round(usd * 1_000_000);
    if (micros === 0 && usd > 0) return fail(`${label} is below the smallest rate, 0.000001.`);
    return micros;
  };
  const rates = (prefix: string, input: string, output: string, cached: string, cacheWrite: string): GatewayPriceRates => {
    const label = (s: string) => (prefix ? `${prefix} ${s}` : s[0].toUpperCase() + s.slice(1));
    const inputMicros = rate(label("input"), input);
    const outputMicros = rate(label("output"), output);
    const cachedInputMicros = cached.trim() === "" ? 0 : rate(label("cached input"), cached);
    const cacheWriteInputMicros = cacheWrite.trim() === "" ? 0 : rate(label("cache write"), cacheWrite);
    // The platform reads a cache rate of 0 as the input rate, not as free.
    if (cached.trim() !== "" && cachedInputMicros === 0 && inputMicros !== 0) {
      fail(`${label("cached input")} cannot be 0. Leave it blank to charge the input rate.`);
    }
    if (cacheWrite.trim() !== "" && cacheWriteInputMicros === 0 && inputMicros !== 0) {
      fail(`${label("cache write")} cannot be 0. Leave it blank to charge the input rate.`);
    }
    return { inputMicros, outputMicros, cachedInputMicros, cacheWriteInputMicros };
  };

  const terms: GatewayPriceTerms = { rates: rates("", f.input, f.output, f.cached, f.cacheWrite), longRates: null, longAboveTokens: 0 };
  if ([f.longAbove, f.longInput, f.longOutput, f.longCached, f.longCacheWrite].some((s) => s.trim() !== "")) {
    terms.longAboveTokens = Number(f.longAbove);
    if (!Number.isSafeInteger(terms.longAboveTokens) || terms.longAboveTokens <= 0) {
      fail("Long-prompt rates need the number of input tokens they start above.");
    }
    terms.longRates = rates("Long-prompt", f.longInput, f.longOutput, f.longCached, f.longCacheWrite);
  }
  return error ? { error } : { terms };
}

export function formatTokenCount(tokens: number): string {
  if (tokens >= 1_000_000) {
    return `${(tokens / 1_000_000).toLocaleString("en-US", { minimumFractionDigits: 2, maximumFractionDigits: 2 })}M`;
  }
  if (tokens >= 10_000) {
    return `${(tokens / 1_000).toLocaleString("en-US", { minimumFractionDigits: 1, maximumFractionDigits: 1 })}k`;
  }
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

const UTC_DATE_RE = /^\d{4}-\d{2}-\d{2}$/;
const UTC_MONTH_RE = /^\d{4}-(0[1-9]|1[0-2])$/;

export function isValidUtcDate(raw: string): boolean {
  if (!UTC_DATE_RE.test(raw)) return false;
  const [y, m, d] = raw.split("-").map(Number);
  const dt = new Date(Date.UTC(y, m - 1, d));
  return dt.getUTCFullYear() === y && dt.getUTCMonth() === m - 1 && dt.getUTCDate() === d;
}

export function todayUtcDate(now: Date = new Date()): string {
  const y = now.getUTCFullYear();
  const m = String(now.getUTCMonth() + 1).padStart(2, "0");
  const d = String(now.getUTCDate()).padStart(2, "0");
  return `${y}-${m}-${d}`;
}

function nextUtcDay(dateStr: string): string {
  const [y, m, d] = dateStr.split("-").map(Number);
  return todayUtcDate(new Date(Date.UTC(y, m - 1, d + 1)));
}

export function defaultCustomRange(now: Date = new Date()): GatewayCustomRange {
  const end = todayUtcDate(now);
  const startDt = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() - 6));
  return { start: todayUtcDate(startDt), end };
}

export interface ResolvedGatewayWindow {
  allTime?: true;
  since?: string;
  until?: string;
}

export function resolveGatewayWindow(
  range: GatewayWindowRange,
  custom?: GatewayCustomRange,
  now: Date = new Date(),
): ResolvedGatewayWindow {
  if (range === "all") return { allTime: true };
  if (range === "mtd") {
    return { since: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1)).toISOString() };
  }
  if (range === "last_month") {
    const start = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - 1, 1));
    const end = new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1));
    return { since: start.toISOString(), until: end.toISOString() };
  }
  if (range === "last_3m") {
    return { since: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth() - 2, 1)).toISOString() };
  }
  if (range === "24h") {
    const flooredMs = Math.floor(now.getTime() / 60_000) * 60_000;
    return { since: new Date(flooredMs - 24 * 3600 * 1000).toISOString() };
  }
  if (range === "custom" && custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end) && custom.start <= custom.end) {
    const since = `${custom.start}T00:00:00.000Z`;
    if (custom.end === todayUtcDate(now)) {
      return { since };
    }
    return { since, until: `${nextUtcDay(custom.end)}T00:00:00.000Z` };
  }
  return { since: new Date(Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1)).toISOString() };
}

export function windowSinceIso(range: Exclude<GatewayWindowRange, "all">, now: Date = new Date(), custom?: GatewayCustomRange): string {
  return resolveGatewayWindow(range, custom, now).since ?? new Date(Math.floor(now.getTime() / 60_000) * 60_000 - 24 * 3600 * 1000).toISOString();
}

export function isRangeWithinRetention(
  range: GatewayWindowRange,
  custom: GatewayCustomRange | undefined,
  eventRetentionDays: number,
  now: Date = new Date(),
): boolean {
  if (range === "all") return false;
  const resolved = resolveGatewayWindow(range, custom, now);
  if (!resolved.since) return false;
  const retDays = eventRetentionDays > 0 ? eventRetentionDays : 90;
  const cutoffMs = now.getTime() - retDays * 24 * 3600 * 1000;
  return new Date(resolved.since).getTime() >= cutoffMs;
}

// Cookie helpers for persisting the Agent Gateway Overview auto-refresh toggle.
export const GATEWAY_AUTO_REFRESH_COOKIE_NAME = "jennah_gateway_auto_refresh";
export const GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE = 60 * 60 * 24 * 365;

export function parseGatewayAutoRefresh(value: string | undefined): boolean {
  return value === "1";
}

export function serializeGatewayAutoRefreshCookie(enabled: boolean, secure = false): string {
  const flag = enabled ? "1" : "0";
  return `${GATEWAY_AUTO_REFRESH_COOKIE_NAME}=${flag}; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}

export const GATEWAY_RANGE_COOKIE_NAME = "jennah_gateway_range";

export function parseGatewayRangeCookie(value: string | undefined): GatewayRangeSelection {
  if (!value) return { range: "mtd" };
  const raw = decodeURIComponent(value).trim();
  switch (raw) {
    case "24h":
    case "mtd":
    case "last_month":
    case "last_3m":
    case "all":
      return { range: raw };
    // Migrate legacy rolling-window cookies gracefully.
    case "30d":
      return { range: "mtd" };
    case "90d":
      return { range: "last_3m" };
    case "7d":
      return { range: "24h" };
  }
  if (raw.startsWith("custom:")) {
    const parts = raw.split(":");
    if (parts.length === 3 && isValidUtcDate(parts[1]) && isValidUtcDate(parts[2]) && parts[1] <= parts[2]) {
      return { range: "custom", custom: { start: parts[1], end: parts[2] } };
    }
  }
  return { range: "mtd" };
}

export function parseGatewayRange(value: string | undefined): GatewayWindowRange {
  return parseGatewayRangeCookie(value).range;
}

export function serializeGatewayRangeCookie(
  range: GatewayWindowRange,
  secure = false,
  custom?: GatewayCustomRange,
): string {
  let encoded = range;
  if (range === "custom" && custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end) && custom.start <= custom.end) {
    encoded = `custom:${custom.start}:${custom.end}` as GatewayWindowRange;
  } else if (range === "custom") {
    encoded = "mtd";
  }
  return `${GATEWAY_RANGE_COOKIE_NAME}=${encodeURIComponent(encoded)}; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}

export const GATEWAY_SERIES_GRANULARITY_COOKIE_NAME = "jennah_gateway_series_granularity";

export function parseGatewaySeriesGranularity(value: string | undefined): GatewayUsageGranularity {
  return value === "monthly" ? "monthly" : "daily";
}

export function serializeGatewaySeriesGranularityCookie(
  granularity: GatewayUsageGranularity,
  secure = false,
): string {
  return `${GATEWAY_SERIES_GRANULARITY_COOKIE_NAME}=${granularity}; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}

export const GATEWAY_SERIES_METRIC_COOKIE_NAME = "jennah_gateway_series_metric";

export function parseGatewaySeriesMetric(value: string | undefined): GatewayUsageMetric {
  switch (value) {
    case "usd":
    case "tokens":
    case "requests":
      return value;
    default:
      return "usd";
  }
}

export function serializeGatewaySeriesMetricCookie(
  metric: GatewayUsageMetric,
  secure = false,
): string {
  return `${GATEWAY_SERIES_METRIC_COOKIE_NAME}=${metric}; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax${secure ? "; Secure" : ""}`;
}

export function gatewayWindowLabel(range: GatewayWindowRange, custom?: GatewayCustomRange): string {
  switch (range) {
    case "24h":
      return "24h";
    case "mtd":
      return "MTD";
    case "last_month":
      return "Last month";
    case "last_3m":
      return "Last 3 months";
    case "all":
      return "All";
    case "custom":
      return custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end)
        ? `${custom.start} to ${custom.end} UTC`
        : "Custom";
  }
}

export function gatewayWindowHeadingLabel(range: GatewayWindowRange, custom?: GatewayCustomRange): string {
  switch (range) {
    case "24h":
      return "24h";
    case "mtd":
      return "MTD";
    case "last_month":
      return "last month";
    case "last_3m":
      return "last 3 months";
    case "all":
      return "all time";
    case "custom":
      return custom && isValidUtcDate(custom.start) && isValidUtcDate(custom.end)
        ? `${custom.start} to ${custom.end} UTC`
        : "custom range";
  }
}

export function gatewayUsageQueryString(
  range: GatewayWindowRange,
  custom?: GatewayCustomRange,
  now: Date = new Date(),
): string {
  const w = resolveGatewayWindow(range, custom, now);
  if (w.allTime) return "allTime=true";
  const parts: string[] = [];
  if (w.since) parts.push(`since=${encodeURIComponent(w.since)}`);
  if (w.until) parts.push(`until=${encodeURIComponent(w.until)}`);
  return parts.join("&");
}

export function gatewayUsageMonthQueryString(month: string): string {
  return `month=${encodeURIComponent(month)}`;
}

// --- per-user roll-up helpers (add-gateway-user-usage-rollups) ---------------

// formatCsvValue applies RFC 4180 quoting and neutralizes leading spreadsheet
// formula characters (=, +, -, @, tab, CR).
export function formatCsvValue(val: string | number | boolean): string {
  let s = String(val);
  if (typeof val === "string" && s.length > 0 && /^[=+\-@\t\r]/.test(s)) {
    s = `'${s}`;
  }
  if (/[",\r\n]/.test(s)) {
    return `"${s.replace(/"/g, '""')}"`;
  }
  return s;
}

export function buildUserUsageCsv(rows: readonly GatewayUserUsage[], totalUsdMicros: number): string {
  const header = [
    "user",
    "kind",
    "user_id",
    "sources",
    "requests",
    "input_tokens",
    "output_tokens",
    "cached_tokens",
    "cache_write_tokens",
    "total_tokens",
    "usd",
    "spend_pct",
    "unpriced_requests",
  ].join(",");
  const lines = rows.map((r) => {
    const pct = totalUsdMicros > 0 ? ((r.usdMicros / totalUsdMicros) * 100).toFixed(2) : "0.00";
    return [
      formatCsvValue(r.displayName),
      formatCsvValue(r.kind),
      formatCsvValue(r.userId),
      formatCsvValue(r.sources.length),
      formatCsvValue(r.requestCount),
      formatCsvValue(r.inputTokens),
      formatCsvValue(r.outputTokens),
      formatCsvValue(r.cachedTokens),
      formatCsvValue(r.cacheWriteTokens),
      formatCsvValue(r.totalTokens),
      formatCsvValue((r.usdMicros / 1_000_000).toFixed(6)),
      formatCsvValue(pct),
      formatCsvValue(r.unpricedRequests),
    ].join(",");
  });
  return [header, ...lines].join("\r\n");
}

// monthOptionsFromEarliest returns descending UTC "YYYY-MM" strings from the
// current UTC month back to earliestMonth (or the last 12 UTC months when
// earliestMonth is empty or invalid).
export function monthOptionsFromEarliest(earliestMonth: string, now: Date = new Date()): string[] {
  const curY = now.getUTCFullYear();
  const curM = now.getUTCMonth(); // 0-indexed
  let startY = curY;
  let startM = curM - 11;
  while (startM < 0) {
    startY -= 1;
    startM += 12;
  }
  const em = earliestMonth.trim();
  if (UTC_MONTH_RE.test(em)) {
    const [ey, emon] = em.split("-").map(Number);
    if (ey < curY || (ey === curY && emon - 1 <= curM)) {
      startY = ey;
      startM = emon - 1;
    }
  }
  const out: string[] = [];
  let y = curY;
  let m = curM;
  while (y > startY || (y === startY && m >= startM)) {
    out.push(`${y}-${String(m + 1).padStart(2, "0")}`);
    m -= 1;
    if (m < 0) {
      y -= 1;
      m = 11;
    }
    if (out.length >= 120) break;
  }
  return out;
}

// fallbackUsersFromCallers produces GatewayUserUsage rows from byKey and byActor
// when communicating with an older N-1 server that omits byUser.
export function fallbackUsersFromCallers(
  byKey: readonly GatewayKeyUsage[],
  byActor: readonly GatewayActorUsage[],
  apiKeys: readonly GatewayApiKeyRef[],
): GatewayUserUsage[] {
  const rows: GatewayUserUsage[] = [];
  for (const k of byKey) {
    const meta = apiKeys.find((a) => a.keyId === k.keyId);
    const label = meta?.label || (k.keyId.length > 12 ? `${k.keyId.slice(0, 8)}...` : k.keyId);
    rows.push({
      userKey: `key:${k.keyId}`,
      userId: "",
      displayName: label,
      kind: "unattributed_key",
      requestCount: k.requestCount,
      inputTokens: k.inputTokens,
      outputTokens: k.outputTokens,
      cachedTokens: k.cachedTokens,
      cacheWriteTokens: k.cacheWriteTokens,
      totalTokens: k.totalTokens,
      usdMicros: k.usdMicros,
      unpricedRequests: 0,
      hasUnpriced: k.hasUnpriced,
      sources: [{
        kind: "api_key",
        keyId: k.keyId,
        keyLabel: meta?.label ?? "",
        keyRevoked: Boolean(meta?.revokedAt),
        actorId: "",
        authType: "",
        requestCount: k.requestCount,
        inputTokens: k.inputTokens,
        outputTokens: k.outputTokens,
        cachedTokens: k.cachedTokens,
        cacheWriteTokens: k.cacheWriteTokens,
        totalTokens: k.totalTokens,
        usdMicros: k.usdMicros,
        hasUnpriced: k.hasUnpriced,
      }],
    });
  }
  const actorGroups = new Map<string, GatewayUserUsage>();
  for (const a of byActor) {
    const norm = a.actorId.trim().toLowerCase();
    const userKey = `actor:${norm}`;
    let u = actorGroups.get(userKey);
    if (!u) {
      u = {
        userKey,
        userId: "",
        displayName: a.actorId,
        kind: "external_actor",
        requestCount: 0,
        inputTokens: 0,
        outputTokens: 0,
        cachedTokens: 0,
        cacheWriteTokens: 0,
        totalTokens: 0,
        usdMicros: 0,
        unpricedRequests: 0,
        hasUnpriced: false,
        sources: [],
      };
      actorGroups.set(userKey, u);
    }
    u.requestCount += a.requestCount;
    u.inputTokens += a.inputTokens;
    u.outputTokens += a.outputTokens;
    u.cachedTokens += a.cachedTokens;
    u.cacheWriteTokens += a.cacheWriteTokens;
    u.totalTokens += a.totalTokens;
    u.usdMicros += a.usdMicros;
    if (a.hasUnpriced) u.hasUnpriced = true;
    u.sources.push({
      kind: "actor",
      keyId: "",
      keyLabel: "",
      keyRevoked: false,
      actorId: a.actorId,
      authType: a.authType,
      requestCount: a.requestCount,
      inputTokens: a.inputTokens,
      outputTokens: a.outputTokens,
      cachedTokens: a.cachedTokens,
      cacheWriteTokens: a.cacheWriteTokens,
      totalTokens: a.totalTokens,
      usdMicros: a.usdMicros,
      hasUnpriced: a.hasUnpriced,
    });
  }
  rows.push(...actorGroups.values());
  rows.sort((a, b) => {
    if (a.usdMicros !== b.usdMicros) return b.usdMicros - a.usdMicros;
    if (a.totalTokens !== b.totalTokens) return b.totalTokens - a.totalTokens;
    return a.displayName.localeCompare(b.displayName);
  });
  return rows;
}

export interface UserSourceBreakdown {
  activeApiKeys: GatewayUserUsageSource[];
  actors: GatewayUserUsageSource[];
  revokedApiKeys: GatewayUserUsageSource[];
  actorsUsdMicros: number;
  revokedUsdMicros: number;
  ordered: GatewayUserUsageSource[];
}

export function userSourceDisplayLabel(s: GatewayUserUsageSource): string {
  if (s.kind === "api_key") {
    const label = s.keyLabel.trim();
    if (label) return label;
    return s.keyId.length > 12 ? `${s.keyId.slice(0, 8)}...` : s.keyId;
  }
  return s.actorId;
}

export function partitionUserSources(sources: readonly GatewayUserUsageSource[]): UserSourceBreakdown {
  const activeApiKeys: GatewayUserUsageSource[] = [];
  const actors: GatewayUserUsageSource[] = [];
  const revokedApiKeys: GatewayUserUsageSource[] = [];
  let actorsUsdMicros = 0;
  let revokedUsdMicros = 0;

  for (const s of sources) {
    if (s.kind === "api_key") {
      if (s.keyRevoked) {
        revokedApiKeys.push(s);
        revokedUsdMicros += s.usdMicros;
      } else {
        activeApiKeys.push(s);
      }
    } else {
      actors.push(s);
      actorsUsdMicros += s.usdMicros;
    }
  }

  return {
    activeApiKeys,
    actors,
    revokedApiKeys,
    actorsUsdMicros,
    revokedUsdMicros,
    ordered: [...activeApiKeys, ...actors, ...revokedApiKeys],
  };
}

export function topCallerBadge(row: Pick<GatewayUserUsage, "kind" | "sources">): string | null {
  const { activeApiKeys, revokedApiKeys } = partitionUserSources(row.sources);

  if (row.kind === "unattributed_key") {
    if (activeApiKeys.length === 0 && revokedApiKeys.length > 0) return "revoked";
    return "API key";
  }

  if (activeApiKeys.length > 0) {
    if (activeApiKeys.length === 1 && row.sources.length === 1) {
      return `via ${userSourceDisplayLabel(activeApiKeys[0])}`;
    }
    return `${activeApiKeys.length.toLocaleString("en-US")} active key${activeApiKeys.length === 1 ? "" : "s"}`;
  }

  if (row.sources.length > 1) {
    return `${row.sources.length.toLocaleString("en-US")} sources`;
  }
  if (
    row.sources.length === 1 &&
    row.sources[0].kind === "actor" &&
    row.sources[0].authType.toLowerCase().startsWith("otlp")
  ) {
    return "OTLP";
  }
  if (row.sources.length === 1 && row.sources[0].kind === "api_key" && row.sources[0].keyRevoked) {
    return "revoked";
  }
  return null;
}

// showGetStarted decides whether the gateway overview opens with its setup
// steps: while no request has reached the gateway in the retention window. A
// filtered list that is empty says nothing about that, so it never shows then.
export function showGetStarted(events: readonly unknown[], filtered: boolean): boolean {
  return !filtered && events.length === 0;
}

// --- daily & monthly usage series (add-gateway-usage-series) -----------------

export type GatewayUsageGranularity = "daily" | "monthly";
export type GatewayUsageMetric = "usd" | "tokens" | "requests";

export interface GatewayUsageBucket {
  bucketStart: string;
  totalRequests: number;
  allowedRequests: number;
  deniedRequests: number;
  errorRequests: number;
  unpricedRequests: number;
  inputTokens: number;
  outputTokens: number;
  cachedTokens: number;
  cacheWriteTokens: number;
  totalTokens: number;
  usdMicros: number;
}

export interface GatewayUsageSeries {
  granularity: GatewayUsageGranularity;
  since: string;
  until: string;
  buckets: GatewayUsageBucket[];
  fromCache?: boolean;
  cachedAt?: string;
}

export function normalizeUsageGranularity(v: unknown): GatewayUsageGranularity {
  const s = asStr(v).toUpperCase();
  if (s === "GATEWAY_USAGE_GRANULARITY_MONTHLY" || s === "MONTHLY") return "monthly";
  return "daily";
}

export function normalizeUsageBucket(raw: unknown): GatewayUsageBucket {
  const o = asObj(raw);
  return {
    bucketStart: asStr(o.bucketStart),
    totalRequests: asNum(o.totalRequests),
    allowedRequests: asNum(o.allowedRequests),
    deniedRequests: asNum(o.deniedRequests),
    errorRequests: asNum(o.errorRequests),
    unpricedRequests: asNum(o.unpricedRequests),
    inputTokens: asNum(o.inputTokens),
    outputTokens: asNum(o.outputTokens),
    cachedTokens: asNum(o.cachedTokens),
    cacheWriteTokens: asNum(o.cacheWriteTokens),
    totalTokens: asNum(o.totalTokens),
    usdMicros: asNum(o.usdMicros),
  };
}

export function normalizeUsageSeries(raw: unknown): GatewayUsageSeries {
  const o = asObj(raw);
  const buckets = Array.isArray(o.buckets) ? o.buckets.map(normalizeUsageBucket) : [];
  return {
    granularity: normalizeUsageGranularity(o.granularity),
    since: asStr(o.since),
    until: asStr(o.until),
    buckets,
    fromCache: asBool(o.fromCache),
    cachedAt: asStr(o.cachedAt),
  };
}

export function usageSeriesBucketValue(b: GatewayUsageBucket, metric: GatewayUsageMetric): number {
  if (metric === "usd") return b.usdMicros;
  if (metric === "tokens") return b.totalTokens;
  return b.allowedRequests + b.deniedRequests + b.errorRequests || b.totalRequests;
}

export function formatUsageAxisTick(value: number, metric: GatewayUsageMetric): string {
  if (value <= 0) return metric === "usd" ? "$0" : "0";
  if (metric === "usd") {
    const dollars = value / 1_000_000;
    if (dollars >= 100) return `$${Math.round(dollars).toLocaleString("en-US")}`;
    if (dollars >= 1) return `$${dollars.toFixed(dollars >= 10 ? 1 : 2)}`;
    return `$${dollars.toFixed(dollars >= 0.01 ? 2 : 4)}`;
  }
  return formatTokenCount(Math.round(value));
}

const UTC_MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

export function formatUsageBucketLabel(bucketStart: string, granularity: GatewayUsageGranularity): string {
  const d = new Date(bucketStart);
  if (Number.isNaN(d.getTime())) return bucketStart;
  const mon = UTC_MONTHS[d.getUTCMonth()] ?? "";
  if (granularity === "monthly") {
    return `${mon} '${String(d.getUTCFullYear()).slice(-2)}`;
  }
  return `${mon} ${d.getUTCDate()}`;
}

export function formatUsageBucketTooltipHeading(
  bucketStart: string,
  granularity: GatewayUsageGranularity,
  isCurrent: boolean,
): string {
  const d = new Date(bucketStart);
  if (Number.isNaN(d.getTime())) return bucketStart;
  const y = d.getUTCFullYear();
  const m = String(d.getUTCMonth() + 1).padStart(2, "0");
  const base = granularity === "monthly"
    ? `${y}-${m} UTC`
    : `${y}-${m}-${String(d.getUTCDate()).padStart(2, "0")} UTC`;
  return isCurrent ? `${base} (in progress)` : base;
}

export interface UsageChartBarLayout {
  bucket: GatewayUsageBucket;
  label: string;
  heading: string;
  value: number;
  heightRatio: number;
  allowedRatio: number;
  deniedRatio: number;
  errorRatio: number;
  isCurrent: boolean;
}

export interface UsageChartLayout {
  maxValue: number;
  ticks: number[];
  bars: UsageChartBarLayout[];
}

function niceAxisMax(rawMax: number): number {
  if (rawMax <= 0) return 0;
  const exp = Math.pow(10, Math.floor(Math.log10(rawMax)));
  const frac = rawMax / exp;
  const nice = frac <= 1 ? 1 : frac <= 2 ? 2 : frac <= 5 ? 5 : 10;
  return nice * exp;
}

export function computeUsageChartLayout(
  series: GatewayUsageSeries,
  metric: GatewayUsageMetric,
  now: Date = new Date(),
): UsageChartLayout {
  const rawMax = series.buckets.reduce((m, b) => Math.max(m, usageSeriesBucketValue(b, metric)), 0);
  const maxValue = niceAxisMax(rawMax);
  const ticks = maxValue > 0 ? [0, maxValue / 2, maxValue] : [0];

  const curDayStart = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate());
  const curMonthStart = Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), 1);

  const bars: UsageChartBarLayout[] = series.buckets.map((bucket) => {
    const t = new Date(bucket.bucketStart).getTime();
    const isCurrent = !Number.isNaN(t) && (
      series.granularity === "monthly" ? t === curMonthStart : t === curDayStart
    );
    const value = usageSeriesBucketValue(bucket, metric);
    const heightRatio = maxValue > 0 ? Math.max(0, Math.min(1, value / maxValue)) : 0;
    return {
      bucket,
      label: formatUsageBucketLabel(bucket.bucketStart, series.granularity),
      heading: formatUsageBucketTooltipHeading(bucket.bucketStart, series.granularity, isCurrent),
      value,
      heightRatio,
      allowedRatio: maxValue > 0 ? bucket.allowedRequests / maxValue : 0,
      deniedRatio: maxValue > 0 ? bucket.deniedRequests / maxValue : 0,
      errorRatio: maxValue > 0 ? bucket.errorRequests / maxValue : 0,
      isCurrent,
    };
  });
  return { maxValue, ticks, bars };
}

// showUsageAxisLabel spaces x-axis ticks uniformly from the newest bucket
// (count - 1) backwards so the current date/month is always labeled and
// never collides with the previous stride tick.
export function showUsageAxisLabel(idx: number, count: number, labelEvery: number): boolean {
  if (count <= 0 || idx < 0 || idx >= count) return false;
  const step = Math.max(1, Math.floor(labelEvery));
  return (count - 1 - idx) % step === 0;
}

// clampPopoverLeft computes the CSS `left` offset (relative to the trigger
// wrapper's left edge) for a dropdown popover that prefers right-alignment with
// its trigger while staying clamped within [margin, viewportWidth - margin].
export function clampPopoverLeft(
  triggerLeft: number,
  triggerRight: number,
  popoverWidth: number,
  viewportWidth: number,
  margin = 16,
): number {
  const effectiveWidth = Math.min(Math.max(popoverWidth, 0), Math.max(0, viewportWidth - 2 * margin));
  const preferredViewportLeft = triggerRight - effectiveWidth;
  const maxViewportLeft = Math.max(margin, viewportWidth - margin - effectiveWidth);
  const clampedViewportLeft = Math.min(Math.max(preferredViewportLeft, margin), maxViewportLeft);
  return Math.round(clampedViewportLeft - triggerLeft);
}
