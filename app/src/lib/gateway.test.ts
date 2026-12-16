import test from "node:test";
import assert from "node:assert/strict";
import {
  budgetPercent,
  budgetState,
  formatTokenCount,
  formatUsdMicros,
  normalizeBudget,
  normalizeEvent,
  normalizeStatus,
  normalizeUsage,
  parseCommaPatterns,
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
