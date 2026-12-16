import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const ROUTES = ["policies/route.ts", "budgets/route.ts", "events/route.ts", "usage/route.ts"];

test("every gateway BFF route requires a fresh session token and maps 403", () => {
  for (const rel of ROUTES) {
    const src = fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
    assert.match(src, /freshAccessToken\(session\)/, `${rel} must call freshAccessToken`);
    assert.match(src, /status:\s*401/, `${rel} must return 401 when unauthenticated`);
    assert.match(src, /status:\s*403/, `${rel} must relay 403 forbidden`);
  }
});

test("gateway policies and budgets BFF routes expose GET, PUT, and DELETE", () => {
  for (const rel of ["policies/route.ts", "budgets/route.ts"]) {
    const src = fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
    assert.match(src, /export async function GET/, `${rel} missing GET`);
    assert.match(src, /export async function PUT/, `${rel} missing PUT`);
    assert.match(src, /export async function DELETE/, `${rel} missing DELETE`);
  }
});
