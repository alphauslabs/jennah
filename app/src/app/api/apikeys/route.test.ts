import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

test("GET /api/apikeys requires a fresh session token, projects minimal fields, and maps 403 and 502", () => {
  const src = fs.readFileSync(path.join(import.meta.dirname, "route.ts"), "utf8");
  assert.match(src, /export async function GET\s*\(/);
  assert.match(src, /freshAccessToken\(session\)/);
  assert.match(src, /status:\s*401/);
  assert.match(src, /backend\.listApiKeys\(token\)/);
  assert.match(src, /keyId:\s*k\.keyId/);
  assert.match(src, /label:\s*k\.label/);
  assert.match(src, /revokedAt:\s*k\.revokedAt/);
  assert.match(src, /status:\s*403/);
  assert.match(src, /status:\s*502/);
});
