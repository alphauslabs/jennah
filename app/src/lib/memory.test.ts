// Guards on the memory-metadata surface: the tag grammar the console mirrors, the
// normalization a renderer depends on, and the two properties of a narrowed read
// that would mislead a person if the console got them wrong.
//
// THREE KINDS OF TEST HERE.
//
// The GRAMMAR is pure functions, tested directly. What is pinned is that the console
// offers the platform's operator set in full (a console serving equality alone would
// be a narrower dialect of a grammar that is uniform everywhere else) and that an
// operator the platform does not publish is REFUSED rather than defaulted.
//
// The RENDERING CONTRACT is pinned because two requirements rest on it: an untagged
// item must render nothing, and two renders of identical data must agree.
//
// The COMPONENT and the BFF ROUTE are tested by reading their source, in the same
// spirit as DestroyScope.test.ts: there is no DOM harness in this project, and the
// properties worth guaranteeing are structural. "This mode offers no pager" and
// "this route does not collapse a 403 into a 404" are provable from the source; they
// do not need a rendered tree.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  GRAPH_ABSENCE,
  MAX_FILTERS,
  NARROWING_RULE,
  OPERATORS,
  PROPS_LABEL,
  SMALL_RESULT_NOTE,
  TAGS_LABEL,
  hasTags,
  isOperator,
  normalizeTags,
  parseFilters,
  queryFailure,
  showPropsLabel,
  tagEntries,
  validateKey,
} from "./memory";

// --- the grammar ---

test("the published operator set is offered in full", () => {
  // Mirrors agent/v1 MetadataFilter.Operator, minus UNSPECIFIED (which is the wire
  // default for equality, not a choice a caller makes).
  assert.deepEqual(
    OPERATORS.map((o) => o.value),
    [
      "OPERATOR_EQUALS",
      "OPERATOR_LESS_THAN",
      "OPERATOR_LESS_THAN_OR_EQUAL",
      "OPERATOR_GREATER_THAN",
      "OPERATOR_GREATER_THAN_OR_EQUAL",
    ],
  );
});

test("what the platform does not publish is not offered", () => {
  // Negation and disjunction were considered and cut on the platform. If they ever
  // arrive they arrive there first, and this test is the reminder to follow rather
  // than to lead.
  for (const op of ["OPERATOR_NOT_EQUALS", "OPERATOR_IN", "OPERATOR_OR", "or", ""]) {
    assert.equal(isOperator(op), false, op);
  }
});

test("a key outside the platform's charset is refused", () => {
  assert.equal(validateKey("session"), null);
  assert.equal(validateKey("run.id_2-a"), null);
  assert.equal(validateKey("A0"), null);
  for (const bad of ["", "has space", "semi;colon", "quote'", "star*", "slash/", "%"]) {
    assert.notEqual(validateKey(bad), null, JSON.stringify(bad));
  }
  assert.notEqual(validateKey("k".repeat(129)), null, "over the 128-char bound");
  assert.equal(validateKey("k".repeat(128)), null, "at the bound");
});

test("an unknown operator is refused, not defaulted to equality", () => {
  // The platform refuses an operator it does not implement rather than quietly
  // serving equality, because a filter that silently meant something else would
  // return a plausible result set that is wrong. The console must not undo that by
  // defaulting on the way in.
  assert.throws(
    () => parseFilters([{ key: "session", value: "s-991", operator: "OPERATOR_NOT_EQUALS" }]),
    /not one the platform supports/,
  );
});

test("an ABSENT operator does default to equality, matching the wire", () => {
  const [f] = parseFilters([{ key: "session", value: "s-991" }]);
  assert.equal(f.operator, "OPERATOR_EQUALS");
});

test("more filters than a section takes is refused, naming the bound", () => {
  const many = Array.from({ length: MAX_FILTERS + 1 }, (_, i) => ({
    key: `k${i}`,
    value: "v",
  }));
  assert.throws(() => parseFilters(many), new RegExp(String(MAX_FILTERS)));
  assert.equal(parseFilters(many.slice(0, MAX_FILTERS)).length, MAX_FILTERS);
});

test("a filter value is neither trimmed nor required", () => {
  // A stored value is whatever was written. Trimming here would fail to match a tag
  // whose value legitimately carries a space, and requiring one would make a tag
  // written as empty unmatchable.
  assert.deepEqual(parseFilters([{ key: "k", value: " a b " }])[0].value, " a b ");
  assert.deepEqual(parseFilters([{ key: "k", value: "" }])[0].value, "");
});

test("a filter key IS trimmed, and a blank one is refused", () => {
  assert.equal(parseFilters([{ key: " session ", value: "x" }])[0].key, "session");
  assert.throws(() => parseFilters([{ key: "   ", value: "x" }]), /needs a key/);
});

// --- reading tags back out ---

test("no tags is an empty map, however it arrived", () => {
  // protojson omits an empty map, so absent and empty are the same answer and there
  // is nothing for a renderer to distinguish.
  for (const raw of [undefined, null, {}, [], "", 0, "nope"]) {
    assert.deepEqual(normalizeTags(raw), {}, JSON.stringify(raw ?? null));
  }
});

test("a non-string tag value is dropped rather than stringified", () => {
  // Impossible against a real backend (the map is <string, string>). If it happened,
  // rendering "[object Object]" as a tag value would be inventing one.
  assert.deepEqual(normalizeTags({ a: "1", b: 2, c: { d: 1 } }), { a: "1" });
});

test("tags render in key order, so two renders of identical data agree", () => {
  // JSON object order follows insertion, which follows the backend's map iteration.
  // Unsorted, the same unchanged data could reshuffle between two polls.
  assert.deepEqual(tagEntries({ session: "s", day: "d", agent: "a" }), [
    ["agent", "a"],
    ["day", "d"],
    ["session", "s"],
  ]);
});

test("an item with no tags renders nothing", () => {
  assert.equal(hasTags({}), false);
  assert.equal(hasTags(undefined), false);
  assert.equal(hasTags({ a: "" }), true, "a tag with an empty VALUE is still a tag");
});

// --- the two labels ---

test("both halves of a graph row say whether they are filterable", () => {
  // The requirement is the LABELLING, not the layout: a caller has to be able to tell
  // which of the two a query could narrow on. The console showed the payload alone
  // before this, which taught the opposite.
  assert.match(TAGS_LABEL, /filterable/i);
  assert.match(PROPS_LABEL, /not filterable/i);
  assert.notEqual(TAGS_LABEL, PROPS_LABEL);
});

test("the payload label appears only where tags sit beside it", () => {
  // Two requirements pull against each other on one row. The separation requirement
  // asks for disambiguation "where an item carries BOTH"; the no-change requirement
  // says an item with no tags is presented as it was before tags existed. A row with
  // properties and no tags satisfies only the second, so labelling it would change an
  // untagged scope's view to disambiguate it from something not on screen.
  assert.equal(showPropsLabel({ session: "s-991" }), true);
  assert.equal(showPropsLabel({}), false, "properties alone stay as they were");
  assert.equal(showPropsLabel(undefined), false);
});

// --- what a narrowed read promises ---

test("the narrowing rule states that the filter comes first", () => {
  assert.match(NARROWING_RULE, /before/i);
  // The log case is the one worth reading twice, so it is spelled out rather than
  // left to the reader to generalize.
  assert.match(NARROWING_RULE, /most recent steps/i);
  assert.match(NARROWING_RULE, /not the most recent steps/i);
});

test("a short result is described as the caller's own narrowing, not truncation", () => {
  assert.match(SMALL_RESULT_NOTE, /fewer items matched/i);
  assert.doesNotMatch(SMALL_RESULT_NOTE, /truncat/i);
});

test("the graph note explains an absence rather than promising a control", () => {
  assert.match(GRAPH_ABSENCE, /traversal/i);
  assert.doesNotMatch(GRAPH_ABSENCE, /coming soon|not yet|unavailable/i);
});

// --- refusals ---

test("an unimplemented operator reads as its own answer, not a transient failure", () => {
  // UNIMPLEMENTED arrives as 501. It is a real answer a caller can act on, so the
  // backend's own words are preferred and the fallback must not invite a retry.
  assert.equal(queryFailure(501, "Operator X is not implemented."), "Operator X is not implemented.");
  assert.doesNotMatch(queryFailure(501, ""), /try again/i);
});

test("the four refusals stay distinct", () => {
  const said = "";
  const msgs = [400, 403, 404, 501].map((s) => queryFailure(s, said));
  assert.equal(new Set(msgs).size, 4);
  assert.match(queryFailure(403, said), /permission/i);
  // 404 covers two things at once (deleted, or reach withdrawn) and says both, since
  // asserting deletion would report an erasure the platform never performed.
  assert.match(queryFailure(404, said), /deleted/i);
  assert.match(queryFailure(404, said), /withdrawn/i);
});

test("the backend's own words win where it wrote any", () => {
  assert.equal(queryFailure(400, "  Key %% is not valid.  "), "Key %% is not valid.");
  assert.match(queryFailure(400, ""), /filter keys/i);
});

// --- structural: the component ---

const COMPONENT = strip(
  readFileSync(new URL("../components/MemoryInspector.tsx", import.meta.url), "utf8"),
);
const ROUTE = strip(
  readFileSync(
    new URL("../app/api/scopes/[id]/memory/query/route.ts", import.meta.url),
    "utf8",
  ),
);

// strip removes comments. Structural assertions read the stripped source: a comment
// that merely NAMES what is absent ("no pager here") would otherwise fail a test
// asserting the thing itself is absent, which is the wrong answer to the right
// question.
function strip(src: string): string {
  return src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
}

test("all four listed kinds render their tags", () => {
  // The log step, the chunk and the narrowed read's semantic match render TagList
  // directly. The two graph kinds go through GraphRowFields, which renders both halves
  // of a row together so neither call site can label one and not the other.
  const direct = COMPONENT.match(/<TagList /g) ?? [];
  assert.ok(direct.length >= 3, `expected a TagList per non-graph kind, found ${direct.length}`);
  const graph = COMPONENT.match(/<GraphRowFields /g) ?? [];
  assert.equal(graph.length, 2, "one for nodes, one for edges");
});

test("the payload block is labelled by the rule, not at the call site", () => {
  // The decision lives in lib/memory so it is testable and stated once. A call site
  // passing a literal would be the drift this guards against.
  assert.match(COMPONENT, /labelled=\{showPropsLabel\(tags\)\}/);
  assert.doesNotMatch(COMPONENT, /labelled=\{(true|false)\}/);
});

test("the narrowed mode offers no pager", () => {
  // The platform does not page a query. A "Load more" in this mode could not deliver,
  // and a control that cannot deliver is worse than none.
  const narrow = COMPONENT.slice(COMPONENT.indexOf("function NarrowView"));
  assert.doesNotMatch(narrow, /LoadMore|nextLogToken|pageToken|Load more/);
});

test("the narrowed mode sends no graph section", () => {
  // The platform narrows graph elements only inside a traversal, and this console has
  // no traversal view. Absent, not present-and-refusing.
  const narrow = COMPONENT.slice(COMPONENT.indexOf("function NarrowView"));
  assert.doesNotMatch(narrow, /graph:\s*\{/);
});

test("the listing does not filter its rows in the browser", () => {
  // The rejected design, and rejected on correctness: a predicate applied after the
  // platform chose the page inverts the platform's ordering guarantee, and the most
  // recent page of a busy log may contain none of the matching steps. It is REJECTED
  // in the spec, so this test is what a review can point at.
  const listing = COMPONENT.slice(0, COMPONENT.indexOf("function NarrowView"));
  assert.doesNotMatch(listing, /\.filter\(\s*\(?\s*(s|c|n|e|row|step)\s*\)?\s*=>[^)]*(includes|match|test)/);
});

// --- structural: the BFF route ---

test("the query route relays each refusal with its own status", () => {
  // add-scope-console 7.6 was exactly this defect one route over: a BFF turning a 403
  // into a 404, caught only in the deployed app. All four statuses must survive.
  for (const s of ["403", "404", "400", "501"]) {
    assert.match(ROUTE, new RegExp(`status:\\s*(e\\.status|${s})`), s);
    assert.match(ROUTE, new RegExp(`===\\s*${s}|status ===\\s*${s}`), s);
  }
});

test("the query route builds only a read", () => {
  // Memory inspection is specified read-only, and the narrowed read inherits that.
  // Nothing on this path may commit, supersede or delete.
  assert.doesNotMatch(ROUTE, /commitMemory|supersede|deleteScope|destroy/i);
  assert.match(ROUTE, /backend\.queryMemory/);
});

test("the query route does not interpret the filters it forwards", () => {
  // It re-checks the SHAPE (operator, key charset, count) via parseFilters and passes
  // the filters on as data. The platform owns what a filter MEANS.
  assert.match(ROUTE, /parseFilters/);
  assert.doesNotMatch(ROUTE, /OPERATOR_LESS_THAN|localeCompare|new RegExp/);
});

test("a plan limit on a query names the limit, its reset, and any retry delay", () => {
  const daily = "Your plan allows 1000 memory and data queries per UTC day and you have used 1000. The allowance resets at the next UTC midnight.";
  assert.equal(queryFailure(429, daily), daily);
  assert.match(queryFailure(429, "Too many queries per second for your plan. Retry shortly.", 2), /Try again in 2s\.$/);
  assert.match(queryFailure(429, ""), /query limit/);
});
