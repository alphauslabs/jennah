import test from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";
import {
  isSameOriginRequest,
  normalizeOrigin,
  resolveExternalOrigin,
  safeLocalPath,
} from "./httpcore";

test("normalizeOrigin accepts canonical http/https origins and rejects invalid or credentialed values", () => {
  assert.equal(normalizeOrigin("https://App.Jennah.Example.com/foo?bar=1"), "https://app.jennah.example.com");
  assert.equal(normalizeOrigin("http://localhost:3001/"), "http://localhost:3001");
  assert.equal(normalizeOrigin("https://example.com:443"), "https://example.com");

  for (const bad of [
    null,
    undefined,
    "",
    "null",
    "javascript:alert(1)",
    "ftp://example.com",
    "https://user:pass@example.com",
    "https://evil.com\r\nX-Test: 1",
    "not-a-url",
  ]) {
    assert.equal(normalizeOrigin(bad), null, `expected null for ${JSON.stringify(bad)}`);
  }
});

test("resolveExternalOrigin prefers configured UI_ORIGIN over spoofed request headers", () => {
  assert.equal(
    resolveExternalOrigin({
      uiOrigin: "https://console.jennah.dev/",
      forwardedProto: "http",
      forwardedHost: "evil.com",
      host: "also-evil.com",
      fallbackOrigin: "http://0.0.0.0:8080",
    }),
    "https://console.jennah.dev",
  );
});

test("resolveExternalOrigin falls back to sanitized headers when UI_ORIGIN is unset", () => {
  assert.equal(
    resolveExternalOrigin({
      uiOrigin: "",
      forwardedProto: "https, http",
      host: "localhost:3001, evil.com",
      forwardedHost: "ignored.example",
      fallbackOrigin: "http://0.0.0.0:8080",
    }),
    "https://localhost:3001",
  );

  // Malformed Host / proto headers never throw and fall back cleanly.
  assert.equal(
    resolveExternalOrigin({
      uiOrigin: "",
      forwardedProto: "javascript",
      host: "evil.com/path",
      forwardedHost: "bad@host",
      fallbackOrigin: "http://localhost:3000",
    }),
    "http://localhost:3000",
  );
});

test("safeLocalPath allows same-origin local paths and rejects open-redirect tricks", () => {
  assert.equal(safeLocalPath("/datasets/sales?tab=rows#top"), "/datasets/sales?tab=rows#top");
  assert.equal(safeLocalPath("/"), "/");
  assert.equal(safeLocalPath("/invite?token=abc"), "/invite?token=abc");

  for (const bad of [
    null,
    undefined,
    "",
    "https://evil.com",
    "//evil.com",
    "///evil.com",
    "/\\evil.com",
    "/\t/evil.com",
    "/\n/evil.com",
    "/\r/evil.com",
    "/memories\x00/evil",
    "memories/abc",
  ]) {
    assert.equal(safeLocalPath(bad), "/", `expected fallback for ${JSON.stringify(bad)}`);
    assert.equal(safeLocalPath(bad, ""), "", `expected empty fallback for ${JSON.stringify(bad)}`);
  }
});

test("isSameOriginRequest validates Origin, Referer, and Sec-Fetch-Site fail-closed", () => {
  const expectedOrigin = "https://console.jennah.dev";

  assert.equal(isSameOriginRequest({ expectedOrigin, origin: "https://console.jennah.dev" }), true);
  assert.equal(isSameOriginRequest({ expectedOrigin, origin: "https://evil.com" }), false);
  assert.equal(isSameOriginRequest({ expectedOrigin, origin: "null" }), false);
  // Origin takes precedence over Referer even if Referer matches.
  assert.equal(
    isSameOriginRequest({
      expectedOrigin,
      origin: "https://evil.com",
      referer: "https://console.jennah.dev/team",
    }),
    false,
  );

  // Absent Origin falls back to Referer.
  assert.equal(
    isSameOriginRequest({ expectedOrigin, referer: "https://console.jennah.dev/settings?tab=domains" }),
    true,
  );
  assert.equal(
    isSameOriginRequest({ expectedOrigin, referer: "https://evil.com/phish" }),
    false,
  );

  // Absent both Origin and Referer: only Sec-Fetch-Site: same-origin passes.
  assert.equal(isSameOriginRequest({ expectedOrigin, secFetchSite: "same-origin" }), true);
  assert.equal(isSameOriginRequest({ expectedOrigin, secFetchSite: "same-site" }), false);
  assert.equal(isSameOriginRequest({ expectedOrigin, secFetchSite: "cross-site" }), false);
  assert.equal(isSameOriginRequest({ expectedOrigin }), false);
});

function walkRouteFiles(dir: string): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir)) {
    const full = path.join(dir, entry);
    if (statSync(full).isDirectory()) {
      out.push(...walkRouteFiles(full));
    } else if (entry === "route.ts") {
      out.push(full);
    }
  }
  return out;
}

const stripComments = (s: string) =>
  s.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

test("every mutating API route handler enforces requireSameOrigin", () => {
  const apiRoot = path.resolve(import.meta.dirname, "../app/api");
  const routeFiles = walkRouteFiles(apiRoot);
  assert.ok(routeFiles.length > 0, "expected API route files");

  let checkedHandlers = 0;
  for (const file of routeFiles) {
    const rel = path.relative(apiRoot, file);
    const code = stripComments(readFileSync(file, "utf8"));
    const handlers = [...code.matchAll(/export\s+async\s+function\s+(GET|POST|PUT|PATCH|DELETE)\s*\(/g)];
    for (let i = 0; i < handlers.length; i++) {
      const verb = handlers[i]![1]!;
      if (verb === "GET") continue;
      checkedHandlers++;
      const start = handlers[i]!.index!;
      const end = i + 1 < handlers.length ? handlers[i + 1]!.index! : code.length;
      const body = code.slice(start, end);
      assert.match(
        body,
        /requireSameOrigin\(/,
        `${rel} ${verb} handler must call requireSameOrigin(req)`,
      );
    }
  }
  assert.ok(checkedHandlers >= 30, `expected at least 30 mutating handlers, found ${checkedHandlers}`);
});

test("OAuth login/callback routes bind callback redemption to LOGIN_PENDING_COOKIE", () => {
  const loginSrc = stripComments(
    readFileSync(path.resolve(import.meta.dirname, "../app/api/auth/login/route.ts"), "utf8"),
  );
  const callbackSrc = stripComments(
    readFileSync(path.resolve(import.meta.dirname, "../app/api/auth/callback/route.ts"), "utf8"),
  );
  assert.match(loginSrc, /cookies\.set\(LOGIN_PENDING_COOKIE/);
  assert.match(callbackSrc, /cookies\.get\(LOGIN_PENDING_COOKIE\)/);
  assert.match(callbackSrc, /cookies\.delete\(LOGIN_PENDING_COOKIE\)/);
});

test("refresh route sanitizes its redirect target through sanitizeRefreshTarget", () => {
  const refreshSrc = stripComments(
    readFileSync(path.resolve(import.meta.dirname, "../app/api/auth/refresh/route.ts"), "utf8"),
  );
  assert.match(refreshSrc, /sanitizeRefreshTarget\(/);
});
