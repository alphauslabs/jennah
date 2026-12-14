// Guard on how the vocabulary route refuses, and on which verbs it guards.
//
// WHY THIS READS THE SOURCE. A route handler imports `next/server`, which does not
// resolve under the type-stripping test runner, so it cannot be imported here. The
// same constraint produced the scope routes' `refusals.test.ts`, and this follows
// it: assert that the route USES the shared collapse, rather than re-testing the
// collapse itself, which is unit-tested where it lives.
//
// WHAT IS BEING PROTECTED. A scope-level call names a scope, and on the subject
// surface that identifier is a person. Relaying 403 and 404 apart from each other
// would answer "is this person known to this enterprise" for free. Every verb must
// collapse, not just the read: an oracle closed on GET and open on DELETE is not
// closed, since a prober simply changes verb.
//
// The enterprise level is exempt on purpose. It names no scope, so a 403 there
// discloses nothing about any scope and is worth relaying as itself.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const SRC = readFileSync(new URL("./route.ts", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

function handlerBodies(): Array<{ verb: string; body: string }> {
  const verbs = [...CODE.matchAll(/export async function ([A-Z]+)\(/g)].map((m) => ({
    verb: m[1],
    at: m.index!,
  }));
  assert.deepEqual(
    verbs.map((v) => v.verb).sort(),
    ["DELETE", "GET", "PUT"],
    "the route should carry exactly the three verbs the platform publishes",
  );
  return verbs.map((v, i) => ({
    verb: v.verb,
    body: CODE.slice(v.at, i + 1 < verbs.length ? verbs[i + 1].at : CODE.length),
  }));
}

test("every verb routes its refusal through the shared relay", () => {
  for (const { verb, body } of handlerBodies()) {
    assert.match(
      body,
      /relayBackendError\(/,
      `${verb} does not relay through relayBackendError; a verb handling its own refusal is how the collapse was lost before`,
    );
  }
});

test("every verb passes the scope, so the collapse applies where a scope is named", () => {
  for (const { verb, body } of handlerBodies()) {
    assert.match(
      body,
      /relayBackendError\([^)]*scopeOf\(req\)\)/,
      `${verb} calls relayBackendError without the scope, so a named scope would not collapse`,
    );
  }
});

test("the relay collapses a named scope's refusal through namedScopeRefusal", () => {
  assert.match(CODE, /namedScopeRefusal\(/, "the route should reuse the shared collapse");
  // The collapse must be reached whenever a scope was named, not gated on a
  // particular status: deciding which statuses collapse is the helper's job, and
  // duplicating that decision here is how the two drift.
  assert.match(
    CODE,
    /if \(scopeId !== undefined\) \{\s*const collapsed = namedScopeRefusal\(e\.status\);/,
    "the collapse should be entered on a named scope, before any per-status branch",
  );
});

test("no verb answers a named scope with a bare 403", () => {
  // A literal 403 response is only legitimate on the enterprise branch, which is
  // the `else` of the named-scope test above. Assert there is exactly one, so a
  // second one added later to a scope path is caught.
  const forbidden = [...CODE.matchAll(/status:\s*403/g)];
  assert.equal(
    forbidden.length,
    1,
    "expected exactly one 403, on the enterprise-level branch where no scope is named",
  );
});

test("a declaration with no vocabulary field is refused before it reaches the platform", () => {
  // An absent vocabulary is a client that forgot the field, and the platform
  // refuses it rather than reading it as an empty declaration or a removal. The
  // route refuses it too, so a malformed request never reaches the one surface
  // where the difference destroys something.
  const put = handlerBodies().find((h) => h.verb === "PUT")!;
  assert.match(put.body, /vocabulary_required/);
});
