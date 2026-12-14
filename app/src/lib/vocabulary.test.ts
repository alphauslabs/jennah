import test from "node:test";
import assert from "node:assert/strict";

import { PERMISSIONS, capabilitiesFor } from "./perms";

// ---------------------------------------------------------------------------
// Permission gating
// ---------------------------------------------------------------------------

// The two capabilities are independent, and the split is the point: the read is
// data-plane so a delegate (or a scoped key) may hold it, while the write is
// management-class. A console that folded them into one flag would either hide
// the vocabulary from someone entitled to see it or offer an editor that only
// ever produces a denial.
test("the vocabulary capabilities are each gated by their own permission", () => {
  const readOnly = capabilitiesFor([PERMISSIONS.vocabularyRead], "ROLE_MEMBER");
  assert.equal(readOnly.readVocabulary, true);
  assert.equal(
    readOnly.manageVocabulary,
    false,
    "reading what classifies memory must not confer changing it",
  );

  const both = capabilitiesFor(
    [PERMISSIONS.vocabularyRead, PERMISSIONS.vocabularyManage],
    "ROLE_MEMBER",
  );
  assert.equal(both.readVocabulary, true);
  assert.equal(both.manageVocabulary, true);
});

// The permission strings are the contract with the platform catalog. A typo here
// fails open in the most confusing possible direction: every vocabulary section
// renders as withheld, on a console whose caller genuinely holds the permission.
test("the vocabulary permissions match the platform catalog", () => {
  assert.equal(PERMISSIONS.vocabularyRead, "agent.vocabulary:read");
  assert.equal(PERMISSIONS.vocabularyManage, "agent.vocabulary:manage");
});

// Neither permission is in the member bundle backend-side, so neither may appear
// for a member under the ROLE-BASED fallback either. The fallback reproduces
// prior reach, and prior reach for a member was nothing: before the permissions
// moved, this surface was gated on settings.enterprise:*, which the member bundle
// also excludes.
test("the role fallback grants the vocabulary to admins only", () => {
  for (const role of ["ROLE_ROOT", "ROLE_ADMIN"]) {
    const caps = capabilitiesFor([], role);
    assert.equal(caps.readVocabulary, true, `${role} should read the vocabulary`);
    assert.equal(caps.manageVocabulary, true, `${role} should manage the vocabulary`);
  }
  const member = capabilitiesFor([], "ROLE_MEMBER");
  assert.equal(member.readVocabulary, false);
  assert.equal(
    member.manageVocabulary,
    false,
    "a member never held this surface; the fallback must not invent access",
  );
});

// A permission set that says nothing about the vocabulary is not the same as an
// EMPTY permission set: the first is authoritative and grants nothing, the second
// triggers the role fallback. An admin with a resolved permission set that omits
// the vocabulary permissions holds neither.
test("an authoritative permission set without the vocabulary grants neither", () => {
  const caps = capabilitiesFor(
    [PERMISSIONS.agentsRead, PERMISSIONS.memoryRead],
    "ROLE_ADMIN",
  );
  assert.equal(caps.readVocabulary, false);
  assert.equal(caps.manageVocabulary, false);
});

// ---------------------------------------------------------------------------
// The four states survive normalization
// ---------------------------------------------------------------------------

// This is the trap the MemoryVocabularyView type exists to avoid. A declared-EMPTY
// vocabulary and an absent one are opposite states (classification off, versus
// inherit), and both arrive as something a careless normalizer turns into {}.
test("an absent declaration stays undefined and an empty one stays present", async () => {
  const { vocabularyViewFrom: normalize } = await import("./vocabulary");

  const inherits = normalize({ resolved: { entityClasses: [{ name: "Person" }] } });
  assert.equal(inherits.declaration, undefined, "an absent declaration must not become {}");
  assert.equal(inherits.resolved?.entityClasses.length, 1);

  const off = normalize({ declaration: {} });
  assert.notEqual(off.declaration, undefined, "a declared-EMPTY vocabulary must stay present");
  assert.equal(off.declaration?.entityClasses.length, 0);
  assert.equal(off.resolved, undefined, "an empty declaration resolves nothing");

  const nothingAnywhere = normalize({});
  assert.equal(nothingAnywhere.declaration, undefined);
  assert.equal(nothingAnywhere.resolved, undefined);

  // The two states that both render as "no classes" are distinguishable here,
  // which is what every rendering downstream depends on.
  assert.notDeepEqual(off, nothingAnywhere);
});

test("a class description survives normalization", async () => {
  const { vocabularyViewFrom: normalize } = await import("./vocabulary");
  const v = normalize({
    resolved: {
      entityClasses: [{ name: "Person", description: "a named human being" }],
      relationTypes: [
        {
          name: "WORKS_AT",
          description: "employment",
          signatures: [{ sourceClass: "Person", targetClass: "Org" }],
        },
      ],
    },
  });
  assert.equal(v.resolved?.entityClasses[0].description, "a named human being");
  assert.equal(v.resolved?.relationTypes[0].signatures[0].targetClass, "Org");
});

// ---------------------------------------------------------------------------
// The four states, named
// ---------------------------------------------------------------------------

// The substance of this surface. Four of these render as "no entity classes", and
// two of them (off / none) are opposite situations: a deliberate choice to stop
// classifying one scope, versus an enterprise that never configured the feature.
test("every state a level can be in is distinguishable", async () => {
  const { vocabularyStateOf, vocabularyViewFrom } = await import("./vocabulary");

  const cases: Array<[string, unknown, string]> = [
    ["declares its own", { declaration: { entityClasses: [{ name: "Ticket" }] }, resolved: { entityClasses: [{ name: "Ticket" }] } }, "declared"],
    ["inherits", { resolved: { entityClasses: [{ name: "Person" }] } }, "inherited"],
    ["classification off", { declaration: {} }, "off"],
    ["nothing anywhere", {}, "none"],
  ];
  const seen = new Set<string>();
  for (const [label, body, want] of cases) {
    const got = vocabularyStateOf(vocabularyViewFrom(body), true);
    assert.equal(got, want, `${label} classified as ${got}`);
    seen.add(got);
  }
  assert.equal(seen.size, cases.length, "two situations collapsed onto one state");
});

test("a caller who may not read gets withheld, not none", async () => {
  const { vocabularyStateOf, vocabularyViewFrom } = await import("./vocabulary");
  // Withheld must not be reachable by accident: even handed a populated view, a
  // caller without the capability is withheld rather than shown.
  const populated = vocabularyViewFrom({ resolved: { entityClasses: [{ name: "Person" }] } });
  assert.equal(vocabularyStateOf(populated, false), "withheld");
  // And a caller who may read but whose fetch never happened is withheld too,
  // rather than being reported as a level that declares nothing.
  assert.equal(vocabularyStateOf(undefined, true), "withheld");
});

// Emptiness follows the platform's rule: entity classes alone. A declaration
// carrying only relation types constrains nothing, so calling it "declared" would
// describe a level as classifying when the platform has decided it does not.
test("relation types alone are still an empty declaration", async () => {
  const { vocabularyStateOf, vocabularyViewFrom } = await import("./vocabulary");
  const relationsOnly = vocabularyViewFrom({ declaration: { relationTypes: [{ name: "WORKS_AT" }] } });
  assert.equal(vocabularyStateOf(relationsOnly, true), "off");
});

// ---------------------------------------------------------------------------
// The diff shown before a replacing write
// ---------------------------------------------------------------------------

test("the diff reports what a declaration would drop", async () => {
  const { diffVocabulary } = await import("./vocabulary");
  const current = {
    entityClasses: [
      { name: "Person", description: "a human" },
      { name: "Place", description: "somewhere" },
    ],
    relationTypes: [{ name: "WORKS_AT", description: "employment", signatures: [] }],
  };
  const next = {
    entityClasses: [{ name: "Person", description: "a NAMED human" }],
    relationTypes: [
      {
        name: "WORKS_AT",
        description: "employment",
        signatures: [{ sourceClass: "Person", targetClass: "Org" }],
      },
    ],
  };

  const byName = new Map(diffVocabulary(current, next).map((c) => [`${c.kind} ${c.name}`, c]));
  assert.equal(byName.get("class Place")?.op, "removed", "a dropped class must be reported as removed");
  assert.equal(byName.get("class Person")?.op, "changed");
  assert.equal(byName.get("relation WORKS_AT")?.detail, "signatures changed");
  assert.equal(byName.size, 3);
});

test("declaring the same thing twice changes nothing", async () => {
  const { diffVocabulary } = await import("./vocabulary");
  const v = {
    entityClasses: [{ name: "Person", description: "a human" }],
    relationTypes: [] as never[],
  };
  assert.equal(diffVocabulary(v, v).length, 0);
});

// A scope declaring its FIRST override drops nothing: it had no declaration to
// drop from. Diffing against what RESOLVES instead would report every inherited
// class as removed, which is both wrong and alarming.
test("a first declaration at a scope adds everything and removes nothing", async () => {
  const { diffVocabulary } = await import("./vocabulary");
  const next = {
    entityClasses: [{ name: "Ticket", description: "a support request" }],
    relationTypes: [] as never[],
  };
  const changes = diffVocabulary(undefined, next);
  assert.equal(changes.length, 1);
  assert.equal(changes[0].op, "added");
  assert.ok(!changes.some((c) => c.op === "removed"));
});

// ---------------------------------------------------------------------------
// The prose that carries the states
// ---------------------------------------------------------------------------

// Four of these render as "no entity classes" in any table, so the sentence is the
// only thing distinguishing them. Asserting the sentences differ is the closest a
// unit test gets to asserting the page reads correctly.
test("each state gets its own sentence", async () => {
  const { vocabularyStatusOf, vocabularyViewFrom } = await import("./vocabulary");
  const enterprise = vocabularyViewFrom({
    declaration: { entityClasses: [{ name: "Person" }, { name: "Organization" }] },
    resolved: { entityClasses: [{ name: "Person" }, { name: "Organization" }] },
  });

  const headlines = [
    vocabularyStatusOf(vocabularyViewFrom({ resolved: { entityClasses: [{ name: "Person" }] } }), true, {
      scopeId: "s-1",
      enterprise,
    }),
    vocabularyStatusOf(vocabularyViewFrom({ declaration: {} }), true, { scopeId: "s-1", enterprise }),
    vocabularyStatusOf(vocabularyViewFrom({}), true, { scopeId: "s-1" }),
    vocabularyStatusOf(
      vocabularyViewFrom({ declaration: { entityClasses: [{ name: "Ticket" }] } }),
      true,
      { scopeId: "s-1", enterprise },
    ),
    vocabularyStatusOf(undefined, false, { scopeId: "s-1" }),
  ].map((s) => s.headline);

  assert.equal(new Set(headlines).size, headlines.length, `two states share a sentence: ${headlines.join(" | ")}`);
});

// "Inherits" without saying WHAT it inherits sends the reader to another page to
// find out, which is the question they already have.
test("an inheriting scope names what it inherits", async () => {
  const { vocabularyStatusOf, vocabularyViewFrom } = await import("./vocabulary");
  const enterprise = vocabularyViewFrom({
    declaration: { entityClasses: [{ name: "Person" }, { name: "Organization" }] },
  });
  const status = vocabularyStatusOf(
    vocabularyViewFrom({ resolved: { entityClasses: [{ name: "Person" }, { name: "Organization" }] } }),
    true,
    { scopeId: "s-1", enterprise },
  );
  assert.equal(status.state, "inherited");
  assert.match(status.detail ?? "", /Person, Organization/);
});

// The pair most consequential to conflate: off is a deliberate choice for one
// scope, none is an enterprise that never configured the feature.
test("off and none say different things about why nothing classifies", async () => {
  const { vocabularyStatusOf, vocabularyViewFrom } = await import("./vocabulary");
  const off = vocabularyStatusOf(vocabularyViewFrom({ declaration: {} }), true, { scopeId: "s-1" });
  const none = vocabularyStatusOf(vocabularyViewFrom({}), true, { scopeId: "s-1" });

  assert.match(off.detail ?? "", /not the same as declaring none/);
  assert.match(none.headline, /Nothing classifies/);
  assert.notEqual(off.headline, none.headline);
});

// The enterprise level has nothing above it, so it can never BE in the inherited
// state, and its wording must never say that IT inherits. It may well mention
// other scopes inheriting from it, which is a different sentence and a true one.
test("the enterprise level is never itself inheriting", async () => {
  const { vocabularyStatusOf, vocabularyStateOf, vocabularyViewFrom } = await import("./vocabulary");
  for (const body of [{}, { declaration: {} }, { declaration: { entityClasses: [{ name: "Person" }] } }]) {
    const view = vocabularyViewFrom(body);
    assert.notEqual(
      vocabularyStateOf(view, true),
      "inherited",
      "the enterprise level has nothing to inherit from",
    );
    const s = vocabularyStatusOf(view, true, {});
    assert.doesNotMatch(
      s.headline + (s.detail ?? ""),
      /this enterprise inherits|inherits the/i,
      `enterprise wording claims it inherits: ${s.headline}`,
    );
  }
});
