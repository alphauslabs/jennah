import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { TtlCache } from "./ttlcache";

function stripComments(src: string): string {
  return src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
}

test("TtlCache caches values until TTL expires and refreshes afterward", async () => {
  let clock = 1_000;
  let calls = 0;
  const cache = new TtlCache<string>(5_000, { now: () => clock });

  const first = await cache.get(async () => `v${++calls}`);
  assert.equal(first, "v1");
  assert.equal(calls, 1);

  clock = 5_999;
  const second = await cache.get(async () => `v${++calls}`);
  assert.equal(second, "v1");
  assert.equal(calls, 1);

  clock = 6_000;
  const third = await cache.get(async () => `v${++calls}`);
  assert.equal(third, "v2");
  assert.equal(calls, 2);
});

test("TtlCache coalesces concurrent cold reads and does not cache failures", async () => {
  let calls = 0;
  const cache = new TtlCache<number>(60_000);

  let release!: (v: number) => void;
  const pending = new Promise<number>((r) => {
    release = r;
  });

  const p1 = cache.get(() => {
    calls++;
    return pending;
  });
  const p2 = cache.get(() => {
    calls++;
    return Promise.resolve(999);
  });
  release(42);
  assert.deepEqual(await Promise.all([p1, p2]), [42, 42]);
  assert.equal(calls, 1);

  // A failure is never cached, and concurrent callers share the failure without
  // triggering a retry storm when shouldRetryFollower is false.
  cache.clear();
  let failCalls = 0;
  let rejectLeader!: (err: Error) => void;
  const failing = new Promise<number>((_, rej) => {
    rejectLeader = rej;
  });
  const f1 = cache.get(() => {
    failCalls++;
    return failing;
  });
  const f2 = cache.get(() => {
    failCalls++;
    return Promise.resolve(7);
  });
  rejectLeader(new Error("503"));
  await assert.rejects(f1, /503/);
  await assert.rejects(f2, /503/);
  assert.equal(failCalls, 1);

  // Subsequent call recovers cleanly.
  assert.equal(await cache.get(async () => 7), 7);
});

test("TtlCache retries waiting followers on caller-specific leader errors and respects clear()", async () => {
  const cache = new TtlCache<string>(60_000, {
    shouldRetryFollower: (err) => err instanceof Error && err.message === "401",
  });

  let rejectLeader!: (err: Error) => void;
  const leaderPromise = new Promise<string>((_, rej) => {
    rejectLeader = rej;
  });

  const leader = cache.get(() => leaderPromise);
  const follower = cache.get(async () => "ok-from-follower");
  rejectLeader(new Error("401"));

  await assert.rejects(leader, /401/);
  assert.equal(await follower, "ok-from-follower");
  assert.equal(await cache.get(async () => "unused"), "ok-from-follower");

  // clear() while a fetch is in flight prevents the stale fetch from populating the cache.
  cache.clear();
  let resolveStale!: (v: string) => void;
  const stale = cache.get(
    () =>
      new Promise<string>((r) => {
        resolveStale = r;
      }),
  );
  cache.clear();
  resolveStale("stale-value");
  assert.equal(await stale, "stale-value");
  assert.equal(await cache.get(async () => "fresh-value"), "fresh-value");
});

test("SSR performance guards: pages parallelize/stream slow RPCs and deduplicate identity", () => {
  const home = stripComments(readFileSync(new URL("../app/(console)/page.tsx", import.meta.url), "utf8"));
  assert.match(home, /<Suspense[\s\S]*?<GatewayDashboardSection/);

  const datasetDetail = stripComments(
    readFileSync(new URL("../app/(console)/datasets/[datasetId]/page.tsx", import.meta.url), "utf8"),
  );
  assert.match(datasetDetail, /Promise\.allSettled\(\[\s*backend\.getDataset\(/);
  assert.match(datasetDetail, /<Suspense[\s\S]*?<DatasetSchemaSection/);

  const agentDetail = stripComments(
    readFileSync(new URL("../app/(console)/memories/[id]/page.tsx", import.meta.url), "utf8"),
  );
  assert.match(agentDetail, /<Suspense[\s\S]*?<VocabularySection/);

  const subjectDetail = stripComments(
    readFileSync(new URL("../app/(console)/subjects/[id]/page.tsx", import.meta.url), "utf8"),
  );
  assert.match(subjectDetail, /<Suspense[\s\S]*?<VocabularySection/);

  const settings = stripComments(
    readFileSync(new URL("../app/(console)/settings/page.tsx", import.meta.url), "utf8"),
  );
  assert.match(settings, /<Suspense fallback=\{null\}>\s*<JoinableEnterprisesSection/);

  const mcp = stripComments(readFileSync(new URL("../app/(console)/mcp/page.tsx", import.meta.url), "utf8"));
  assert.match(mcp, /<Suspense[\s\S]*?<ConnectedMcpAppsSection/);

  const onboarding = stripComments(
    readFileSync(new URL("../app/onboarding/page.tsx", import.meta.url), "utf8"),
  );
  assert.match(onboarding, /Promise\.allSettled\(\[\s*backend\.whoami\(/);
  assert.match(onboarding, /<Link className="btn primary"/);

  const decide = stripComments(
    readFileSync(new URL("../app/approvals/decide/page.tsx", import.meta.url), "utf8"),
  );
  assert.doesNotMatch(decide, /force-dynamic/);

  const session = stripComments(readFileSync(new URL("./session.ts", import.meta.url), "utf8"));
  assert.match(session, /export const getSession = cache\(/);

  const guard = stripComments(readFileSync(new URL("./guard.ts", import.meta.url), "utf8"));
  assert.match(guard, /const resolveRequestIdentity = cache\(/);

  const backend = stripComments(readFileSync(new URL("./backend.ts", import.meta.url), "utf8"));
  assert.match(backend, /locationsCache\.get\(/);
});
