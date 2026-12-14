// The SUBJECT selector namespace, as the console presents it.
//
// The namespace arrived as one entry in the selectors table, and these tests pin the
// properties that entry is supposed to buy. Each one guards a specific way of being
// wrong that a person, not a machine, would pay for:
//
//   - Subject reach must be presented per namespace, with "withheld from you" kept
//     distinct from "reaches nothing". Merging them tells an admin a key is
//     harmless when they simply cannot see what it reaches.
//   - Nothing may describe subject reach with another namespace's noun, because the
//     namespaces are contained separately and blanket agent reach grants no subject
//     scope at all.
//   - `agent.subjects:manage` must never be offered as a key scope: it is
//     management-class, so no key can hold it, and offering it invites a caller to
//     hunt for the grant that would make it work.
//   - An update that does not touch subject reach must leave it alone, or a rename
//     silently revokes it.
//
// Imports are relative, not "@/lib/...": the alias is a bundler feature and node
// resolves paths.

import test from "node:test";
import assert from "node:assert/strict";
import { PERMISSIONS, capabilitiesFor } from "./perms";
import { keyScopeGroups } from "./scopes";
import {
  hasUnpresentedReach,
  normalizeSelectorSets,
  parseSelectorInput,
  selectorNamespaces,
  BLANKET_SELECTOR,
} from "./selectors";

const SUBJECT = selectorNamespaces().find((ns) => ns.id === "subject")!;

test("the subject namespace is presented, with its own field, noun and permissions", () => {
  assert.ok(SUBJECT, "the console presents no subject namespace at all");
  assert.equal(SUBJECT.field, "subjectSelectors");
  assert.equal(SUBJECT.wireField, "subject_selectors");
  assert.equal(SUBJECT.readPermission, PERMISSIONS.subjectAccessRead);
  assert.equal(SUBJECT.managePermission, PERMISSIONS.subjectAccessManage);
  // Its own noun. Describing subject reach as "agent" access would state the
  // opposite of how the backend contains the two.
  assert.match(SUBJECT.noun, /subject/);
  const others = selectorNamespaces().filter((ns) => ns.id !== "subject");
  for (const ns of others) {
    assert.notEqual(ns.field, SUBJECT.field, `${ns.id} shares the subject field`);
    assert.notEqual(
      ns.readPermission,
      SUBJECT.readPermission,
      `${ns.id} shares the subject read permission`,
    );
    assert.notEqual(
      ns.managePermission,
      SUBJECT.managePermission,
      `${ns.id} shares the subject manage permission`,
    );
  }
});

test("the subject namespace states what a grant confers", () => {
  // The one namespace that needs it: "reaches subject acme.user.4821" does not read
  // as "can read everything the platform holds about that person", and the blanket
  // form covers people who do not exist yet.
  assert.ok(SUBJECT.consequence, "no consequence copy on the subject namespace");
  assert.match(SUBJECT.consequence!, /person|memory/i);
  assert.match(SUBJECT.consequence!, /every subject scope|created later/i);
});

test("subject reach a response carries is not reported as unpresented", () => {
  // The flag exists so a principal holding reach the console cannot display is never
  // rendered as reaching nothing. Now that the namespace IS presented, a key with
  // subject reach must not trip it, or the console would report a warning about
  // reach it is showing on the same row.
  assert.equal(hasUnpresentedReach({ subject_selectors: ["acme.user.4821"] }), false);
  assert.equal(hasUnpresentedReach({ subjectSelectors: ["acme.user.4821"] }), false);
  // A namespace the console really has no entry for still trips it.
  assert.equal(hasUnpresentedReach({ warehouse_selectors: ["w1"] }), true);
});

test("the subject grammar is the shared one, with the subject noun in its errors", () => {
  const ok = parseSelectorInput("acme.user.4821, acme.user.*", SUBJECT);
  assert.deepEqual("selectors" in ok ? ok.selectors : null, [
    "acme.user.4821",
    "acme.user.*",
  ]);
  assert.ok("selectors" in parseSelectorInput(BLANKET_SELECTOR, SUBJECT));
  // The traps the grammar exists to close apply here too: a raw prefix would also
  // match "acme.user-evil", which is the over-grant the ".*" form prevents.
  const bad = parseSelectorInput("acme.user*", SUBJECT);
  assert.ok("error" in bad);
  assert.match((bad as { error: string }).error, /wildcard/i);
  // And the message names THIS namespace's resource.
  const badId = parseSelectorInput("Acme.User", SUBJECT);
  assert.ok("error" in badId);
  assert.match((badId as { error: string }).error, /subject/i);
});

test("no key may be scoped with agent.subjects:manage", () => {
  // Management-class on the backend, so validateKeyScopes rejects it whoever mints
  // the key. It is dropped from the picker rather than shown disabled: there is no
  // further permission that would unlock it, so a disabled row would imply one.
  const catalog = [
    { id: "agent.memory:read", group: "agent", resource: "memory", action: "read", management: false },
    { id: PERMISSIONS.subjectAccessRead, group: "agent", resource: "subjects", action: "read", management: false },
    { id: PERMISSIONS.subjectAccessManage, group: "agent", resource: "subjects", action: "manage", management: true },
  ];
  const offered = keyScopeGroups(catalog).flatMap((g) => g.perms.map((p) => p.id));
  assert.ok(!offered.includes(PERMISSIONS.subjectAccessManage));
  // The read permission is data-plane and stays offerable, so this is not a blanket
  // "drop anything mentioning subjects".
  assert.ok(offered.includes(PERMISSIONS.subjectAccessRead));
});

test("an update that does not name subject reach leaves it untouched", () => {
  // Absent means "leave the stored set alone"; present-but-empty means "clear it".
  // Conflating them is what would let a rename by someone who cannot even SEE
  // subject reach revoke a team's access to a person's memory.
  const rename = normalizeSelectorSets({ name: "support" });
  assert.ok(!("subjectSelectors" in rename));

  const cleared = normalizeSelectorSets({ subjectSelectors: [] });
  assert.deepEqual(cleared.subjectSelectors, []);

  const set = normalizeSelectorSets({ subjectSelectors: ["acme.user.4821", "acme.user.4821"] });
  assert.deepEqual(set.subjectSelectors, ["acme.user.4821"]);

  // Editing one namespace must not imply anything about another.
  const agentOnly = normalizeSelectorSets({ agentSelectors: ["support.*"] });
  assert.ok(!("subjectSelectors" in agentOnly));
});

test("subject reach visibility is gated by its own permission, not the agent one", () => {
  // A caller who may see agent reach but not subject reach must get "withheld" for
  // the subject column, never "reaches nothing".
  const caps = capabilitiesFor(
    [PERMISSIONS.accessRead, PERMISSIONS.accessManage],
    "ROLE_UNSPECIFIED",
  );
  assert.equal(caps.readAgentAccess, true);
  assert.equal(caps.readSubjectAccess, false);
  assert.equal(caps.manageSubjectAccess, false);

  const subjectCaps = capabilitiesFor([PERMISSIONS.subjectAccessRead], "ROLE_UNSPECIFIED");
  assert.equal(subjectCaps.readSubjectAccess, true);
  assert.equal(subjectCaps.manageSubjectAccess, false);
  assert.equal(subjectCaps.readAgentAccess, false);

  // Built-in roles: root and admin hold both, a member holds neither, matching the
  // catalogs on the backend.
  for (const role of ["ROLE_ROOT", "ROLE_ADMIN"]) {
    const c = capabilitiesFor([], role);
    assert.equal(c.readSubjectAccess, true, role);
    assert.equal(c.manageSubjectAccess, true, role);
  }
  const member = capabilitiesFor([], "ROLE_MEMBER");
  assert.equal(member.readSubjectAccess, false);
  assert.equal(member.manageSubjectAccess, false);
});
