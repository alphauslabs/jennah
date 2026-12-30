import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  escapeHtml,
  freshAccessTokenWith,
  handleRefreshRoute,
  refreshApiPath,
  refreshPagePath,
  resolveIdentityWith,
  sanitizeRefreshTarget,
  type RefreshSession,
  type TokenSet,
} from "./authcore";

function makeSession(overrides: Partial<RefreshSession> = {}) {
  let saved = 0;
  let destroyed = 0;
  const session: RefreshSession = {
    accessToken: "at-old",
    refreshToken: "rt-old",
    accessExpiresAt: 0,
    async save() {
      saved++;
    },
    destroy() {
      destroyed++;
    },
    ...overrides,
  };
  return {
    session,
    get saved() {
      return saved;
    },
    get destroyed() {
      return destroyed;
    },
  };
}

class FakeBackendError extends Error {
  status: number;
  constructor(status: number, msg: string) {
    super(msg);
    this.status = status;
  }
}

const isFake401 = (err: unknown) => err instanceof FakeBackendError && err.status === 401;

test("freshAccessTokenWith does not destroy or save session when refresh fails", async () => {
  const s = makeSession({ accessExpiresAt: 0 });
  const inFlight = new Map<string, Promise<TokenSet>>();

  const got = await freshAccessTokenWith(
    s.session,
    async () => {
      throw new FakeBackendError(401, "session invalid");
    },
    inFlight,
    { now: 1_000_000 },
  );

  assert.equal(got, null);
  assert.equal(s.destroyed, 0);
  assert.equal(s.saved, 0);
  assert.equal(s.session.accessToken, "at-old");
  assert.equal(s.session.refreshToken, "rt-old");
  assert.equal(inFlight.size, 0);
});

test("freshAccessTokenWith coalesces parallel calls with the same refresh token", async () => {
  const s1 = makeSession({ accessExpiresAt: 0 });
  const s2 = makeSession({ accessExpiresAt: 0 });
  const s3 = makeSession({ accessExpiresAt: 0 });
  const inFlight = new Map<string, Promise<TokenSet>>();
  let calls = 0;
  let resolveRefresh!: (v: TokenSet) => void;

  const refreshFn = () => {
    calls++;
    return new Promise<TokenSet>((resolve) => {
      resolveRefresh = resolve;
    });
  };

  const p1 = freshAccessTokenWith(s1.session, refreshFn, inFlight, { now: 1_000_000 });
  const p2 = freshAccessTokenWith(s2.session, refreshFn, inFlight, { now: 1_000_000 });
  const p3 = freshAccessTokenWith(s3.session, refreshFn, inFlight, { now: 1_000_000 });

  assert.equal(calls, 1);
  assert.equal(inFlight.size, 1);

  resolveRefresh({ accessToken: "at-new", refreshToken: "rt-new", expiresIn: 3600 });
  const results = await Promise.all([p1, p2, p3]);

  assert.deepEqual(results, ["at-new", "at-new", "at-new"]);
  assert.equal(calls, 1);
  assert.equal(inFlight.size, 0);
  assert.equal(s1.saved, 1);
  assert.equal(s2.saved, 1);
  assert.equal(s3.saved, 1);
});

test("freshAccessTokenWith clears failed in-flight promise so a later retry calls backend again", async () => {
  const inFlight = new Map<string, Promise<TokenSet>>();
  let calls = 0;

  const s1 = makeSession({ accessExpiresAt: 0 });
  const first = await freshAccessTokenWith(
    s1.session,
    async () => {
      calls++;
      throw new FakeBackendError(503, "down");
    },
    inFlight,
    { now: 1_000_000 },
  );
  assert.equal(first, null);
  assert.equal(calls, 1);
  assert.equal(inFlight.size, 0);

  const s2 = makeSession({ accessExpiresAt: 0 });
  const second = await freshAccessTokenWith(
    s2.session,
    async () => {
      calls++;
      return { accessToken: "at-ok", refreshToken: "rt-ok", expiresIn: 3600 };
    },
    inFlight,
    { now: 1_000_000 },
  );
  assert.equal(second, "at-ok");
  assert.equal(calls, 2);
});

test("handleRefreshRoute succeeds, saves tokens, and redirects to destination", async () => {
  let saved: TokenSet | undefined;
  let destroyed = 0;

  const outcome = await handleRefreshRoute({
    retryMatchesDest: false,
    authenticated: true,
    refreshToken: "rt-1",
    refresh: async () => ({ accessToken: "at-2", refreshToken: "rt-2", expiresIn: 3600 }),
    isUnauthorized: isFake401,
    saveTokens: async (t) => {
      saved = t;
    },
    destroySession: () => {
      destroyed++;
    },
  });

  assert.deepEqual(outcome, { kind: "redirect-dest" });
  assert.deepEqual(saved, { accessToken: "at-2", refreshToken: "rt-2", expiresIn: 3600 });
  assert.equal(destroyed, 0);
});

test("handleRefreshRoute clears session and redirects to /login on 401", async () => {
  let destroyed = 0;
  let saved = 0;

  const outcome = await handleRefreshRoute({
    retryMatchesDest: false,
    authenticated: true,
    refreshToken: "rt-1",
    refresh: async () => {
      throw new FakeBackendError(401, "invalid");
    },
    isUnauthorized: isFake401,
    saveTokens: async () => {
      saved++;
    },
    destroySession: () => {
      destroyed++;
    },
  });

  assert.deepEqual(outcome, { kind: "redirect-login" });
  assert.equal(destroyed, 1);
  assert.equal(saved, 0);
});

test("handleRefreshRoute keeps session and returns 503 on non-401 or network error", async () => {
  for (const err of [new FakeBackendError(500, "boom"), new TypeError("fetch failed")]) {
    let destroyed = 0;
    let saved = 0;

    const outcome = await handleRefreshRoute({
      retryMatchesDest: false,
      authenticated: true,
      refreshToken: "rt-1",
      refresh: async () => {
        throw err;
      },
      isUnauthorized: isFake401,
      saveTokens: async () => {
        saved++;
      },
      destroySession: () => {
        destroyed++;
      },
    });

    assert.deepEqual(outcome, { kind: "service-unavailable" });
    assert.equal(destroyed, 0);
    assert.equal(saved, 0);
  }
});

test("handleRefreshRoute clears session before redirecting to /login on retry loop", async () => {
  let destroyed = 0;
  let refreshCalls = 0;

  const outcome = await handleRefreshRoute({
    retryMatchesDest: true,
    authenticated: true,
    refreshToken: "rt-1",
    refresh: async () => {
      refreshCalls++;
      return { accessToken: "at-2", refreshToken: "rt-2", expiresIn: 3600 };
    },
    isUnauthorized: isFake401,
    saveTokens: async () => {},
    destroySession: () => {
      destroyed++;
    },
  });

  assert.deepEqual(outcome, { kind: "redirect-login" });
  assert.equal(destroyed, 1);
  assert.equal(refreshCalls, 0);
});

test("resolveIdentityWith redirects to refresh only on 401 and re-throws transient errors", async () => {
  const now = 1_000_000;
  const fresh = { accessToken: "at-1", refreshToken: "rt-1", accessExpiresAt: now + 300_000 };

  assert.deepEqual(
    await resolveIdentityWith({
      session: fresh,
      whoami: async () => {
        throw new FakeBackendError(401, "expired");
      },
      isUnauthorized: isFake401,
      now,
    }),
    { kind: "redirect-refresh" },
  );

  await assert.rejects(
    resolveIdentityWith({
      session: fresh,
      whoami: async () => {
        throw new FakeBackendError(503, "unavailable");
      },
      isUnauthorized: isFake401,
      now,
    }),
    (e: unknown) => e instanceof FakeBackendError && e.status === 503,
  );

  await assert.rejects(
    resolveIdentityWith({
      session: fresh,
      whoami: async () => {
        throw new TypeError("network down");
      },
      isUnauthorized: isFake401,
      now,
    }),
    (e: unknown) => e instanceof TypeError,
  );
});

test("escapeHtml escapes attribute-breaking characters", () => {
  assert.equal(escapeHtml(`/a?x="1"&y=<2>'3'`), "/a?x=&quot;1&quot;&amp;y=&lt;2&gt;&#39;3&#39;");
});

test("sanitizeRefreshTarget allows safe local paths and rejects unsafe or looping targets", () => {
  assert.equal(sanitizeRefreshTarget("/memories?size=50"), "/memories?size=50");
  assert.equal(
    sanitizeRefreshTarget("/onboarding?returnTo=%2Finvite"),
    "/onboarding?returnTo=%2Finvite",
  );
  assert.equal(sanitizeRefreshTarget("/"), "/");

  for (const bad of [
    null,
    undefined,
    "",
    "https://evil.com",
    "//evil.com",
    "/\\evil.com",
    "/\t/evil.com",
    "/\n/evil.com",
    "/\r/evil.com",
    "/auth/refresh",
    "/auth/refresh?to=/x",
    "/api",
    "/api/auth/refresh",
    "/api/auth/refresh?to=/memories",
  ]) {
    assert.equal(sanitizeRefreshTarget(bad), "/", `expected fallback for ${String(bad)}`);
  }
});

test("refreshPagePath and refreshApiPath encode safe targets and fall back to /", () => {
  assert.equal(refreshPagePath("/memories?size=50"), "/auth/refresh?to=%2Fmemories%3Fsize%3D50");
  assert.equal(refreshApiPath("/memories?size=50"), "/api/auth/refresh?to=%2Fmemories%3Fsize%3D50");
  assert.equal(refreshPagePath("/auth/refresh?to=/x"), "/auth/refresh?to=%2F");
  assert.equal(refreshApiPath("/api/auth/refresh"), "/api/auth/refresh?to=%2F");
  assert.equal(refreshPagePath("https://evil.com"), "/auth/refresh?to=%2F");
  assert.equal(refreshApiPath("//evil.com"), "/api/auth/refresh?to=%2F");
});

test("server component guards bounce through refreshPagePath and RefreshBounce uses location.replace", () => {
  const guardSrc = readFileSync(new URL("./guard.ts", import.meta.url), "utf8");
  const onboardingSrc = readFileSync(
    new URL("../app/onboarding/page.tsx", import.meta.url),
    "utf8",
  );
  const bounceSrc = readFileSync(
    new URL("../components/RefreshBounce.tsx", import.meta.url),
    "utf8",
  );

  assert.match(guardSrc, /redirect\(refreshPagePath\(/);
  assert.doesNotMatch(guardSrc, /\/api\/auth\/refresh/);
  assert.match(onboardingSrc, /redirect\(refreshPagePath\(/);
  assert.doesNotMatch(onboardingSrc, /\/api\/auth\/refresh/);
  assert.match(bounceSrc, /refreshApiPath\(/);
  assert.match(bounceSrc, /window\.location\.replace\(/);
});
