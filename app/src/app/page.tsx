import type { Metadata } from "next";
import { Suspense } from "react";
import { cookies } from "next/headers";
import { requireIdentity } from "@/lib/guard";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import { getConfig } from "@/lib/config";
import * as backend from "@/lib/backend";
import {
  GATEWAY_AUTO_REFRESH_COOKIE_NAME,
  GATEWAY_RANGE_COOKIE_NAME,
  GATEWAY_SERIES_GRANULARITY_COOKIE_NAME,
  GATEWAY_SERIES_METRIC_COOKIE_NAME,
  parseGatewayAutoRefresh,
  parseGatewayRangeCookie,
  parseGatewaySeriesGranularity,
  parseGatewaySeriesMetric,
  planIncludesGateway,
  resolveGatewayWindow,
  type GatewayCustomRange,
  type GatewayStatus,
  type GatewayUsageGranularity,
  type GatewayUsageMetric,
  type GatewayWindowRange,
} from "@/lib/gateway";
import AppShell from "@/components/AppShell";
import AgentGateway from "@/components/AgentGateway";
import { LinesSkeleton } from "@/components/Skeletons";
import { consoleExtensions } from "@/extensions";

export const metadata: Metadata = { title: "Agent Gateway" };
export const dynamic = "force-dynamic";

export default async function AgentGatewayPage() {
  const { session, id } = await requireIdentity("/");
  const token = session.accessToken ?? "";
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  const cfg = getConfig();
  const cookieStore = await cookies();
  const initialAutoRefresh = parseGatewayAutoRefresh(
    cookieStore.get(GATEWAY_AUTO_REFRESH_COOKIE_NAME)?.value,
  );
  const { range: initialRange, custom: initialCustomRange } = parseGatewayRangeCookie(
    cookieStore.get(GATEWAY_RANGE_COOKIE_NAME)?.value,
  );
  const initialSeriesGranularity = parseGatewaySeriesGranularity(
    cookieStore.get(GATEWAY_SERIES_GRANULARITY_COOKIE_NAME)?.value,
  );
  const initialSeriesMetric = parseGatewaySeriesMetric(
    cookieStore.get(GATEWAY_SERIES_METRIC_COOKIE_NAME)?.value,
  );

  const hasAnyGatewayRead =
    caps.readGatewayPolicies || caps.readGatewayBudgets || caps.readGatewayEvents;

  if (!hasAnyGatewayRead) {
    return (
      <AppShell active="agent-gateway" id={id} activeEnterprise={active} caps={caps}>
        <header className="page-head">
          <h1>Agent gateway</h1>
          <p className="muted">
            Govern LLM and MCP traffic with per-enterprise policies, token and USD budgets, and OTLP audit trails.
          </p>
        </header>
        <section className="card">
          <h2>Permissions required</h2>
          <p className="muted" style={{ marginBottom: 0 }}>
            Your active role does not hold <code>gateway.policies:read</code>,{" "}
            <code>gateway.budgets:read</code>, or <code>gateway.events:read</code>. Ask an enterprise
            administrator to grant gateway read permissions to inspect Agent gateway governance.
          </p>
        </section>
      </AppShell>
    );
  }

  return (
    <AppShell active="agent-gateway" id={id} activeEnterprise={active} caps={caps} wide>
      <Suspense
        fallback={
          <>
            <header className="page-head">
              <h1>Agent gateway</h1>
              <p className="muted">
                Route and govern LLM and MCP requests across your enterprise through agentgateway.
              </p>
            </header>
            <section className="card">
              <LinesSkeleton lines={4} />
            </section>
          </>
        }
      >
        <GatewayDashboardSection
          token={token}
          caps={caps}
          gatewayPublicURL={cfg.gatewayPublicURL}
          planIncludesIt={planIncludesGateway(id.entitlement.tier)}
          initialAutoRefresh={initialAutoRefresh}
          initialRange={initialRange}
          initialCustomRange={initialCustomRange}
          initialSeriesGranularity={initialSeriesGranularity}
          initialSeriesMetric={initialSeriesMetric}
        />
      </Suspense>
    </AppShell>
  );
}

// GatewayDashboardSection loads gateway status and initial tab data inside
// <Suspense> so the console shell and header flush immediately on navigation.
async function GatewayDashboardSection({
  token,
  caps,
  gatewayPublicURL,
  planIncludesIt,
  initialAutoRefresh,
  initialRange,
  initialCustomRange,
  initialSeriesGranularity,
  initialSeriesMetric,
}: {
  token: string;
  caps: Capabilities;
  gatewayPublicURL: string;
  planIncludesIt: boolean;
  initialAutoRefresh: boolean;
  initialRange: GatewayWindowRange;
  initialCustomRange: GatewayCustomRange | undefined;
  initialSeriesGranularity: GatewayUsageGranularity;
  initialSeriesMetric: GatewayUsageMetric;
}) {
  let status: GatewayStatus = {
    enabled: false,
    otlpEnabled: false,
    defaultEffect: "allow",
    maxRequestsPerMinute: 0,
    operatorPolicyCount: 0,
    eventRetentionDays: 90,
    bodyRedactionActive: false,
    operatorPolicies: [],
    controlPlaneEndpoint: "",
    otlpHttpEndpoint: "",
    maxGatewayTokens: 0,
    activeGatewayTokens: 0,
    maxOtlpTokens: 0,
    activeOtlpTokens: 0,
    monthlyGatewayEventsLimit: 0,
    monthlyGatewayEventsUsed: 0,
    auditStoragePaused: false,
  };

  if (caps.readGatewayPolicies) {
    try {
      status = await backend.getGatewayStatus(token);
    } catch {
      // Treat unreachable/unimplemented GatewayService on older backends as disabled.
    }
  } else {
    status.enabled = true;
  }

  if (!status.enabled) {
    const DisabledCard = consoleExtensions.gatewayDisabledCard;
    return (
      // Match standard non-wide .content inner measure (1440px - 2*40px padding)
      // so the disabled card keeps its original proportions inside the wide shell.
      <div style={{ maxWidth: 1360 }}>
        <header className="page-head">
          <h1>Agent gateway</h1>
          <p className="muted">
            Route and govern LLM and MCP requests across your enterprise through agentgateway.
          </p>
        </header>
        {DisabledCard ? (
          <DisabledCard />
        ) : (
          <section className="card">
            <h2>Enable agentgateway on this deployment</h2>
            <p className="muted">
              Gateway governance is currently disabled on this Jennah backend (<code>gateway.enabled: false</code>).
              To activate dynamic policies, token and USD budgets, and live OTLP traffic telemetry, enable{" "}
              <code>gateway:</code> in <code>config.yaml</code> and run <code>agentgateway</code> in front of
              your LLM providers.
            </p>
            <pre className="gw-code">{`gateway:
  enabled: true
  extAuthzAddr: ":8085"
  defaultEffect: allow
  eventRetentionDays: 90`}</pre>
            <p className="muted" style={{ marginBottom: 0 }}>
              See the self-hosting guide (<code>deploy/postgres/README.md</code>) for the ready-to-run{" "}
              <code>agentgateway</code> Docker Compose setup.
            </p>
          </section>
        )}
      </div>
    );
  }

  const [usage, usageSeries, policyList, budgets, eventPage, gatewayTokens, prices, apiKeys] = await Promise.all([
    caps.readGatewayEvents
      ? backend
          .getGatewayUsage(
            token,
            resolveGatewayWindow(initialRange, initialCustomRange),
          )
          .catch(() => null)
      : Promise.resolve(null),
    caps.readGatewayEvents
      ? backend.getGatewayUsageSeries(token, { granularity: initialSeriesGranularity }).catch(() => null)
      : Promise.resolve(null),
    caps.readGatewayPolicies
      ? backend.listGatewayPolicies(token).catch(() => ({
          policies: [],
          operatorPolicies: status.operatorPolicies,
          defaultEffect: status.defaultEffect,
        }))
      : Promise.resolve({
          policies: [],
          operatorPolicies: status.operatorPolicies,
          defaultEffect: status.defaultEffect,
        }),
    caps.readGatewayBudgets
      ? backend.listGatewayBudgets(token).catch(() => [])
      : Promise.resolve([]),
    caps.readGatewayEvents
      ? backend.listGatewayEvents(token, { pageSize: 50 }).catch(() => ({ events: [], nextPageToken: "" }))
      : Promise.resolve({ events: [], nextPageToken: "" }),
    caps.readGatewayPolicies
      ? backend.listGatewayTokens(token).catch(() => null)
      : Promise.resolve([]),
    caps.readGatewayBudgets
      ? backend.listGatewayPrices(token).then((r) => r.prices).catch(() => null)
      : Promise.resolve([]),
    caps.readGatewayEvents
      ? backend.listApiKeys(token).catch(() => [])
      : Promise.resolve([]),
  ]);

  return (
    <>
      <header className="page-head">
        <h1>Agent gateway</h1>
        <p className="muted">
          Monitor governed LLM and MCP traffic, manage priority-ordered policies, and enforce token and USD budgets.
        </p>
      </header>
      <AgentGateway
        status={status}
        initialUsage={usage}
        initialUsageSeries={usageSeries}
        initialAutoRefresh={initialAutoRefresh}
        initialRange={initialRange}
        initialCustomRange={initialCustomRange}
        initialSeriesGranularity={initialSeriesGranularity}
        initialSeriesMetric={initialSeriesMetric}
        initialPolicies={policyList.policies}
        initialOperatorPolicies={policyList.operatorPolicies}
        initialBudgets={budgets}
        initialEvents={eventPage.events}
        initialNextPageToken={eventPage.nextPageToken}
        initialTokens={gatewayTokens}
        initialPrices={prices}
        initialApiKeys={apiKeys.map((k) => ({
          keyId: k.keyId,
          label: k.label,
          revokedAt: k.revokedAt,
        }))}
        gatewayPublicURL={gatewayPublicURL}
        planIncludesIt={planIncludesIt}
        billingHref={consoleExtensions.billingHref}
        canReadPolicies={caps.readGatewayPolicies}
        canManagePolicies={caps.manageGatewayPolicies}
        canReadBudgets={caps.readGatewayBudgets}
        canManageBudgets={caps.manageGatewayBudgets}
        canReadEvents={caps.readGatewayEvents}
      />
    </>
  );
}
