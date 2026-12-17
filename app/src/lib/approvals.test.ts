import test from "node:test";
import assert from "node:assert/strict";
import {
  readTokenFromFragment,
  clearFragment,
  linkState,
  statusLabel,
  deliveryLabel,
  deliveryTone,
  quorumSummary,
  expiryNote,
  EXPIRY_NOTE_ANY,
  approvalReadOutcome,
  decisionLabel,
  payloadText,
} from "./approvals";
import { PERMISSIONS, capabilitiesFor } from "./perms";

// THE FRAGMENT READ IS THE SECURITY CENTRE OF THE CLIENT SIDE. The token reaches
// the browser and nothing else precisely because it rides in the fragment, so this
// is the half of that contract the console owns.
test("readTokenFromFragment reads the token the platform emits", () => {
  assert.equal(readTokenFromFragment("#t=jennah_apr_abc123"), "jennah_apr_abc123");
  // With or without the leading '#': location.hash includes it, a hand-parsed URL
  // may not.
  assert.equal(readTokenFromFragment("t=jennah_apr_abc123"), "jennah_apr_abc123");
});

test("readTokenFromFragment tolerates other parameters and ordering", () => {
  assert.equal(readTokenFromFragment("#a=1&t=tok&b=2"), "tok");
  assert.equal(readTokenFromFragment("#b=2&t=tok"), "tok");
});

test("readTokenFromFragment percent-decodes", () => {
  assert.equal(readTokenFromFragment("#t=a%2Bb"), "a+b");
});

test("readTokenFromFragment returns empty for anything that is not a token", () => {
  // Each of these must produce the "open this from your email" state rather than
  // sending junk to the platform and rendering its refusal as a broken link.
  for (const hash of ["", "#", "#other=1", "#t", "#tt=x", "#T=x"]) {
    assert.equal(readTokenFromFragment(hash), "", `hash ${JSON.stringify(hash)}`);
  }
  // A malformed escape is not a half-decoded token.
  assert.equal(readTokenFromFragment("#t=%E0%A4%A"), "");
});

test("readTokenFromFragment does not read a query parameter", () => {
  // Guards against the "simplification" this design exists to prevent: a token in
  // the query string lands in access logs and Referer headers.
  assert.equal(readTokenFromFragment("?t=tok"), "");
});

test("clearFragment strips the fragment and leaves the rest alone", () => {
  assert.equal(
    clearFragment("https://console.example/approvals/decide#t=tok"),
    "https://console.example/approvals/decide",
  );
  assert.equal(
    clearFragment("https://console.example/approvals/decide?x=1#t=tok"),
    "https://console.example/approvals/decide?x=1",
  );
  assert.equal(
    clearFragment("https://console.example/approvals/decide"),
    "https://console.example/approvals/decide",
  );
});

test("linkState offers the decision only when the platform says decidable", () => {
  assert.equal(linkState({ status: "APPROVAL_STATUS_PENDING", decidable: true }), "decidable");
});

test("linkState explains each terminal outcome", () => {
  assert.equal(linkState({ status: "APPROVAL_STATUS_APPROVED", decidable: false }), "decided");
  assert.equal(linkState({ status: "APPROVAL_STATUS_REJECTED", decidable: false }), "decided");
  assert.equal(linkState({ status: "APPROVAL_STATUS_EXPIRED", decidable: false }), "expired");
  assert.equal(linkState({ status: "APPROVAL_STATUS_CANCELLED", decidable: false }), "cancelled");
});

test("linkState directs to sign-in when the request refuses the link", () => {
  assert.equal(
    linkState({
      status: "APPROVAL_STATUS_PENDING",
      decidable: false,
      requireAuthenticatedDecider: true,
    }),
    "sign-in",
  );
});

// An approver who has already answered sees the outcome, not an error: from their
// point of view the request IS decided, whatever the quorum is still waiting for.
test("linkState reads an already-answered approver as decided", () => {
  assert.equal(linkState({ status: "APPROVAL_STATUS_PENDING", decidable: false }), "decided");
});

// The platform refuses to distinguish never-issued from spent from foreign, so the
// console must not appear to either. A null describe is one state with one message.
test("linkState collapses every unusable token into one state", () => {
  assert.equal(linkState(null), "unusable");
});

test("statusLabel does not guess at an unknown status", () => {
  assert.equal(statusLabel("APPROVAL_STATUS_PENDING"), "Waiting");
  assert.equal(statusLabel("APPROVAL_STATUS_APPROVED"), "Approved");
  assert.equal(statusLabel("APPROVAL_STATUS_CANCELLED"), "Withdrawn");
  // An older console reading a newer platform says so rather than inventing a
  // label that might mean the opposite of the truth.
  assert.equal(statusLabel("APPROVAL_STATUS_SOMETHING_NEW"), "Unknown");
});

// "Sent", not "Delivered": the platform records provider acceptance, not arrival,
// and the console must not imply a guarantee the platform does not make.
test("deliveryLabel does not overclaim", () => {
  assert.equal(deliveryLabel("DELIVERY_STATE_DELIVERED"), "Sent");
  assert.equal(deliveryLabel("DELIVERY_STATE_PENDING"), "Sending");
  assert.equal(deliveryLabel("DELIVERY_STATE_FAILED"), "Undelivered");
});

test("deliveryTone makes a failed notification read as a problem", () => {
  assert.equal(deliveryTone("DELIVERY_STATE_FAILED"), "bad");
  assert.equal(deliveryTone("DELIVERY_STATE_DELIVERED"), "ok");
  assert.equal(deliveryTone("DELIVERY_STATE_PENDING"), "muted");
  assert.equal(deliveryTone("whatever"), "warn");
});

test("quorumSummary is silent for a single approver and explicit otherwise", () => {
  assert.equal(quorumSummary(1, 0, 1), "");
  assert.match(quorumSummary(1, 0, 3), /first answer decides/);
  assert.match(quorumSummary(3, 2, 3), /2 of 3/);
});

test("expiryNote says plainly that not answering is a no", () => {
  assert.match(expiryNote("ON_EXPIRE_DENY"), /denied/);
  assert.match(expiryNote("ON_EXPIRE_EXPIRE"), /never approved automatically/);
});

// ---------------------------------------------------------------------------
// Permission gating
// ---------------------------------------------------------------------------

// The personal queue needs NO permission — it returns only what was addressed to
// the caller — while the enterprise listing is what approval.requests:read widens
// to. A console that gated the whole page would hide it from exactly the people
// being asked to decide something.
test("a plain member can reach approvals but not browse the enterprise's", () => {
  const member = capabilitiesFor(
    [
      "agent.agents:read",
      "agent.memory:read",
      "iam.members:read",
      "billing.plan:read",
    ],
    "ROLE_MEMBER",
  );
  assert.equal(member.readApprovals, false);
  assert.equal(member.cancelApprovals, false);
  assert.equal(member.readApprovers, false);
  assert.equal(member.manageApprovers, false);
});

test("the approval capabilities are each gated by their own permission", () => {
  const caps = capabilitiesFor(
    [
      PERMISSIONS.approvalsRead,
      PERMISSIONS.approvalsCancel,
      PERMISSIONS.approversRead,
      PERMISSIONS.approversManage,
    ],
    "ROLE_MEMBER",
  );
  assert.equal(caps.readApprovals, true);
  assert.equal(caps.cancelApprovals, true);
  assert.equal(caps.readApprovers, true);
  assert.equal(caps.manageApprovers, true);

  // Reading the allowlist does not confer editing it: management-class is what
  // keeps an agent from widening who it may email.
  const readOnly = capabilitiesFor([PERMISSIONS.approversRead], "ROLE_MEMBER");
  assert.equal(readOnly.readApprovers, true);
  assert.equal(readOnly.manageApprovers, false);
});

// The catalog has no decide action, and the console must never invent one: a
// permission that let an administrator answer a question addressed to someone else
// would defeat the point of asking a named human.
test("the console gates no decide permission", () => {
  for (const id of Object.values(PERMISSIONS)) {
    assert.ok(
      !/^approval\..*:(decide|approve)$/.test(id),
      `console gates ${id}, but deciding is capability-based and cannot be a role grant`,
    );
  }
});

// ---------------------------------------------------------------------------
// The token never reaches a log line
// ---------------------------------------------------------------------------

// A SOURCE SCAN, for the same reason the backend's rule-inference guard is one:
// the defect is an ABSENCE (nobody logged it) and no input can demonstrate that a
// log statement was never written. The token arrives in a request BODY rather than
// a URL precisely so it stays out of access logs; writing it into an application
// log would give back everything that design bought.
test("no BFF approval route logs the token", async () => {
  const { readFileSync, readdirSync, statSync } = await import("node:fs");
  const { join } = await import("node:path");

  const walk = (dir: string): string[] =>
    readdirSync(dir).flatMap((name) => {
      const full = join(dir, name);
      return statSync(full).isDirectory() ? walk(full) : full.endsWith(".ts") ? [full] : [];
    });

  const routes = walk("src/app/api/approvals").concat(walk("src/app/api/approvers"));
  assert.ok(routes.length >= 4, `expected the approval BFF routes, found ${routes.length}`);

  for (const file of routes) {
    const src = readFileSync(file, "utf8");
    for (const [i, line] of src.split("\n").entries()) {
      const code = line.split("//")[0];
      if (!/console\.(log|info|warn|error|debug)/.test(code)) continue;
      assert.fail(
        `${file}:${i + 1} logs from an approval route; the capability token passes through ` +
          `these handlers and must never reach a log line:\n\t${line.trim()}`,
      );
    }
  }
});

// The decision page component must not put the token anywhere the browser would
// expose it: no query string, no link href, no rendered output.
test("the decision component keeps the token out of URLs", async () => {
  const { readFileSync } = await import("node:fs");
  const src = readFileSync("src/components/DecideApproval.tsx", "utf8");
  const code = src
    .split("\n")
    .map((l) => l.split("//")[0])
    .join("\n");

  assert.ok(!/[?&]t=\$\{/.test(code), "the component builds a URL carrying the token");
  assert.ok(!/console\./.test(code), "the component logs; the token is in scope here");
  // The token leaves only in a POST body to our own BFF.
  assert.ok(
    /JSON.stringify\(\{\s*token/.test(code) || /token,\n/.test(code),
    "the component should send the token in a JSON body",
  );
});

// The public decision page cannot know on_expire: the token view deliberately
// carries the question put to the approver, not the enterprise's configuration. So
// its note must be true under BOTH dispositions.
//
// It previously hardcoded the DENY wording, which told an approver on an
// ON_EXPIRE_EXPIRE request that not answering would deny it. Wrong about
// consequences is the worst thing this page can be.
test("the public expiry note is true under either disposition", () => {
  assert.doesNotMatch(EXPIRY_NOTE_ANY, /denied/i, "claims a disposition it cannot know");
  assert.doesNotMatch(EXPIRY_NOTE_ANY, /expires undecided/i, "claims a disposition it cannot know");
  // The part that IS identical either way, and the part worth stating.
  assert.match(EXPIRY_NOTE_ANY, /never approved automatically/i);
});

// A REGRESSION GUARD FOR A PAGE-KILLING BUG.
//
// Intl throws a TypeError when dateStyle/timeStyle are combined with any individual
// component option, timeZoneName included. The decision page did exactly that, so
// rendering any approval WITH a deadline (all of them) threw during render and
// React's error boundary replaced the entire page with "a client-side exception has
// occurred" — on the one page an external approver can reach, with no way to answer.
//
// The formatter itself lives in a client component that cannot be imported here
// (it pulls in next/link), so this asserts the OPTION COMBINATIONS directly. That is
// the actual contract: the page may use these, and must never use the third.
test("the deadline format options are ones Intl accepts", () => {
  const at = new Date("2026-08-12T12:14:57Z");

  // What the page uses: two calls, each valid on its own.
  assert.doesNotThrow(() => at.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" }));
  assert.doesNotThrow(() => new Intl.DateTimeFormat(undefined, { timeZoneName: "short" }).formatToParts(at));

  // What it must never go back to. If a future Intl relaxes this, the test fails
  // loudly rather than silently blessing a combination that still throws on older
  // browsers, which is where an approver's mail client actually opens the link.
  assert.throws(
    () => at.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short", timeZoneName: "short" }),
    TypeError,
    "dateStyle/timeStyle combined with timeZoneName must still be rejected",
  );
});

// ---------------------------------------------------------------------------
// Questions (add-approval-questions)
// ---------------------------------------------------------------------------

import {
  isQuestion,
  kindLabel,
  toggleChoice,
  answerProblem,
  answerLabels,
  answerSummary,
  normalizeQuestion,
  normalizeAnswer,
  parseDecideBody,
  QUESTION_EXPIRY_NOTE,
  isLongText,
  type Question,
} from "./approvals";

const single: Question = {
  choices: [
    { id: "canary", label: "Canary first", description: "5% for an hour" },
    { id: "all", label: "All at once", description: "" },
  ],
  multiSelect: false,
  allowFreeText: false,
};
const multi: Question = { ...single, multiSelect: true };
const textOnly: Question = { choices: [], multiSelect: false, allowFreeText: true };
const both: Question = { ...single, allowFreeText: true };

test("a question's statuses read in its own words", () => {
  assert.equal(statusLabel("APPROVAL_STATUS_ANSWERED", "APPROVAL_KIND_QUESTION"), "Answered");
  assert.equal(statusLabel("APPROVAL_STATUS_REJECTED", "APPROVAL_KIND_QUESTION"), "Declined");
  // An approval's rejection is unchanged.
  assert.equal(statusLabel("APPROVAL_STATUS_REJECTED", "APPROVAL_KIND_APPROVAL"), "Rejected");
  assert.equal(statusLabel("APPROVAL_STATUS_REJECTED"), "Rejected");
  // An answered link is a decided one.
  assert.equal(linkState({ status: "APPROVAL_STATUS_ANSWERED", decidable: false }), "decided");
});

test("kinds are matched explicitly and never guessed", () => {
  assert.equal(isQuestion("APPROVAL_KIND_QUESTION"), true);
  for (const k of ["", "APPROVAL_KIND_APPROVAL", "APPROVAL_KIND_UNSPECIFIED", "APPROVAL_KIND_POLL"]) {
    assert.equal(isQuestion(k), false, k);
  }
  assert.equal(kindLabel("APPROVAL_KIND_QUESTION"), "Question");
  assert.equal(kindLabel("APPROVAL_KIND_APPROVAL"), "Approval");
  assert.equal(kindLabel("APPROVAL_KIND_POLL"), "Unknown");
});

test("a question's expiry is never described as denial", () => {
  assert.doesNotMatch(QUESTION_EXPIRY_NOTE, /den|no\b|reject|approv/i);
  assert.match(QUESTION_EXPIRY_NOTE, /expires unanswered/);
});

test("toggleChoice: single replaces, multi toggles and keeps the offered order", () => {
  assert.deepEqual(toggleChoice(single, ["canary"], "all"), ["all"]);
  assert.deepEqual(toggleChoice(multi, ["all"], "canary"), ["canary", "all"]);
  assert.deepEqual(toggleChoice(multi, ["canary", "all"], "canary"), ["all"]);
});

test("answerProblem mirrors the platform's answer rules", () => {
  assert.equal(answerProblem(single, ["canary"], ""), null);
  assert.equal(answerProblem(multi, ["canary", "all"], ""), null);
  assert.equal(answerProblem(textOnly, [], "use blue"), null);
  assert.equal(answerProblem(both, ["all"], "because"), null);

  assert.match(answerProblem(single, ["nope"], "") ?? "", /options shown/);
  assert.match(answerProblem(single, ["canary", "all"], "") ?? "", /one option/);
  assert.match(answerProblem(single, ["canary"], "extra") ?? "", /written answer/);
  // Empty is refused, because declining is a separate act.
  assert.match(answerProblem(single, [], "") ?? "", /or decline/);
  assert.match(answerProblem(textOnly, [], "   ") ?? "", /or decline/);
  assert.match(answerProblem(textOnly, [], "x".repeat(4001)) ?? "", /limit is 4000/);
});

test("answerSummary reads an answer back in one line", () => {
  assert.deepEqual(answerLabels(multi, ["all", "canary"]), ["Canary first", "All at once"]);
  assert.equal(answerSummary({ choiceLabels: ["Canary first"], text: "ship monday" }), 'Canary first; "ship monday"');
  assert.equal(answerSummary({ choiceLabels: [], text: "just text" }), '"just text"');
  assert.equal(answerSummary(null), "");
});

test("the question and answer read the same under either wire spelling", () => {
  const json = normalizeQuestion({
    choices: [{ id: "a", label: "A", description: "d" }],
    multiSelect: true,
    allowFreeText: true,
  });
  const proto = normalizeQuestion({
    choices: [{ id: "a", label: "A", description: "d" }],
    multi_select: true,
    allow_free_text: true,
  });
  assert.deepEqual(json, proto);
  assert.deepEqual(json?.choices[0], { id: "a", label: "A", description: "d" });

  assert.deepEqual(
    normalizeAnswer({ choice_ids: ["a"], choice_labels: ["A"], text: "t", approver_id: "ap-1", answered_at: "2026-10-13T00:00:00Z" }),
    { choiceIds: ["a"], choiceLabels: ["A"], text: "t", approverId: "ap-1", answeredAt: "2026-10-13T00:00:00Z" },
  );
  // Absent stays absent: a declined question must not appear to carry an answer.
  assert.equal(normalizeAnswer(undefined), null);
  assert.equal(normalizeQuestion(null), null);
});

test("parseDecideBody: an answer travels only with ANSWER", () => {
  const ok = parseDecideBody({
    token: "t",
    decision: "DECISION_VALUE_ANSWER",
    answer: { choiceIds: ["a"], text: "x" },
  });
  assert.ok(!("error" in ok));
  if (!("error" in ok)) assert.deepEqual(ok.answer, { choiceIds: ["a"], text: "x" });

  const decline = parseDecideBody({ approvalId: "ap-1", decision: "DECISION_VALUE_REJECT" });
  assert.ok(!("error" in decline) && decline.answer === undefined);

  for (const [name, body, want] of [
    ["answer without one", { token: "t", decision: "DECISION_VALUE_ANSWER" }, "invalid_answer"],
    ["answer on a reject", { token: "t", decision: "DECISION_VALUE_REJECT", answer: { choiceIds: ["a"] } }, "invalid_answer"],
    ["answer on an approve", { token: "t", decision: "DECISION_VALUE_APPROVE", answer: { text: "x" } }, "invalid_answer"],
    ["ids not strings", { token: "t", decision: "DECISION_VALUE_ANSWER", answer: { choiceIds: [1] } }, "invalid_answer"],
    ["unknown decision", { token: "t", decision: "DECISION_VALUE_MAYBE" }, "invalid_decision"],
    ["no origin", { decision: "DECISION_VALUE_APPROVE" }, "token_or_approval_required"],
    ["empty body", null, "invalid_decision"],
  ] as const) {
    const got = parseDecideBody(body);
    assert.ok("error" in got && got.error === want, `${name}: ${JSON.stringify(got)}`);
  }
});

test("isLongText collapses a wall of text and leaves a short summary alone", () => {
  assert.equal(isLongText("", 3), false);
  assert.equal(isLongText("Refund order 1234 for a damaged item.", 3), false);
  // Three short lines fit in three; a fourth does not.
  assert.equal(isLongText("a\nb\nc", 3), false);
  assert.equal(isLongText("a\nb\nc\nd", 3), true);
  // One long paragraph wraps past the limit.
  assert.equal(isLongText("x".repeat(90 * 3), 3), false);
  assert.equal(isLongText("x".repeat(90 * 3 + 1), 3), true);
  // The typical agent pause: several paragraphs and a list.
  const wall = "I finished the schema task.\n\nBefore I continue:\n- option one\n- option two\n- option three";
  // Six lines, the blank one included: it fits six exactly and not five.
  assert.equal(isLongText(wall, 6), false);
  assert.equal(isLongText(wall, 5), true);
});

test("approvalReadOutcome never tells a non-reader whether an approval exists", () => {
  assert.equal(approvalReadOutcome(403, false), "hidden");
  assert.equal(approvalReadOutcome(404, false), "hidden");
  assert.equal(approvalReadOutcome(403, true), "hidden");
  assert.equal(approvalReadOutcome(404, true), "not_found");
  assert.equal(approvalReadOutcome(502, true), "failed");
});

test("decisionLabel names each decision", () => {
  assert.equal(decisionLabel("DECISION_VALUE_APPROVE"), "Approved");
  assert.equal(decisionLabel("DECISION_VALUE_REJECT"), "Rejected");
  assert.equal(decisionLabel("DECISION_VALUE_ANSWER"), "Answered");
});

test("payloadText writes hidden characters as escapes and keeps the rest", () => {
  const payload = { to: "acct\u202e9012\u200b", tag: "\u{e0041}", name: "山田　太郎 é" };
  const text = payloadText(payload);
  assert.ok(text.includes("acct\\u202e9012\\u200b"));
  assert.ok(text.includes("\\udb40\\udc41"));
  assert.ok(text.includes('\n  "name": "山田　太郎 é"'));
  assert.deepEqual(JSON.parse(text), payload);
});
