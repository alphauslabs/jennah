"use client";

import { useEffect, useRef, useState } from "react";
import Link from "next/link";
import {
  readTokenFromFragment,
  clearFragment,
  linkState,
  EXPIRY_NOTE_ANY,
  QUESTION_EXPIRY_NOTE,
  statusLabel,
  isQuestion,
  answerSummary,
  payloadText,
  type LinkState,
  type Question,
  type Answer,
} from "@/lib/approvals";
import QuestionForm, { type QuestionDecision } from "./QuestionForm";
import LongText from "./LongText";

type View = {
  approvalId: string;
  enterpriseName: string;
  title: string;
  summary: string;
  payload: unknown;
  approverEmail: string;
  status: string;
  requiredApprovals: number;
  approvalsRecorded: number;
  expiresAt: string;
  decidable: boolean;
  requireAuthenticatedDecider: boolean;
  renderedDigest: string;
  kind: string;
  question: Question | null;
  answer: Answer | null;
};

type Choice = "DECISION_VALUE_APPROVE" | "DECISION_VALUE_REJECT";

// KIND_APPROVAL is matched explicitly, like the question kind. An empty kind is a
// platform that predates kinds, where everything is an approval.
const KIND_APPROVAL = "APPROVAL_KIND_APPROVAL";

// DecideApproval is the approver's view of one request, and the only place in the
// console where a capability token is handled.
//
// THREE RULES SHAPE THIS COMPONENT, all of them security rather than style:
//
//  1. The token is read from the FRAGMENT and never leaves this browser except in
//     a POST body to our own BFF. It is not put in a query string, not in a link,
//     and not in anything React renders.
//  2. LOADING THE PAGE DECIDES NOTHING. Rendering is a separate request from
//     deciding, and the decision needs an explicit choice AND a confirmation. Mail
//     scanners fetch every URL in a message; a page that decided on load would let
//     a spam filter approve a refund.
//  3. An unusable link is ONE state with ONE message. Never-issued, already spent,
//     and belonging-to-someone-else are deliberately indistinguishable, because
//     distinguishing them would let a caller probe which tokens exist.
export default function DecideApproval() {
  const [token, setToken] = useState<string | null>(null);
  const tokenRef = useRef<string | null>(null);
  const [view, setView] = useState<View | null>(null);
  const [state, setState] = useState<LinkState | "loading" | "no-token">("loading");
  const [choice, setChoice] = useState<Choice | null>(null);
  const [comment, setComment] = useState("");
  const [busy, setBusy] = useState(false);
  const [outcome, setOutcome] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    // Hold the extracted token in a ref across React StrictMode's dev unmount/remount
    // cycle: replaceState strips the fragment on the first mount, so a second mount
    // reading window.location.hash directly would otherwise see an empty fragment.
    const t = tokenRef.current ?? readTokenFromFragment(window.location.hash);
    if (!t) {
      setState("no-token");
      return;
    }
    tokenRef.current = t;
    setToken(t);
    // Drop the fragment from the address bar once it is in memory. Hygiene rather
    // than protection, since the mail client already put it in this history entry,
    // but it keeps a live credential out of a screenshot or a shared screen.
    if (window.location.hash) {
      window.history.replaceState(null, "", clearFragment(window.location.href));
    }

    const ctrl = new AbortController();
    (async () => {
      try {
        const res = await fetch("/api/approvals/describe", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ token: t }),
          signal: ctrl.signal,
        });
        if (ctrl.signal.aborted) return;
        if (!res.ok) {
          setState("unusable");
          return;
        }
        const j = (await res.json()) as { view: View };
        if (ctrl.signal.aborted) return;
        setView(j.view);
        setState(linkState(j.view));
      } catch {
        if (!ctrl.signal.aborted) setState("unusable");
      }
    })();
    return () => ctrl.abort();
  }, []);

  async function submit(d: QuestionDecision | { decision: Choice }) {
    if (!token || busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/approvals/decide", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          token,
          decision: d.decision,
          answer: "answer" in d ? d.answer : undefined,
          comment,
          // Echoed back so the audit record shows WHAT THIS APPROVER WAS SHOWN,
          // not merely that they approved an identifier.
          seenDigest: view?.renderedDigest ?? "",
        }),
      });
      if (res.status === 409) {
        setState("decided");
        setError("Someone already answered this request.");
        return;
      }
      if (res.status === 422) {
        // The answer did not fit the question. Nothing was recorded and the link
        // is still usable, so the person can go back and correct it.
        setError("That answer could not be accepted. Go back, check it, and send it again.");
        return;
      }
      if (!res.ok) {
        setState(res.status === 404 ? "unusable" : state);
        setError("Your decision could not be recorded. Please try again.");
        return;
      }
      const j = (await res.json()) as { status: string };
      setOutcome(j.status);
    } catch {
      setError("Your decision could not be recorded. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  const question = view && isQuestion(view.kind) ? view.question : null;

  if (outcome) {
    return (
      <>
        <h1 className="auth-title">
          {outcome === "APPROVAL_STATUS_APPROVED"
            ? "Approved"
            : outcome === "APPROVAL_STATUS_ANSWERED"
              ? "Answer recorded"
              : "Recorded"}
        </h1>
        <p className="auth-sub">
          Thank you. Your answer has been recorded
          {view?.enterpriseName ? ` and ${view.enterpriseName} has been notified` : ""}. You can
          close this page.
        </p>
        {outcome === "APPROVAL_STATUS_PENDING" && (
          <p className="auth-sub">
            This request needs more approvals before it resolves, so it is still open.
          </p>
        )}
      </>
    );
  }

  if (state === "loading") {
    return <p className="auth-sub">Loading the request…</p>;
  }

  if (state === "no-token") {
    return (
      <>
        <h1 className="auth-title">Open this from your email</h1>
        <p className="auth-sub">
          This page requires the secure token provided in your approval email link.
        </p>
        <p className="auth-sub">
          If you have a Jennah account, you can also sign in and answer from your approvals inbox.
        </p>
        <div className="stack">
          <Link className="btn provider" href="/approvals">
            Go to my approvals
          </Link>
        </div>
      </>
    );
  }

  if (state === "unusable") {
    return (
      <>
        <h1 className="auth-title">This link is no longer usable</h1>
        {/* ONE MESSAGE for every reason. Do not "improve" this by telling the
            reader which case applies: the platform refuses to distinguish them so
            that a caller cannot probe which tokens exist, and none of the
            distinctions helps the person reading this: they need to contact
            whoever asked them, either way. */}
        <p className="auth-sub">
          It may have already been used, the request may have been withdrawn, or its deadline may
          have passed. Ask whoever requested the approval to send a new one.
        </p>
      </>
    );
  }

  if (state === "sign-in") {
    return (
      <>
        <h1 className="auth-title">Sign in to answer this</h1>
        <p className="auth-sub">
          {view?.enterpriseName || "This organization"} requires this {question ? "question" : "request"}{" "}
          to be answered by a signed-in {question ? "member" : "approver"}, so the emailed link cannot
          be used to {question ? "answer" : "decide"} it.
        </p>
        {view && <Request view={view} />}
        <p className="auth-sub">
          Sign in and this request will be waiting in your approvals, where you can answer it.
        </p>
        <div className="stack">
          <Link className="btn primary" href="/approvals">
            Sign in and open my approvals
          </Link>
        </div>
      </>
    );
  }

  if (state === "decided" || state === "expired" || state === "cancelled") {
    return (
      <>
        <h1 className="auth-title">
          {state === "expired"
            ? "This request has expired"
            : state === "cancelled"
              ? "This request was withdrawn"
              : "Already answered"}
        </h1>
        <p className="auth-sub">
          {state === "expired"
            ? question
              ? "Its deadline passed before anyone answered, so it expired unanswered."
              : "Its deadline passed before anyone answered, so it was resolved without a decision."
            : state === "cancelled"
              ? `${view?.enterpriseName || "The requester"} withdrew this request, so it no longer needs an answer.`
              : question && view?.status === "APPROVAL_STATUS_REJECTED"
                ? "Someone declined to answer this question, so it is closed."
                : "This request already has an answer, and an answer cannot be changed."}
        </p>
        {view && (
          <p className="auth-sub">
            <strong>Outcome:</strong> {statusLabel(view.status, view.kind)}
          </p>
        )}
        {/* An answered link reports the answer, so the person who comes back to it
            sees what was decided, not only that something was. */}
        {question && view?.answer && (
          <p className="auth-sub">
            <strong>Answer:</strong> {answerSummary(view.answer)}
          </p>
        )}
        {view && <Request view={view} />}
        {error && <p className="auth-error" role="alert">{error}</p>}
      </>
    );
  }

  // state === "decidable"

  // A question is answered with its own controls, and never offered approve.
  if (question) {
    return (
      <>
        <h1 className="auth-title">A question for you</h1>
        <p className="auth-sub">
          {view?.enterpriseName || "An organization"} is asking you a question. You are answering
          as <strong>{view?.approverEmail}</strong>.
        </p>
        {view && <Request view={view} />}
        <QuestionForm question={question} busy={busy} onSubmit={(d) => submit(d)} />
        {error && <p className="auth-error" role="alert">{error}</p>}
      </>
    );
  }

  // A kind this page does not know is not answered as an approval: approving
  // something that is not an approval would record a decision nobody was asked.
  if (view && view.kind && view.kind !== KIND_APPROVAL) {
    return (
      <>
        <h1 className="auth-title">This request cannot be answered here</h1>
        <p className="auth-sub">
          This page does not support this kind of request yet. Reload the page later, or ask whoever
          sent it.
        </p>
        <Request view={view} />
      </>
    );
  }

  return (
    <>
      <h1 className="auth-title">Approval requested</h1>
      <p className="auth-sub">
        {view?.enterpriseName || "An organization"} is asking you to approve the following. You are
        answering as <strong>{view?.approverEmail}</strong>.
      </p>
      {view && <Request view={view} />}

      {/* THE DECISION IS A TWO-STEP, EXPLICIT ACT. Choosing sets an intent; a
          separate confirm records it. Nothing here happens on load, on hover, or
          on a link being followed. */}
      <div className="stack">
        <label className="field-label" htmlFor="approval-comment">
          Comment (optional)
        </label>
        <textarea
          id="approval-comment"
          className="input"
          rows={3}
          value={comment}
          onChange={(e) => setComment(e.target.value)}
          placeholder="Anything the requester should know"
        />
      </div>

      {!choice ? (
        <div className="create-actions">
          <button
            className="btn primary"
            type="button"
            onClick={() => setChoice("DECISION_VALUE_APPROVE")}
          >
            Approve
          </button>
          <button
            className="btn danger"
            type="button"
            onClick={() => setChoice("DECISION_VALUE_REJECT")}
          >
            Reject
          </button>
        </div>
      ) : (
        <div className="ap-confirm">
          <p className="auth-sub">
            {choice === "DECISION_VALUE_APPROVE"
              ? "Approve this request? This cannot be undone."
              : "Reject this request? This cannot be undone."}
          </p>
          <div className="create-actions">
            <button
              className={choice === "DECISION_VALUE_APPROVE" ? "btn primary" : "btn danger"}
              type="button"
              onClick={() => submit({ decision: choice })}
              disabled={busy}
            >
              {busy
                ? "Recording…"
                : choice === "DECISION_VALUE_APPROVE"
                  ? "Yes, approve"
                  : "Yes, reject"}
            </button>
            <button className="btn" type="button" onClick={() => setChoice(null)} disabled={busy}>
              Go back
            </button>
          </div>
        </div>
      )}
      {error && <p className="auth-error" role="alert">{error}</p>}
    </>
  );
}

// Request renders what the approver is being asked, read-only.
//
// Laid out as stacked lines rather than a label/value grid. On this page the card
// is narrow and the values are long — a full timestamp plus the "not answering is a
// no" sentence — so a two-column grid squeezed the value into a ~100px column and
// wrapped one sentence over eight lines. Reading what you are authorizing is the
// entire job of this page.
function Request({ view }: { view: View }) {
  const deadline = view.expiresAt ? new Date(view.expiresAt) : null;
  return (
    <div className="ap-panel">
      <h2>{view.title}</h2>
      {/* Collapsed when long, so a question's choices stay near the top. */}
      <LongText text={view.summary} lines={6} className="ap-summary" markdown />
      {view.payload != null && (
        // The codeblock is a DARK container whose light text colour lives on the
        // `code` child, so the <pre><code> nesting is load-bearing: a bare <pre>
        // inherits the page's dark body colour and renders the payload invisible
        // against the dark background.
        <div className="codeblock codeblock--wrap">
          <pre>
            <code>{payloadText(view.payload)}</code>
          </pre>
        </div>
      )}

      {deadline && (
        <p className="ap-fact">
          <span className="ap-fact-label">Deadline</span>
          <LocalDeadline at={deadline} />
        </p>
      )}
      <p className="ap-note">{isQuestion(view.kind) ? QUESTION_EXPIRY_NOTE : EXPIRY_NOTE_ANY}</p>

      {view.requiredApprovals > 1 && (
        <p className="ap-fact">
          <span className="ap-fact-label">Approvals</span>
          {view.approvalsRecorded} of {view.requiredApprovals} recorded
        </p>
      )}

      <p className="ap-fact">
        <span className="ap-fact-label">Request</span>
        <span className="ap-id">{view.approvalId}</span>
      </p>
    </div>
  );
}

// LocalDeadline renders the deadline in the reader's own timezone, with the zone
// named. An approver deciding whether they have time to think should not have to
// guess which clock a bare timestamp is on.
//
// THE ZONE IS FORMATTED SEPARATELY, and that is not stylistic: Intl throws a
// TypeError when dateStyle/timeStyle are combined with any individual component
// option, timeZoneName included. Doing so here took down the whole page through
// React's error boundary — and only for approvals that HAVE a deadline, which is
// all of them, on the one page an external approver can reach.
//
// Both calls are wrapped because a hostile or unusual locale must not be able to
// break the page again: a deadline that renders in UTC is a cosmetic loss, a page
// that does not render is a decision that cannot be made.
function LocalDeadline({ at }: { at: Date }) {
  return <span>{formatDeadline(at)}</span>;
}

function formatDeadline(at: Date): string {
  try {
    const when = at.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
    const zone = new Intl.DateTimeFormat(undefined, { timeZoneName: "short" })
      .formatToParts(at)
      .find((p) => p.type === "timeZoneName")?.value;
    return zone ? `${when} ${zone}` : when;
  } catch {
    return at.toISOString();
  }
}
