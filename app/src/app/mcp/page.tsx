import type { Metadata } from "next";
import { Suspense } from "react";
import Link from "next/link";
import { requireIdentity } from "@/lib/guard";
import { capabilitiesFor } from "@/lib/perms";
import * as backend from "@/lib/backend";
import AppShell from "@/components/AppShell";
import ConnectMcp from "@/components/ConnectMcp";
import ConnectedMcpApps from "@/components/ConnectedMcpApps";
import { LinesSkeleton } from "@/components/Skeletons";

export const metadata: Metadata = { title: "Connect via MCP" };
export const dynamic = "force-dynamic";

// /mcp: connect an MCP host to Jennah (rebuild-mcp-surface): choose the agents'
// and subjects' memory and the datasets it reads, the one scope it remembers into,
// and approvers. An agent's page opens the same form with that agent filled in.
export default async function McpPage() {
  const { session, id } = await requireIdentity("/mcp");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  return (
    <AppShell active="settings" id={id} activeEnterprise={active} caps={caps}>
      <header className="page-head">
        <h1>Connect via MCP</h1>
        <p className="muted">
          Jennah&apos;s MCP server lets a host read what your agents keep: memory, datasets,
          approvals, Agent Gateway governance and spend, and managed agents, within the reach of
          the key or OAuth grant it uses. An <Link href="/memories">agent&apos;s page</Link> opens
          this form with that agent filled in.
        </p>
      </header>
      {caps.mintApiKeys ? (
        <ConnectMcp />
      ) : (
        <section className="card">
          <p className="muted">Connecting a host creates an API key, which your role can&apos;t do.</p>
        </section>
      )}
      <Suspense
        fallback={
          <section className="card">
            <h2>Connected MCP apps</h2>
            <LinesSkeleton lines={2} />
          </section>
        }
      >
        <ConnectedMcpAppsSection
          token={session.accessToken ?? ""}
          canViewEnterprise={caps.mintApiKeys}
        />
      </Suspense>
    </AppShell>
  );
}

// ConnectedMcpAppsSection streams OAuth grants under <Suspense> so the shell and
// ConnectMcp form paint immediately.
async function ConnectedMcpAppsSection({
  token,
  canViewEnterprise,
}: {
  token: string;
  canViewEnterprise: boolean;
}) {
  let initialGrants: backend.OAuthGrantRecord[] = [];
  if (token) {
    try {
      initialGrants = await backend.listOAuthGrants(token, false);
    } catch {
      // Leave empty if OAuth service is unavailable.
    }
  }
  return (
    <ConnectedMcpApps
      initialGrants={initialGrants}
      canViewEnterprise={canViewEnterprise}
    />
  );
}
