// Guard on how the scope routes refuse a NAMED scope.
//
// WHY THIS READS THE SOURCE. A route handler imports `next/server`, which does not
// resolve under plain node, so it cannot be imported here; the decision itself lives
// in lib/memoryscopes.namedScopeRefusal and is unit-tested there. What this file adds
// is the other half: that the route actually USES it. A correct helper nothing calls
// is the exact shape this bug already took once, since the route carried a comment
// asserting the platform made 403 and 404 one answer while the code forwarded both.
//
// WHAT IS BEING PROTECTED. The platform answers 403 for a scope that exists but is
// unreachable and 404 for one that does not exist (confirmed live against prod,
// add-scope-console 7.4). Relaying that pair tells any caller which identifiers name a
// real scope, and on the subject surface an identifier names a person. Every verb
// addressing a named scope must collapse it, not just the read: an oracle closed on
// GET and open on DELETE is not closed.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

// The bracketed directory is read by path rather than matched by the runner's glob.
const SRC = readFileSync(new URL("./[id]/route.ts", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

// handlerBodies splits the file into its exported handlers, so an assertion can say
// "every verb" rather than "somewhere in this file".
function handlerBodies(): Array<{ verb: string; body: string }> {
  const verbs = [...CODE.matchAll(/export async function ([A-Z]+)\(/g)].map((m) => ({
    verb: m[1],
    at: m.index!,
  }));
  assert.ok(verbs.length >= 2, "expected at least a GET and a DELETE in this route");
  return verbs.map((v, i) => ({
    verb: v.verb,
    body: CODE.slice(v.at, i + 1 < verbs.length ? verbs[i + 1].at : CODE.length),
  }));
}

test("no verb on a named scope answers 403", () => {
  for (const { verb, body } of handlerBodies()) {
    assert.doesNotMatch(
      body,
      /status:\s*403/,
      `${verb} forwards the platform's 403, which discloses that the scope exists`,
    );
  }
});

test("every verb routes its refusal through the one decision", () => {
  for (const { verb, body } of handlerBodies()) {
    assert.match(body, /namedScopeRefusal\(e\.status\)/, verb);
    // And the collapsed answer is returned, not merely computed.
    assert.match(body, /status:\s*refusal\.status/, verb);
  }
});

test("a refusal is still distinguishable from a broken backend", () => {
  // The collapse must not swallow everything: a 502 means the console could not get an
  // answer, and reporting that as not-found would send a caller looking for a scope
  // that is there. Each handler keeps its own fall-through.
  for (const { verb, body } of handlerBodies()) {
    assert.match(body, /status:\s*502/, verb);
  }
});
