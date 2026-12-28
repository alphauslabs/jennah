import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const ROUTES = ["policies/route.ts", "budgets/route.ts", "events/route.ts", "usage/route.ts", "usage/series/route.ts", "tokens/route.ts", "tokens/[tokenId]/route.ts", "prices/route.ts", "prices/resolve/route.ts"];

test("every gateway BFF route requires a fresh session token and maps 403", () => {
  for (const rel of ROUTES) {
    const src = fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
    assert.match(src, /freshAccessToken\(session\)/, `${rel} must call freshAccessToken`);
    assert.match(src, /status:\s*401/, `${rel} must return 401 when unauthenticated`);
    assert.match(src, /status:\s*403/, `${rel} must relay 403 forbidden`);
  }
});

test("gateway policies, budgets, and prices BFF routes expose GET, PUT, and DELETE", () => {
  for (const rel of ["policies/route.ts", "budgets/route.ts", "prices/route.ts"]) {
    const src = fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
    assert.match(src, /export async function GET/, `${rel} missing GET`);
    assert.match(src, /export async function PUT/, `${rel} missing PUT`);
    assert.match(src, /export async function DELETE/, `${rel} missing DELETE`);
  }
});

test("gateway token routes list, create, and revoke, and the events route filters by gateway", () => {
  const read = (rel: string) => fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
  const tokens = read("tokens/route.ts");
  assert.match(tokens, /export async function GET/);
  assert.match(tokens, /export async function POST/);
  assert.match(tokens, /"Cache-Control": "no-store"/, "the raw token must not be cached");
  assert.match(read("tokens/[tokenId]/route.ts"), /export async function DELETE/);
  assert.match(read("events/route.ts"), /gatewayTokenId: sp\.get\("gatewayTokenId"\)/);
  assert.match(read("events/route.ts"), /actorId: sp\.get\("actorId"\)/);
});

test("gateway usage series BFF route validates granularity and maps unimplemented to 501", () => {
  const src = fs.readFileSync(path.join(import.meta.dirname, "usage/series/route.ts"), "utf8");
  assert.match(src, /export async function GET/);
  assert.match(src, /invalid_granularity/);
  assert.match(src, /getGatewayUsageSeries/);
  assert.match(src, /status:\s*501/);
});

test("gateway dashboard BFF routes forward fresh=1 to bypassCache", () => {
  for (const rel of ["usage/route.ts", "usage/series/route.ts", "events/route.ts"]) {
    const src = fs.readFileSync(path.join(import.meta.dirname, rel), "utf8");
    assert.match(src, /sp\.get\("fresh"\)/, `${rel} must parse fresh query param`);
    assert.match(src, /bypassCache/, `${rel} must forward bypassCache`);
  }
});

test("gateway usage and series BFF routes forward month and caller filter params", () => {
  const usageSrc = fs.readFileSync(path.join(import.meta.dirname, "usage/route.ts"), "utf8");
  assert.match(usageSrc, /sp\.get\("month"\)/);
  assert.match(usageSrc, /invalid_month/);
  assert.match(usageSrc, /status === 400/);

  const seriesSrc = fs.readFileSync(path.join(import.meta.dirname, "usage/series/route.ts"), "utf8");
  for (const name of ["actorId", "userId", "keyIds", "actorIds"]) {
    assert.match(seriesSrc, new RegExp(`"${name}"`), `series route must parse ${name}`);
  }
});
