import type { Metadata } from "next";
import { Suspense } from "react";
import { getConfig } from "@/lib/config";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import ApiKeys from "@/components/ApiKeys";
import CopyBlock from "@/components/CopyBlock";
import EnterpriseName from "@/components/EnterpriseName";
import InlineCopy from "@/components/InlineCopy";
import EnterpriseSwitcher from "@/components/EnterpriseSwitcher";
import JoinableEnterprises from "@/components/JoinableEnterprises";
import FormationModel from "@/components/FormationModel";
import MemoryVocabulary from "@/components/MemoryVocabulary";
import SettingsTabs from "@/components/SettingsTabs";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import { TableSkeleton } from "@/components/Skeletons";
import { consoleExtensions } from "@/extensions";

export const metadata: Metadata = { title: "Settings" };
export const dynamic = "force-dynamic";

const KEY_COLS = ["Label", "Key", "Access", "Created", "Last used", "Status", ""];
const VOCAB_COLS = ["Class", "Description"];
const DEFAULT_SAAS_ENDPOINT = "https://jennah.alphaus.cloud";
const INSTALL_BREW = "brew install flowerinthenight/tap/jnh";
const INSTALL_UNIX =
  "curl -fsSL https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.sh | bash";
const INSTALL_WIN =
  "irm https://raw.githubusercontent.com/alphauslabs/jennah/main/jnh/install.ps1 | iex";

function providerLabel(p: string): string {
  return p.replace(/^PROVIDER_/, "").toLowerCase() || "unknown";
}

export default async function SettingsPage({
  searchParams,
}: {
  searchParams: Promise<{ error?: string }>;
}) {
  const { session, id } = await requireIdentity("/settings");
  const { error } = await searchParams;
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

  // The rename control is gated on the settings.enterprise:update permission
  // (the backend enforces it too), resolved from the caller's effective
  // permissions with a fallback to the built-in role. Everything on this page
  // except the API keys list derives from the identity we already have, so it
  // renders immediately; only the keys section (NAM-region reads) streams in.
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  const activeName = membership?.enterpriseName ?? "";
  const rootOrAdmin = membership?.role === "ROLE_ROOT" || membership?.role === "ROLE_ADMIN";
  // The plans that include an own formation model. The backend gates prepare and
  // set the same way; this only decides whether to offer the form or an upgrade.
  const paid = ["pro", "scale", "team", "enterprise"].includes(id.entitlement.tier);

  const generalSlot = (
    <>
      <section className="card">
        <h2>Enterprise</h2>
        {/* The "You're working in X" line lives inside EnterpriseName when the
            caller can rename, so it can show the just-confirmed name instead of a
            possibly-stale WhoAmI read. A read-only caller never writes, so the
            server value is always right for them. */}
        {caps.updateEnterprise ? (
          <EnterpriseName initialName={activeName} enterpriseId={active} />
        ) : (
          <>
            <p className="muted" style={{ marginTop: 0 }}>
              You&apos;re working in{" "}
              <strong>{activeName || active || "-"}</strong>{" "}
              (<InlineCopy value={active} label="enterprise ID" />).
            </p>
            <p className="muted" style={{ marginBottom: 0 }}>
              You don&apos;t have permission to rename this enterprise.
            </p>
          </>
        )}
      </section>

      {error === "switch_failed" && (
        <div className="card auth-error" role="alert" style={{ border: 0 }}>
          Could not switch enterprise. You may not be a member.
        </div>
      )}

      <section className="card">
        <h2>Your enterprises</h2>
        <p className="muted" style={{ marginTop: 0 }}>
          Every enterprise you belong to. Switch which one you&apos;re working in.
        </p>
        <EnterpriseSwitcher memberships={id.memberships} active={active} />
        <Suspense fallback={null}>
          <JoinableEnterprisesSection token={session.accessToken!} />
        </Suspense>
      </section>

      <section className="card">
        <h2>Account</h2>
        <div className="row">
          <div>
            <div style={{ fontWeight: 600 }}>
              {id.name || id.email || "Signed in"}
            </div>
            <p className="muted" style={{ margin: 0 }}>
              {id.email} · via {providerLabel(id.provider)}
            </p>
          </div>
        </div>
      </section>
    </>
  );

  const keysSlot = (
    <section className="card">
      <h2>API keys</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        API keys authenticate programmatic access, scoped to{" "}
        <strong>{activeName || active || "your enterprise"}</strong>
        {activeName && active ? <> (<InlineCopy value={active} label="enterprise ID" />)</> : null}. The
        secret is shown once at creation. Store it securely; it can&apos;t be
        retrieved again.
      </p>
      <Suspense fallback={<TableSkeleton headers={KEY_COLS} rows={3} colClass="key-cols" />}>
        <ApiKeysSection token={session.accessToken!} caps={caps} />
      </Suspense>
    </section>
  );

  const aiSlot = (
    <>
      {/* Root and administrators only: the backend authorizes these calls by that
          live role, and the setup values grant access to the enterprise's own
          account. Nobody else sees the section at all. */}
      {rootOrAdmin && (
        <section className="card">
          <h2>Formation model</h2>
          <Suspense fallback={<p className="muted">Loading…</p>}>
            <FormationModelSection token={session.accessToken!} planIncludesIt={paid} />
          </Suspense>
        </section>
      )}

      <Suspense fallback={<TableSkeleton headers={VOCAB_COLS} rows={2} colClass="vocab-class-cols" />}>
        <VocabularySection token={session.accessToken!} caps={caps} />
      </Suspense>
    </>
  );

  const cliSlot = (
    <section className="card">
      <h2>Install the CLI</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        Use the <code>jnh</code> command-line client to manage agent workspaces, commit
        and query memory, manage datasets and subjects, and request approvals from your
        terminal. Install it, then run{" "}
        <code>jnh login [--provider google|github|microsoft|oidc]</code> (defaults to{" "}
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
  );

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Settings</h1>
        <p className="muted">Your enterprise, account, API keys, AI configuration, and CLI.</p>
      </header>

      <SettingsTabs
        generalSlot={generalSlot}
        keysSlot={keysSlot}
        aiSlot={aiSlot}
        cliSlot={cliSlot}
      />
    </>
  );
}

// ApiKeysSection resolves the enterprise's API keys, then renders the
// interactive ApiKeys client component. Streamed under <Suspense> so it never
// blocks first paint. A failed read renders the component's own load-error
// state rather than failing the page.
async function ApiKeysSection({ token, caps }: { token: string; caps: Capabilities }) {
  // The permission catalog drives the create form's scope picker. Read in parallel
  // and independently: it is authenticated but grant-free discovery metadata, so a
  // failure here is not a reason to fail the listing (or the reverse), and the form
  // degrades to minting default-scoped keys.
  const [keysRes, permsRes] = await Promise.allSettled([
    backend.listApiKeys(token),
    backend.listPermissions(token),
  ]);

  const keys = keysRes.status === "fulfilled" ? keysRes.value : [];
  const keysError = keysRes.status === "rejected";
  const permissions = permsRes.status === "fulfilled" ? permsRes.value : [];

  return (
    <ApiKeys
      initialKeys={keys}
      loadError={keysError}
      permissions={permissions}
      caps={caps}
    />
  );
}

// VocabularySection resolves the ENTERPRISE-level memory vocabulary.
//
// The read is gated on the capability rather than attempted and recovered from:
// a section rendered for a caller who will 403 is the failure mode the dataset
// capability flags were split out to avoid. A caller without it still sees the
// section, reporting the vocabulary as withheld, because "you may not see this"
// and "there is none" are different answers.
async function VocabularySection({ token, caps }: { token: string; caps: Capabilities }) {
  if (!caps.readVocabulary) {
    return <MemoryVocabulary canRead={false} canManage={false} />;
  }
  const view = await backend.getMemoryVocabulary(token).catch(() => undefined);
  return (
    <MemoryVocabulary
      initial={view}
      canRead={true}
      canManage={caps.manageVocabulary}
    />
  );
}

// FormationModelSection reads the enterprise's formation model, streamed so it
// never blocks first paint. A failed read says so rather than offering a form
// over state it could not see.
async function FormationModelSection({ token, planIncludesIt }: { token: string; planIncludesIt: boolean }) {
  const view = await backend.getFormationModel(token).catch(() => undefined);
  if (!view) {
    return <p className="muted">We couldn&apos;t read your formation model just now.</p>;
  }
  // Keyed by the stored model, so a refresh after a set or remove remounts the
  // section and no choice made in the old state survives into the new one.
  const modelKey = view.model ? `${view.model.provider}:${view.model.updateTime}` : "none";
  return <FormationModel key={modelKey} initial={view} planIncludesIt={planIncludesIt} billingHref={consoleExtensions.billingHref} />;
}

// JoinableEnterprisesSection streams domain-matched enterprises under <Suspense>
// so the Settings shell and identity cards flush immediately. Renders nothing
// when empty.
async function JoinableEnterprisesSection({ token }: { token: string }) {
  const joinable = await backend.listJoinableEnterprises(token).catch(() => []);
  return <JoinableEnterprises enterprises={joinable} />;
}
