import type { Metadata } from "next";
import { Suspense } from "react";
import Link from "next/link";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import MemoryVocabulary from "@/components/MemoryVocabulary";
import { statusLabel } from "@/lib/format";
import DestroyScope from "@/components/DestroyScope";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import InlineCopy from "@/components/InlineCopy";
import LocalTime from "@/components/LocalTime";
import MemoryInspector from "@/components/MemoryInspector";
import AgentApprovals from "@/components/AgentApprovals";
import ConnectMcp from "@/components/ConnectMcp";
import { TableSkeleton } from "@/components/Skeletons";

const VOCAB_COLS = ["Class", "Description"];

export const dynamic = "force-dynamic";

export async function generateMetadata({
  params,
}: {
  params: Promise<{ id: string }>;
}): Promise<Metadata> {
  const { id } = await params;
  return { title: `${id} — Agent memory` };
}

export default async function AgentDetailPage({
  params,
}: {
  params: Promise<{ id: string }>;
}) {
  const { id: agentId } = await params;
  const { session, id } = await requireIdentity(`/memories/${agentId}`);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  // Capabilities from the caller's effective permissions in the active
  // enterprise (delivered on whoami), falling back to the built-in role, with no
  // extra round trip. Gates the read (GetAgent needs agents:read) and the delete
  // control, so a caller lacking a permission gets a no-access state or a hidden
  // control rather than a permission error.
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  // Fetching one agent fails the same ways the list does: the id is unknown
  // (404) or a generic backend error, each rendered as its own state rather than
  // a hard page failure. When the caller can't read agents we skip the read
  // entirely (no-access state).
  let agent: backend.AgentInstance | null = null;
  let notFound = false;
  let loadError = false;
  let trialEnded = false;
  if (caps.readAgents) {
    try {
      agent = await backend.getAgent(session.accessToken!, agentId);
    } catch (e) {
      if (e instanceof backend.BackendError && e.status === 404) {
        notFound = true;
      } else if (backend.isTrialExpired(e)) {
        // The entitlements gate, not an outage. The shell's TrialBanner carries
        // the detail, so this state just needs to not misreport the cause.
        trialEnded = true;
      } else {
        loadError = true;
      }
    }
  }

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <Link className="back-link" href="/memories">
          ← Agent memory
        </Link>
        <div className="page-head-row">
          <div>
            <h1>{agent?.agentName || agentId}</h1>
            <p className="muted page-head-meta">
              <InlineCopy value={agentId} label="agent ID" />
            </p>
          </div>
          {agent && (
            <div className="page-head-actions">
              <span className={`status status-${statusLabel(agent.status)}`}>
                {statusLabel(agent.status)}
              </span>
            </div>
          )}
        </div>
      </header>

      {!caps.readAgents ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            You don&apos;t have permission to view agents.
          </p>
        </section>
      ) : notFound ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            No agent <code>{agentId}</code> in this enterprise. It may have been
            deleted, or it belongs to a different enterprise.
          </p>
        </section>
      ) : trialEnded ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Your free trial has ended, so this agent can&apos;t be read. Nothing
            was deleted. See the notice above to continue on a paid plan.
          </p>
        </section>
      ) : loadError ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Agent workspaces are temporarily unavailable. Please try again
            later.
          </p>
        </section>
      ) : (
        agent && (
          <section className="card">
            <h2>Details</h2>
            <div className="detail-grid">
              <div className="detail-label">Status</div>
              <div>
                <span className={`status status-${statusLabel(agent.status)}`}>
                  {statusLabel(agent.status)}
                </span>
                {agent.statusDetail && (
                  <span className="muted" style={{ marginLeft: 8 }}>
                    {agent.statusDetail}
                  </span>
                )}
              </div>

              <div className="detail-label">Instance ID</div>
              <div>
                <InlineCopy value={agent.agentInstanceId} label="instance ID" />
              </div>

              <div className="detail-label">Name</div>
              <div>{agent.agentName || "-"}</div>

              <div className="detail-label">Region</div>
              <div>{agent.region || "-"}</div>

              <div className="detail-label">Enterprise</div>
              <div>
                {(() => {
                  const entName = id.memberships.find(
                    (m) => m.enterpriseId === agent!.enterpriseId,
                  )?.enterpriseName;
                  if (entName && agent!.enterpriseId) {
                    return (
                      <>
                        <strong>{entName}</strong>{" "}
                        <code className="muted">{agent!.enterpriseId}</code>
                      </>
                    );
                  }
                  return <code>{agent!.enterpriseId || "-"}</code>;
                })()}
              </div>

              <div className="detail-label">Created</div>
              <div className="muted">
                <LocalTime iso={agent.createdAt} />
              </div>
            </div>
          </section>
        )
      )}

      {/* Pending approvals for THIS agent. Rendered above the memory inspector
          because "who is this agent waiting on" is the more urgent question when
          one appears stuck. Suspense-wrapped so it never blocks the rest of the
          page, and it renders nothing at all when there is nothing pending. */}
      {agent && (
        <Suspense fallback={null}>
          <AgentApprovals token={session.accessToken!} agentId={agent.agentInstanceId} />
        </Suspense>
      )}

      {agent && caps.readMemory && (
        <MemoryInspector scopeId={agent.agentInstanceId} />
      )}

      {agent && caps.readMemory && (
        <p className="muted" style={{ marginTop: 12, fontSize: 13 }}>
          Memory inspection is read-only. Memory entries can be updated or managed using the{" "}
          <code>jnh</code> CLI and SDK.
        </p>
      )}

      {/* Connect via MCP (add-remote-mcp): mints a key reaching only this agent
          and shows the endpoint URL with it. Shown to callers who may mint keys;
          the platform still decides whether they may confer reach over this agent. */}
      {agent && caps.mintApiKeys && <ConnectMcp agentId={agent.agentInstanceId} />}

      {/* The scope-level vocabulary, read alongside the enterprise level so
          "inherits" can name what is inherited. Streamed under <Suspense> so it
          never blocks the details card or memory inspector from flushing. */}
      {agent && (
        <Suspense
          fallback={
            <section className="card">
              <h2>Memory vocabulary</h2>
              <TableSkeleton headers={VOCAB_COLS} rows={2} colClass="vocab-class-cols" />
            </section>
          }
        >
          <VocabularySection
            token={session.accessToken!}
            scopeId={agent.agentInstanceId}
            caps={caps}
          />
        </Suspense>
      )}

      {/* The SAME destruction control the subject surface uses. An agent workspace is
          one kind of memory scope, the cascade and the receipt are identical, and the
          only difference is what the copy says about consequences. It replaced
          DeleteAgent, which returned to the listing and discarded the receipt the
          platform had already sent.

          LAST ON THE PAGE, deliberately: it is the only irreversible control here,
          so nothing informational sits below it. */}
      {agent && caps.deleteAgents && (
        <DestroyScope
          scopeId={agent.agentInstanceId}
          kind="SCOPE_KIND_AGENT"
          returnTo="/memories"
        />
      )}
    </>
  );
}

// VocabularySection resolves the vocabulary for one scope, plus the enterprise
// level so that "inherits" can name what is inherited.
//
// Both reads are issued together: they are independent control-plane reads behind
// the platform's cache, and a page that could not say WHAT a scope inherits would
// be withholding the answer its reader came for. The capability gates the fetch
// rather than only the render, since a section that will 403 is worse than one
// that says it is withheld.
async function VocabularySection({
  token,
  scopeId,
  caps,
}: {
  token: string;
  scopeId: string;
  caps: Capabilities;
}) {
  if (!caps.readVocabulary) {
    return <MemoryVocabulary scopeId={scopeId} canRead={false} canManage={false} />;
  }
  const [view, enterprise] = await Promise.all([
    backend.getMemoryVocabulary(token, scopeId).catch(() => undefined),
    backend.getMemoryVocabulary(token).catch(() => undefined),
  ]);
  return (
    <MemoryVocabulary
      initial={view}
      enterprise={enterprise}
      scopeId={scopeId}
      canRead={true}
      canManage={caps.manageVocabulary}
    />
  );
}
