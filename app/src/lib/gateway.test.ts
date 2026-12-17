import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import {
  budgetPercent,
  budgetState,
  formatTokenCount,
  formatUsdMicros,
  gatewayName,
  normalizeBudget,
  normalizeEvent,
  normalizeStatus,
  normalizeToken,
  normalizeUsage,
  parseCommaPatterns,
  planIncludesGateway,
  remoteGatewayConfig,
  windowSinceIso,
} from "./gateway";

test("formatUsdMicros formats zero, sub-cent, and dollar amounts cleanly", () => {
  assert.equal(formatUsdMicros(0), "$0.00");
  assert.equal(formatUsdMicros(450), "$0.0005");
  assert.equal(formatUsdMicros(12_500_000), "$12.50");
});

test("formatTokenCount abbreviates large counts and formats small counts", () => {
  assert.equal(formatTokenCount(1500), "1,500");
  assert.equal(formatTokenCount(25_400), "25.4k");
  assert.equal(formatTokenCount(1_250_000), "1.25M");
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
  });
  assert.equal(u.totalRequests, 10);
  assert.equal(u.byModel.length, 1);
});

test("parseCommaPatterns and windowSinceIso handle edge cases", () => {
  assert.deepEqual(parseCommaPatterns(" *opus* , , gpt-4o* "), ["*opus*", "gpt-4o*"]);
  const now = new Date("2026-12-16T00:00:00.000Z");
  assert.equal(windowSinceIso("24h", now), "2026-12-15T00:00:00.000Z");
  assert.equal(windowSinceIso("7d", now), "2026-12-09T00:00:00.000Z");
});

test("gateway tokens, and the gateway an event came through, are normalized", () => {
  const t = normalizeToken({ tokenId: "t1", name: "aws-prod", last4: "wxyz", lastUsedAt: null, rawToken: "jennah_gw_x" });
  assert.deepEqual(t, {
    tokenId: "t1", name: "aws-prod", last4: "wxyz", createdBy: "", createdAt: "", lastUsedAt: "", revokedAt: "",
  });
  assert.equal(normalizeEvent({ gatewayTokenId: "t1" }).gatewayTokenId, "t1");
  assert.equal(normalizeStatus({ controlPlaneEndpoint: "https://gw.example.com" }).controlPlaneEndpoint, "https://gw.example.com");
  assert.equal(gatewayName("t1", [t]), "aws-prod");
  assert.equal(gatewayName("t2", [t]), "t2");
  assert.equal(gatewayName("", [t]), "local");
});

test("gateway governance is offered on paid plans and when no tier is reported", () => {
  for (const tier of ["pro", "scale", "team", "enterprise", ""]) assert.equal(planIncludesGateway(tier), true, tier);
  for (const tier of ["free", "trial"]) assert.equal(planIncludesGateway(tier), false, tier);
});

test("the remote gateway config keeps bodies local, fails closed, and holds no secret", () => {
  const cfg = remoteGatewayConfig("https://jennah-gw.example.com");
  assert.match(cfg, /jennah\.request_source: metadata/);
  assert.doesNotMatch(cfg, /includeRequestBody/);
  assert.match(cfg, /failureMode: deny/);
  assert.doesNotMatch(cfg, /failureMode: allow/);
  assert.doesNotMatch(cfg, /jennah_gw_/);
  // Both connections, checks and usage reports, sign in and use TLS.
  assert.equal(cfg.match(/host: jennah-gw\.example\.com:443\n/g)?.length, 2);
  assert.equal(cfg.match(/backendTLS: \{\}/g)?.length, 2);
  assert.equal(cfg.match(/x-jennah-gateway-secret: "\$JENNAH_GATEWAY_TOKEN"/g)?.length, 2);
});

test("the remote gateway config follows the endpoint's scheme and port", () => {
  assert.match(remoteGatewayConfig("https://gw.example.com:8443"), /host: gw\.example\.com:8443\n/);
  const local = remoteGatewayConfig("");
  assert.equal(local.match(/host: jennah:8085\n/g)?.length, 2);
  assert.doesNotMatch(local, /backendTLS/);
});

test("the self-hosting guide shows the same remote gateway config as the console", (t) => {
  const guide = path.join(import.meta.dirname, "../../../docs/docs/self-hosting.md");
  // The console also builds from a copy of app/ without the docs.
  if (!fs.existsSync(guide)) return t.skip("docs not present");
  assert.ok(fs.readFileSync(guide, "utf8").includes("\n" + remoteGatewayConfig("https://jennah-gw.example.com") + "```\n"));
});
