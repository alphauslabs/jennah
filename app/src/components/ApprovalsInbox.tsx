"use client";

import { useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import type { Approval, ApprovalPage } from "@/lib/backend";
import {
  statusLabel,
  deliveryLabel,
  quorumSummary,
  isQuestion,
  kindLabel,
  answerSummary,
  statusClass,
  deliveryClass,
} from "@/lib/approvals";
import ConfirmDialog from "./ConfirmDialog";
import LocalTime from "./LocalTime";
import PageSize from "./PageSize";
import QuestionForm, { type QuestionDecision } from "./QuestionForm";
import LongText from "./LongText";
import { showToast } from "@/lib/toast";
import { searchEscapeAction } from "@/lib/shortcuts";

type Choice = "DECISION_VALUE_APPROVE" | "DECISION_VALUE_REJECT";

function matchesFilter(a: Approval, needle: string): boolean {
  return [
    a.title,
    a.summary,
    a.agentId,
    a.approvalId,
    kindLabel(a.kind),
    statusLabel(a.status, a.kind),
    ...a.approvers.map((ap) => ap.email),
  ].some((v) => v?.toLowerCase().includes(needle));
}

// ApprovalsInbox renders the two sections of /approvals, each in its own card.
//
// The split is the permission model made visible: "waiting on you" is something
// every member can see because it is only ever their own mail, and "everything in
// the enterprise" is what approval.requests:read widens to. A caller without the
// permission is told the section exists and why they cannot see it, rather than
// being shown a mysteriously short list.
//
// The same approval legitimately appears in both when the reader is an approver AND
// can read the enterprise's requests: a focused slice above a complete ledger, the
// way a review queue sits above a full list. The controls differ because the acts
// differ. You ANSWER from your queue and WITHDRAW from the ledger.
export default function ApprovalsInbox({
  mine: initialMine,
  mineNextPageToken,
  all: firstPage,
  allNextPageToken,
  pageSize,
  canReadAll,
  canCancel,
  mineFailed,
  allFailed,
}: {
  mine: Approval[];
  // The token for the page after `mine`; empty when `mine` is every request waiting on this user.
  mineNextPageToken: string;
  all: Approval[];
  // The token for the page after `all`; empty when `all` is every request.
  allNextPageToken: string;
  // The page size both first pages were read at; continuations use the same one.
  pageSize: number;
  canReadAll: boolean;
  canCancel: boolean;
  mineFailed: boolean;
  allFailed: boolean;
}) {
  const router = useRouter();

  // Statuses this session moved rows to. The two sections are rendered from one
  // server read, so without this a row answered or withdrawn in place would update
  // itself while the OTHER section went on listing it as "Waiting": the page
  // contradicting itself until a refresh. Tracking both resolution and new status
  // here keeps both sections consistent immediately with no extra round trip.
  const [statusOverrides, setStatusOverrides] = useState<Map<string, string>>(() => new Map());
  const resolve = (id: string, nextStatus: string) =>
    setStatusOverrides((prev) => {
      if (prev.get(id) === nextStatus) return prev;
      const next = new Map(prev);
      next.set(id, nextStatus);
      return next;
    });

  // Each listing grows a page at a time with "Load more", following the API's
  // keyset token at the selected page size. Rows are appended, never replaced, so
  // the search below covers everything loaded so far.
  const [mineRows, setMineRows] = useState<Approval[]>(initialMine);
  const [mineNextToken, setMineNextToken] = useState(mineNextPageToken);
  const [mineExhausted, setMineExhausted] = useState(mineNextPageToken === "");
  const [mineLoading, setMineLoading] = useState(false);
  const [mineLoadError, setMineLoadError] = useState<string | null>(null);
  async function loadMoreMine() {
    if (mineLoading || mineExhausted || !mineNextToken) return;
    setMineLoading(true);
    setMineLoadError(null);
    try {
      const res = await fetch(
        `/api/approvals?awaiting_me=true&page_size=${pageSize}&page_token=${encodeURIComponent(mineNextToken)}`,
      );
      if (!res.ok) {
        setMineLoadError("Older requests waiting on you could not be loaded. Please try again.");
        return;
      }
      const page = (await res.json()) as ApprovalPage;
      setMineRows((prev) => {
        const seen = new Set(prev.map((a) => a.approvalId));
        return [...prev, ...page.approvals.filter((a) => !seen.has(a.approvalId))];
      });
      setMineNextToken(page.nextPageToken);
      setMineExhausted(page.nextPageToken === "");
    } finally {
      setMineLoading(false);
    }
  }

  // A resolved request is waiting on nobody, so it leaves the queue at once. The
  // ledger below keeps it, with its new status: that section is the record of what
  // was asked, not of what is outstanding.
  const queue = mineRows.filter((a) => !statusOverrides.has(a.approvalId));
  const awaiting = new Set(queue.map((a) => a.approvalId));

  const [all, setAll] = useState<Approval[]>(firstPage);
  const [nextToken, setNextToken] = useState(allNextPageToken);
  const [exhausted, setExhausted] = useState(allNextPageToken === "");
  const [loading, setLoading] = useState(false);
  const [loadError, setLoadError] = useState<string | null>(null);
  async function loadMore() {
    if (loading || exhausted || !nextToken) return;
    setLoading(true);
    setLoadError(null);
    try {
      const res = await fetch(
        `/api/approvals?page_size=${pageSize}&page_token=${encodeURIComponent(nextToken)}`,
      );
      if (!res.ok) {
        setLoadError("Older requests could not be loaded. Please try again.");
        return;
      }
      const page = (await res.json()) as ApprovalPage;
      // A row the first read already holds (a request decided between the reads
      // can't move pages, but be safe) is not listed twice.
      setAll((prev) => {
        const seen = new Set(prev.map((a) => a.approvalId));
        return [...prev, ...page.approvals.filter((a) => !seen.has(a.approvalId))];
      });
      setNextToken(page.nextPageToken);
      setExhausted(page.nextPageToken === "");
    } finally {
      setLoading(false);
    }
  }

  // POST-filters over the rows loaded so far in each section, not a search of the
  // platform. Enter on either search box opens an exact approval ID directly so
  // an operator can reach an older request without walking every page.
  const [mineFilter, setMineFilter] = useState("");
  const [mineLookupError, setMineLookupError] = useState<string | null>(null);
  const mineNeedle = mineFilter.trim().toLowerCase();
  const mineShown = mineNeedle ? queue.filter((a) => matchesFilter(a, mineNeedle)) : queue;

  const [filter, setFilter] = useState("");
  const [lookupError, setLookupError] = useState<string | null>(null);
  const needle = filter.trim().toLowerCase();
  const shown = needle ? all.filter((a) => matchesFilter(a, needle)) : all;

  function openById(raw: string, setLookupErr: (msg: string | null) => void) {
    const id = raw.trim();
    if (!id) return;
    if (/\s/.test(id)) {
      setLookupErr("Enter an exact approval ID (no spaces) to open it directly.");
      return;
    }
    setLookupErr(null);
    router.push(`/approvals/${encodeURIComponent(id)}`);
  }

  return (
    <>
      <section className="card">
        <h2>Waiting on you</h2>
        {mineFailed ? (
          <p className="muted">Your approvals could not be loaded. Refresh to try again.</p>
        ) : queue.length === 0 && mineExhausted ? (
          <p className="muted">
            Nothing is waiting on you. Requests addressed to you appear here, and you will also get
            an email with a link.
          </p>
        ) : (
          <>
            {mineLoadError && (
              <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
                {mineLoadError}
              </div>
            )}
            <form
              onSubmit={(e) => {
                e.preventDefault();
                openById(mineFilter, setMineLookupError);
              }}
              style={{ marginBottom: 12 }}
            >
              <label className="field">
                <span className="field-label">Search waiting on you</span>
                <input
                  className="input"
                  type="search"
                  value={mineFilter}
                  onChange={(e) => {
                    setMineFilter(e.target.value);
                    setMineLookupError(null);
                  }}
                  onKeyDown={(e) => {
                    if (e.key !== "Escape") return;
                    e.preventDefault();
                    if (searchEscapeAction(mineFilter) === "clear") {
                      setMineFilter("");
                      setMineLookupError(null);
                    } else {
                      e.currentTarget.blur();
                    }
                  }}
                  placeholder="Title, summary, ID, agent, kind, or status (Enter opens an exact ID)"
                  autoComplete="off"
                />
              </label>
            </form>
            {mineLookupError && (
              <p className="muted" style={{ marginTop: 0, marginBottom: 12 }}>
                {mineLookupError}
              </p>
            )}
            {queue.length > 0 ? (
              <ApprovalTable
                rows={queue}
                visible={mineNeedle ? new Set(mineShown.map((a) => a.approvalId)) : undefined}
                canCancel={false}
                showApprovers={false}
                canDecide
                onResolved={resolve}
              />
            ) : (
              <p className="muted">All loaded requests have been answered.</p>
            )}
            <div className="list-foot">
              <p className="muted">
                {mineNeedle && (
                  <>
                    {mineShown.length} of {queue.length} loaded match.
                    {!mineExhausted && " Load more to search older requests."}{" "}
                  </>
                )}
                {mineExhausted ? (
                  <>
                    Showing all {queue.length} request{queue.length === 1 ? "" : "s"} waiting on
                    you.
                  </>
                ) : (
                  <>
                    Showing the first {queue.length}. More remain.{" "}
                    <button
                      className="btn small"
                      type="button"
                      onClick={loadMoreMine}
                      disabled={mineLoading}
                    >
                      {mineLoading ? "Loading..." : "Load more"}
                    </button>
                  </>
                )}
              </p>
              <PageSize value={pageSize} />
            </div>
          </>
        )}
      </section>

      <section className="card">
        <h2>All requests</h2>
        {!canReadAll ? (
          // An explained empty state, not a hidden section: a member who can answer
          // their own approvals but cannot browse the enterprise's should understand
          // that this is a permission boundary rather than an absence.
          <p className="muted">
            You can answer requests addressed to you, but seeing every request in this enterprise
            needs the <code>approval.requests:read</code> permission. An administrator can grant it.
          </p>
        ) : allFailed ? (
          <p className="muted">The enterprise&apos;s requests could not be loaded.</p>
        ) : all.length === 0 ? (
          <p className="muted">
            No approval requests yet. An agent raises one when it needs a human to authorize
            something before it acts.
          </p>
        ) : (
          <>
            {loadError && (
              <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
                {loadError}
              </div>
            )}
            <form
              onSubmit={(e) => {
                e.preventDefault();
                openById(filter, setLookupError);
              }}
              style={{ marginBottom: 12 }}
            >
              <label className="field">
                <span className="field-label">Search requests</span>
                <input
                  className="input"
                  type="search"
                  value={filter}
                  onChange={(e) => {
                    setFilter(e.target.value);
                    setLookupError(null);
                  }}
                  onKeyDown={(e) => {
                    if (e.key !== "Escape") return;
                    e.preventDefault();
                    if (searchEscapeAction(filter) === "clear") {
                      setFilter("");
                      setLookupError(null);
                    } else {
                      e.currentTarget.blur();
                    }
                  }}
                  placeholder="Title, summary, ID, agent, approver, kind, or status (Enter opens an exact ID)"
                  autoComplete="off"
                />
              </label>
            </form>
            {lookupError && (
              <p className="muted" style={{ marginTop: 0, marginBottom: 12 }}>
                {lookupError}
              </p>
            )}
            <ApprovalTable
              rows={all}
              visible={needle ? new Set(shown.map((a) => a.approvalId)) : undefined}
              canCancel={canCancel}
              showApprovers
              awaiting={awaiting}
              statusOverrides={statusOverrides}
              onResolved={resolve}
            />
            <div className="list-foot">
              <p className="muted">
                {needle && (
                  <>
                    {shown.length} of {all.length} loaded match.
                    {!exhausted && " Load more to search older requests."}{" "}
                  </>
                )}
                {exhausted ? (
                  <>
                    Showing all {all.length} request{all.length === 1 ? "" : "s"}.
                  </>
                ) : (
                  <>
                    Showing the first {all.length}. More remain.{" "}
                    <button className="btn small" type="button" onClick={loadMore} disabled={loading}>
                      {loading ? "Loading..." : "Load more"}
                    </button>
                  </>
                )}
              </p>
              <PageSize value={pageSize} />
            </div>
          </>
        )}
      </section>
    </>
  );
}

function ApprovalTable({
  rows,
  visible,
  canCancel,
  showApprovers,
  canDecide = false,
  awaiting,
  statusOverrides,
  onResolved,
}: {
  rows: Approval[];
  // visible, when set, is the filtered subset. The other rows are hidden rather
  // than unmounted, because each row holds the status this session moved it to and
  // a remount would put a withdrawn request back to "Waiting".
  visible?: Set<string>;
  canCancel: boolean;
  showApprovers: boolean;
  // canDecide is set ONLY for the caller's own queue. It is not a permission (there
  // is no decide permission, and there could not be one); it just says these rows
  // were addressed to the person reading them, which is the whole of the authority
  // the backend checks again anyway.
  canDecide?: boolean;
  // awaiting marks the ledger rows that also appear in the queue above, so the
  // repetition reads as deliberate rather than as a rendering bug. Labelled
  // "Yours" rather than "Awaiting", which would read as a near-duplicate of the
  // "Waiting" status already in the next column and lose the distinction the tag
  // exists to draw: the request is pending for everyone, and yours to answer.
  awaiting?: Set<string>;
  statusOverrides?: Map<string, string>;
  // Called when a row is answered or withdrawn in this session, so the page's
  // other section immediately reflects its new status.
  onResolved: (approvalId: string, nextStatus: string) => void;
}) {
  const showActions = canDecide || canCancel;
  const tableCols = showApprovers
    ? `approval-cols${showActions ? " action-col" : ""}`
    : "queue-cols";
  return (
    <div className={`table fit-cols ${tableCols}`}>
      <div className="table-head">
        <span>Request</span>
        <span>Kind</span>
        <span>Deadline</span>
        <span>Status</span>
        {showApprovers && <span>Approvers</span>}
        {showActions && <span />}
      </div>
      {rows.map((a) => (
        <ApprovalRow
          key={a.approvalId}
          a={a}
          hidden={visible ? !visible.has(a.approvalId) : false}
          canCancel={canCancel}
          showApprovers={showApprovers}
          canDecide={canDecide}
          showActions={showActions}
          alsoAwaiting={awaiting?.has(a.approvalId) ?? false}
          overrideStatus={statusOverrides?.get(a.approvalId)}
          onResolved={onResolved}
        />
      ))}
    </div>
  );
}

function ApprovalRow({
  a,
  hidden,
  canCancel,
  showApprovers,
  canDecide,
  showActions,
  alsoAwaiting,
  overrideStatus,
  onResolved,
}: {
  a: Approval;
  hidden: boolean;
  canCancel: boolean;
  showApprovers: boolean;
  canDecide: boolean;
  showActions: boolean;
  alsoAwaiting: boolean;
  overrideStatus?: string;
  onResolved: (approvalId: string, nextStatus: string) => void;
}) {
  const [status, setStatus] = useState(a.status);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [confirm, setConfirm] = useState<Choice | null>(null);
  const [confirmWithdraw, setConfirmWithdraw] = useState(false);
  const [answered, setAnswered] = useState(false);
  const [answering, setAnswering] = useState(false);
  const effectiveStatus = overrideStatus ?? status;
  const pending = effectiveStatus === "APPROVAL_STATUS_PENDING";
  const question = isQuestion(a.kind) ? a.question : null;

  // decide is the AUTHENTICATED origin: no capability token, just the session and
  // the approval id. The backend re-checks that this caller is a listed approver,
  // so this control being visible is a convenience, never the authority.
  //
  // It is the only way to answer a request that sets require_authenticated_decider,
  // which refuses the emailed link outright. Without it that whole flow dead-ends at
  // a page telling the approver to sign in and answer somewhere with no answer
  // control.
  async function decide(d: { decision: Choice } | QuestionDecision) {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/approvals/decide", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          approvalId: a.approvalId,
          decision: d.decision,
          answer: "answer" in d ? d.answer : undefined,
        }),
      });
      if (res.status === 409) {
        setError("This request has already been answered.");
        setAnswered(true);
        return;
      }
      if (res.status === 403) {
        setError("You are not an approver on this request, or it needs a different person to decide it.");
        return;
      }
      if (res.status === 422) {
        setError("That answer could not be accepted. Go back, check it, and send it again.");
        return;
      }
      if (!res.ok) {
        setError("Your decision could not be recorded. Please try again.");
        return;
      }
      const j = (await res.json()) as { status: string };
      setStatus(j.status);
      setAnswered(true);
      setAnswering(false);
      showToast("Decision recorded");
      // Under ALL the request may still be PENDING for others, but it is no longer
      // waiting on THIS person, which is what the queue above is about.
      onResolved(a.approvalId, j.status);
    } finally {
      setBusy(false);
      setConfirm(null);
    }
  }

  async function cancel() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/approvals/${encodeURIComponent(a.approvalId)}/cancel`, {
        method: "POST",
      });
      if (res.status === 409) {
        setError("This request is no longer pending.");
        return;
      }
      if (!res.ok) {
        setError("Could not withdraw the request.");
        return;
      }
      setStatus("APPROVAL_STATUS_CANCELLED");
      onResolved(a.approvalId, "APPROVAL_STATUS_CANCELLED");
      showToast("Request withdrawn");
    } catch {
      setError("Could not withdraw the request.");
    } finally {
      setBusy(false);
      setConfirmWithdraw(false);
    }
  }

  const quorum = quorumSummary(a.requiredApprovals, a.approvalsRecorded, a.approvers.length);

  return (
    <div className="table-row" hidden={hidden}>
      <div className="ap-request">
        <div className="ap-title">
          <Link href={`/approvals/${encodeURIComponent(a.approvalId)}`}>{a.title || a.approvalId}</Link>
        </div>
        <LongText text={a.summary} lines={3} className="ap-sub" markdown />
        {a.agentId && (
          <div className="ap-sub">
            Agent <code>{a.agentId}</code>
          </div>
        )}
        {quorum && <div className="ap-sub">{quorum}</div>}
        {a.answer && (
          <div className="ap-sub">
            <strong>Answer:</strong> {answerSummary(a.answer)}
          </div>
        )}
        {alsoAwaiting && pending && <span className="tag tag-active">Yours</span>}
        {/* A question is answered in place, with its own controls. */}
        {question && answering && pending && !answered && (
          <QuestionForm question={question} busy={busy} compact onSubmit={(d) => decide(d)} />
        )}
        {error && <div className="ds-form-error" role="alert">{error}</div>}
      </div>

      <span>{kindLabel(a.kind)}</span>

      <span className="muted">{a.expiresAt ? <LocalTime iso={a.expiresAt} /> : "-"}</span>

      <span>
        <span className={`status ${statusClass(effectiveStatus)}`}>
          {statusLabel(effectiveStatus, a.kind)}
        </span>
      </span>

      {showApprovers && (
        <div className="ap-approvers">
          {/* Per-approver delivery state, because "has not answered" and "was never
              reached" are different problems and only one of them is the human's
              fault. */}
          {a.approvers.map((ap) => (
            <div key={ap.approverId} className="ap-approver">
              <span className="ap-email">{ap.email}</span>{" "}
              <span className={`status ${deliveryClass(ap.decided, ap.deliveryState)}`}>
                {ap.decided ? "Answered" : deliveryLabel(ap.deliveryState)}
              </span>
              {ap.lastDeliveryError && <div className="ap-sub">{ap.lastDeliveryError}</div>}
            </div>
          ))}
        </div>
      )}

      {showActions && (
        <div className="ap-actions">
        {canDecide && pending && !answered && question && !answering && (
          <button className="btn primary small" type="button" onClick={() => setAnswering(true)}>
            Answer
          </button>
        )}
        {canDecide && pending && !answered && !question && a.kind !== "" && a.kind !== "APPROVAL_KIND_APPROVAL" && (
          // A kind this console does not know is not offered approve or reject.
          <span className="muted">Not supported here</span>
        )}
        {canDecide && pending && !answered && !question && (a.kind === "" || a.kind === "APPROVAL_KIND_APPROVAL") && (
          confirm ? (
            // A confirmation step, for the same reason the emailed page has one: a
            // decision cannot be undone. Not for the prefetch reason (a signed-in
            // click is nobody's mail scanner), but because a misclick here is as
            // final as a considered one.
            <>
              <button
                className={confirm === "DECISION_VALUE_APPROVE" ? "btn primary small" : "btn danger small"}
                type="button"
                onClick={() => decide({ decision: confirm })}
                disabled={busy}
              >
                {busy ? "Recording…" : confirm === "DECISION_VALUE_APPROVE" ? "Yes, approve" : "Yes, reject"}
              </button>
              <button className="btn small" type="button" onClick={() => setConfirm(null)} disabled={busy}>
                Cancel
              </button>
            </>
          ) : (
            <>
              <button
                className="btn primary small"
                type="button"
                onClick={() => setConfirm("DECISION_VALUE_APPROVE")}
              >
                Approve
              </button>
              <button
                className="btn danger small"
                type="button"
                onClick={() => setConfirm("DECISION_VALUE_REJECT")}
              >
                Reject
              </button>
            </>
          )
        )}
        {canDecide && answered && <span className="muted">Answered</span>}
        {canCancel && pending && (
          <button
            className="btn danger small"
            type="button"
            onClick={() => setConfirmWithdraw(true)}
            disabled={busy}
          >
            {busy ? "Withdrawing…" : "Withdraw"}
          </button>
        )}
        {confirmWithdraw && (
          <ConfirmDialog
            title="Withdraw this request?"
            message={`Withdraw "${a.title || a.approvalId}"? Approvers will no longer be able to answer it.`}
            confirmLabel="Withdraw"
            busy={busy}
            onCancel={() => setConfirmWithdraw(false)}
            onConfirm={() => void cancel()}
          />
        )}
        </div>
      )}
    </div>
  );
}
