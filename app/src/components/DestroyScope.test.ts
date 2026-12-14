// Guards on the destruction flow, which is the highest-consequence control in the
// console: it erases every memory row beneath a scope in one transaction, with no
// undo, and for a subject scope it is somebody's answer to a right-to-be-forgotten
// request.
//
// TWO KINDS OF TEST HERE, and the split is deliberate.
//
// The COPY is pure functions in lib/memoryscopes, so it is tested directly. What is
// being pinned is not wording-for-its-own-sake but three platform properties that
// would mislead a person if the console got them wrong: that the erasure is described
// as total and irreversible, that a SUBJECT erasure states the limit of what it
// reaches, and that the receipt claims an instant and never an inventory.
//
// The COMPONENT is tested by reading its source, in the same spirit as
// middleware.test.ts: there is no DOM harness in this project (node's own runner, no
// framework), and the properties worth guaranteeing here are structural rather than
// visual. "Mounting this cannot delete anything" is provable from the absence of
// effects; it does not need a rendered tree.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  erasureGate,
  erasureLimit,
  erasureReceipt,
  erasureScope,
} from "../lib/memoryscopes";

const SRC = readFileSync(new URL("./DestroyScope.tsx", import.meta.url), "utf8");

// CODE is the source with comments stripped. Structural assertions read this rather
// than SRC: a comment that merely NAMES a hook ("this component runs no useEffect")
// would otherwise fail a test asserting the hook is absent, which is the wrong answer
// to the right question. Copy assertions do not read the source at all; they read the
// functions in lib/memoryscopes, because a sentence in JSX is wrapped across lines by
// the formatter and matching it here would pin the line breaks instead of the words.
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");

// --- the copy ---

test("the erasure is described as total and irreversible, for both kinds", () => {
  for (const kind of ["SCOPE_KIND_AGENT", "SCOPE_KIND_SUBJECT"] as const) {
    const s = erasureScope(kind);
    assert.match(s, /every memory row/i, kind);
    assert.match(s, /one transaction/i, kind);
    assert.match(s, /no undo/i, kind);
  }
});

test("a subject erasure states the limit of what it reaches", () => {
  const limit = erasureLimit("SCOPE_KIND_SUBJECT");
  assert.ok(limit, "a subject destruction states no limit");
  // The sentence someone answering a request about a person needs BEFORE they treat
  // this control as their answer: an agent workspace that recorded something about
  // the same person separately is untouched.
  assert.match(limit!, /does not reach/i);
  assert.match(limit!, /agent workspace/i);
  assert.match(limit!, /same subject/i);
  // Says "subject", not "person": a subject is any durable entity (an end user, a
  // customer account, a team), and what makes this sentence matter is that the
  // erasure is incomplete, not who it is about.
  assert.doesNotMatch(limit!, /person/i);
});

test("an agent destruction invents no symmetrical caveat", () => {
  // Nobody destroys a workspace as a compliance act, so a limit sentence there would
  // be noise that dilutes the one that matters.
  assert.equal(erasureLimit("SCOPE_KIND_AGENT"), null);
});

test("the receipt reports the instant it committed", () => {
  const line = erasureReceipt("SCOPE_KIND_SUBJECT", "12 Aug 2026, 09:14");
  assert.match(line, /erased at 12 Aug 2026, 09:14/);
});

test("the receipt claims no inventory of what was removed", () => {
  // The platform makes no itemised erasure claim on any surface, so the console must
  // not appear to either: no counts, and nothing reconstructed into one. A number in
  // this sentence would read as platform-attested evidence.
  for (const kind of ["SCOPE_KIND_AGENT", "SCOPE_KIND_SUBJECT"] as const) {
    const line = erasureReceipt(kind, "12 Aug 2026, 09:14");
    const withoutInstant = line.replace("12 Aug 2026, 09:14", "");
    assert.doesNotMatch(withoutInstant, /\d/, `${kind}: the receipt carries a figure`);
    assert.doesNotMatch(withoutInstant, /\brows?\b|\bchunks?\b|\bsteps?\b|\bnodes?\b|\bedges?\b/i, kind);
  }
});

test("a receipt with no instant says so rather than inventing one", () => {
  // A 200 whose receipt carries no timestamp. (A 404 no longer reaches this copy at
  // all: it is a refusal now, not a completed erasure — see the 404 test below.) The
  // commit instant IS the attestation, so its absence has to be stated, not papered
  // over with "just now".
  const line = erasureReceipt("SCOPE_KIND_SUBJECT", "");
  assert.match(line, /no commit instant/i);
  assert.doesNotMatch(line, /just now|moments ago/i);
});

// --- the component's structure ---

test("mounting the control cannot delete anything", () => {
  // No effects at all, so there is no code path that runs on mount, on re-render, or
  // on navigating back to the page. The destruction is reachable only from the click
  // handler. This is the property that makes "loading the page destroys nothing" true
  // by construction rather than by review.
  assert.doesNotMatch(CODE, /useEffect|useLayoutEffect/);
});

test("the only unsafe request is a DELETE, and it is behind the armed gate", () => {
  // Exactly one fetch in the file, and it is the DELETE.
  const fetches = [...CODE.matchAll(/fetch\(/g)];
  assert.equal(fetches.length, 1, "expected exactly one request in this component");
  assert.match(CODE, /method:\s*"DELETE"/);

  // The gate: the handler returns early unless the typed id matches, and the button
  // is disabled until then. Both, deliberately, so neither is the only thing standing
  // between a click and an erasure.
  assert.match(CODE, /if \(busy \|\| !armed\) return;/);
  assert.match(CODE, /disabled=\{busy \|\| !armed\}/);
  assert.match(CODE, /const armed = typed\.trim\(\) === scopeId;/);
});

test("the typed id is presented as a gate, not as the identification", () => {
  // The read-back above the card is what identifies the target; retyping an id you
  // already had proves nothing about whether it is the right one. The copy has to say
  // which is which, or the gate reads as the check.
  for (const kind of ["SCOPE_KIND_AGENT", "SCOPE_KIND_SUBJECT"] as const) {
    const gate = erasureGate(kind);
    assert.match(gate, /only unlocks the button/, kind);
    assert.match(gate, /cannot tell you/, kind);
    // It points at the read-back, naming the fields the caller is meant to compare.
    assert.match(gate, /region and creation date/, kind);
  }
  // A subject's read-back includes its KIND, because an id that names an agent
  // workspace is exactly the wrong-but-existing identifier this guards against.
  assert.match(erasureGate("SCOPE_KIND_SUBJECT"), /kind, region and creation date/);
  // And the box's own label says unlock, never confirm.
  assert.match(CODE, /to unlock/);
  assert.doesNotMatch(CODE, /to confirm/);
});

test("the receipt replaces the control instead of navigating away", () => {
  // The old agent flow pushed back to the listing and dropped the receipt, leaving a
  // caller with a row that vanished and no record of the erasure. The instant is the
  // platform's only attestation, so it stays on screen until dismissed.
  assert.match(CODE, /if \(receipt\) \{/);
  assert.match(CODE, /erasureReceipt\(kind,/);
  // And the navigation is the caller's choice, from a button, after they have seen it.
  assert.match(CODE, /onClick=\{\(\) => router\.push\(returnTo\)\}/);
});

test("a 404 is refused rather than rendered as a completed erasure", () => {
  // The BFF route answers 404 for a scope the caller cannot reach as well as for one
  // that is absent, so that neither discloses the other. This control therefore cannot
  // read a 404 as "already gone, job done": that would attest an erasure to a caller
  // whose delete was REFUSED, and the receipt is the platform's only attestation.
  //
  // Structural, because the branch is what matters: the 404 arm must set an error and
  // return, and must not fall through to the setReceipt path.
  assert.match(CODE, /if \(res\.status === 404\) \{/);
  const arm = CODE.match(/if \(res\.status === 404\) \{([\s\S]*?)\n {6}\}/);
  assert.ok(arm, "could not isolate the 404 arm");
  assert.match(arm[1], /setError\(erasureUnavailable\(kind\)\)/);
  assert.match(arm[1], /return;/);
  assert.doesNotMatch(arm[1], /setReceipt/);
  // And the old reading must be gone: a guard that tolerated 404 alongside res.ok is
  // exactly what let a refusal through.
  assert.doesNotMatch(CODE, /!res\.ok && res\.status !== 404/);
});
