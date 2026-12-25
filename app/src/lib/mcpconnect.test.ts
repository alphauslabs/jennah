import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  authorizationHeader,
  connectRefusal,
  mcpConnectable,
  mcpEndpointUrl,
  mcpKeyRequest,
  parseMcpConnect,
  publicApiBase,
  splitApprovers,
  type McpConnect,
} from "./mcpconnect";
import { selectorMatches } from "./selectors";

const agentOnly: McpConnect = { agents: ["support.bot-01"], subjects: [], datasets: [], memory: "support.bot-01", approvers: [], quorum: "any" };

test("an agent connection reads and remembers into that agent only", () => {
  const r = mcpKeyRequest(agentOnly);
  assert.deepEqual(r.selectors, { agentSelectors: ["support.bot-01"], datasetSelectors: [], subjectSelectors: [] });
  assert.deepEqual(r.scopes, ["agent.agents:read", "agent.memory:read", "agent.memory:write"]);
  assert.equal(r.label, "MCP: support.bot-01");
  assert.equal(mcpEndpointUrl("https://jennah.alphaus.cloud/", agentOnly), "https://jennah.alphaus.cloud/mcp?memory=support.bot-01");
});

test("memory reads over several scopes with no write target get no memory write", () => {
  const c: McpConnect = { ...agentOnly, agents: ["support.*"], subjects: ["acme.user.*"], memory: "" };
  const r = mcpKeyRequest(c);
  assert.deepEqual(r.selectors, { agentSelectors: ["support.*"], datasetSelectors: [], subjectSelectors: ["acme.user.*"] });
  assert.deepEqual(r.scopes, ["agent.agents:read", "agent.memory:read"]);
  assert.equal(mcpEndpointUrl("https://jennah.alphaus.cloud", c), "https://jennah.alphaus.cloud/mcp");
});

test("datasets add their read reach and permissions, and nothing that writes", () => {
  const r = mcpKeyRequest({ ...agentOnly, datasets: ["guardrail.e2e.*"] });
  assert.deepEqual(r.selectors.datasetSelectors, ["guardrail.e2e.*"]);
  assert.deepEqual(r.scopes, ["agent.agents:read", "agent.memory:read", "agent.memory:write",
    "datastore.datasets:read", "datastore.schema:read", "datastore.data:read"]);
  const only = mcpKeyRequest({ ...agentOnly, agents: [], memory: "", datasets: ["guardrail.e2e.*"] });
  assert.deepEqual(only.scopes, ["datastore.datasets:read", "datastore.schema:read", "datastore.data:read"]);
  assert.notEqual(mcpConnectable({ ...agentOnly, agents: [], memory: "" }), null);
  assert.equal(mcpConnectable({ ...agentOnly, agents: [], memory: "", datasets: ["x.*"] }), null);
});

test("approval permissions and policy come only with approvers", () => {
  const c = { ...agentOnly, approvers: ["lead@acme.example", "ops@acme.example"], quorum: "all" as const };
  const r = mcpKeyRequest(c);
  assert.ok(r.scopes.includes("approval.requests:create") && r.scopes.includes("approval.requests:read"));
  assert.equal(
    mcpEndpointUrl("https://jennah.alphaus.cloud", c),
    "https://jennah.alphaus.cloud/mcp?memory=support.bot-01&approver=lead%40acme.example&approver=ops%40acme.example&quorum=all",
  );
});

test("the body is parsed strictly, and the write target must be among what is read", () => {
  assert.deepEqual(parseMcpConnect({}), { ok: true, value: { agents: [], subjects: [], datasets: [], gatewayRead: false, memory: "", approvers: [], quorum: "any" } });
  assert.deepEqual(
    parseMcpConnect({ agents: ["support.*"], memory: "support.bot-01", approvers: [" Lead@Acme.example ", "lead@acme.example"], quorum: "ALL" }),
    { ok: true, value: { agents: ["support.*"], subjects: [], datasets: [], gatewayRead: false, memory: "support.bot-01", approvers: ["lead@acme.example"], quorum: "all" } },
  );
  for (const bad of [
    { approvers: ["not an address"] }, { approvers: ["a@b.c&quorum=any"] }, { quorum: "most" },
    { datasets: ["bad selector!"] }, { agents: ["support.*"], memory: "billing.bot" }, { memory: "support.bot-01" },
  ]) {
    assert.equal(parseMcpConnect(bad).ok, false, JSON.stringify(bad));
  }
});

test("selectors match as the platform matches them", () => {
  assert.ok(selectorMatches("*", "anything"));
  assert.ok(selectorMatches("support.*", "support.bot-01"));
  assert.ok(selectorMatches("support.*", "support"));
  assert.ok(!selectorMatches("support.*", "supportive"));
  assert.ok(selectorMatches("support.bot-01", "support.bot-01"));
  assert.ok(!selectorMatches("support.bot-01", "support.bot-02"));
});

test("the public origin defaults when the deployment names none", () => {
  assert.equal(publicApiBase(undefined), "https://jennah.alphaus.cloud");
  assert.equal(publicApiBase(" https://api.example.test/ "), "https://api.example.test");
});

// The route handler imports next/server, which does not resolve under plain node,
// so its wiring is checked from source, as the approval routes are.
test("the connect route mints through the tested plan and passes refusals through", () => {
  assert.match(readFileSync(new URL("../app/api/mcp-connect/route.ts", import.meta.url), "utf8"), /handleMcpConnect\(req\)/);
  const src = readFileSync(new URL("./mcpconnecthandler.ts", import.meta.url), "utf8")
    .replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
  assert.match(src, /parseMcpConnect\(raw\)/);
  assert.match(src, /mcpConnectable\(parsed\.value\)/);
  assert.match(src, /mcpKeyRequest\(parsed\.value\)/);
  assert.match(src, /createApiKey\(token, plan\.label, undefined, plan\.selectors, plan\.scopes\)/);
  assert.match(src, /mcpEndpointUrl\(publicApiBase\(process\.env\.JENNAH_PUBLIC_API_BASE\), parsed\.value\)/);
  assert.match(src, /message: e\.serverMessage/);
});

test("the header is shown as the line a host is configured with", () => {
  assert.equal(authorizationHeader("jennah_sk_abc"), "Authorization: Bearer jennah_sk_abc");
});

test("the list fields accept commas, spaces and new lines", () => {
  assert.deepEqual(splitApprovers(" a@x.io, b@x.io\nc@x.io  "), ["a@x.io", "b@x.io", "c@x.io"]);
  assert.deepEqual(splitApprovers("   "), []);
});

test("a refusal names what was refused, in the platform's words when it gave them", () => {
  assert.equal(connectRefusal(403, { message: "cannot grant agent reach over billing.bot" }), "cannot grant agent reach over billing.bot");
  assert.match(connectRefusal(403, null), /reach does not cover everything you chose/);
  assert.equal(connectRefusal(502, {}), "Could not create the key (502).");
});

test("gateway-only MCP key mints without memory or dataset selectors", () => {
  const parsed = parseMcpConnect({ gatewayRead: true });
  assert.equal(parsed.ok, true);
  if (!parsed.ok) return;
  assert.equal(parsed.value.gatewayRead, true);
  assert.equal(mcpConnectable(parsed.value), null);
  const req = mcpKeyRequest(parsed.value);
  assert.equal(req.label, "MCP: Agent Gateway");
  assert.deepEqual(req.scopes, ["gateway.policies:read", "gateway.budgets:read", "gateway.events:read"]);
  assert.deepEqual(req.selectors, { agentSelectors: [], datasetSelectors: [], subjectSelectors: [] });
  assert.equal(mcpEndpointUrl("https://jennah.alphaus.cloud", parsed.value), "https://jennah.alphaus.cloud/mcp");
});

test("combined memory, dataset, and gateway MCP key includes all requested scopes", () => {
  const parsed = parseMcpConnect({
    agents: ["support.bot-01"],
    datasets: ["orders"],
    memory: "support.bot-01",
    gatewayRead: true,
  });
  assert.equal(parsed.ok, true);
  if (!parsed.ok) return;
  assert.equal(mcpConnectable(parsed.value), null);
  const req = mcpKeyRequest(parsed.value);
  assert.deepEqual(req.scopes, [
    "agent.agents:read",
    "agent.memory:read",
    "agent.memory:write",
    "datastore.datasets:read",
    "datastore.schema:read",
    "datastore.data:read",
    "gateway.policies:read",
    "gateway.budgets:read",
    "gateway.events:read",
  ]);
});

test("omitting gatewayRead or setting it false preserves existing behavior", () => {
  for (const raw of [{}, { gatewayRead: false }]) {
    const parsed = parseMcpConnect(raw);
    assert.equal(parsed.ok, true);
    if (!parsed.ok) return;
    assert.equal(parsed.value.gatewayRead, false);
    assert.notEqual(mcpConnectable(parsed.value), null);
    assert.deepEqual(mcpKeyRequest(parsed.value).scopes, []);
  }
  const omitted = mcpKeyRequest(agentOnly);
  assert.ok(!omitted.scopes.some((s) => s.startsWith("gateway.")));
});
