import * as backend from "@/lib/backend";
import { statusLabel, deliveryLabel, quorumSummary, kindLabel, answerSummary } from "@/lib/approvals";
import LocalTime from "./LocalTime";
import LongText from "./LongText";

// AgentApprovals is the pending-approvals section on an agent's detail page: what
// this agent is currently waiting on a human for.
//
// PER-APPROVER DELIVERY STATE IS THE POINT OF THIS PANEL, not decoration. When an
// agent appears stuck on an approval, the first question is always whether the
// human was actually reached: "has not answered" and "was never reached" look
// identical from the agent's side and need completely different responses. The
// retained provider error is what turns the second into something an operator can
// fix.
//
// Server component: it reads with the page's token and renders. Nothing here is
// interactive, so there is no reason to ship it to the browser.
export default async function AgentApprovals({
  token,
  agentId,
}: {
  token: string;
  agentId: string;
}) {
  let approvals: backend.Approval[] = [];
  let answered: backend.Approval[] = [];
  let failed = false;
  try {
    // The recent answers are read beside the pending requests: an answered
    // question is what the agent was TOLD, and an operator looking at the agent
    // needs that as much as what it is still waiting on.
    const [p, a] = await Promise.all([
      backend.listApprovals(token, { agentId, status: "APPROVAL_STATUS_PENDING", pageSize: 25 }),
      backend.listApprovals(token, { agentId, status: "APPROVAL_STATUS_ANSWERED", pageSize: 5 }),
    ]);
    approvals = p.approvals;
    answered = a.approvals;
  } catch {
    failed = true;
  }

  // Nothing pending and nothing answered is the normal state, and a
  // permanently-empty card is noise on a page that already has several. Render
  // only when there is something to say.
  if (!failed && approvals.length === 0 && answered.length === 0) return null;

  return (
    <section className="card">
      <h2>Waiting on a human</h2>
      {failed ? (
        <p className="muted">This agent&apos;s approvals could not be loaded.</p>
      ) : approvals.length === 0 ? (
        <p className="muted">Nothing is pending.</p>
      ) : (
        <div className="table">
          <div className="table-head approval-cols">
            <span>Request</span>
            <span>Kind</span>
            <span>Deadline</span>
            <span>Status</span>
            <span>Approvers</span>
            <span />
          </div>
            {approvals.map((a) => {
              const quorum = quorumSummary(
                a.requiredApprovals,
                a.approvalsRecorded,
                a.approvers.length,
              );
              return (
                <div key={a.approvalId} className="table-row approval-cols">
                  <div className="ap-request">
                    <div className="ap-title">{a.title}</div>
                    <LongText text={a.summary} lines={3} className="ap-sub" markdown />
                    {quorum && <div className="ap-sub">{quorum}</div>}
                  </div>
                  <span>{kindLabel(a.kind)}</span>
                  <span>{a.expiresAt ? <LocalTime iso={a.expiresAt} /> : "-"}</span>
                  <span>
                    <span className="status status-provisioning">{statusLabel(a.status, a.kind)}</span>
                  </span>
                  <div className="ap-approvers">
                    {a.approvers.map((ap) => (
                      <div key={ap.approverId} className="ap-approver">
                        <span className="ap-email">{ap.email}</span>{" "}
                        <span className={`status ${ap.decided ? "status-active" : deliveryStatusClass(ap.deliveryState)}`}>
                          {ap.decided ? "Answered" : deliveryLabel(ap.deliveryState)}
                        </span>
                        {ap.lastDeliveryError && <div className="ap-sub">{ap.lastDeliveryError}</div>}
                      </div>
                    ))}
                  </div>
                  <span />
                </div>
              );
            })}
        </div>
      )}
      {!failed && answered.length > 0 && (
        <>
          <h3 className="ap-subhead">Recently answered</h3>
          <div className="table">
            {answered.map((a) => (
              <div key={a.approvalId} className="table-row answer-cols">
                <div className="ap-request">
                  <div className="ap-title">{a.title}</div>
                  <div className="ap-sub">
                    <strong>Answer:</strong> {answerSummary(a.answer) || "-"}
                  </div>
                </div>
                <span>{a.decidedAt ? <LocalTime iso={a.decidedAt} /> : "-"}</span>
              </div>
            ))}
          </div>
        </>
      )}
    </section>
  );
}

// deliveryStatusClass maps a delivery state onto the platform's existing status
// vocabulary, so a notification that never arrived reads with the same red as any
// other failure on the page rather than as neutral information.
function deliveryStatusClass(s: string): string {
  switch (s) {
    case "DELIVERY_STATE_DELIVERED":
      return "status-ready";
    case "DELIVERY_STATE_FAILED":
      return "status-failed";
    default:
      return "status-provisioning";
  }
}
