import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  applyGrantRevoked,
  grantDisplayName,
  isGrantActive,
  revokeGrantErrorMessage,
  type OAuthGrantSummary,
} from "./oauthgrants";

const baseGrant: OAuthGrantSummary = {
  grantId: "og-1",
  userId: "u-1",
  enterpriseId: "ent-1",
  clientId: "https://claude.ai/client.json",
  clientName: "Claude",
  scopes: ["agent.agents:read"],
  agentSelectors: ["support.*"],
  datasetSelectors: [],
  subjectSelectors: [],
  memoryScope: "",
  approvers: [],
  quorum: "",
  approvalTtlSeconds: 0,
  resource: "https://jennah.example/mcp",
  createdAt: "2026-12-24T00:00:00Z",
  lastUsedAt: "",
  revokedAt: "",
};

test("grant helpers format display name, active status, and revocation update", () => {
  assert.equal(grantDisplayName(baseGrant), "Claude");
  assert.equal(grantDisplayName({ ...baseGrant, clientName: "  " }), baseGrant.clientId);
  assert.equal(isGrantActive(baseGrant), true);

  const updated = applyGrantRevoked([baseGrant], "og-1", "2026-12-24T01:00:00Z");
  assert.equal(isGrantActive(updated[0]), false);
  assert.equal(updated[0].revokedAt, "2026-12-24T01:00:00Z");
});

test("revokeGrantErrorMessage handles backend text and statuses", () => {
  assert.equal(revokeGrantErrorMessage(403, { message: "admin only" }), "admin only");
  assert.match(revokeGrantErrorMessage(403, null), /permission/);
  assert.match(revokeGrantErrorMessage(404, null), /not found/);
  assert.equal(revokeGrantErrorMessage(500, {}), "Could not revoke connected app (500).");
});

test("oauth revoke route wires through backend.revokeOAuthGrant", () => {
  const src = readFileSync(
    new URL("../app/api/oauth/grants/[grantId]/revoke/route.ts", import.meta.url),
    "utf8",
  );
  assert.match(src, /revokeOAuthGrant\(token, grantId\)/);
});
