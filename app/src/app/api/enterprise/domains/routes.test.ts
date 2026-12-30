import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const strip = (s: string) => s.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const DOMAINS_ROUTE = strip(readFileSync(new URL("./route.ts", import.meta.url), "utf8"));
const VERIFY_ROUTE = strip(readFileSync(new URL("./[domainId]/verify/route.ts", import.meta.url), "utf8"));
const REMOVE_ROUTE = strip(readFileSync(new URL("./[domainId]/route.ts", import.meta.url), "utf8"));
const JOINABLE_ROUTE = strip(readFileSync(new URL("../../joinable-enterprises/route.ts", import.meta.url), "utf8"));
const JOIN_ROUTE = strip(readFileSync(new URL("../../joinable-enterprises/[enterpriseId]/join/route.ts", import.meta.url), "utf8"));
const DOMAINS_UI = strip(readFileSync(new URL("../../../../components/EnterpriseDomains.tsx", import.meta.url), "utf8"));
const JOINABLE_UI = strip(readFileSync(new URL("../../../../components/JoinableEnterprises.tsx", import.meta.url), "utf8"));

test("domain management and join routes never leak access tokens or log them", () => {
  for (const [name, src] of [
    ["domains/route.ts", DOMAINS_ROUTE],
    ["verify/route.ts", VERIFY_ROUTE],
    ["[domainId]/route.ts", REMOVE_ROUTE],
    ["joinable/route.ts", JOINABLE_ROUTE],
    ["join/route.ts", JOIN_ROUTE],
  ] as const) {
    assert.doesNotMatch(src, /console\./, `${name} must not log`);
    assert.doesNotMatch(src, /NextResponse\.json\([^)]*token/i, `${name} must not return tokens`);
  }
});

test("mutating domain and join routes enforce same-origin checks", () => {
  assert.match(DOMAINS_ROUTE, /requireSameOrigin/);
  assert.match(VERIFY_ROUTE, /requireSameOrigin/);
  assert.match(REMOVE_ROUTE, /requireSameOrigin/);
  assert.match(JOIN_ROUTE, /requireSameOrigin/);
});

test("EnterpriseDomains handles paid upgrade prompt and keeps TXT instructions on verify failure", () => {
  assert.match(DOMAINS_UI, /billingHref/);
  assert.match(DOMAINS_UI, /CopyBlock/);
  assert.match(DOMAINS_UI, /ConfirmDialog/);
  assert.match(DOMAINS_UI, /verifyErrors\[d\.domainId\]/);
});

test("JoinableEnterprises hides when empty and reuses /api/auth/switch after join", () => {
  assert.match(JOINABLE_UI, /if \(enterprises\.length === 0\) return null/);
  assert.match(JOINABLE_UI, /\/api\/auth\/switch/);
  assert.match(JOINABLE_UI, /\/api\/joinable-enterprises\//);
});
