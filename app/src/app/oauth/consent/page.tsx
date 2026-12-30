import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { refreshPagePath, resolveIdentityWith } from "@/lib/authcore";
import * as backend from "@/lib/backend";
import { getSession } from "@/lib/session";
import OAuthConsent from "@/components/OAuthConsent";

export const metadata: Metadata = { title: "Authorize application" };
export const dynamic = "force-dynamic";

export default async function OAuthConsentPage({
  searchParams,
}: {
  searchParams: Promise<{ request_id?: string }>;
}) {
  const { request_id: requestId = "" } = await searchParams;
  const returnTo = requestId
    ? `/oauth/consent?request_id=${encodeURIComponent(requestId)}`
    : "/oauth/consent";

  const session = await getSession();
  const outcome = await resolveIdentityWith({
    session,
    whoami: (accessToken) => backend.whoami(accessToken),
    isUnauthorized: (e) => e instanceof backend.BackendError && e.status === 401,
  });
  if (outcome.kind === "redirect-login") {
    redirect(`/login?returnTo=${encodeURIComponent(returnTo)}`);
  }
  if (outcome.kind === "redirect-refresh") {
    redirect(refreshPagePath(returnTo));
  }

  let details: backend.OAuthRequestDetails | null = null;
  let loadError: string | null = null;
  if (!requestId) {
    loadError = "This authorization link is missing its request_id.";
  } else {
    try {
      details = await backend.describeOAuthRequest(session.accessToken!, requestId);
    } catch (e) {
      loadError =
        e instanceof backend.BackendError && e.serverMessage
          ? e.serverMessage
          : "This authorization request is invalid, expired, or has already been completed.";
    }
  }

  const activeEnt = session.activeEnterpriseId || outcome.id.activeEnterpriseId;

  return (
    <main className="auth shell">
      <div className="auth-card" style={{ maxWidth: 620 }}>
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>
        <h1 className="auth-title">Authorize MCP App</h1>
        {loadError || !details ? (
          <p className="auth-error" role="alert">{loadError ?? "Authorization request not found."}</p>
        ) : (
          <OAuthConsent
            request={{
              requestId: details.requestId,
              clientId: details.clientId,
              clientName: details.clientName,
              clientUri: details.clientUri,
              redirectHost: details.redirectHost,
              isCimd: details.isCimd,
              resource: details.resource,
            }}
            memberships={outcome.id.memberships.map((m) => ({
              enterpriseId: m.enterpriseId,
              enterpriseName: m.enterpriseName,
            }))}
            defaultEnterpriseId={activeEnt}
          />
        )}
      </div>
    </main>
  );
}
