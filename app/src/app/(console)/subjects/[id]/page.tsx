import type { Metadata } from "next";
import { Suspense } from "react";
import Link from "next/link";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import MemoryVocabulary from "@/components/MemoryVocabulary";
import { statusLabel } from "@/lib/format";
import { scopeKindLabel } from "@/lib/memoryscopes";
import DestroyScope from "@/components/DestroyScope";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import InlineCopy from "@/components/InlineCopy";
import LocalTime from "@/components/LocalTime";
import MemoryInspector from "@/components/MemoryInspector";
import { TableSkeleton } from "@/components/Skeletons";

const VOCAB_COLS = ["Class", "Description"];

export const dynamic = "force-dynamic";

export async function generateMetadata({
  params,
}: {
  params: Promise<{ id: string }>;
}): Promise<Metadata> {
  const { id } = await params;
  return { title: `${id} — Subjects` };
}

export default async function SubjectDetailPage({
  params,
}: {
  params: Promise<{ id: string }>;
}) {
  const { id: subjectId } = await params;
  const { session, id } = await requireIdentity(`/subjects/${subjectId}`);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  // Reading one scope fails the same ways the listing does: the id is unknown or
  // unreachable (404, and the two are ONE outcome by design), or a generic backend
  // error. When the caller cannot read scopes at all we skip the read entirely.
  let scope: backend.MemoryScope | null = null;
  let notFound = false;
  let loadError = false;
  let trialEnded = false;
  if (caps.readAgents) {
    try {
      scope = await backend.getScope(session.accessToken!, subjectId);
    } catch (e) {
      if (e instanceof backend.BackendError && (e.status === 404 || e.status === 403)) {
        notFound = true;
      } else if (backend.isTrialExpired(e)) {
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
        <Link className="back-link" href="/subjects">
          ← Subjects
        </Link>
        <div className="page-head-row">
          <div>
            <h1>{scope?.scopeName || subjectId}</h1>
            <p className="muted page-head-meta">
              <InlineCopy value={subjectId} label="subject ID" />
            </p>
          </div>
          {scope && (
            <div className="page-head-actions">
              <span className={`status status-${statusLabel(scope.status)}`}>
                {statusLabel(scope.status)}
              </span>
            </div>
          )}
        </div>
      </header>

      {!caps.readAgents ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            You don&apos;t have permission to view subjects.
          </p>
        </section>
      ) : notFound ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Subject <code>{subjectId}</code> was not found or is not accessible with your
            current permissions.
          </p>
        </section>
      ) : trialEnded ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Your free trial has ended, so this subject can&apos;t be read. Nothing was
            deleted. See the notice above to continue on a paid plan.
          </p>
        </section>
      ) : loadError ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Subjects are temporarily unavailable. Please try again later.
          </p>
        </section>
      ) : (
        scope && (
          <section className="card">
            <h2>Details</h2>
            {/* THE READ-BACK, and it is load-bearing rather than decorative: it is
                what identifies the target of the destruction control at the bottom of
                this page. Every value here comes from the platform's own response, so
                a caller who arrived with a wrong-but-existing identifier can see that
                it is the wrong one. */}
            <div className="detail-grid">
              <div className="detail-label">Kind</div>
              <div>{scopeKindLabel(scope.kind)}</div>

              <div className="detail-label">Status</div>
              <div>
                <span className={`status status-${statusLabel(scope.status)}`}>
                  {statusLabel(scope.status)}
                </span>
                {scope.statusDetail && (
                  <span className="muted" style={{ marginLeft: 8 }}>
                    {scope.statusDetail}
                  </span>
                )}
              </div>

              <div className="detail-label">Subject ID</div>
              <div>
                <InlineCopy value={scope.scopeId} label="subject ID" />
              </div>

              <div className="detail-label">Name</div>
              <div>{scope.scopeName || "-"}</div>

              <div className="detail-label">Region</div>
              <div>
                {scope.region || "-"}
                <span className="muted" style={{ marginLeft: 8, fontSize: 13 }}>
                  (configured at creation)
                </span>
              </div>

              <div className="detail-label">Created</div>
              <div className="muted">
                <LocalTime iso={scope.createdAt} />
              </div>
            </div>
          </section>
        )
      )}

      {scope && caps.readMemory && (
        <>
          <MemoryInspector scopeId={scope.scopeId} />
          <p className="muted" style={{ marginTop: 12, fontSize: 13 }}>
            Memory inspection is read-only. Memory entries can be updated or managed using the{" "}
            <code>jnh</code> CLI and SDK.
          </p>
        </>
      )}

      {/* The scope-level vocabulary, read alongside the enterprise level so
          "inherits" can name what is inherited. Streamed under <Suspense> so it
          never blocks the details card or memory inspector from flushing. */}
      {scope && (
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
            scopeId={scope.scopeId}
            caps={caps}
          />
        </Suspense>
      )}

      {/* LAST ON THE PAGE, deliberately: erasing a person's memory is the only
          irreversible control here, so nothing informational sits below it. The
          agent page orders these the same way. */}
      {scope && caps.deleteAgents && (
        <DestroyScope scopeId={scope.scopeId} kind={scope.kind} returnTo="/subjects" />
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
