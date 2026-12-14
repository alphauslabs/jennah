// Guards on the approval BFF routes for questions (add-approval-questions).
//
// A route handler imports `next/server`, which does not resolve under plain node,
// so these read the source. The decisions themselves live in lib/approvals
// (parseDecideBody, normalizeQuestion, normalizeAnswer) and are unit-tested there;
// what this file adds is that the routes and the backend client USE them.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const strip = (s: string) => s.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const DECIDE = strip(readFileSync(new URL("./decide/route.ts", import.meta.url), "utf8"));
const BACKEND = strip(readFileSync(new URL("../../../lib/backend.ts", import.meta.url), "utf8"));

test("decide parses its body through the one tested shape check", () => {
  assert.match(DECIDE, /parseDecideBody\(raw\)/);
  // And the answer it parsed is the one it sends.
  assert.match(DECIDE, /submitApprovalDecision\(\s*\{[^}]*\banswer,/s);
});

test("an answer that does not fit is not reported as already decided", () => {
  // Both arrive from the platform as a bad request; the reason is what separates
  // them, and the invalid one must be checked FIRST or it reads as decided.
  const invalid = DECIDE.indexOf("REASON_APPROVAL_INVALID");
  const decided = DECIDE.indexOf('"already_decided"');
  assert.ok(invalid >= 0, "the decide route never checks the invalid-request reason");
  assert.ok(invalid < decided, "the already-decided mapping runs before the invalid-answer one");
  assert.match(DECIDE, /error: "invalid_answer" \}, \{ status: 422 \}/);
});

test("the backend client carries kind, question, and answer on every approval read", () => {
  const describe = BACKEND.slice(BACKEND.indexOf("export async function describeApprovalByToken"));
  const describeBody = describe.slice(0, describe.indexOf("\n}\n"));
  for (const f of ["kind:", "question: normalizeQuestion(", "answer: normalizeAnswer("]) {
    assert.ok(describeBody.includes(f), `describeApprovalByToken does not map ${f}`);
  }
  const norm = BACKEND.slice(BACKEND.indexOf("function normalizeApproval"));
  const normBody = norm.slice(0, norm.indexOf("\n}\n"));
  for (const f of ["kind:", "question: normalizeQuestion(", "answer: normalizeAnswer("]) {
    assert.ok(normBody.includes(f), `normalizeApproval does not map ${f}`);
  }
  // The submitted answer sends ids and text only; labels are the platform's.
  assert.match(BACKEND, /body\.answer = \{ choice_ids: input\.answer\.choiceIds, text: input\.answer\.text \}/);
});
