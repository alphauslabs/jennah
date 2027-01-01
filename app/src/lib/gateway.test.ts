import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fromJson } from "@bufbuild/protobuf";
import { GetGatewayUsageRequestSchema, ListGatewayEventsRequestSchema } from "jennah-sdk-ts/gen/jennah/gateway/v1/gateway_pb";
import {
  approvalTermsToProto,
  emptyPriceForm,
  formatGatewayVersion,
  formatHours,
  needsApprovers,
  normalizePolicy,
  formatRate,
  isPriceTerms,
  normalizePrice,
  normalizePriceChange,
  normalizePriceResolution,
  parsePriceForm,
  priceFormFrom,
  termsToProto,
  budgetPercent,
  budgetState,
  buildCallerFilterOptions,
  buildUserUsageCsv,
  callerLabel,
  clampPopoverLeft,
  defaultCustomRange,
  eventTotalTokens,
  fallbackUsersFromCallers,
  formatCsvValue,
  formatTokenCount,
  formatUsdMicros,
  gatewayName,
  gatewayUsageMonthQueryString,
  isPassiveOtlpEvent,
  isRangeWithinRetention,
  isValidUtcDate,
  monthOptionsFromEarliest,
  resolveGatewayWindow,
  mergeObservedCallers,
  mergeTopCallers,
  normalizeBudget,
  normalizeEvent,
  normalizeStatus,
  normalizeToken,
  normalizeTokenKind,
  normalizeUsage,
  parseCallerFilterValue,
  parseCommaPatterns,
  partitionUserSources,
  planIncludesGateway,
  remoteGatewayHost,
  topCallerBadge,
  userSourceDisplayLabel,
  GATEWAY_GUIDE_URL,
  GATEWAY_PRICING_DEFAULTS_URL,
  GATEWAY_PRICING_DOCS_URL,
  AGENTGATEWAY_IMAGE,
  GATEWAY_MODULES,
  GATEWAY_MODULES_REF,
  gatewayModuleURL,
  gatewayStop,
  showGetStarted,
  showRemoteGatewayGuide,
  visibleGatewayTokens,
  gatewayUsageQueryString,
  gatewayWindowHeadingLabel,
  gatewayWindowLabel,
  GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE,
  GATEWAY_AUTO_REFRESH_COOKIE_NAME,
  GATEWAY_RANGE_COOKIE_NAME,
  GATEWAY_SERIES_GRANULARITY_COOKIE_NAME,
  GATEWAY_SERIES_METRIC_COOKIE_NAME,
  parseGatewayAutoRefresh,
  parseGatewayRange,
  parseGatewayRangeCookie,
  parseGatewaySeriesGranularity,
  parseGatewaySeriesMetric,
  serializeGatewayAutoRefreshCookie,
  serializeGatewayRangeCookie,
  serializeGatewaySeriesGranularityCookie,
  serializeGatewaySeriesMetricCookie,
  todayUtcDate,
  windowSinceIso,
  computeUsageChartLayout,
  formatUsageAxisTick,
  formatUsageBucketLabel,
  formatUsageBucketTooltipHeading,
  normalizeUsageSeries,
  showUsageAxisLabel,
  usageSeriesBucketValue,
} from "./gateway";

test("formatUsdMicros formats zero, sub-cent, and dollar amounts cleanly", () => {
  assert.equal(formatUsdMicros(0), "$0.00");
  assert.equal(formatUsdMicros(450), "$0.0005");
  assert.equal(formatUsdMicros(12_500_000), "$12.50");
  assert.equal(formatUsdMicros(1_234_560_000), "$1,234.56");
  assert.equal(formatUsdMicros(15_000_000_000), "$15,000.00");
  assert.equal(formatUsdMicros(-1_500_000_000), "-$1,500.00");
});

test("formatTokenCount abbreviates large counts and formats small counts", () => {
  assert.equal(formatTokenCount(1500), "1,500");
  assert.equal(formatTokenCount(25_400), "25.4k");
  assert.equal(formatTokenCount(1_250_000), "1.25M");
  assert.equal(formatTokenCount(1_500_000_000), "1,500.00M");
});

test("budgetPercent and budgetState classify normal, warning, and exceeded caps", () => {
  assert.equal(budgetPercent(50, 100), 50);
  assert.equal(budgetPercent(150, 100), 100);
  assert.equal(budgetState(50, 100), "ok");
  assert.equal(budgetState(80, 100), "warn");
  assert.equal(budgetState(100, 100), "exceeded");
});

test("normalizers convert protojson int64 strings and enums cleanly", () => {
  const st = normalizeStatus({
    enabled: true,
    otlpEnabled: true,
    defaultEffect: "GATEWAY_EFFECT_DENY",
    maxRequestsPerMinute: 120,
    operatorPolicyCount: 1,
  });
  assert.equal(st.enabled, true);
  assert.equal(st.defaultEffect, "deny");
  assert.equal(st.eventRetentionDays, 90);

  const b = normalizeBudget({
    budgetId: "ent-daily",
    scopeKind: "GATEWAY_BUDGET_SCOPE_ENTERPRISE",
    period: "GATEWAY_BUDGET_PERIOD_DAILY",
    maxTokens: "100000",
    maxUsdMicros: "5000000",
    enabled: true,
    currentUsage: { totalTokens: "82000", usdMicros: "1200000" },
  });
  assert.equal(b.maxTokens, 100000);
  assert.equal(b.currentUsage.totalTokens, 82000);
  assert.equal(budgetState(b.currentUsage.totalTokens, b.maxTokens), "warn");

  const ev = normalizeEvent({
    eventId: "e1",
    model: "gpt-4o-mini",
    outcome: "GATEWAY_OUTCOME_DENY",
    pricingStatus: "GATEWAY_PRICING_STATUS_UNPRICED",
    inputTokens: "1000",
    outputTokens: "500",
  });
  assert.equal(ev.outcome, "deny");
  assert.equal(ev.pricingStatus, "unpriced");
  assert.equal(ev.inputTokens, 1000);

  const u = normalizeUsage({
    totalRequests: "10",
    usdMicros: "450000",
    byModel: [{ model: "gpt-4o-mini", requestCount: "10", usdMicros: "450000" }],
    byKey: [{
      keyId: "key-1",
      requestCount: "7",
      inputTokens: "9000",
      outputTokens: "3000",
      cachedTokens: "500",
      totalTokens: "12000",
      usdMicros: "300000",
      hasUnpriced: true,
    }],
  });
  assert.equal(u.totalRequests, 10);
  assert.equal(u.byModel.length, 1);
  assert.deepEqual(u.byKey, [
    {
      keyId: "key-1",
      requestCount: 7,
      inputTokens: 9000,
      outputTokens: 3000,
      cachedTokens: 500,
      cacheWriteTokens: 0,
      totalTokens: 12000,
      usdMicros: 300000,
      hasUnpriced: true,
    },
  ]);
});

test("parseCommaPatterns and windowSinceIso handle edge cases", () => {
  assert.deepEqual(parseCommaPatterns(" *opus* , , gpt-4o* "), ["*opus*", "gpt-4o*"]);
  const now = new Date("2026-12-29T00:00:00.000Z");
  assert.equal(windowSinceIso("24h", now), "2026-12-28T00:00:00.000Z");
  assert.equal(windowSinceIso("mtd", now), "2026-12-01T00:00:00.000Z");
  assert.deepEqual(resolveGatewayWindow("last_month", undefined, now), {
    since: "2026-11-01T00:00:00.000Z",
    until: "2026-12-01T00:00:00.000Z",
  });
  assert.equal(windowSinceIso("last_3m", now), "2026-10-01T00:00:00.000Z");
  assert.deepEqual(resolveGatewayWindow("custom", { start: "2026-10-01", end: "2026-10-15" }, now), {
    since: "2026-10-01T00:00:00.000Z",
    until: "2026-10-16T00:00:00.000Z",
  });
  // Custom range ending today omits until so live refreshes stay current.
  assert.deepEqual(resolveGatewayWindow("custom", { start: "2026-12-20", end: "2026-12-29" }, now), {
    since: "2026-12-20T00:00:00.000Z",
  });
  assert.equal(todayUtcDate(now), "2026-12-29");
  assert.deepEqual(defaultCustomRange(now), { start: "2026-12-23", end: "2026-12-29" });
  assert.equal(isValidUtcDate("2026-02-29"), false);
  assert.equal(isValidUtcDate("2026-10-15"), true);
});

test("gateway tokens, and the gateway an event came through, are normalized", () => {
  const t = normalizeToken({ tokenId: "t1", name: "aws-prod", last4: "wxyz", lastUsedAt: null, rawToken: "jennah_gw_x" });
  assert.deepEqual(t, {
    tokenId: "t1", name: "aws-prod", last4: "wxyz", kind: "gateway", createdBy: "", createdAt: "", lastUsedAt: "", revokedAt: "", lastSeenVersion: "",
  });
  assert.equal(normalizeToken({ tokenId: "t1", lastSeenVersion: "1.9.0" }).lastSeenVersion, "1.9.0");
  assert.equal(formatGatewayVersion(""), "");
  assert.equal(formatGatewayVersion("  "), "");
  assert.equal(formatGatewayVersion("1.9.0"), "v1.9.0");
  assert.equal(formatGatewayVersion("v1.9.0"), "v1.9.0");
  assert.equal(formatGatewayVersion("abc1234"), "abc1234");
  assert.equal(normalizeEvent({ gatewayTokenId: "t1" }).gatewayTokenId, "t1");
  assert.equal(normalizeStatus({ controlPlaneEndpoint: "https://gw.example.com" }).controlPlaneEndpoint, "https://gw.example.com");
  assert.equal(normalizeStatus({ otlpHttpEndpoint: "https://jennah.example.com" }).otlpHttpEndpoint, "https://jennah.example.com");
  assert.equal(gatewayName("t1", [t]), "aws-prod");
  assert.equal(gatewayName("t2", [t]), "t2");
  assert.equal(gatewayName("", [t]), "local");
});

test("callerLabel resolves API key labels and falls back cleanly", () => {
  const keys = [
    { keyId: "452e69e7-d120-4da2-89cc-f319e59590e1", label: "code-reviewer", revokedAt: "" },
    { keyId: "a88b0321-08fe-409f-b049-003fc67b354a", label: "", revokedAt: "" },
  ];
  assert.equal(
    callerLabel({ keyId: "452e69e7-d120-4da2-89cc-f319e59590e1", actorId: "actor-1", authType: "api_key" }, keys),
    "code-reviewer",
  );
  assert.equal(
    callerLabel({ keyId: "99999999-1111-2222-3333-444444444444", actorId: "", authType: "api_key" }, keys),
    "99999999",
  );
  assert.equal(
    callerLabel({ keyId: "a88b0321-08fe-409f-b049-003fc67b354a", actorId: "", authType: "api_key" }, keys),
    "a88b0321",
  );
  assert.equal(
    callerLabel({ keyId: "short", actorId: "", authType: "api_key" }, keys),
    "short",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", authType: "jwt" }, keys),
    "jwt:8d0ee8fd",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "alice@example.com", authType: "otlp_claude_code" }, keys),
    "otlp_claude_code:alice@example.com",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "alice@example.com", authType: "" }, keys),
    "alice@example.com",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", authType: "api_key" }, keys),
    "8d0ee8fd",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", authType: "" }, keys),
    "8d0ee8fd",
  );
  assert.equal(
    callerLabel({ keyId: "", actorId: "", authType: "" }, keys),
    "-",
  );
});

test("gateway governance is offered on paid plans and when no tier is reported", () => {
  for (const tier of ["trial", "pro", "scale", "team", "enterprise", ""]) assert.equal(planIncludesGateway(tier), true, tier);
  for (const tier of ["free", "cancelled"]) assert.equal(planIncludesGateway(tier), false, tier);
});

test("remoteGatewayHost formats host, port, and TLS for each endpoint shape", () => {
  assert.deepEqual(remoteGatewayHost("https://jennah-gw.example.com"), {
    host: "jennah-gw.example.com:443",
    tls: true,
  });
  assert.deepEqual(remoteGatewayHost("https://gw.example.com:8443"), {
    host: "gw.example.com:8443",
    tls: true,
  });
  assert.deepEqual(remoteGatewayHost("http://gw.internal"), {
    host: "gw.internal:80",
    tls: false,
  });
  assert.deepEqual(remoteGatewayHost(""), {
    host: "jennah:8085",
    tls: false,
  });
});

test("showRemoteGatewayGuide shows only when the list loaded with no active tokens", () => {
  assert.equal(showRemoteGatewayGuide([], false), true);
  assert.equal(showRemoteGatewayGuide([{ revokedAt: "2026-12-19T00:00:00Z" }], false), true);
  assert.equal(showRemoteGatewayGuide([{ revokedAt: "" }], false), false);
  assert.equal(
    showRemoteGatewayGuide([{ revokedAt: "2026-12-19T00:00:00Z" }, { revokedAt: "" }], false),
    false,
  );
  assert.equal(showRemoteGatewayGuide([], true), false);
});

test("a price keeps every rate from the form to the platform and back", () => {
  const form = {
    input: "2.00", output: "12.00", cached: "0.0825", cacheWrite: "2.50",
    longAbove: "200000", longInput: "4.00", longOutput: "18.00", longCached: "0.40", longCacheWrite: "5.00",
  };
  const parsed = parsePriceForm(form);
  assert.ok("terms" in parsed);
  const wire = termsToProto(parsed.terms);
  assert.deepEqual(wire, {
    rates: {
      inputMicrosPerMillion: "2000000", outputMicrosPerMillion: "12000000",
      cachedInputMicrosPerMillion: "82500", cacheWriteInputMicrosPerMillion: "2500000",
    },
    longContextRates: {
      inputMicrosPerMillion: "4000000", outputMicrosPerMillion: "18000000",
      cachedInputMicrosPerMillion: "400000", cacheWriteInputMicrosPerMillion: "5000000",
    },
    longContextAboveTokens: "200000",
  });
  assert.ok(isPriceTerms(JSON.parse(JSON.stringify(parsed.terms))));
  assert.deepEqual(priceFormFrom(normalizePrice({ pattern: "m", terms: wire }).terms), form);
});

test("the price form accepts free models and refuses what would be misread", () => {
  const parse = (f: Partial<typeof emptyPriceForm>) => parsePriceForm({ ...emptyPriceForm, ...f });
  const free = parse({ input: "0", output: "0", cached: "0", cacheWrite: "0" });
  assert.deepEqual(free, {
    terms: { rates: { inputMicros: 0, outputMicros: 0, cachedInputMicros: 0, cacheWriteInputMicros: 0 }, longRates: null, longAboveTokens: 0 },
  });
  for (const [f, want] of [
    [{}, /Input is required/],
    [{ input: "1" }, /Output is required/],
    [{ input: "-1", output: "1" }, /between 0 and 1000/],
    [{ input: "1", output: "1001" }, /between 0 and 1000/],
    [{ input: "0.0000001", output: "1" }, /smallest rate/],
    [{ input: "1", output: "1", cached: "0" }, /Cached input cannot be 0/],
    [{ input: "1", output: "1", cacheWrite: "0" }, /Cache write cannot be 0/],
    [{ input: "1", output: "1", longInput: "2", longOutput: "2" }, /start above/],
    [{ input: "1", output: "1", longAbove: "1.5", longInput: "2", longOutput: "2" }, /start above/],
    [{ input: "1", output: "1", longAbove: "100", longInput: "2" }, /Long-prompt output is required/],
  ] as const) {
    const got = parse(f);
    assert.ok("error" in got, JSON.stringify(f));
    assert.match(got.error, want);
  }
});

test("the price route refuses terms with a missing rate instead of making a model free", () => {
  const rates = { inputMicros: 1, outputMicros: 1, cachedInputMicros: 0, cacheWriteInputMicros: 0 };
  const ok = { rates, longRates: null, longAboveTokens: 0 };
  assert.ok(isPriceTerms(ok));
  assert.ok(isPriceTerms({ rates: { inputMicros: 1, outputMicros: 1, cachedInputMicros: 0 }, longRates: null, longAboveTokens: 0 }));
  for (const bad of [null, {}, { ...ok, rates: { inputMicros: 1, cachedInputMicros: 0 } }, { ...ok, rates: { ...rates, inputMicros: "1" } },
    { ...ok, rates: { ...rates, outputMicros: -1 } }, { ...ok, rates: { ...rates, cacheWriteInputMicros: -1 } }, { ...ok, longRates: {} }, { rates, longAboveTokens: 0 }]) {
    assert.equal(isPriceTerms(bad), false, JSON.stringify(bad));
  }
});

test("price history and lookups keep absent sides apart from zero prices", () => {
  const zero = { rates: { inputMicrosPerMillion: "0", outputMicrosPerMillion: "0" } };
  const c = normalizePriceChange({ changeId: "1", pattern: "m", after: zero });
  assert.equal(c.before, null);
  assert.equal(c.after?.rates.inputMicros, 0);
  assert.deepEqual(normalizePriceResolution({ priced: false, source: "GATEWAY_PRICE_SOURCE_UNSPECIFIED" }), {
    source: "none", pattern: "", terms: null, serverTerms: null,
  });
  const r = normalizePriceResolution({ priced: true, source: "GATEWAY_PRICE_SOURCE_BUILT_IN", pattern: "m", terms: zero });
  assert.equal(r.source, "built_in");
  assert.equal(r.terms?.rates.outputMicros, 0);
  assert.equal(formatRate(82_500), "$0.0825");
  assert.equal(formatRate(1_800_000), "$1.80");
  assert.equal(formatRate(0), "$0.00");
});

test("a policy keeps its approvers through a read and a write", () => {
  const p = normalizePolicy({
    policyId: "refunds",
    effect: "GATEWAY_EFFECT_ALLOW",
    mcpTools: ["refund:*"],
    requireApproval: true,
    approvers: ["dana@acme.com", "lee@acme.com"],
    approvalQuorum: "GATEWAY_APPROVAL_QUORUM_ALL",
    approvalTtlSeconds: 5400,
  });
  assert.equal(p.approvalQuorum, "all");
  assert.equal(formatHours(p.approvalTtlSeconds), "1.5");
  assert.equal(needsApprovers(p), false);
  assert.deepEqual(approvalTermsToProto(p), {
    approvers: ["dana@acme.com", "lee@acme.com"],
    approvalQuorum: "GATEWAY_APPROVAL_QUORUM_ALL",
    approvalTtlSeconds: 5400,
  });
  assert.deepEqual(approvalTermsToProto({ ...p, requireApproval: false }), {});
  assert.deepEqual(approvalTermsToProto({ ...p, approvers: [] }), {});
  assert.equal(
    approvalTermsToProto({ requireApproval: true, approvers: ["a@x.com"] }).approvalQuorum,
    "GATEWAY_APPROVAL_QUORUM_ANY_ONE",
  );
});

test("formatHours keeps whole hours and short lifetimes readable", () => {
  assert.equal(formatHours(259200), "72");
  assert.equal(Math.round(Number(formatHours(61)) * 3600), 61);
});

test("a policy that holds tool calls with nobody to ask is flagged", () => {
  const held = { requireApproval: true, mcpTools: ["refund:*"] };
  assert.equal(needsApprovers(normalizePolicy(held)), true);
  assert.equal(needsApprovers(normalizePolicy({ requireApproval: true })), true);
  assert.equal(needsApprovers(normalizePolicy({ requireApproval: true, models: ["*opus*"] })), false);
  assert.equal(needsApprovers(normalizePolicy({ ...held, requireApproval: false })), false);
  assert.equal(needsApprovers(normalizePolicy({ ...held, effect: "GATEWAY_EFFECT_DENY" })), false);
});

test("the console points to the Terraform modules at the version their READMEs pin", (t) => {
  const deploy = path.join(import.meta.dirname, "../../../deploy/agentgateway");
  // The console also builds from a copy of app/ without deploy/.
  if (!fs.existsSync(deploy)) return t.skip("deploy not present");
  for (const m of GATEWAY_MODULES) {
    const readme = fs.readFileSync(path.join(deploy, "..", "..", m.path, "README.md"), "utf8");
    assert.ok(readme.includes(`//${m.path}?ref=${GATEWAY_MODULES_REF}"`), `${m.path} README pins another version`);
    assert.equal(gatewayModuleURL(m.path), `https://github.com/alphauslabs/jennah/tree/${GATEWAY_MODULES_REF}/${m.path}`);
  }
  const aws = fs.readFileSync(path.join(deploy, "aws-ecs", "variables.tf"), "utf8");
  assert.ok(aws.includes(`default     = "${AGENTGATEWAY_IMAGE}@sha256:`), "the AWS module runs another agentgateway image");
  const azure = fs.readFileSync(path.join(deploy, "azure-container-apps", "variables.tf"), "utf8");
  assert.ok(azure.includes(`default     = "${AGENTGATEWAY_IMAGE}@sha256:`), "the Azure module runs another agentgateway image");
});

test("the gateway guide has the section the console links to", (t) => {
  assert.ok(GATEWAY_GUIDE_URL.endsWith("#remote-gateways-in-your-own-network"));
  assert.ok(GATEWAY_PRICING_DOCS_URL.endsWith("#model-prices"));
  assert.ok(GATEWAY_PRICING_DEFAULTS_URL.endsWith("/pkg/gateway/pricing_defaults.json"));
  const guide = path.join(import.meta.dirname, "../../../docs/docs/gateway.md");
  if (!fs.existsSync(guide)) return t.skip("docs not present");
  const text = fs.readFileSync(guide, "utf8");
  assert.match(text, /\n## Remote gateways in your own network\n/);
  assert.match(text, /\n## Model prices\n/);
});

test("the gateway status carries the plan's token limit and the active count", () => {
  const s = normalizeStatus({ enabled: true, maxGatewayTokens: 2, activeGatewayTokens: 1 });
  assert.equal(s.maxGatewayTokens, 2);
  assert.equal(s.activeGatewayTokens, 1);
  const none = normalizeStatus({ enabled: true });
  assert.equal(none.maxGatewayTokens, 0, "no limit reported reads as no limit");
  assert.equal(none.monthlyGatewayEventsLimit, 0, "no event limit reads as unlimited");
  assert.equal(none.monthlyGatewayEventsUsed, 0);
  assert.equal(none.auditStoragePaused, false);
});

test("the gateway status carries monthly governed event usage and pause state", () => {
  const s = normalizeStatus({
    enabled: true,
    eventRetentionDays: 90,
    monthlyGatewayEventsLimit: "2500000",
    monthlyGatewayEventsUsed: "2500012",
    auditStoragePaused: true,
  });
  assert.equal(s.eventRetentionDays, 90);
  assert.equal(s.monthlyGatewayEventsLimit, 2500000);
  assert.equal(s.monthlyGatewayEventsUsed, 2500012);
  assert.equal(s.auditStoragePaused, true);
});

test("gatewayStop tells the grace from the stop", () => {
  const now = Date.parse("2027-01-10T00:00:00Z");
  assert.equal(gatewayStop("", now), null);
  assert.equal(gatewayStop("not a date", now), null);
  assert.deepEqual(gatewayStop("2027-01-20T00:00:00Z", now), { state: "grace", at: "2027-01-20T00:00:00Z" });
  assert.deepEqual(gatewayStop("2027-01-01T00:00:00Z", now), { state: "stopped", at: "2027-01-01T00:00:00Z" });
  // The server's fail-closed zero time reads as stopped.
  assert.equal(gatewayStop("0001-01-01T00:00:00Z", now)?.state, "stopped");
});

test("the setup steps show until the first request, and never for an empty filtered list", () => {
  assert.equal(showGetStarted([], false), true);
  assert.equal(showGetStarted([{}], false), false);
  assert.equal(showGetStarted([], true), false);
});

test("gateway window helpers support All, MTD, Last month, Last 3 months, and Custom", () => {
  const now = new Date("2026-12-24T00:00:00Z");
  assert.equal(gatewayWindowLabel("all"), "All");
  assert.equal(gatewayWindowLabel("mtd"), "MTD");
  assert.equal(gatewayWindowLabel("last_month"), "Last month");
  assert.equal(gatewayWindowLabel("last_3m"), "Last 3 months");
  assert.equal(gatewayWindowLabel("custom", { start: "2026-10-01", end: "2026-10-15" }), "2026-10-01 to 2026-10-15 UTC");
  assert.equal(gatewayWindowHeadingLabel("all"), "all time");
  assert.equal(gatewayWindowHeadingLabel("last_month"), "last month");
  assert.equal(gatewayWindowHeadingLabel("last_3m"), "last 3 months");
  assert.equal(gatewayUsageQueryString("all", undefined, now), "allTime=true");
  assert.equal(gatewayUsageMonthQueryString("2026-11"), "month=2026-11");
  assert.equal(
    gatewayUsageQueryString("24h", undefined, now),
    `since=${encodeURIComponent("2026-12-23T00:00:00.000Z")}`,
  );
  assert.equal(isRangeWithinRetention("24h", undefined, 90, now), true);
  assert.equal(isRangeWithinRetention("mtd", undefined, 90, now), true);
  assert.equal(isRangeWithinRetention("last_month", undefined, 90, now), true);
  assert.equal(isRangeWithinRetention("all", undefined, 90, now), false);
  assert.equal(isRangeWithinRetention("custom", { start: "2026-06-01", end: "2026-06-15" }, 90, now), false);
});

test("jennah-sdk-ts GetGatewayUsageRequest preserves allTime field", () => {
  const req = fromJson(GetGatewayUsageRequestSchema, { allTime: true }, { ignoreUnknownFields: true });
  assert.equal(req.allTime, true);
});

test("jennah-sdk-ts ListGatewayEventsRequest preserves actorId field", () => {
  const req = fromJson(ListGatewayEventsRequestSchema, { actorId: "alice@example.com" }, { ignoreUnknownFields: true });
  assert.equal(req.actorId, "alice@example.com");
});

test("caller filter helpers parse selections, merge cumulatively, and group options", () => {
  assert.deepEqual(parseCallerFilterValue(""), {});
  assert.deepEqual(parseCallerFilterValue("   "), {});
  assert.deepEqual(parseCallerFilterValue("key:"), {});
  assert.deepEqual(parseCallerFilterValue("actor:"), {});
  assert.deepEqual(parseCallerFilterValue("key:k-1"), { keyId: "k-1" });
  assert.deepEqual(parseCallerFilterValue("actor:alice@example.com"), { actorId: "alice@example.com" });
  assert.deepEqual(parseCallerFilterValue("legacy-key"), { keyId: "legacy-key" });

  const initial = mergeObservedCallers(
    new Map(),
    [
      { keyId: "k-active", actorId: "user-1", authType: "api_key" },
      { keyId: "", actorId: "alice@example.com", authType: "" },
    ],
    [{ keyId: "k-usage" }],
  );
  assert.equal(initial.size, 3);
  assert.equal(mergeObservedCallers(initial, [{ keyId: "k-active", actorId: "", authType: "api_key" }], []), initial);

  const merged = mergeObservedCallers(
    initial,
    [
      { keyId: "", actorId: "alice@example.com", authType: "otlp_claude_code" },
      { keyId: "", actorId: "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", authType: "jwt" },
    ],
    [],
  );
  assert.equal(merged.size, 4);
  assert.equal(merged.get("actor:alice@example.com")?.authType, "otlp_claude_code");

  const groups = buildCallerFilterOptions(merged.values(), [
    { keyId: "k-active", label: "Active key", revokedAt: "" },
    { keyId: "k-usage", label: "Revoked key", revokedAt: "2026-12-20T00:00:00Z" },
    { keyId: "k-unused", label: "Idle key", revokedAt: "" },
  ]);
  assert.deepEqual(groups.observed, [
    { value: "key:k-active", label: "Active key" },
    { value: "actor:8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", label: "jwt:8d0ee8fd" },
    { value: "actor:alice@example.com", label: "otlp_claude_code:alice@example.com" },
    { value: "key:k-usage", label: "Revoked key (revoked)" },
  ]);
  assert.deepEqual(groups.otherApiKeys, [{ value: "key:k-unused", label: "Idle key" }]);

  const noKeys = buildCallerFilterOptions(merged.values(), []);
  assert.equal(noKeys.observed.length, 4);
  assert.deepEqual(noKeys.otherApiKeys, []);

  const allObserved = buildCallerFilterOptions(
    [{ value: "key:k-active", keyId: "k-active", actorId: "", authType: "api_key" }],
    [{ keyId: "k-active", label: "Active key", revokedAt: "" }],
  );
  assert.deepEqual(allObserved.otherApiKeys, []);
});

test("visibleGatewayTokens hides revoked tokens by default and includes all when toggled on", () => {
  const activeA = { tokenId: "a", revokedAt: "" };
  const revokedB = { tokenId: "b", revokedAt: "2026-12-19T00:00:00Z" };
  const activeC = { tokenId: "c", revokedAt: "" };
  const mixed = [activeA, revokedB, activeC];

  assert.deepEqual(visibleGatewayTokens(mixed, false), [activeA, activeC]);
  assert.deepEqual(visibleGatewayTokens(mixed, true), [activeA, revokedB, activeC]);
  assert.deepEqual(visibleGatewayTokens([revokedB], false), []);
  assert.deepEqual(visibleGatewayTokens([], false), []);
  assert.deepEqual(visibleGatewayTokens([], true), []);
});

test("normalizeUsageSeries and chart layout handle daily, monthly, empty, and stacked requests", () => {
  const empty = normalizeUsageSeries({ granularity: "GATEWAY_USAGE_GRANULARITY_DAILY", buckets: [] });
  assert.equal(empty.granularity, "daily");
  const emptyLayout = computeUsageChartLayout(empty, "usd");
  assert.equal(emptyLayout.maxValue, 0);
  assert.deepEqual(emptyLayout.ticks, [0]);
  assert.deepEqual(emptyLayout.bars, []);

  const series = normalizeUsageSeries({
    granularity: "GATEWAY_USAGE_GRANULARITY_DAILY",
    since: "2026-12-23T00:00:00Z",
    until: "2026-12-26T00:00:00Z",
    buckets: [
      {
        bucketStart: "2026-12-23T00:00:00Z",
        totalRequests: "10",
        allowedRequests: "7",
        deniedRequests: "2",
        errorRequests: "1",
        unpricedRequests: "1",
        inputTokens: "1000",
        outputTokens: "500",
        cachedTokens: "100",
        totalTokens: "1500",
        usdMicros: "1250000",
      },
      {
        bucketStart: "2026-12-24T00:00:00Z",
        totalRequests: 0,
      },
      {
        bucketStart: "2026-12-25T00:00:00Z",
        totalRequests: 5,
        allowedRequests: 5,
        totalTokens: 500,
        usdMicros: 500000,
      },
    ],
  });

  const now = new Date("2026-12-25T12:00:00Z");
  const usdLayout = computeUsageChartLayout(series, "usd", now);
  assert.equal(usdLayout.maxValue, 2_000_000);
  assert.deepEqual(usdLayout.ticks, [0, 1_000_000, 2_000_000]);
  assert.equal(usdLayout.bars[0].heightRatio, 0.625);
  assert.equal(usdLayout.bars[1].heightRatio, 0);
  assert.equal(usdLayout.bars[2].isCurrent, true);
  assert.equal(usdLayout.bars[0].isCurrent, false);
  assert.equal(formatUsageAxisTick(0, "usd"), "$0");
  assert.equal(formatUsageAxisTick(1_500_000, "usd"), "$1.50");
  assert.equal(formatUsageAxisTick(15_000_000_000, "usd"), "$15,000");
  assert.equal(formatUsageBucketLabel("2026-12-23T00:00:00Z", "daily"), "Dec 23");
  assert.equal(formatUsageBucketLabel("2026-12-01T00:00:00Z", "monthly"), "Dec '26");
  assert.equal(formatUsageBucketTooltipHeading("2026-12-25T00:00:00Z", "daily", true), "2026-12-25 UTC (in progress)");
  assert.equal(formatUsageBucketTooltipHeading("2026-12-01T00:00:00Z", "monthly", false), "2026-12 UTC");

  const reqLayout = computeUsageChartLayout(series, "requests", now);
  assert.equal(reqLayout.maxValue, 10);
  assert.equal(usageSeriesBucketValue(series.buckets[0], "requests"), 10);
  assert.equal(reqLayout.bars[0].allowedRatio, 0.7);
  assert.equal(reqLayout.bars[0].deniedRatio, 0.2);
  assert.equal(reqLayout.bars[0].errorRatio, 0.1);
});

test("normalizeUsage normalizes byGateway entries and defaults to empty array", () => {
  const empty = normalizeUsage({ totalRequests: 0 });
  assert.deepEqual(empty.byGateway, []);

  const usage = normalizeUsage({
    totalRequests: "3",
    byGateway: [
      {
        gatewayTokenId: "tok-aws",
        requestCount: "2",
        allowedRequests: "2",
        deniedRequests: 0,
        errorRequests: 0,
        inputTokens: "1400",
        outputTokens: "600",
        cachedTokens: "100",
        totalTokens: "2000",
        usdMicros: "10500",
        hasUnpriced: true,
        models: ["claude-sonnet-4", ""],
        mcpTools: ["deploy_release"],
        keyIds: ["k1"],
      },
      {
        gatewayTokenId: "",
        requestCount: 1,
        allowedRequests: 0,
        deniedRequests: 1,
        models: ["gpt-5"],
      },
    ],
  });
  assert.equal(usage.byGateway.length, 2);
  assert.deepEqual(usage.byGateway[0], {
    gatewayTokenId: "tok-aws",
    requestCount: 2,
    allowedRequests: 2,
    deniedRequests: 0,
    errorRequests: 0,
    inputTokens: 1400,
    outputTokens: 600,
    cachedTokens: 100,
    cacheWriteTokens: 0,
    totalTokens: 2000,
    usdMicros: 10500,
    hasUnpriced: true,
    models: ["claude-sonnet-4"],
    mcpTools: ["deploy_release"],
    keyIds: ["k1"],
    actors: [],
  });
  assert.equal(usage.byGateway[1].gatewayTokenId, "");
  assert.equal(usage.byGateway[1].deniedRequests, 1);
  assert.deepEqual(usage.byGateway[1].models, ["gpt-5"]);
  assert.deepEqual(usage.byGateway[1].mcpTools, []);
  assert.deepEqual(usage.byGateway[1].keyIds, []);
  assert.deepEqual(usage.byGateway[1].actors, []);
});

test("showUsageAxisLabel anchors on the newest bucket and avoids trailing label collisions", () => {
  assert.equal(showUsageAxisLabel(0, 0, 2), false);
  assert.equal(showUsageAxisLabel(-1, 30, 2), false);
  assert.equal(showUsageAxisLabel(30, 30, 2), false);

  for (const count of [12, 30]) {
    for (const labelEvery of [1, 2, 3, 4, 5]) {
      const shown: number[] = [];
      for (let i = 0; i < count; i++) {
        if (showUsageAxisLabel(i, count, labelEvery)) shown.push(i);
      }
      assert.equal(shown.at(-1), count - 1, `count=${count}, labelEvery=${labelEvery} must label newest bucket`);
      for (let j = 1; j < shown.length; j++) {
        assert.equal(
          shown[j] - shown[j - 1],
          labelEvery,
          `count=${count}, labelEvery=${labelEvery} uneven spacing between ${shown[j - 1]} and ${shown[j]}`,
        );
      }
    }
  }
});

test("windowSinceIso floors rolling windows to the UTC minute and normalizers carry cache metadata", () => {
  const a = new Date("2026-12-28T12:34:05.123Z");
  const b = new Date("2026-12-28T12:34:59.999Z");
  assert.equal(windowSinceIso("24h", a), "2026-12-27T12:34:00.000Z");
  assert.equal(windowSinceIso("24h", a), windowSinceIso("24h", b));

  const u = normalizeUsage({ totalRequests: "5", fromCache: true, cachedAt: "2026-12-28T12:34:00Z" });
  assert.equal(u.fromCache, true);
  assert.equal(u.cachedAt, "2026-12-28T12:34:00Z");

  const s = normalizeUsageSeries({ granularity: "DAILY", fromCache: true, cachedAt: "2026-12-28T12:34:00Z" });
  assert.equal(s.fromCache, true);
  assert.equal(s.cachedAt, "2026-12-28T12:34:00Z");

  const st = normalizeStatus({ enabled: true, fromCache: true, cachedAt: "2026-12-28T12:34:00Z" });
  assert.equal(st.fromCache, true);
  assert.equal(st.cachedAt, "2026-12-28T12:34:00Z");
});

test("gateway auto-refresh cookie helpers parse and serialize cleanly", () => {
  assert.equal(parseGatewayAutoRefresh(undefined), false);
  assert.equal(parseGatewayAutoRefresh(""), false);
  assert.equal(parseGatewayAutoRefresh("0"), false);
  assert.equal(parseGatewayAutoRefresh("1"), true);

  assert.equal(
    serializeGatewayAutoRefreshCookie(true, false),
    `${GATEWAY_AUTO_REFRESH_COOKIE_NAME}=1; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeGatewayAutoRefreshCookie(false, true),
    `${GATEWAY_AUTO_REFRESH_COOKIE_NAME}=0; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );

  assert.equal(parseGatewayRange(undefined), "mtd");
  assert.equal(parseGatewayRange("invalid"), "mtd");
  for (const r of ["24h", "mtd", "last_month", "last_3m", "all"] as const) {
    assert.equal(parseGatewayRange(r), r);
  }
  // Legacy cookies migrate gracefully.
  assert.equal(parseGatewayRange("30d"), "mtd");
  assert.equal(parseGatewayRange("90d"), "last_3m");
  assert.equal(parseGatewayRange("7d"), "24h");
  assert.deepEqual(parseGatewayRangeCookie("custom:2026-10-01:2026-10-15"), {
    range: "custom",
    custom: { start: "2026-10-01", end: "2026-10-15" },
  });
  assert.deepEqual(parseGatewayRangeCookie("custom:2026-10-20:2026-10-15"), { range: "mtd" });
  assert.equal(
    serializeGatewayRangeCookie("custom", false),
    `${GATEWAY_RANGE_COOKIE_NAME}=mtd; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeGatewayRangeCookie("mtd", false),
    `${GATEWAY_RANGE_COOKIE_NAME}=mtd; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeGatewayRangeCookie("custom", true, { start: "2026-10-01", end: "2026-10-15" }),
    `${GATEWAY_RANGE_COOKIE_NAME}=${encodeURIComponent("custom:2026-10-01:2026-10-15")}; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );

  // User roll-up normalization, CSV formula guard, month options, and N-1 fallback.
  const uNorm = normalizeUsage({
    earliestMonth: "2026-09",
    byUser: [{
      userKey: "user:u-1",
      userId: "u-1",
      displayName: "=alice@example.com",
      kind: "member",
      requestCount: "3",
      usdMicros: "1500000",
      sources: [{ kind: "api_key", keyId: "k-1", keyLabel: "laptop", keyRevoked: true, usdMicros: "1500000" }],
    }],
  });
  assert.equal(uNorm.earliestMonth, "2026-09");
  assert.equal(uNorm.byUser.length, 1);
  assert.equal(uNorm.byUser[0].sources[0].keyRevoked, true);
  assert.equal(formatCsvValue("=SUM(A1)"), "'=SUM(A1)");
  assert.equal(formatCsvValue("a,b\"c"), '"a,b""c"');
  const csv = buildUserUsageCsv(uNorm.byUser, 3_000_000);
  assert.match(csv, /'=alice@example\.com,member,u-1,1,3,/);
  assert.deepEqual(monthOptionsFromEarliest("2026-10", new Date("2026-12-29T00:00:00Z")), [
    "2026-12",
    "2026-11",
    "2026-10",
  ]);
  const fb = fallbackUsersFromCallers(
    [{ keyId: "k-1", requestCount: 1, inputTokens: 10, outputTokens: 5, cachedTokens: 0, cacheWriteTokens: 0, totalTokens: 15, usdMicros: 500, hasUnpriced: false }],
    [
      { actorId: "Alice@Example.com", authType: "otlp_claude_code", requestCount: 2, inputTokens: 20, outputTokens: 10, cachedTokens: 0, cacheWriteTokens: 0, totalTokens: 30, usdMicros: 1000, hasUnpriced: false },
      { actorId: "alice@example.com", authType: "otlp", requestCount: 1, inputTokens: 5, outputTokens: 5, cachedTokens: 0, cacheWriteTokens: 0, totalTokens: 10, usdMicros: 200, hasUnpriced: true },
    ],
    [{ keyId: "k-1", label: "ci-key", revokedAt: "2026-12-01T00:00:00Z" }],
  );
  assert.equal(fb.length, 2);
  assert.equal(fb[0].sources.length, 2);
  assert.equal(fb[0].usdMicros, 1200);
  assert.equal(fb[1].displayName, "ci-key");
  assert.equal(fb[1].sources[0].keyRevoked, true);

  assert.equal(parseGatewaySeriesGranularity(undefined), "daily");
  assert.equal(parseGatewaySeriesGranularity("invalid"), "daily");
  assert.equal(parseGatewaySeriesGranularity("daily"), "daily");
  assert.equal(parseGatewaySeriesGranularity("monthly"), "monthly");
  assert.equal(
    serializeGatewaySeriesGranularityCookie("monthly", false),
    `${GATEWAY_SERIES_GRANULARITY_COOKIE_NAME}=monthly; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeGatewaySeriesGranularityCookie("daily", true),
    `${GATEWAY_SERIES_GRANULARITY_COOKIE_NAME}=daily; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );

  assert.equal(parseGatewaySeriesMetric(undefined), "usd");
  assert.equal(parseGatewaySeriesMetric("invalid"), "usd");
  for (const m of ["usd", "tokens", "requests"] as const) {
    assert.equal(parseGatewaySeriesMetric(m), m);
  }
  assert.equal(
    serializeGatewaySeriesMetricCookie("tokens", false),
    `${GATEWAY_SERIES_METRIC_COOKIE_NAME}=tokens; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeGatewaySeriesMetricCookie("requests", true),
    `${GATEWAY_SERIES_METRIC_COOKIE_NAME}=requests; Path=/; Max-Age=${GATEWAY_AUTO_REFRESH_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );
});

test("token kind normalization, OTLP status limits, passive detection, and separate-cache token totals", () => {
  assert.equal(normalizeTokenKind(undefined), "gateway");
  assert.equal(normalizeTokenKind(""), "gateway");
  assert.equal(normalizeTokenKind("GATEWAY_TOKEN_KIND_GATEWAY"), "gateway");
  assert.equal(normalizeTokenKind("GATEWAY_TOKEN_KIND_OTLP"), "otlp");
  assert.equal(normalizeTokenKind("otlp"), "otlp");
  assert.equal(normalizeTokenKind(2), "otlp");

  assert.equal(normalizeToken({ tokenId: "t1", name: "legacy" }).kind, "gateway");
  assert.equal(normalizeToken({ tokenId: "t2", name: "sink", kind: "GATEWAY_TOKEN_KIND_OTLP" }).kind, "otlp");

  const st = normalizeStatus({ maxGatewayTokens: 2, activeGatewayTokens: 1, maxOtlpTokens: 5, activeOtlpTokens: 3 });
  assert.equal(st.maxGatewayTokens, 2);
  assert.equal(st.activeGatewayTokens, 1);
  assert.equal(st.maxOtlpTokens, 5);
  assert.equal(st.activeOtlpTokens, 3);

  const tokens = [
    normalizeToken({ tokenId: "tok-gw", name: "aws-prod", kind: "gateway" }),
    normalizeToken({ tokenId: "tok-otlp", name: "anthropic-otlp", kind: "otlp" }),
  ];
  assert.equal(isPassiveOtlpEvent({ gatewayTokenId: "tok-gw", authType: "api_key" }, tokens), false);
  assert.equal(isPassiveOtlpEvent({ gatewayTokenId: "tok-otlp", authType: "" }, tokens), true);
  assert.equal(isPassiveOtlpEvent({ gatewayTokenId: "tok-gw", authType: "otlp_claude_code" }, tokens), true);

  // Inclusive cache counts (inputTokens >= cached + cacheWrite).
  assert.equal(
    eventTotalTokens({ inputTokens: 1000, outputTokens: 200, cachedTokens: 600, cacheWriteTokens: 100 }),
    1200,
  );
  // Separate cache counts (cached + cacheWrite > inputTokens).
  assert.equal(
    eventTotalTokens({ inputTokens: 50, outputTokens: 100, cachedTokens: 2000, cacheWriteTokens: 500 }),
    2650,
  );
});

test("normalizeUsage parses byActor and byGateway actors, mergeTopCallers ranks both, and mergeObservedCallers seeds actors", () => {
  const usage = normalizeUsage({
    byKey: [
      { keyId: "k-1", requestCount: 10, inputTokens: 1000, outputTokens: 500, totalTokens: 1500, usdMicros: 2000, hasUnpriced: false },
    ],
    byActor: [
      { actorId: "alice@example.com", authType: "otlp_claude_code", requestCount: 4, inputTokens: 400, outputTokens: 200, cacheWriteTokens: 50, totalTokens: 600, usdMicros: 5000, hasUnpriced: true },
      { actorId: "8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", authType: "jwt", requestCount: 1, inputTokens: 100, outputTokens: 50, totalTokens: 150, usdMicros: 2000, hasUnpriced: false },
    ],
    byGateway: [
      {
        gatewayTokenId: "tok-otlp",
        requestCount: 4,
        actors: [
          { actorId: "alice@example.com", authType: "otlp_claude_code" },
          { actorId: "", authType: "otlp" },
        ],
      },
    ],
  });

  assert.equal(usage.byActor.length, 2);
  assert.equal(usage.byActor[0].cacheWriteTokens, 50);
  assert.deepEqual(usage.byGateway[0].actors, [{ actorId: "alice@example.com", authType: "otlp_claude_code" }]);

  const apiKeys = [{ keyId: "k-1", label: "prod-key", createdAt: "", revokedAt: "2026-12-20T00:00:00Z" }];
  const merged = mergeTopCallers(usage.byKey, usage.byActor, apiKeys);
  assert.deepEqual(
    merged.map((r) => ({ id: r.id, label: r.label, isOtlp: r.isOtlp, revoked: r.revoked })),
    [
      { id: "actor:otlp_claude_code:alice@example.com", label: "otlp_claude_code:alice@example.com", isOtlp: true, revoked: false },
      { id: "key:k-1", label: "prod-key", isOtlp: false, revoked: true },
      { id: "actor:jwt:8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9", label: "jwt:8d0ee8fd", isOtlp: false, revoked: false },
    ],
  );

  const observed = mergeObservedCallers(new Map(), [], usage.byKey, usage.byActor);
  assert.ok(observed.has("key:k-1"));
  assert.equal(observed.get("actor:alice@example.com")?.authType, "otlp_claude_code");
  assert.equal(observed.get("actor:8d0ee8fd-e6c6-41c7-a94f-cdebc61a3dc9")?.authType, "jwt");
});

test("userSourceDisplayLabel, partitionUserSources, and topCallerBadge attribute active API keys clearly", () => {
  const mkKey = (keyId: string, keyLabel: string, keyRevoked: boolean, usdMicros: number) => ({
    kind: "api_key" as const,
    keyId,
    keyLabel,
    keyRevoked,
    actorId: "",
    authType: "",
    requestCount: 1,
    inputTokens: 10,
    outputTokens: 5,
    cachedTokens: 0,
    cacheWriteTokens: 0,
    totalTokens: 15,
    usdMicros,
    hasUnpriced: false,
  });
  const mkActor = (actorId: string, authType: string, usdMicros: number) => ({
    kind: "actor" as const,
    keyId: "",
    keyLabel: "",
    keyRevoked: false,
    actorId,
    authType,
    requestCount: 1,
    inputTokens: 10,
    outputTokens: 5,
    cachedTokens: 0,
    cacheWriteTokens: 0,
    totalTokens: 15,
    usdMicros,
    hasUnpriced: false,
  });

  // userSourceDisplayLabel
  assert.equal(userSourceDisplayLabel(mkKey("k-1", "  ci-pipeline  ", false, 100)), "ci-pipeline");
  assert.equal(userSourceDisplayLabel(mkKey("short-key", "", false, 100)), "short-key");
  assert.equal(userSourceDisplayLabel(mkKey("1234567890abcdef", " ", false, 100)), "12345678...");
  assert.equal(userSourceDisplayLabel(mkActor("alice@example.com", "otlp_claude_code", 100)), "alice@example.com");

  // partitionUserSources preserves relative order, sums actor/revoked USD, and orders active -> actors -> revoked.
  const kRev1 = mkKey("k-r1", "old-key-1", true, 500_000);
  const a1 = mkActor("alice@example.com", "jwt", 200_000);
  const kAct1 = mkKey("k-a1", "active-1", false, 1_000_000);
  const kRev2 = mkKey("k-r2", "old-key-2", true, 300_000);
  const a2 = mkActor("alice@example.com", "otlp_claude_code", 150_000);
  const kAct2 = mkKey("k-a2", "active-2", false, 400_000);

  const breakdown = partitionUserSources([kRev1, a1, kAct1, kRev2, a2, kAct2]);
  assert.deepEqual(breakdown.activeApiKeys, [kAct1, kAct2]);
  assert.deepEqual(breakdown.actors, [a1, a2]);
  assert.deepEqual(breakdown.revokedApiKeys, [kRev1, kRev2]);
  assert.equal(breakdown.actorsUsdMicros, 350_000);
  assert.equal(breakdown.revokedUsdMicros, 800_000);
  assert.deepEqual(breakdown.ordered, [kAct1, kAct2, a1, a2, kRev1, kRev2]);

  // topCallerBadge
  assert.equal(topCallerBadge({ kind: "member", sources: [kAct1] }), "via active-1");
  assert.equal(topCallerBadge({ kind: "member", sources: [kAct1, kAct2] }), "2 active keys");
  assert.equal(topCallerBadge({ kind: "member", sources: [kAct1, kRev1] }), "1 active key");
  assert.equal(topCallerBadge({ kind: "member", sources: [a2] }), "OTLP");
  assert.equal(topCallerBadge({ kind: "member", sources: [kRev1] }), "revoked");
  assert.equal(topCallerBadge({ kind: "member", sources: [a1, a2] }), "2 sources");
  assert.equal(topCallerBadge({ kind: "member", sources: [a1] }), null);
  assert.equal(topCallerBadge({ kind: "unattributed_key", sources: [kAct1] }), "API key");
  assert.equal(topCallerBadge({ kind: "unattributed_key", sources: [kRev1] }), "revoked");
});

test("clampPopoverLeft keeps range picker popover inside viewport on wide, left-aligned, centered, and tiny screens", () => {
  // Desktop right-aligned: trigger [1200, 1380] on 1440px -> spans [1100, 1380].
  assert.equal(clampPopoverLeft(1200, 1380, 280, 1440, 16), -100);

  // Mobile wrapped to left edge: trigger [16, 150] on 375px -> spans [16, 296].
  assert.equal(clampPopoverLeft(16, 150, 280, 375, 16), 0);

  // Narrow screen with centered trigger where neither right- nor left-align fits:
  // trigger [150, 250] on 360px -> clamped to viewport [16, 296] (local left = -134).
  const centeredLocal = clampPopoverLeft(150, 250, 280, 360, 16);
  assert.equal(centeredLocal, -134);
  assert.ok(150 + centeredLocal >= 16, "left edge must stay inside viewport margin");
  assert.ok(150 + centeredLocal + 280 <= 360 - 16, "right edge must stay inside viewport margin");

  // Tiny 300px viewport where popover shrinks to 268px: trigger [80, 200] -> viewport [16, 284].
  const tinyLocal = clampPopoverLeft(80, 200, 280, 300, 16);
  assert.equal(tinyLocal, -64);
  assert.equal(80 + tinyLocal, 16);
});
