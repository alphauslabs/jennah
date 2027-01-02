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
import ScopeDetailTabs from "@/components/ScopeDetailTabs";
import { TableSkeleton } from "@/components/Skeletons";
import Tooltip from "@/components/Tooltip";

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

  const enterpriseName = agent
    ? id.memberships.find((m) => m.enterpriseId === agent.enterpriseId)?.enterpriseName
    : undefined;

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
            <div className="muted page-head-meta ds-meta-strip">
              <InlineCopy value={agent?.agentInstanceId ?? agentId} label="instance ID" />
              {agent && (
                <>
                  <span className="ds-meta-sep" aria-hidden="true">·</span>
                  <Tooltip content="Region is fixed at creation and cannot be changed.">
                    <span className="ds-meta-item">{agent.region || "default region"}</span>
                  </Tooltip>
                  {(enterpriseName || agent.enterpriseId) && (
                    <>
                      <span className="ds-meta-sep" aria-hidden="true">·</span>
                      <span className="ds-meta-item">
                        {enterpriseName || <code>{agent.enterpriseId}</code>}
                      </span>
                    </>
                  )}
                  {agent.createdAt && (
                    <>
                      <span className="ds-meta-sep" aria-hidden="true">·</span>
                      <span className="ds-meta-item">
                        Created <LocalTime iso={agent.createdAt} />
                      </span>
                    </>
                  )}
                </>
              )}
            </div>
          </div>
          {agent && (
            <div className="page-head-actions">
              <span className={`status status-${statusLabel(agent.status)}`}>
                {statusLabel(agent.status)}
              </span>
              {agent.statusDetail && (
                <span className="muted" style={{ fontSize: 13 }}>
                  {agent.statusDetail}
                </span>
              )}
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
          <>
            {/* Pending approvals for THIS agent. Rendered above the tabs
                because "who is this agent waiting on" is urgent when one
                appears stuck; renders nothing when none are pending. */}
            <Suspense fallback={null}>
              <AgentApprovals token={session.accessToken!} agentId={agent.agentInstanceId} />
            </Suspense>

            <ScopeDetailTabs
              memorySlot={
                caps.readMemory ? (
                  <>
                    <MemoryInspector scopeId={agent.agentInstanceId} />
                    <p className="muted" style={{ marginTop: 12, fontSize: 13 }}>
                      Memory inspection is read-only. Memory entries can be updated or managed
                      using the <code>jnh</code> CLI and SDK.
                    </p>
                  </>
                ) : undefined
              }
              vocabularySlot={
                <Suspense
                  fallback={
                    <section className="card">
                      <h2>Memory vocabulary</h2>
                      <TableSkeleton
                        headers={VOCAB_COLS}
                        rows={2}
                        colClass="vocab-class-cols"
                      />
                    </section>
                  }
                >
                  <VocabularySection
                    token={session.accessToken!}
                    scopeId={agent.agentInstanceId}
                    caps={caps}
                  />
                </Suspense>
              }
              connectSlot={
                caps.mintApiKeys ? (
                  <ConnectMcp agentId={agent.agentInstanceId} />
                ) : undefined
              }
              dangerSlot={
                caps.deleteAgents ? (
                  <DestroyScope
                    scopeId={agent.agentInstanceId}
                    kind="SCOPE_KIND_AGENT"
                    returnTo="/memories"
                  />
                ) : undefined
              }
            />
          </>
        )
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
