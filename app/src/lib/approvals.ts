// Approval helpers for the console: the parts of the human-approval surface that
// both a server page and a client component need, and that are worth testing
// without a DOM. Framework-neutral (no "server-only"), no React.
//
// Three concerns live here:
//
//   1. Reading the capability token out of the URL FRAGMENT. This is the security
//      centre of the feature on the client side, so it is a named, tested function
//      rather than an inline `location.hash.slice(3)` somewhere in a component.
//   2. Classifying an unusable link into something a human can act on, WITHOUT
//      distinguishing states the platform deliberately refuses to distinguish.
//   3. Display labels for statuses and delivery states.
//
// The backend is the authority for all three. Everything here mirrors it so the
// browser can present; it is never the only check.

// ---------------------------------------------------------------------------
// The token in the fragment
// ---------------------------------------------------------------------------

// FRAGMENT_KEY is the parameter the emailed link carries the token under. The
// platform builds `<console-url>#t=<token>`; this is the other half of that
// contract and the two must not drift.
export const FRAGMENT_KEY = "t";

// readTokenFromFragment extracts the capability token from a URL fragment.
//
// WHY A FRAGMENT AT ALL, restated here because this is where someone would be
// tempted to "simplify" it into a query parameter: browsers do not send the
// fragment to the server. The token therefore reaches this page's JavaScript and
// nothing else: not the console's access log, not a Referer header, not a
// link-rewriting proxy's telemetry, not the platform's own logs. Moving it to a
// query string would defeat the entire delivery design.
//
// Accepts the fragment with or without its leading '#', and tolerates other
// parameters alongside it. Returns "" when there is no token, which is the signal
// the page uses to show the "open this from your email" state rather than a
// broken one.
export function readTokenFromFragment(hash: string): string {
  const raw = hash.startsWith("#") ? hash.slice(1) : hash;
  if (!raw) return "";
  for (const part of raw.split("&")) {
    const eq = part.indexOf("=");
    if (eq < 0) continue;
    if (part.slice(0, eq) !== FRAGMENT_KEY) continue;
    try {
      return decodeURIComponent(part.slice(eq + 1)).trim();
    } catch {
      // A malformed escape is not a token. Treat it as absent rather than
      // passing a half-decoded string to the platform.
      return "";
    }
  }
  return "";
}

// clearFragment returns the URL with its fragment removed, for replacing the
// address-bar entry once the token has been read into memory.
//
// This is hygiene, not protection: the token was already in the browser's history
// entry when the mail client opened it, and this cannot undo that. What it does
// buy is that a screenshot, a screen-share, or a shoulder-surfer sees a plain URL,
// and that a later copy-paste of the address bar does not hand someone a live
// credential.
export function clearFragment(href: string): string {
  const i = href.indexOf("#");
  return i < 0 ? href : href.slice(0, i);
}

// ---------------------------------------------------------------------------
// Link states
// ---------------------------------------------------------------------------

export type ApprovalStatus =
  | "APPROVAL_STATUS_PENDING"
  | "APPROVAL_STATUS_APPROVED"
  | "APPROVAL_STATUS_REJECTED"
  | "APPROVAL_STATUS_EXPIRED"
  | "APPROVAL_STATUS_CANCELLED"
  | "APPROVAL_STATUS_ANSWERED"
  | "APPROVAL_STATUS_UNSPECIFIED";

// LinkState is what the decision page shows.
//
//   "decidable"   the approver may act: buttons, with a confirmation step
//   "decided"     someone already answered; show the recorded outcome
//   "expired"     the deadline passed undecided
//   "cancelled"   the enterprise withdrew the request
//   "sign-in"     the request refuses the emailed link; direct them to sign in
//   "unusable"    the token resolved to nothing usable
export type LinkState =
  | "decidable"
  | "decided"
  | "expired"
  | "cancelled"
  | "sign-in"
  | "unusable";

// linkState maps a describe response onto what the page should render.
//
// NOTE WHAT IT CANNOT DISTINGUISH, because the platform deliberately refuses to:
// a token that was never issued, one already spent, and one belonging to an
// approval the caller may not see all arrive as the same refusal. So "unusable"
// is one state with one message. Splitting it would let a caller probe which
// tokens exist, and would not help the legitimate approver, who needs to contact
// whoever asked them either way.
export function linkState(d: {
  status?: string;
  decidable?: boolean;
  requireAuthenticatedDecider?: boolean;
} | null): LinkState {
  if (!d) return "unusable";
  if (d.decidable) return "decidable";
  switch (d.status) {
    case "APPROVAL_STATUS_APPROVED":
    case "APPROVAL_STATUS_REJECTED":
    case "APPROVAL_STATUS_ANSWERED":
      return "decided";
    case "APPROVAL_STATUS_EXPIRED":
      return "expired";
    case "APPROVAL_STATUS_CANCELLED":
      return "cancelled";
  }
  // Still pending but not decidable: either this approver has already answered
  // (which reads as decided to them) or the request refuses the link entirely.
  if (d.requireAuthenticatedDecider) return "sign-in";
  return "decided";
}

// ---------------------------------------------------------------------------
// Display
// ---------------------------------------------------------------------------

// statusLabel names a status. Pass the kind so a question reads in its own words:
// a rejected question is one somebody declined to answer.
export function statusLabel(s: string, kind?: string): string {
  switch (s) {
    case "APPROVAL_STATUS_PENDING":
      return "Waiting";
    case "APPROVAL_STATUS_APPROVED":
      return "Approved";
    case "APPROVAL_STATUS_REJECTED":
      return isQuestion(kind) ? "Declined" : "Rejected";
    case "APPROVAL_STATUS_ANSWERED":
      return "Answered";
    case "APPROVAL_STATUS_EXPIRED":
      return "Expired";
    case "APPROVAL_STATUS_CANCELLED":
      return "Withdrawn";
    default:
      // A status this console does not know about, i.e. an older build reading a
      // newer platform. Say so rather than guessing at a label.
      return "Unknown";
  }
}

// deliveryLabel describes one approver's notification state.
//
// "Sent" rather than "Delivered", deliberately: the platform records that a
// provider ACCEPTED the message, which is not the same as it reaching a human's
// inbox, and the console should not imply a guarantee the platform does not make.
export function deliveryLabel(s: string): string {
  switch (s) {
    case "DELIVERY_STATE_PENDING":
      return "Sending";
    case "DELIVERY_STATE_DELIVERED":
      return "Sent";
    case "DELIVERY_STATE_FAILED":
      return "Undelivered";
    default:
      return "Unknown";
  }
}

// deliveryTone maps a delivery state onto the console's status-pill vocabulary, so
// a failed notification reads as a problem rather than as neutral information. An
// approver who was never reached is the case this whole column exists for.
export function deliveryTone(s: string): "ok" | "warn" | "bad" | "muted" {
  switch (s) {
    case "DELIVERY_STATE_DELIVERED":
      return "ok";
    case "DELIVERY_STATE_PENDING":
      return "muted";
    case "DELIVERY_STATE_FAILED":
      return "bad";
    default:
      return "warn";
  }
}

// quorumSummary describes an approval's progress in one line.
export function quorumSummary(required: number, recorded: number, approvers: number): string {
  if (approvers <= 1) return "";
  if (required <= 1) return `${approvers} people asked; the first answer decides`;
  return `${recorded} of ${required} approvals recorded (${approvers} people asked)`;
}

// EXPIRY_NOTE_ANY is what the public decision page says, because the token view
// deliberately does not carry on_expire: the holder of a mailed link sees the
// question put to them, not the enterprise's configuration.
//
// It is worded to be true under BOTH dispositions. The page previously hardcoded
// the DENY wording, which told an approver on an ON_EXPIRE_EXPIRE request that not
// answering would deny it — a claim about consequences that was simply wrong. The
// part that matters is identical either way and is the part worth stating: nothing
// approves on its own.
export const EXPIRY_NOTE_ANY =
  "If nobody answers by then, the request resolves without a decision. It is never approved automatically.";

// expiryNote states what happens if nobody answers. It matters more than it looks:
// "not answering is a no" changes how urgently a person treats the request.
export function expiryNote(onExpire: string): string {
  return onExpire === "ON_EXPIRE_EXPIRE"
    ? "If nobody answers by then, the request expires undecided. It is never approved automatically."
    : "If nobody answers by then, the request is denied. Not answering is a no.";
}

// ---------------------------------------------------------------------------
// Questions (add-approval-questions)
// ---------------------------------------------------------------------------

export const KIND_QUESTION = "APPROVAL_KIND_QUESTION";

export type QuestionChoice = { id: string; label: string; description: string };
export type Question = { choices: QuestionChoice[]; multiSelect: boolean; allowFreeText: boolean };
export type Answer = {
  choiceIds: string[];
  choiceLabels: string[];
  text: string;
  approverId: string;
  answeredAt: string;
};

// isQuestion matches the question kind EXPLICITLY. Anything else, an unknown kind
// included, is not treated as a question, and a page that does not recognize a
// kind must not offer approve controls for it either (see DecideApproval).
export function isQuestion(kind?: string): boolean {
  return kind === KIND_QUESTION;
}

// kindLabel names a kind for a listing. Unknown is shown as such, never guessed.
export function kindLabel(kind: string): string {
  switch (kind) {
    case "APPROVAL_KIND_APPROVAL":
      return "Approval";
    case KIND_QUESTION:
      return "Question";
    default:
      return "Unknown";
  }
}

// QUESTION_EXPIRY_NOTE is what a question says about its deadline. A question is
// never denied by silence, so it never says "not answering is a no".
export const QUESTION_EXPIRY_NOTE = "If nobody answers by then, the question expires unanswered.";

// Bounds the platform enforces on an answer, mirrored so the page can say so
// before sending. The platform checks again and is the authority.
export const MAX_ANSWER_TEXT = 4000;

// toggleChoice returns the selection after clicking one choice: single-select
// replaces, multi-select toggles. The result keeps the question's own order, so an
// answer reads in the order the choices were offered.
export function toggleChoice(q: Question, selected: string[], id: string): string[] {
  if (!q.multiSelect) return [id];
  const next = new Set(selected);
  if (next.has(id)) next.delete(id);
  else next.add(id);
  return q.choices.map((c) => c.id).filter((c) => next.has(c));
}

// answerProblem says why an answer would be refused, or null when it fits. It
// mirrors the platform's rules so the page can explain instead of failing; the
// platform validates again against the question it stored.
export function answerProblem(q: Question, selected: string[], text: string): string | null {
  const offered = new Set(q.choices.map((c) => c.id));
  if (selected.some((id) => !offered.has(id))) return "Choose from the options shown.";
  if (!q.multiSelect && selected.length > 1) return "Choose one option.";
  const trimmed = text.trim();
  if (trimmed && !q.allowFreeText) return "This question does not take a written answer.";
  if (selected.length === 0 && !trimmed) {
    return q.choices.length > 0 && !q.allowFreeText
      ? "Choose an option to answer, or decline."
      : "Write an answer, or decline.";
  }
  if (trimmed.length > MAX_ANSWER_TEXT) {
    return `Your answer is ${trimmed.length} characters; the limit is ${MAX_ANSWER_TEXT}.`;
  }
  return null;
}

// answerLabels returns the labels of the selected ids, in the question's order,
// for confirming an answer before it is sent.
export function answerLabels(q: Question, selected: string[]): string[] {
  const chosen = new Set(selected);
  return q.choices.filter((c) => chosen.has(c.id)).map((c) => c.label);
}

// answerSummary renders a recorded answer on one line: the chosen labels, then
// the text, quoted. Empty when there is no answer.
export function answerSummary(a: Pick<Answer, "choiceLabels" | "text"> | null | undefined): string {
  if (!a) return "";
  const parts = [...a.choiceLabels];
  if (a.text) parts.push(`"${a.text}"`);
  return parts.join("; ");
}

// field reads a proto3 JSON field under its JSON name or its proto name: the
// gateway emits one and the SDK path the other, and both must read the same.
function field(o: Record<string, unknown>, json: string, proto: string): unknown {
  return o[json] ?? o[proto];
}

function strings(v: unknown): string[] {
  return Array.isArray(v) ? v.map(String) : [];
}

// normalizeQuestion reads a question off the wire. Absent is null, never an
// empty question, so "no question" stays distinguishable.
export function normalizeQuestion(raw: unknown): Question | null {
  if (raw == null || typeof raw !== "object") return null;
  const o = raw as Record<string, unknown>;
  const choices = field(o, "choices", "choices");
  return {
    choices: (Array.isArray(choices) ? choices : []).map((c) => {
      const co = (c ?? {}) as Record<string, unknown>;
      return {
        id: String(field(co, "id", "id") ?? ""),
        label: String(field(co, "label", "label") ?? ""),
        description: String(field(co, "description", "description") ?? ""),
      };
    }),
    multiSelect: Boolean(field(o, "multiSelect", "multi_select")),
    allowFreeText: Boolean(field(o, "allowFreeText", "allow_free_text")),
  };
}

// normalizeAnswer reads an answer off the wire. Absent is null: a question that
// was declined or expired carries no answer, and must not appear to.
export function normalizeAnswer(raw: unknown): Answer | null {
  if (raw == null || typeof raw !== "object") return null;
  const o = raw as Record<string, unknown>;
  return {
    choiceIds: strings(field(o, "choiceIds", "choice_ids")),
    choiceLabels: strings(field(o, "choiceLabels", "choice_labels")),
    text: String(field(o, "text", "text") ?? ""),
    approverId: String(field(o, "approverId", "approver_id") ?? ""),
    answeredAt: String(field(o, "answeredAt", "answered_at") ?? ""),
  };
}

// DecideBody is a decide request after its shape is checked.
export type DecideBody = {
  token: string;
  approvalId: string;
  decision: "DECISION_VALUE_APPROVE" | "DECISION_VALUE_REJECT" | "DECISION_VALUE_ANSWER";
  answer?: { choiceIds: string[]; text: string };
  comment: string;
  seenDigest: string;
};

// parseDecideBody checks the shape of a decide request, or says what is wrong
// with it. An answer travels only with ANSWER, and ANSWER only with an answer;
// whether the answer FITS the question is the platform's to decide, against the
// question it stored.
export function parseDecideBody(body: unknown): DecideBody | { error: string } {
  const b = (body ?? {}) as Record<string, unknown>;
  const str = (v: unknown) => String(v ?? "").trim();
  const decision = str(b.decision);
  if (
    decision !== "DECISION_VALUE_APPROVE" &&
    decision !== "DECISION_VALUE_REJECT" &&
    decision !== "DECISION_VALUE_ANSWER"
  ) {
    return { error: "invalid_decision" };
  }
  let answer: DecideBody["answer"];
  if (b.answer != null) {
    const a = b.answer as Record<string, unknown>;
    const ids = a.choiceIds ?? [];
    const text = a.text ?? "";
    if (!Array.isArray(ids) || !ids.every((x) => typeof x === "string") || typeof text !== "string") {
      return { error: "invalid_answer" };
    }
    answer = { choiceIds: ids, text };
  }
  if ((decision === "DECISION_VALUE_ANSWER") !== (answer !== undefined)) {
    return { error: "invalid_answer" };
  }
  const token = str(b.token);
  const approvalId = str(b.approvalId);
  if (!token && !approvalId) return { error: "token_or_approval_required" };
  return { token, approvalId, decision, answer, comment: str(b.comment), seenDigest: str(b.seenDigest) };
}

// isLongText reports whether text would run past `lines` lines at roughly
// `charsPerLine` characters each, counting each line break as its own line. It
// decides whether a summary is shown collapsed with a show-all control. An
// estimate rather than a measurement, so the decision is the same on the server
// and in the browser and does not depend on fonts; erring long only costs an
// unneeded control.
export function isLongText(text: string, lines: number, charsPerLine = 90): boolean {
  let used = 0;
  for (const para of text.split("\n")) {
    used += Math.max(1, Math.ceil(para.length / charsPerLine));
    if (used > lines) return true;
  }
  return false;
}

// statusClass reuses the platform's existing status vocabulary rather than adding a
// parallel one: an approved request is settled like an active agent, a rejected or
// expired one is the same red as a failed anything.
export function statusClass(s: string): string {
  switch (s) {
    case "APPROVAL_STATUS_APPROVED":
    case "APPROVAL_STATUS_ANSWERED":
      return "status-active";
    case "APPROVAL_STATUS_REJECTED":
    case "APPROVAL_STATUS_EXPIRED":
      return "status-expired";
    case "APPROVAL_STATUS_CANCELLED":
      return "status-revoked";
    default:
      return "status-provisioning"; // waiting: amber, the same "not settled yet" reading
  }
}

export function deliveryClass(decided: boolean, s: string): string {
  if (decided) return "status-active";
  switch (s) {
    case "DELIVERY_STATE_DELIVERED":
      return "status-ready";
    case "DELIVERY_STATE_FAILED":
      return "status-failed";
    default:
      return "status-provisioning";
  }
}

// approvalReadOutcome turns a failed GetApproval into what the approval page says
// (add-approval-detail-page). The API answers PermissionDenied to a member who is
// neither a reader nor a listed approver whether or not the approval exists, so
// "hidden" never says which; NotFound reaches only readers.
export function approvalReadOutcome(status: number, canReadAll: boolean): "hidden" | "not_found" | "failed" {
  if (status === 403) return "hidden";
  if (status === 404) return canReadAll ? "not_found" : "hidden";
  return "failed";
}

// decisionLabel names a recorded decision for people.
export function decisionLabel(d: string): string {
  switch (d) {
    case "DECISION_VALUE_APPROVE":
      return "Approved";
    case "DECISION_VALUE_REJECT":
      return "Rejected";
    case "DECISION_VALUE_ANSWER":
      return "Answered";
    default:
      return d.replace(/^DECISION_VALUE_/, "").toLowerCase() || "Unknown";
  }
}

// payloadText prints a payload for an approver. Characters that do not show, or
// that reorder the text around them, are written as \uXXXX, as in the email, so a
// payload cannot look like something it is not.
export function payloadText(payload: unknown): string {
  return JSON.stringify(payload, null, 2).replace(/[\p{Cc}\p{Cf}\p{Co}\p{Zl}\p{Zp}]/gu, (c) =>
    c === "\n"
      ? c
      : Array.from({ length: c.length }, (_, i) => "\\u" + c.charCodeAt(i).toString(16).padStart(4, "0")).join(""),
  );
}
