// Tests for the API-key scope helpers.
//
// The seam worth testing is the one the form can silently get wrong: a key's scope
// list REPLACES the member-equivalent default instead of extending it, and a
// management-class permission can never be on a key at all. Both failures produce a
// key that looks fine in a listing and doesn't work: a key that can declare a table
// and not write to it, or a mint the platform refuses with an id the console
// suggested.
//
// Imports are relative, not "@/lib/...": the alias is a bundler feature and node
// resolves paths.

import test from "node:test";
import assert from "node:assert/strict";
import {
  APP_KEY_SCOPES,
  MAX_KEY_SCOPES,
  describeKeyScopes,
  isKeyGrantable,
  keyScopeGroups,
  parseScopeList,
  scopeLabel,
} from "./scopes";

// A catalog in the shape /v1/permissions returns, small but with one entry of every
// kind that matters here: data-plane, management-class, and two groups.
const CATALOG = [
  { id: "datastore.data:read", group: "datastore", resource: "data", action: "read", management: false },
  { id: "datastore.data:write", group: "datastore", resource: "data", action: "write", management: false },
  { id: "datastore.schema:read", group: "datastore", resource: "schema", action: "read", management: false },
  { id: "datastore.schema:manage", group: "datastore", resource: "schema", action: "manage", management: false },
  { id: "agent.memory:write", group: "agent", resource: "memory", action: "write", management: false },
  { id: "iam.apikeys:create", group: "iam", resource: "apikeys", action: "create", management: true },
  { id: "iam.members:manage", group: "iam", resource: "members", action: "manage", management: true },
];

test("the picker never offers a permission a key cannot hold", () => {
  const groups = keyScopeGroups(CATALOG);
  const offered = groups.flatMap((g) => g.perms.map((p) => p.id));

  // Management-class entries are dropped entirely, not shown disabled: no caller,
  // however privileged, can put one on a key, so there is no permission that would
  // unlock them and nothing to explain per row.
  assert.ok(!offered.includes("iam.apikeys:create"));
  assert.ok(!offered.includes("iam.members:manage"));
  // The iam group had nothing else, so it disappears rather than rendering empty.
  assert.deepEqual(
    groups.map((g) => g.group),
    ["agent", "datastore"],
  );
  assert.equal(offered.length, 5);
});

test("groups and their permissions come back in a stable, sorted order", () => {
  const groups = keyScopeGroups(CATALOG);
  assert.deepEqual(
    groups.map((g) => g.group),
    ["agent", "datastore"],
  );
  assert.deepEqual(
    groups[1].perms.map((p) => p.id),
    [
      "datastore.data:read",
      "datastore.data:write",
      "datastore.schema:manage",
      "datastore.schema:read",
    ],
  );
});

test("the app-key preset names every permission such a key needs", () => {
  // The rule this guards: an explicit scope replaces the default, so a preset for
  // "declares its own tables" that named only schema:manage would mint a key that
  // creates a table and then cannot write a row to it.
  assert.ok(APP_KEY_SCOPES.includes("datastore.schema:manage"));
  assert.ok(APP_KEY_SCOPES.includes("datastore.schema:read"));
  assert.ok(APP_KEY_SCOPES.includes("datastore.data:read"));
  assert.ok(APP_KEY_SCOPES.includes("datastore.data:write"));

  // And every one of them is key-grantable, i.e. the console never suggests an id
  // the platform would refuse.
  for (const id of APP_KEY_SCOPES) {
    assert.equal(isKeyGrantable(id, CATALOG), true, id);
  }
});

test("a preset id the platform doesn't list is not grantable", () => {
  // Withholding the preset is the intended behaviour when the deployed catalog has
  // renamed or reclassified a permission: better no button than a button that mints
  // a refusal.
  assert.equal(isKeyGrantable("datastore.schema:manage", []), false);
  assert.equal(isKeyGrantable("datastore.nope:read", CATALOG), false);
  // Management-class is never grantable even though the catalog lists it.
  assert.equal(isKeyGrantable("iam.apikeys:create", CATALOG), false);
});

test("an empty scope set reads as the default, never as no permissions", () => {
  // The two states are different keys: empty means the platform applies the
  // member-equivalent data-plane bundle. Describing it as "none" would state the
  // opposite of what the key can do.
  assert.equal(describeKeyScopes([]), "Default (member)");
  assert.equal(describeKeyScopes(["datastore.data:read"]), "1 permission");
  assert.equal(describeKeyScopes(APP_KEY_SCOPES), "4 permissions");
});

test("a scope chip drops the group prefix and nothing else", () => {
  assert.equal(scopeLabel("datastore.schema:manage"), "schema:manage");
  assert.equal(scopeLabel("agent.memory:write"), "memory:write");
  // No prefix to drop: returned unchanged rather than truncated at index 0.
  assert.equal(scopeLabel("weird"), "weird");
  assert.equal(scopeLabel(".leading"), ".leading");
});

test("a request body's scope list is normalized without being judged", () => {
  // Trimmed, blanks dropped, deduplicated, order preserved.
  assert.deepEqual(
    parseScopeList([" datastore.data:read ", "", "datastore.data:read", "agent.memory:write"]),
    ["datastore.data:read", "agent.memory:write"],
  );
  // Non-arrays and non-strings are ignored rather than coerced: String({}) would
  // forward "[object Object]" as a permission id.
  assert.deepEqual(parseScopeList(undefined), []);
  assert.deepEqual(parseScopeList("datastore.data:read"), []);
  assert.deepEqual(parseScopeList([1, null, {}, "agent.memory:write"]), ["agent.memory:write"]);

  // Unknown and management-class ids pass through untouched: only the platform knows
  // which is which, and it refuses with a message naming the id. The BFF guessing
  // here would mean authoring a refusal it cannot get right.
  assert.deepEqual(parseScopeList(["iam.members:manage", "nope"]), [
    "iam.members:manage",
    "nope",
  ]);

  // Capped, so a hostile body isn't forwarded at size.
  const many = Array.from({ length: MAX_KEY_SCOPES + 50 }, (_, i) => `g.r:${i}`);
  assert.equal(parseScopeList(many).length, MAX_KEY_SCOPES);
});
