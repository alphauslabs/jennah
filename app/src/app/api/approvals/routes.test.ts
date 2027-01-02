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

const LIST_ROUTE = strip(readFileSync(new URL("./route.ts", import.meta.url), "utf8"));
const APPROVALS_PAGE = strip(readFileSync(new URL("../../(console)/approvals/page.tsx", import.meta.url), "utf8"));
const APPROVALS_INBOX = strip(readFileSync(new URL("../../../components/ApprovalsInbox.tsx", import.meta.url), "utf8"));

test("GET /api/approvals matches the console keyset pagination contract", () => {
  assert.match(LIST_ROUTE, /export const dynamic = "force-dynamic"/);
  assert.match(LIST_ROUTE, /Math\.min\(Math\.floor\(sizeRaw\), 200\)/);
  assert.match(LIST_ROUTE, /DEFAULT_PAGE_SIZE/);
  assert.match(LIST_ROUTE, /const awaitingMe = req\.nextUrl\.searchParams\.get\("awaiting_me"\) === "true"/);
  assert.match(LIST_ROUTE, /listApprovals\(token,\s*\{\s*awaitingMe,\s*pageSize,\s*pageToken\s*\}\)/);
  assert.match(LIST_ROUTE, /invalid_cursor/);
});

test("/approvals page wires parsePageSize to both listings and keys ApprovalsInbox", () => {
  assert.match(APPROVALS_PAGE, /parsePageSize\(\(await searchParams\)\.size\)/);
  assert.match(APPROVALS_PAGE, /awaitingMe:\s*true,\s*pageSize/);
  assert.match(APPROVALS_PAGE, /listApprovals\(token,\s*\{\s*pageSize\s*\}\)/);
  assert.match(APPROVALS_PAGE, /<ApprovalsInbox\s+key=\{pageSize\}/);
});

test("ApprovalsInbox paginates and displays both tables like other console listings", () => {
  assert.match(
    APPROVALS_INBOX,
    /\/api\/approvals\?awaiting_me=true&page_size=\$\{pageSize\}&page_token=/,
  );
  assert.match(
    APPROVALS_INBOX,
    /\/api\/approvals\?page_size=\$\{pageSize\}&page_token=/,
  );
  const pageSizeMatches = APPROVALS_INBOX.match(/<PageSize value=\{pageSize\} \/>/g) ?? [];
  assert.equal(pageSizeMatches.length, 2, "expected PageSize in both approval tables");
  const listFootMatches = APPROVALS_INBOX.match(/className="list-foot"/g) ?? [];
  assert.equal(listFootMatches.length, 2, "expected list-foot in both approval tables");
  assert.match(APPROVALS_INBOX, /className=\{`table fit-cols \$\{tableCols\}`\}/);
});
