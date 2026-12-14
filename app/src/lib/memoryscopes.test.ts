// Memory-scope rule tests. Run with `npm test`.
//
// Three seams are covered here, and each is a place where getting it wrong would
// mislead a person rather than merely break a render:
//
//   1. An ABSENT kind means agent. The platform resolves a pre-kind directory row
//      that way, so a response omitting the field describes an agent workspace. If
//      the console guessed subject, it would label a workspace as a person's memory.
//   2. A refused creation is read back as the refusal it was. A 409 is a taken id,
//      not a malformed one; a 403 on a subject creation is about SUBJECT reach,
//      which is granted separately and is empty by default.
//   3. An empty listing is classified from the caller's own reach, because a
//      filtered listing cannot tell "you reach none" from "there are none".
//
// Imports are relative, not "@/lib/...": the alias is a bundler feature and node
// resolves paths.

import test from "node:test";
import assert from "node:assert/strict";
import {
  createScopeFailure,
  erasureUnavailable,
  isSubject,
  namedScopeRefusal,
  scopeKindLabel,
  scopeKindOf,
  validateScopeId,
  MAX_SCOPE_ID_LEN,
} from "./memoryscopes";
import { emptyListingKind, reachFromMembership, reachFromSelectors } from "./reach";

// --- kind ---

test("an absent kind resolves to agent, as it does on the platform", () => {
  assert.equal(scopeKindOf(""), "SCOPE_KIND_AGENT");
  assert.equal(scopeKindOf(undefined), "SCOPE_KIND_AGENT");
  assert.equal(scopeKindOf(null), "SCOPE_KIND_AGENT");
  // The unspecified enum value is the same case: it is a filter value and a
  // rejected input, never a kind a stored scope can have.
  assert.equal(scopeKindOf("SCOPE_KIND_UNSPECIFIED"), "SCOPE_KIND_AGENT");
});

test("only the subject kind reads as a subject", () => {
  assert.equal(scopeKindOf("SCOPE_KIND_SUBJECT"), "SCOPE_KIND_SUBJECT");
  assert.ok(isSubject(scopeKindOf("SCOPE_KIND_SUBJECT")));
  assert.ok(!isSubject(scopeKindOf("SCOPE_KIND_AGENT")));
  assert.equal(scopeKindLabel("SCOPE_KIND_SUBJECT"), "Subject");
  assert.equal(scopeKindLabel("SCOPE_KIND_AGENT"), "Agent");
});

test("an unrecognized kind is not reported as a subject", () => {
  // A kind this console has no name for must not fall towards the higher-consequence
  // reading. Labelling an unknown scope "Subject" would claim it holds a person's
  // memory on no evidence.
  assert.equal(scopeKindOf("SCOPE_KIND_FUTURE"), "SCOPE_KIND_AGENT");
});

// --- the id grammar ---

test("a scope id follows the platform's charset", () => {
  assert.equal(validateScopeId("acme.user.4821"), null);
  assert.equal(validateScopeId("support-bot_2"), null);
  assert.ok(validateScopeId(""));
  assert.ok(validateScopeId("Acme.User")); // uppercase
  assert.ok(validateScopeId(".leading"));
  assert.ok(validateScopeId("trailing."));
  assert.ok(validateScopeId("has/slash"));
  assert.ok(validateScopeId("has space"));
  assert.ok(validateScopeId("a".repeat(MAX_SCOPE_ID_LEN + 1)));
  assert.equal(validateScopeId("a".repeat(MAX_SCOPE_ID_LEN)), null);
});

// --- refusals ---

test("a taken id is reported as taken, not as invalid", () => {
  const msg = createScopeFailure(409, "SCOPE_KIND_SUBJECT");
  assert.match(msg, /already in use/i);
  // And it says WHY a subject creation can collide with something the caller cannot
  // see on the subjects page: one id space across both kinds.
  assert.match(msg, /one ID space|share one/i);
  assert.doesNotMatch(msg, /invalid/i);
});

test("a refused subject creation names subject reach, not access in general", () => {
  const msg = createScopeFailure(403, "SCOPE_KIND_SUBJECT");
  assert.match(msg, /subject reach/i);
  assert.match(msg, /separately|namespace/i);
  // The agent-kind refusal must not borrow the subject wording, and vice versa:
  // naming the wrong namespace sends the reader to the wrong admin.
  assert.doesNotMatch(createScopeFailure(403, "SCOPE_KIND_AGENT"), /subject/i);
});

test("an invalid creation is distinguishable from a taken id and a refusal", () => {
  const invalid = createScopeFailure(400, "SCOPE_KIND_SUBJECT");
  assert.doesNotMatch(invalid, /already in use/i);
  assert.doesNotMatch(invalid, /reach/i);
});

// --- the empty listing ---

test("a member with no selectors gets the no-reach empty state", () => {
  // The expected first view for everyone except root and admin: subject reach is
  // default-deny and no migration granted any.
  const reach = reachFromMembership({ role: "ROLE_MEMBER", customRoleId: "" });
  assert.equal(reach, "none");
  assert.equal(emptyListingKind(reach), "no-reach");
});

test("a blanket caller seeing nothing means the enterprise holds nothing", () => {
  for (const role of ["ROLE_ROOT", "ROLE_ADMIN"]) {
    const reach = reachFromMembership({ role, customRoleId: "" });
    assert.equal(reach, "all", role);
    assert.equal(emptyListingKind(reach), "none-exist", role);
  }
});

test("a custom role's reach is unknowable here, so both next steps are offered", () => {
  const reach = reachFromMembership({ role: "ROLE_UNSPECIFIED", customRoleId: "role-123" });
  assert.equal(reach, "unknown");
  assert.equal(emptyListingKind(reach), "either");
});

test("reach read from an actual selector set follows the blanket rule", () => {
  assert.equal(reachFromSelectors(["*"]), "all");
  assert.equal(reachFromSelectors([]), "none");
  assert.equal(reachFromSelectors(["acme.user.*"]), "unknown");
  // A blanket selector among others is still blanket: it subsumes them.
  assert.equal(reachFromSelectors(["acme.user.*", "*"]), "all");
});

// --- refusing a named scope ---
//
// These are the regression guards for a live finding (add-scope-console 7.4): the
// PLATFORM answers 403 for a scope that exists but is unreachable and 404 for one that
// does not exist, so a route forwarding both verbatim tells any caller which
// identifiers name a real person. The console cannot fix the platform; it can refuse
// to relay it.

test("an unreachable scope is answered exactly as an absent one", () => {
  const unreachable = namedScopeRefusal(403);
  const absent = namedScopeRefusal(404);
  assert.deepEqual(unreachable, absent, "403 and 404 must be indistinguishable");
  assert.equal(unreachable?.status, 404);
  assert.equal(unreachable?.error, "not_found");
});

test("the collapse runs toward not-found, never toward forbidden", () => {
  // The direction is the whole point: 404 discloses nothing, 403 discloses existence.
  for (const status of [403, 404]) {
    assert.equal(namedScopeRefusal(status)?.status, 404, `status ${status}`);
    assert.notEqual(namedScopeRefusal(status)?.status, 403, `status ${status}`);
  }
});

test("statuses that are not a refusal of the named scope are left to the caller", () => {
  // A 400 or a 502 says nothing about existence, and swallowing them here would hide
  // a rejected request or a broken backend behind "not found".
  for (const status of [400, 401, 409, 500, 502, 503]) {
    assert.equal(namedScopeRefusal(status), null, `status ${status}`);
  }
});

test("a refused destroy never reads as an erasure that happened", () => {
  // The counterpart of the collapse: once 403 arrives as 404, the destroy control can
  // no longer read a 404 as "already gone, so the job is done" without attesting an
  // erasure to a caller who was refused.
  for (const kind of ["SCOPE_KIND_SUBJECT", "SCOPE_KIND_AGENT"] as const) {
    const line = erasureUnavailable(kind);
    assert.match(line, /nothing was erased/i, kind);
    // It must not borrow the receipt's language, which attests a commit.
    assert.doesNotMatch(line, /were erased at|was erased at/i, kind);
    // Both readings are named; picking one would be a guess about the caller.
    assert.match(line, /already/i, kind);
    assert.match(line, /reach/i, kind);
  }
});
