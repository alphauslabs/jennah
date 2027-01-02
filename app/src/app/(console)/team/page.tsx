import type { Metadata } from "next";
import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import Team from "@/components/Team";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import InlineCopy from "@/components/InlineCopy";
import { consoleExtensions } from "@/extensions";
import { TableSkeleton } from "@/components/Skeletons";

export const metadata: Metadata = { title: "Team" };
export const dynamic = "force-dynamic";

const MEMBER_COLS = ["Member", "Role", "Joined", ""];

export default async function TeamPage() {
  const { session, id } = await requireIdentity("/team");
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
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Team</h1>
        <p className="muted">
          Members, roles, verified domains, and approvers for{" "}
          <strong>{activeName || active || "your enterprise"}</strong>
          {activeName && active ? <> (<InlineCopy value={active} label="enterprise ID" />)</> : null}.
        </p>
      </header>

      <Suspense fallback={<TeamSkeleton />}>
        <TeamSection
          token={session.accessToken!}
          caps={caps}
          selfUserId={id.userId}
          planIncludesDomains={paid}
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
}: {
  token: string;
  caps: Capabilities;
  selfUserId: string;
  planIncludesDomains: boolean;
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
      initialDomains={domains}
      domainsError={domainsError}
      planIncludesDomains={planIncludesDomains}
      billingHref={consoleExtensions.billingHref}
      initialApprovers={approvers}
    />
  );
}

// TeamSkeleton mirrors the tabbed Team page while its data streams in.
function TeamSkeleton() {
  return (
    <section className="card">
      <TableSkeleton headers={MEMBER_COLS} rows={3} colClass="member-cols" />
    </section>
  );
}
