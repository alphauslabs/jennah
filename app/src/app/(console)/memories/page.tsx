import type { Metadata } from "next";
import { Suspense } from "react";
import { getConfig } from "@/lib/config";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import Agents from "@/components/Agents";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import CopyBlock from "@/components/CopyBlock";
import CreateAgent from "@/components/CreateAgent";
import { TableSkeleton } from "@/components/Skeletons";
import { parsePageSize } from "@/lib/paging";

export const metadata: Metadata = { title: "Agent memory" };
export const dynamic = "force-dynamic";

const DEFAULT_SAAS_ENDPOINT = "https://jennah.alphaus.cloud";
const INSTALL_BREW = "brew install flowerinthenight/tap/jnh";
const INSTALL_UNIX =
  "curl -fsSL https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.sh | bash";
const INSTALL_WIN =
  "irm https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.ps1 | iex";

const AGENT_COLS = ["Instance", "Name", "Region", "Status", "Created"];

// The first page of the list is read at the `size` query parameter (see
// @/lib/paging). The platform's agent listing is keyset-paged, and continuations
// come through the BFF from the Agents component at the same size.
export default async function AgentsPage({
  searchParams,
}: {
  searchParams: Promise<{ size?: string }>;
}) {
  const pageSize = parsePageSize((await searchParams).size);
  const { session, id } = await requireIdentity("/memories");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const cfg = getConfig();
  const loginParts = ["jnh login"];
  if (cfg.backendPublicBaseURL !== DEFAULT_SAAS_ENDPOINT) {
    loginParts.push(`--endpoint ${cfg.backendPublicBaseURL}`);
  }
  if (cfg.oidcEnabled) {
    loginParts.push("--provider oidc");
  }
  const quickstartCmd = [
    loginParts.join(" "),
    "jnh whoami",
    "jnh agents create my-agent",
    "jnh agents list",
  ].join("\n");

  // Capabilities are resolved from the caller's effective permissions in the
  // active enterprise (delivered on whoami), falling back to the built-in role
  // when unavailable, derived from the identity we already have, no extra round
  // trip. Gates whether the agents read runs and whether the create form shows.
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  // The shell and both section frames render immediately from the identity we
  // already have; the agents list (a NAM-region round trip from wherever this
  // runs) streams in via <Suspense>, so clicking into this page is never gated
  // on that call. The CLI section below is fully static.
  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Agent memory</h1>
        <p className="muted">Agent workspaces in your active enterprise.</p>
      </header>

      <section className="card">
        <h2>Agent workspaces</h2>
        <Suspense fallback={<TableSkeleton headers={AGENT_COLS} rows={3} />}>
          <AgentsSection token={session.accessToken!} caps={caps} pageSize={pageSize} />
        </Suspense>
      </section>

      <section className="card">
        <h2>Install the CLI</h2>
        <p className="muted" style={{ marginTop: 0 }}>
          Manage agent workspaces right here in the console, or use the <code>jnh</code>{" "}
          command-line client to create them, commit and query
          memory, manage datasets, and request approvals from your terminal.
          Install it, then run <code>jnh login [--provider google|github|microsoft|oidc]</code> (defaults to{" "}
          <code>google</code>).
        </p>

        <h3>Homebrew (macOS / Linux)</h3>
        <CopyBlock code={INSTALL_BREW} />

        <h3>macOS / Linux</h3>
        <CopyBlock code={INSTALL_UNIX} />

        <h3>Windows (PowerShell)</h3>
        <CopyBlock code={INSTALL_WIN} />

        <h3>Then sign in and go</h3>
        <CopyBlock code={quickstartCmd} />
      </section>
    </>
  );
}

// AgentsSection resolves the agent list and region allowlist, then renders the
// create form and the list. Like every other page, the list is read once per
// navigation; there is no background poller. Streamed under <Suspense> so it
// never blocks first paint. The agents read is gated on `caps.readAgents`, so
// a caller without that permission skips it and gets a no-access state rather
// than a permission error dressed up as an outage. Any other listing failure
// renders as a generic backend/availability notice. The two reads run in
// parallel; a regions failure only downgrades CreateAgent to its free-text
// fallback, never blocking agent creation.
async function AgentsSection({
  token,
  caps,
  pageSize,
}: {
  token: string;
  caps: Capabilities;
  pageSize: number;
}) {
  const emptyPage: backend.AgentPage = { agents: [], nextPageToken: "" };
  const [agentsRes, locationsRes] = await Promise.allSettled([
    caps.readAgents
      ? backend.listAgents(token, { pageSize })
      : Promise.resolve(emptyPage),
    backend.listLocations(token),
  ]);

  let page = emptyPage;
  let agentsError = false;
  let trialEnded = false;
  if (agentsRes.status === "fulfilled") {
    page = agentsRes.value;
  } else {
    agentsError = true;
    // A lapsed trial rejects this read like any other RPC; say so instead of
    // blaming the platform. The shell's TrialBanner carries the full detail.
    trialEnded = backend.isTrialExpired(agentsRes.reason);
  }

  // Narrowed to the places that actually serve agents: the listing now covers
  // dataset-only locations too, and offering one here would produce a spawn the
  // platform rejects.
  let regions: backend.Location[] = [];
  let defaultRegion = "";
  if (locationsRes.status === "fulfilled") {
    regions = backend.agentLocations(locationsRes.value);
    defaultRegion = backend.defaultLocationFor(regions, "agents");
  }

  return (
    <>
      {caps.readAgents && caps.createAgents && !agentsError && (
        <CreateAgent regions={regions} defaultRegion={defaultRegion} />
      )}
      {!caps.readAgents ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          You don&apos;t have permission to view agent workspaces.
        </p>
      ) : trialEnded ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          Your free trial has ended, so agent workspaces can&apos;t be listed.
          Nothing was deleted. See the notice above to continue on a paid plan.
        </p>
      ) : agentsError ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          Agent workspaces are temporarily unavailable. Please try again later.
        </p>
      ) : page.agents.length === 0 ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          No agent workspaces yet. Create one above, or use the CLI below with{" "}
          <code>jnh agents create &lt;id&gt;</code>. New here? Try the{" "}
          <a href="https://getjennah.alphaus.cloud/docs/">Getting started</a> guide,
          or explore some of the{" "}
          <a href="https://getjennah.alphaus.cloud/docs/demo-agents/">demo agents</a>.
        </p>
      ) : (
        // Keyed on the size so a change restarts the walk: the loaded rows and the
        // continuation token belong to the previous size's keyset.
        <Agents
          key={pageSize}
          pageSize={pageSize}
          initialAgents={page.agents}
          initialPageToken={page.nextPageToken}
          locations={regions}
        />
      )}
    </>
  );
}
