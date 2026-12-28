import test from "node:test";
import assert from "node:assert/strict";
import {
  buildGatewayTopology,
  formatCompactRequests,
  truncateLabel,
} from "./gatewayTopology";
import type { GatewayApiKeyRef, GatewayToken, GatewayTokenUsage } from "./gateway";

function tok(id: string, name: string, opts: Partial<GatewayToken> = {}): GatewayToken {
  return {
    tokenId: id,
    name,
    last4: id.slice(-4).padStart(4, "0"),
    kind: "gateway",
    createdBy: "u1",
    createdAt: "2026-12-01T00:00:00Z",
    lastUsedAt: "",
    revokedAt: "",
    lastSeenVersion: "",
    ...opts,
  };
}

function usage(id: string, opts: Partial<GatewayTokenUsage> = {}): GatewayTokenUsage {
  return {
    gatewayTokenId: id,
    requestCount: 0,
    allowedRequests: 0,
    deniedRequests: 0,
    errorRequests: 0,
    inputTokens: 0,
    outputTokens: 0,
    cachedTokens: 0,
    cacheWriteTokens: 0,
    totalTokens: 0,
    usdMicros: 0,
    hasUnpriced: false,
    models: [],
    mcpTools: [],
    keyIds: [],
    actors: [],
    ...opts,
  };
}

const BASE = {
  apiKeys: [
    { keyId: "k1", label: "ci-agent", revokedAt: "" },
    { keyId: "k2", label: "old-bot", revokedAt: "2026-12-10T00:00:00Z" },
  ] satisfies GatewayApiKeyRef[],
  controlPlaneEndpoint: "https://jennah-gw.alphaus.cloud",
  otlpEnabled: true,
  defaultEffect: "allow" as const,
  policyCount: 6,
  budgetCount: 2,
  maxTokens: 6,
};

test("buildGatewayTopology enters preview mode when no visible gateways exist", () => {
  const layout = buildGatewayTopology({
    ...BASE,
    tokens: [],
    showRevoked: false,
    byGateway: [],
  });
  assert.equal(layout.preview, true);
  assert.equal(layout.totalGateways, 0);
  assert.equal(layout.gateways.length, 1);
  assert.equal(layout.gateways[0].state, "preview");
  assert.equal(layout.gateways[0].name, "your-gateway");
  assert.equal(layout.callerEdges.length, 1);
  assert.equal(layout.targetEdges.length, 2);
  assert.equal(layout.controlPlane.host, "jennah-gw.alphaus.cloud:443");
  assert.equal(layout.controlPlane.tls, true);
});

test("buildGatewayTopology classifies active, idle, never, revoked, and local gateways", () => {
  const tokens = [
    tok("tok-aws1", "aws-vpc-prod", { lastUsedAt: "2026-12-26T00:00:00Z" }),
    tok("tok-idle", "gcp-idle", { lastUsedAt: "2026-12-20T00:00:00Z" }),
    tok("tok-new", "azure-new"),
    tok("tok-rev", "old-gw", { revokedAt: "2026-12-15T00:00:00Z", lastUsedAt: "2026-12-14T00:00:00Z" }),
  ];
  const byGateway = [
    usage("tok-aws1", {
      requestCount: 120,
      allowedRequests: 110,
      deniedRequests: 10,
      usdMicros: 500_000,
      models: ["claude-sonnet-4"],
      mcpTools: ["deploy_release"],
      keyIds: ["k1"],
    }),
    usage("", {
      requestCount: 15,
      allowedRequests: 15,
      usdMicros: 100_000,
      models: ["claude-sonnet-4", "gpt-5"],
      keyIds: ["k1", "k2"],
    }),
  ];

  const hiddenRevoked = buildGatewayTopology({
    ...BASE,
    tokens,
    showRevoked: false,
    byGateway,
  });
  assert.equal(hiddenRevoked.preview, false);
  assert.deepEqual(
    hiddenRevoked.gateways.map((g) => [g.name, g.state]),
    [
      ["aws-vpc-prod", "active"],
      ["local", "active"],
      ["gcp-idle", "idle"],
      ["azure-new", "never"],
    ],
  );
  assert.equal(hiddenRevoked.controlPlane.activeTokens, 3);
  // Deduplicated endpoints: k1, k2 (revoked); models claude-sonnet-4, gpt-5; tool mcp:deploy_release.
  assert.deepEqual(
    hiddenRevoked.callers.map((c) => [c.label, c.revoked]),
    [
      ["ci-agent", false],
      ["old-bot", true],
    ],
  );
  assert.deepEqual(
    hiddenRevoked.targets.map((t) => [t.kind, t.label]),
    [
      ["model", "claude-sonnet-4"],
      ["model", "gpt-5"],
      ["mcp", "mcp:deploy_release"],
    ],
  );

  const shownRevoked = buildGatewayTopology({
    ...BASE,
    tokens,
    showRevoked: true,
    byGateway,
  });
  assert.ok(shownRevoked.gateways.some((g) => g.name === "old-gw" && g.state === "revoked"));
});

test("buildGatewayTopology sorts, filters, caps gateways, and overflows callers/targets", () => {
  const tokens = Array.from({ length: 54 }, (_, i) =>
    tok(`tok-${String(i).padStart(4, "0")}`, `gw-${String(i).padStart(2, "0")}`),
  );
  const byGateway = [
    usage("tok-0005", {
      requestCount: 500,
      usdMicros: 2_000_000,
      keyIds: Array.from({ length: 11 }, (_, i) => `key-${i}`),
      models: Array.from({ length: 13 }, (_, i) => `model-${String(i).padStart(2, "0")}`),
    }),
  ];

  const layout = buildGatewayTopology({
    ...BASE,
    tokens,
    showRevoked: false,
    byGateway,
  });
  assert.equal(layout.gateways.length, 50);
  assert.equal(layout.hiddenGateways, 4);
  assert.equal(layout.totalGateways, 54);
  assert.equal(layout.gateways[0].tokenId, "tok-0005");
  assert.equal(layout.callers.at(-1)?.kind, "overflow");
  assert.equal(layout.callers.at(-1)?.label, "+3 more callers");
  assert.equal(layout.callers.at(-1)?.clickable, true);
  assert.equal(layout.allCallers.length, 11);
  assert.equal(layout.targets.at(-1)?.id, "target:overflow:models");
  assert.equal(layout.targets.at(-1)?.kind, "overflow");
  assert.equal(layout.targets.at(-1)?.label, "+3 more models");
  assert.equal(layout.targets.at(-1)?.clickable, true);
  assert.equal(layout.allModels.length, 13);

  // No vertical overlap within any column and control plane sits cleanly below network box.
  for (const col of [layout.callers, layout.gateways, layout.targets]) {
    for (let i = 1; i < col.length; i++) {
      assert.ok(col[i].y >= col[i - 1].y + col[i - 1].h, `overlap at index ${i}`);
    }
  }
  assert.ok(layout.controlPlane.y > layout.networkBox.y + layout.networkBox.h);

  const filtered = buildGatewayTopology({
    ...BASE,
    tokens,
    showRevoked: false,
    byGateway,
    filterText: "gw-05",
  });
  assert.equal(filtered.gateways.length, 1);
  assert.equal(filtered.gateways[0].name, "gw-05");
  assert.equal(filtered.hiddenGateways, 0);
});

test("buildGatewayTopology scales columns cleanly across widths", () => {
  const tokens = [tok("tok-aws1", "aws-vpc-prod")];
  const byGateway = [
    usage("tok-aws1", {
      requestCount: 10,
      allowedRequests: 10,
      models: ["claude-sonnet-4"],
      keyIds: ["k1"],
    }),
  ];
  for (const w of [680, 1200, 1400]) {
    const layout = buildGatewayTopology({
      ...BASE,
      tokens,
      showRevoked: false,
      byGateway,
      width: w,
    });
    assert.equal(layout.width, w);
    const c = layout.callers[0];
    const g = layout.gateways[0];
    const t = layout.targets[0];
    assert.equal(c.w, t.w);
    assert.ok(Math.abs(g.w - c.w) <= 2, `columns must stay equal width at ${w}`);
    assert.ok(c.x + c.w < g.x, `caller overlaps gateway at width ${w}`);
    assert.ok(g.x + g.w < t.x, `gateway overlaps target at width ${w}`);
    assert.equal(layout.controlPlane.trunkX, g.x + g.w / 2);
    assert.equal(layout.colX.callers, c.x);
    assert.equal(layout.colX.gateways, g.x);
    assert.equal(layout.colX.targets, t.x);
    assert.ok(t.x + t.w <= layout.networkBox.x + layout.networkBox.w);
  }
});

test("buildGatewayTopology propagates lastSeenVersion on remote gateway nodes only", () => {
  const layout = buildGatewayTopology({
    ...BASE,
    tokens: [
      tok("tok-v", "aws-prod", { lastSeenVersion: "1.8.1" }),
      tok("tok-none", "gcp-prod"),
    ],
    showRevoked: false,
    byGateway: [usage("", { requestCount: 1, allowedRequests: 1 })],
  });
  const byId = new Map(layout.gateways.map((g) => [g.id, g]));
  assert.equal(byId.get("gw:tok-v")?.lastSeenVersion, "1.8.1");
  assert.equal(byId.get("gw:tok-none")?.lastSeenVersion, "");
  assert.equal(byId.get("gw:local")?.lastSeenVersion, "");
});

test("buildGatewayTopology splits inline gateways and passive OTLP sinks with solid edges", () => {
  const layout = buildGatewayTopology({
    ...BASE,
    maxOtlpTokens: 15,
    tokens: [
      tok("tok-gw", "aws-prod", { kind: "gateway", lastSeenVersion: "1.8.1" }),
      tok("tok-otlp", "anthropic-otlp", { kind: "otlp", lastSeenVersion: "2.0.0" }),
    ],
    showRevoked: false,
    byGateway: [
      usage("tok-gw", {
        requestCount: 100,
        allowedRequests: 100,
        models: ["claude-sonnet-4"],
        keyIds: ["k1"],
      }),
      usage("tok-otlp", {
        requestCount: 50,
        allowedRequests: 50,
        models: ["claude-sonnet-4"],
        mcpTools: ["ToolSearch"],
      }),
    ],
  });
  const byId = new Map(layout.gateways.map((g) => [g.id, g]));
  const gw = byId.get("gw:tok-gw")!;
  const otlp = byId.get("gw:tok-otlp")!;
  assert.equal(gw.kind, "gateway");
  assert.equal(gw.lastSeenVersion, "1.8.1");
  assert.equal(otlp.kind, "otlp");
  assert.equal(otlp.lastSeenVersion, "");
  assert.ok(otlp.y >= gw.y + gw.h + 50, "OTLP group sits below inline gateways with heading gap");
  assert.ok(layout.otlpGroupHeaderY !== null);
  assert.ok(
    otlp.y - layout.otlpGroupHeaderY <= 12,
    "OTLP heading stays anchored closely above the first OTLP box",
  );
  assert.ok(
    layout.otlpGroupHeaderY - (gw.y + gw.h + 10) >= 30,
    "OTLP heading sits well below the ext_authz bypass exit line",
  );
  assert.equal(layout.controlPlane.activeTokens, 1);
  assert.equal(layout.controlPlane.activeOtlpTokens, 1);
  assert.equal(layout.controlPlane.maxOtlpTokens, 15);
  assert.equal(layout.controlPlane.hasInlineGateways, true);
  assert.equal(layout.controlPlane.hasOtlpSinks, true);
  assert.ok(layout.controlPlane.inlineTrunkPath.length > 0);
  const netBottom = layout.networkBox.y + layout.networkBox.h;
  assert.equal(
    layout.controlPlane.otlpTrunkPath,
    `M ${layout.controlPlane.otlpArrowX} ${otlp.cy} L ${layout.controlPlane.otlpArrowX} ${netBottom}`,
  );
  assert.equal(layout.controlPlane.otlpArrowTopY, netBottom);

  const edgeToModel = layout.targetEdges.filter((e) => e.endpointId === "model:claude-sonnet-4");
  assert.equal(edgeToModel.length, 2);
  assert.equal(edgeToModel.find((e) => e.gatewayId === "gw:tok-gw")?.dashed, false);
  assert.equal(edgeToModel.find((e) => e.gatewayId === "gw:tok-otlp")?.dashed, false);

  // OTLP-only topology omits ext_authz and routes a single one-way OTLP channel.
  const otlpOnly = buildGatewayTopology({
    ...BASE,
    tokens: [tok("tok-otlp", "anthropic-otlp", { kind: "otlp" })],
    showRevoked: false,
    byGateway: [usage("tok-otlp", { requestCount: 5, allowedRequests: 5, models: ["claude-sonnet-4"] })],
  });
  assert.equal(otlpOnly.controlPlane.hasInlineGateways, false);
  assert.equal(otlpOnly.controlPlane.hasOtlpSinks, true);
  assert.equal(otlpOnly.controlPlane.activeTokens, 0);
  assert.equal(otlpOnly.controlPlane.activeOtlpTokens, 1);
});

test("buildGatewayTopology collapses >3 MCP tools into one clickable summary node", () => {
  const manyMcpTools = Array.from({ length: 12 }, (_, i) => `tool-${String(i).padStart(2, "0")}`);
  const collapsed = buildGatewayTopology({
    ...BASE,
    tokens: [
      tok("tok-gw", "aws-prod", { kind: "gateway" }),
      tok("tok-otlp", "anthropic-otlp", { kind: "otlp" }),
    ],
    showRevoked: false,
    byGateway: [
      usage("tok-gw", {
        requestCount: 10,
        allowedRequests: 10,
        models: ["claude-sonnet-4", "claude-opus-4"],
        mcpTools: manyMcpTools.slice(0, 8),
      }),
      usage("tok-otlp", {
        requestCount: 5,
        allowedRequests: 5,
        models: ["claude-sonnet-4"],
        mcpTools: manyMcpTools.slice(4),
      }),
    ],
  });

  assert.equal(collapsed.targets.length, 3);
  const summary = collapsed.targets.find((t) => t.id === "target:mcp-summary");
  assert.ok(summary, "expected MCP tools summary pill");
  assert.equal(summary.kind, "mcp");
  assert.equal(summary.label, "MCP tools (12)");
  assert.equal(summary.clickable, true);
  assert.deepEqual(new Set(summary.gatewayIds), new Set(["gw:tok-gw", "gw:tok-otlp"]));
  assert.equal(collapsed.allMcpTools.length, 12);
  assert.equal(collapsed.allModels.length, 2);
  const summaryEdges = collapsed.targetEdges.filter((e) => e.endpointId === "target:mcp-summary");
  assert.deepEqual(new Set(summaryEdges.map((e) => e.gatewayId)), new Set(["gw:tok-gw", "gw:tok-otlp"]));

  const fewMcpTools = buildGatewayTopology({
    ...BASE,
    tokens: [tok("tok-gw", "aws-prod", { kind: "gateway" })],
    showRevoked: false,
    byGateway: [
      usage("tok-gw", {
        requestCount: 10,
        allowedRequests: 10,
        models: ["claude-sonnet-4", "claude-opus-4"],
        mcpTools: ["tool-a", "tool-b", "tool-c"],
      }),
    ],
  });
  assert.equal(fewMcpTools.targets.length, 5);
  assert.equal(fewMcpTools.targets.find((t) => t.id === "target:mcp-summary"), undefined);
  assert.ok(fewMcpTools.targets.some((t) => t.label === "mcp:tool-a"));
});

test("buildGatewayTopology renders passive OTLP actors in the CALLERS column", () => {
  const layout = buildGatewayTopology({
    ...BASE,
    tokens: [tok("tok-otlp", "anthropic-otlp", { kind: "otlp" })],
    showRevoked: false,
    byGateway: [
      usage("tok-otlp", {
        requestCount: 12,
        allowedRequests: 12,
        models: ["claude-opus-4-6"],
        keyIds: [],
        actors: [{ actorId: "alice@example.com", authType: "otlp_claude_code" }],
      }),
    ],
  });
  const caller = layout.callers.find((c) => c.id === "caller:actor:otlp_claude_code:alice@example.com");
  assert.ok(caller, "expected passive OTLP actor caller node");
  assert.equal(caller.label, "otlp_claude_code:alice@example.com");
  assert.deepEqual(caller.gatewayIds, ["gw:tok-otlp"]);
  assert.ok(
    layout.callerEdges.some(
      (e) => e.endpointId === caller.id && e.gatewayId === "gw:tok-otlp",
    ),
    "expected edge connecting actor caller node to OTLP sink",
  );
  assert.deepEqual(layout.gateways[0].actors, [{ actorId: "alice@example.com", authType: "otlp_claude_code" }]);
});

test("helpers format compact request counts and truncate labels", () => {
  assert.equal(formatCompactRequests(42), "42 req");
  assert.equal(formatCompactRequests(1460), "1.5k req");
  assert.equal(formatCompactRequests(2_300_000), "2.3M req");
  assert.equal(truncateLabel("short", 10), "short");
  assert.equal(truncateLabel("very-long-model-name", 12), "very-long...");
});
