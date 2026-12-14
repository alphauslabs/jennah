import { requireIdentity } from "@/lib/guard";
import { capabilitiesFor } from "@/lib/perms";
import AppShell from "@/components/AppShell";

export const dynamic = "force-dynamic";

export default async function LlmProxyPage() {
  const { session, id } = await requireIdentity("/");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  return (
    <AppShell active="llm-proxy" id={id} activeEnterprise={active} caps={caps}>
      <header className="page-head">
        <h1>LLM proxy</h1>
        <p className="muted">
          Route and monitor LLM requests across your enterprise.
        </p>
      </header>

      <section className="card catalog-soon">
        <h2>Coming soon</h2>
        <p className="muted" style={{ marginBottom: 0 }}>
          LLM proxy is currently in development and will be available here soon.
        </p>
      </section>
    </AppShell>
  );
}
