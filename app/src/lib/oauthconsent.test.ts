import test from "node:test";
import assert from "node:assert/strict";
import {
  buildOAuthApprovePayload,
  consentRefusal,
  parseOAuthConsent,
} from "./oauthconsent";

test("parseOAuthConsent accepts agent reach with memory write target", () => {
  const res = parseOAuthConsent({
    enterpriseId: "ent-1",
    agents: ["support.*"],
    memory: "support.bot-01",
    approvers: ["lead@acme.example"],
    quorum: "all",
    approvalTtlSeconds: 3600,
    gatewayRead: true,
  });
  assert.equal(res.ok, true);
  if (!res.ok) return;
  const payload = buildOAuthApprovePayload(res.value);
  assert.equal(payload.enterpriseId, "ent-1");
  assert.deepEqual(payload.agentSelectors, ["support.*"]);
  assert.equal(payload.memoryScope, "support.bot-01");
  assert.equal(payload.quorum, "all");
  assert.equal(payload.approvalTtlSeconds, 3600);
  assert.ok(payload.scopes.includes("agent.memory:write"));
  assert.ok(payload.scopes.includes("approval.requests:create"));
  assert.ok(payload.scopes.includes("gateway.policies:read"));
  assert.ok(payload.scopes.includes("gateway.budgets:read"));
  assert.ok(payload.scopes.includes("gateway.events:read"));
});

test("parseOAuthConsent accepts gateway-read-only grants without selectors", () => {
  const res = parseOAuthConsent({
    enterpriseId: "ent-1",
    gatewayRead: true,
  });
  assert.equal(res.ok, true);
  if (!res.ok) return;
  const payload = buildOAuthApprovePayload(res.value);
  assert.deepEqual(payload.scopes, [
    "gateway.policies:read",
    "gateway.budgets:read",
    "gateway.events:read",
  ]);
  assert.equal(payload.quorum, "");
  assert.equal(payload.approvalTtlSeconds, 0);
});

test("parseOAuthConsent rejects missing enterprise, empty reach, or bad ttl", () => {
  assert.equal(parseOAuthConsent({ agents: ["a"] }).ok, false);
  assert.equal(parseOAuthConsent({ enterpriseId: "ent-1" }).ok, false);
  assert.equal(
    parseOAuthConsent({ enterpriseId: "ent-1", agents: ["a"], approvalTtlSeconds: 60 }).ok,
    false,
  );
  assert.equal(
    parseOAuthConsent({
      enterpriseId: "ent-1",
      agents: ["a"],
      approvers: ["lead@acme.example"],
      approvalTtlSeconds: 99999999,
    }).ok,
    false,
  );
});

test("consentRefusal prefers backend message and explains 403", () => {
  assert.equal(consentRefusal(403, { message: "denied scope" }), "denied scope");
  assert.match(consentRefusal(403, null), /only grant access and reach/);
});
