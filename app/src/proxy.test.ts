import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

// Guards on the proxy's protected-route matcher.
//
// WHY THIS READS THE SOURCE instead of importing it. `proxy.ts` imports
// `next/server`, which does not resolve under plain node, and the matcher cannot be
// moved to a dependency-free module either: Next requires `config.matcher` to be
// statically analyzable literals, so a value imported from elsewhere would not be
// read at build time. Parsing the literal is therefore the only way to assert on the
// thing that actually ships.
//
// WHAT IS BEING PROTECTED. The matcher is a fast-path redirect for pages that need a
// session. Listing a path with a `:path*` wildcard also captures everything beneath
// it, and for two entries that would be a serious bug rather than a cosmetic one, so
// both are listed WITHOUT one.

const SRC = readFileSync(new URL("./proxy.ts", import.meta.url), "utf8");

// matcherEntries pulls the literal strings out of the `matcher: [...]` array.
function matcherEntries(): string[] {
  const block = SRC.match(/matcher:\s*\[([\s\S]*?)\]/);
  assert.ok(block, "could not find the matcher array in proxy.ts");
  return [...block[1].matchAll(/"([^"]+)"/g)].map((m) => m[1]);
}

// matches applies the two pattern forms this file actually uses:
//   "/x"         exact path only
//   "/x/:path*"  the prefix and everything beneath it
//
// Deliberately not a general reimplementation of Next's matcher: a partial
// reimplementation that got the general case subtly wrong would give false
// confidence. Any entry using a form beyond these two fails the test below, so this
// stays honest as the file evolves.
function matches(pattern: string, path: string): boolean {
  if (pattern.endsWith("/:path*")) {
    const prefix = pattern.slice(0, -"/:path*".length);
    return path === prefix || path.startsWith(prefix + "/");
  }
  return path === pattern;
}

function isProtected(path: string): boolean {
  return matcherEntries().some((p) => matches(p, path));
}

test("every matcher entry uses a form this test understands", () => {
  for (const p of matcherEntries()) {
    const known = p === "/" || /^\/[a-z-]+$/.test(p) || /^\/[a-z-]+\/:path\*$/.test(p);
    assert.ok(known, `matcher entry ${JSON.stringify(p)} uses a form these guards do not model`);
  }
});

// THE ONE THAT MATTERS. /approvals/decide is what an emailed approval link opens,
// and the approver may have no jennah account at all.
//
// A redirect there does not merely inconvenience them: the capability token lives in
// the URL FRAGMENT, and a redirect DROPS the fragment. They would land on a login
// screen they cannot pass, holding a link stripped of its only credential, and the
// request would then expire fail-closed into a denial nobody chose.
//
// This is exactly what "tidying" `/approvals` into `/approvals/:path*` would do.
test("the public decision page is NOT behind the session guard", () => {
  assert.equal(isProtected("/approvals/decide"), false);
  assert.ok(
    !matcherEntries().includes("/approvals/:path*"),
    "/approvals must not carry a :path* wildcard: it would capture /approvals/decide, " +
      "and the redirect would drop the URL fragment carrying the approver's token",
  );
});

test("the signed-in approvals inbox IS behind the session guard", () => {
  assert.equal(isProtected("/approvals"), true);
});

// The same shape, for the same reason: AWS sends a buyer to /billing/aws/complete
// straight after purchase carrying a single-use handle, and that buyer may have no
// account yet. A bare redirect would discard the handle.
test("the marketplace completion page is NOT behind the session guard", () => {
  assert.equal(isProtected("/billing/aws/complete"), false);
  assert.equal(isProtected("/billing"), true);
  assert.ok(!matcherEntries().includes("/billing/:path*"));
});

// Positive controls, so the assertions above cannot pass because the matcher stopped
// protecting anything at all.
test("the wildcard entries still protect their subtrees", () => {
  for (const path of [
    "/memories",
    "/memories/abc",
    // The subject surface and its detail pages. Worth naming explicitly: a subject
    // scope's detail view renders the memory the platform holds about one person, so
    // an unprotected route here leaks more than a workspace listing would.
    "/subjects",
    "/subjects/acme.user.4821",
    "/datasets/x/y",
    "/team",
    "/mcp",
    "/settings",
    "/onboarding",
  ]) {
    assert.equal(isProtected(path), true, `${path} should be protected`);
  }
  assert.equal(isProtected("/"), true);
  assert.equal(isProtected("/choose-enterprise"), true);
});

// Sign-in and the BFF must never be captured, or the redirect is circular and the
// public API routes stop working.
test("login and API routes are not captured", () => {
  for (const path of ["/login", "/auth/refresh", "/api/auth/callback", "/api/approvals/describe", "/invite"]) {
    assert.equal(isProtected(path), false, `${path} must not be protected`);
  }
});
