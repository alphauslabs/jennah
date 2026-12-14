// Guard on the vocabulary component's two load-bearing properties, read from the
// source for the reason the route tests are: a .tsx component importing React
// does not resolve under the type-stripping test runner. The logic it delegates to
// (the states, the diff) is unit-tested in lib/vocabulary; what this adds is that
// the component USES it, which is the half a correct helper cannot guarantee.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const SRC = readFileSync(new URL("./MemoryVocabulary.tsx", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

// The editor is seeded from the DECLARATION. Seeding from `resolved` would turn
// "this scope inherits" into "this scope declares a copy of the enterprise
// default" the moment anyone opened the editor and saved, which is a silent
// override of a scope that was deliberately inheriting.
test("the editor is seeded from the declaration, never from what resolves", () => {
  const seed = CODE.slice(CODE.indexOf("function startEditing"), CODE.indexOf("async function review"));
  assert.match(seed, /declaration\?\.entityClasses/);
  assert.match(seed, /declaration\?\.relationTypes/);
  assert.doesNotMatch(seed, /resolved/, "seeding the editor from the resolution would override an inheriting scope");
});

// A declaration REPLACES, so the submitted body must be the whole document. The
// failure this guards is an "add a class" control that posts only the new class:
// the platform would accept it and the vocabulary would become one class.
test("the only declaring request sends the whole draft", () => {
  const puts = [...CODE.matchAll(/method:\s*"PUT"/g)];
  assert.equal(puts.length, 1, "more than one PUT means more than one way to declare");
  // The two callers of apply() pass a complete vocabulary: the draft, or the
  // explicit empty one that turns classification off.
  assert.match(CODE, /apply\(\{ vocabulary: draft \}/);
  assert.match(CODE, /apply\(\s*\{ vocabulary: \{ entityClasses: \[\], relationTypes: \[\] \} \}/);
});

// Removal is offered only against a declaration that exists, because the
// platform's removal is idempotent and answers identically either way: a control
// shown unconditionally would report a removal that did not happen.
test("removal renders only when a declaration exists", () => {
  assert.match(CODE, /\{declaration && \(\s*<button[\s\S]{0,400}?Remove this declaration/);
});

// The two adjacent controls have opposite outcomes, so each confirmation states
// the resulting state rather than the operation.
test("emptying and removing each state their outcome and deny being the other", () => {
  assert.match(CODE, /Turn classification OFF[\s\S]{0,200}?NOT the same as/);
  assert.match(CODE, /removalPrompt/);
  const prompt = CODE.slice(CODE.indexOf("function removalPrompt"), CODE.indexOf("function VocabularyTables"));
  assert.match(prompt, /inherit the enterprise default/);
  assert.match(prompt, /resolve NOTHING/);
  assert.match(prompt, /NOT the same as turning classification off/);
});

// The status block is what carries the four states, so it must not be conditional
// on there being rows to show: an empty table is exactly the case it explains.
test("the status renders unconditionally, above any table", () => {
  const statusAt = CODE.indexOf('className="vocab-status"');
  const tablesAt = CODE.indexOf("<VocabularyTables");
  assert.ok(statusAt > 0 && tablesAt > statusAt, "the status must render before the tables");
  const block = CODE.slice(CODE.indexOf("<section className=\"card\">"), tablesAt);
  assert.doesNotMatch(
    block,
    /classes\.length|resolved\s*&&/,
    "the status must not be gated on there being classes; the empty case is what it explains",
  );
});

// A caller with read and not manage sees the vocabulary and is told what an edit
// would need, rather than silently getting a read-only page.
test("read without manage names the permission an edit requires", () => {
  assert.match(CODE, /agent\.vocabulary:manage/);
  assert.match(CODE, /canManage \?/);
});
