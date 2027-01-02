import type { Metadata } from "next";
import Link from "next/link";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor } from "@/lib/perms";
import {
  approvalReadOutcome,
  answerSummary,
  decisionLabel,
  deliveryClass,
  deliveryLabel,
  kindLabel,
  payloadText,
  quorumSummary,
  statusClass,
  statusLabel,
} from "@/lib/approvals";
import LocalTime from "@/components/LocalTime";
import LongText from "@/components/LongText";
import ApprovalCancel from "@/components/ApprovalCancel";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import InlineCopy from "@/components/InlineCopy";

export const dynamic = "force-dynamic";

export async function generateMetadata({
  params,
}: {
  params: Promise<{ approvalId: string }>;
}): Promise<Metadata> {
  const { approvalId } = await params;
  return { title: `Approval ${approvalId}` };
}

// /approvals/<id> shows one approval (add-approval-detail-page). It reads the
// approval by id, so an approval of any age opens here, where the list only holds
// what has been loaded. It decides nothing: deciding stays on the emailed decision
// page and in "Waiting on you". The backend lets a reader see any approval and an
// approver see their own; anyone else is told it isn't one they can see, in the same
// words whether or not it exists.
export default async function ApprovalPage({ params }: { params: Promise<{ approvalId: string }> }) {
  const { approvalId } = await params;
  const path = `/approvals/${encodeURIComponent(approvalId)}`;
  const { session, id } = await requireIdentity(path);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  let got: { approval: backend.Approval; decisions: backend.ApprovalDecision[] } | null = null;
  let outcome: "hidden" | "not_found" | "failed" | null = null;
  try {
    got = await backend.getApproval(session.accessToken!, approvalId);
  } catch (e) {
    outcome = approvalReadOutcome(e instanceof backend.BackendError ? e.status : 0, caps.readApprovals);
  }

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <Link className="back-link" href="/approvals">
          ← Approvals
        </Link>
        <div className="page-head-row">
          <div>
            <h1>{got ? got.approval.title || "Approval" : "Approval"}</h1>
            <p className="muted page-head-meta">
              <InlineCopy value={approvalId} label="approval ID" />
            </p>
          </div>
          {got && (
            <div className="page-head-actions">
              <span className={`status ${statusClass(got.approval.status)}`}>
                {statusLabel(got.approval.status, got.approval.kind)}
              </span>
            </div>
          )}
        </div>
      </header>

      {!got ? (
        <section className="card">
          <p className="muted">
            {outcome === "not_found"
              ? "No approval with this id was found."
              : outcome === "hidden"
                ? "This approval isn't one you can see. You can see an approval that lists you as an approver, or any approval with the approval.requests:read permission."
                : "The approval could not be loaded. Refresh to try again."}
          </p>
        </section>
      ) : (
        <ApprovalDetail
          a={got.approval}
          decisions={got.decisions}
          canCancel={caps.cancelApprovals}
        />
      )}
    </>
  );
}

function ApprovalDetail({
  a,
  decisions,
  canCancel,
}: {
  a: backend.Approval;
  decisions: backend.ApprovalDecision[];
  canCancel: boolean;
}) {
  const quorum = quorumSummary(a.requiredApprovals, a.approvalsRecorded, a.approvers.length);
  const pending = a.status === "APPROVAL_STATUS_PENDING";
  const emailOf = new Map(a.approvers.map((ap) => [ap.approverId, ap.email]));
  const payload = a.payload == null ? "" : payloadText(a.payload);

  return (
    <>
      <section className="card">
        <dl className="kv-list">
          <dt>Status</dt>
          <dd>
            <span className={`status ${statusClass(a.status)}`}>{statusLabel(a.status, a.kind)}</span>
            {quorum && <span className="muted"> {quorum}</span>}
          </dd>
          <dt>Kind</dt>
          <dd>{kindLabel(a.kind)}</dd>
          <dt>Requested</dt>
          <dd>
            {a.createdAt ? <LocalTime iso={a.createdAt} /> : "-"}
            {a.createdByKeyId ? (
              <>
                {" "}
                by API key <code>{a.createdByKeyId}</code>
              </>
            ) : a.createdByUserId ? (
              <>
                {" "}
                by user <code>{a.createdByUserId}</code>
              </>
            ) : null}
          </dd>
          {a.agentId && (
            <>
              <dt>Agent</dt>
              <dd>
                <code>{a.agentId}</code>
              </dd>
            </>
          )}
          <dt>Deadline</dt>
          <dd>{a.expiresAt ? <LocalTime iso={a.expiresAt} /> : "-"}</dd>
          {a.decidedAt && (
            <>
              <dt>Settled</dt>
              <dd>
                <LocalTime iso={a.decidedAt} />
              </dd>
            </>
          )}
          {a.answer && (
            <>
              <dt>Answer</dt>
              <dd>{answerSummary(a.answer)}</dd>
            </>
          )}
        </dl>
        {canCancel && pending && (
          <div style={{ marginTop: 12 }}>
            <ApprovalCancel approvalId={a.approvalId} />
          </div>
        )}
      </section>

      <section className="card">
        <h2>Approvers</h2>
        <div className="ap-approvers">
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
      </section>

      {decisions.length > 0 && (
        <section className="card">
          <h2>Decisions</h2>
          <div className="table">
            {decisions.map((d) => (
              <div key={d.decisionId} className="table-row">
                <span>
                  <strong>{decisionLabel(d.decision)}</strong> by {emailOf.get(d.approverId) ?? <code>{d.approverId}</code>}
                  {d.decidedAt && (
                    <>
                      {" "}
                      at <LocalTime iso={d.decidedAt} />
                    </>
                  )}
                  {d.viaToken ? " (from the emailed link)" : " (signed in)"}
                  {d.answer && <div className="ap-sub">{answerSummary(d.answer)}</div>}
                  {d.comment && <div className="ap-sub">{d.comment}</div>}
                </span>
              </div>
            ))}
          </div>
        </section>
      )}

      <section className="card">
        <h2>Summary</h2>
        <LongText text={a.summary} lines={30} markdown />
      </section>

      {payload && (
        <section className="card">
          <h2>Payload</h2>
          <pre className="mem-pre">{payload}</pre>
        </section>
      )}
    </>
  );
}
