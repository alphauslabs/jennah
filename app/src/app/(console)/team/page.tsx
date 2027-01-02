import type { Metadata } from "next";
import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import Team from "@/components/Team";
import ApproverAllowlist from "@/components/ApproverAllowlist";
import EnterpriseDomains from "@/components/EnterpriseDomains";
import { consoleExtensions } from "@/extensions";
import { TableSkeleton } from "@/components/Skeletons";

export const metadata: Metadata = { title: "Team" };
export const dynamic = "force-dynamic";

const MEMBER_COLS = ["Email", "Role", "Joined", ""];
const INVITE_COLS = ["Email", "Role", "Invited", "Expires", ""];
const ROLE_COLS = ["Name", "Permissions", "Access", "Updated", ""];

export default async function TeamPage({
  searchParams,
}: {
  searchParams: Promise<{ tab?: string }>;
}) {
  const [{ session, id }, { tab }] = await Promise.all([
    requireIdentity("/team"),
    searchParams,
  ]);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  // Which management controls (invite, role change, remove, custom roles) render
  // is decided per-permission from the caller's effective permissions in the
  // active enterprise (resolved server-side, delivered on whoami), falling back
  // to the built-in role when unavailable. Derived from the identity we already
  // have (no extra round trip), so the page frame renders at once; only the
  // members/invitations/roles reads stream in below.
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  const activeName = membership?.enterpriseName ?? "";
  const paid = ["pro", "scale", "team", "enterprise"].includes(id.entitlement.tier);

  return (
    <>
      <header className="page-head">
        <h1>Team</h1>
        <p className="muted">
          Members, invitations, roles, and trust settings for{" "}
          <strong>{activeName || active || "your enterprise"}</strong>
          {activeName && active ? <> (<code>{active}</code>)</> : null}.
        </p>
      </header>

      <Suspense fallback={<TeamSkeleton caps={caps} />}>
        <TeamSection
          token={session.accessToken!}
          caps={caps}
          selfUserId={id.userId}
          planIncludesDomains={paid}
          initialTab={tab}
        />
      </Suspense>
    </>
  );
}

// TeamSection resolves the members and, per the caller's capabilities, pending
// invitations, custom roles, and the permission catalog, then hands them to the
// interactive Team client component. Streamed under <Suspense> so it never
// blocks first paint. The reads run in parallel and each is gated by the
// permission its RPC requires, so a caller without a capability skips that read
// (and its section) entirely rather than provoking a permission error.
async function TeamSection({
  token,
  caps,
  selfUserId,
  planIncludesDomains,
  initialTab,
}: {
  token: string;
  caps: Capabilities;
  selfUserId: string;
  planIncludesDomains: boolean;
  initialTab?: string;
}) {
  const [membersRes, invitesRes, rolesRes, permsRes, approversRes, domainsRes] = await Promise.allSettled([
    caps.readMembers ? backend.listMembers(token) : Promise.resolve([]),
    caps.inviteMembers ? backend.listInvitations(token) : Promise.resolve([]),
    caps.readRoles ? backend.listRoles(token) : Promise.resolve([]),
    // The catalog is needed only by the role editor (manageRoles).
    caps.manageRoles ? backend.listPermissions(token) : Promise.resolve([]),
    // The approver allowlist sits with members and roles because it answers the
    // same question they do — who this enterprise trusts — and because the people
    // who manage members are the ones who should decide who an agent may email.
    caps.readApprovers ? backend.listApprovers(token) : Promise.resolve([]),
    caps.manageMembers ? backend.listEnterpriseDomains(token) : Promise.resolve([]),
  ]);

  const members = membersRes.status === "fulfilled" ? membersRes.value : [];
  const membersError = membersRes.status === "rejected";

  const invitations = invitesRes.status === "fulfilled" ? invitesRes.value : [];
  const invitesError = invitesRes.status === "rejected";

  const roles = rolesRes.status === "fulfilled" ? rolesRes.value : [];
  const rolesError = rolesRes.status === "rejected";

  const permissions = permsRes.status === "fulfilled" ? permsRes.value : [];
  const approvers = approversRes.status === "fulfilled" ? approversRes.value : [];
  const domains = domainsRes.status === "fulfilled" ? domainsRes.value : [];
  const domainsError = domainsRes.status === "rejected";

  return (
    <Team
      initialMembers={members}
      initialInvitations={invitations}
      initialRoles={roles}
      permissions={permissions}
      membersError={membersError}
      invitesError={invitesError}
      rolesError={rolesError}
      caps={caps}
      selfUserId={selfUserId}
      initialTab={initialTab}
      domainsSlot={
        caps.manageMembers ? (
          <EnterpriseDomains
            initialDomains={domains}
            loadError={domainsError}
            planIncludesIt={planIncludesDomains}
            billingHref={consoleExtensions.billingHref}
          />
        ) : undefined
      }
      domainCount={domains.length}
      approversSlot={
        caps.readApprovers ? (
          <ApproverAllowlist initial={approvers} canManage={caps.manageApprovers} />
        ) : undefined
      }
      approverCount={approvers.length}
    />
  );
}

// TeamSkeleton mirrors Team's card layout while its data streams in: the invite
// and roles cards appear only for callers who can see them.
function TeamSkeleton({ caps }: { caps: Capabilities }) {
  return (
    <div>
      {caps.inviteMembers && (
        <section className="card">
          <h2>Invite a teammate</h2>
          <TableSkeleton headers={INVITE_COLS} rows={2} colClass="invite-cols" />
        </section>
      )}
      {caps.readMembers && (
        <section className="card">
          <h2>Members</h2>
          <TableSkeleton headers={MEMBER_COLS} rows={3} colClass="member-cols" />
        </section>
      )}
      {caps.readRoles && (
        <section className="card">
          <h2>Custom roles</h2>
          <TableSkeleton headers={ROLE_COLS} rows={2} colClass="role-cols" />
        </section>
      )}
    </div>
  );
}
