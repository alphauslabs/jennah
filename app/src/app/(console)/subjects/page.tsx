import type { Metadata } from "next";
import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import { reachFromMembership, type Reach } from "@/lib/reach";
import Subjects from "@/components/Subjects";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import { TableSkeleton } from "@/components/Skeletons";
import { parsePageSize } from "@/lib/paging";

export const metadata: Metadata = { title: "Subjects" };
export const dynamic = "force-dynamic";

const SUBJECT_COLS = ["Subject", "Name", "Region", "Status"];

// The first page of the list, read at the `size` query parameter (see
// @/lib/paging). Deliberately a page rather than everything: a subject stands for a
// person, so the population scales with the customer's user base, and the platform's
// listing is keyset-paged for that reason.
export default async function SubjectsPage({
  searchParams,
}: {
  searchParams: Promise<{ size?: string }>;
}) {
  const pageSize = parsePageSize((await searchParams).size);
  const { session, id } = await requireIdentity("/subjects");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  // Reach is resolved from the membership rather than from the listing, because it is
  // what makes an EMPTY listing interpretable: the platform filters the listing to
  // the caller's selectors in each row's own namespace, and so returns the same empty
  // page whether the caller reaches no subject or the enterprise holds none.
  const reach = reachFromMembership({
    role: membership?.role ?? "ROLE_MEMBER",
    customRoleId: membership?.customRoleId ?? "",
  });

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Subjects</h1>
        <p className="muted">
          Shared memory scopes for durable entities (such as users, accounts, or
          teams) accessible across multiple agents.
        </p>
      </header>

      <section className="card">
        {/* Gated on the SAME capability as the agents list, because the platform
            gates the scope lifecycle on the same agent.agents:* permissions for both
            kinds: what varies by kind is the selector namespace that grants reach,
            not the permission that gates the verb. Presenting this as needing a
            permission of its own would send a caller looking for a grant that does
            not exist. */}
        {caps.readAgents ? (
          <Suspense fallback={<TableSkeleton headers={SUBJECT_COLS} rows={3} />}>
            <SubjectsSection
              token={session.accessToken!}
              caps={caps}
              reach={reach}
              pageSize={pageSize}
            />
          </Suspense>
        ) : (
          <p className="muted" style={{ margin: 0 }}>
            You do not have the <code>agent.agents:read</code> permission in this
            enterprise, so subjects are not listed here.
          </p>
        )}
      </section>
    </>
  );
}

// SubjectsSection performs the listing read and hands the first page to the client
// component. Split out so the shell and the section frame render immediately from the
// identity we already have, and only this streams in.
async function SubjectsSection({
  token,
  caps,
  reach,
  pageSize,
}: {
  token: string;
  caps: Capabilities;
  reach: Reach;
  pageSize: number;
}) {
  // Both reads in parallel, and a locations failure must NOT block the list: it only
  // degrades the region control to free text, exactly as it does on the agents and
  // datasets pages.
  const [pageRes, locsRes] = await Promise.allSettled([
    backend.listScopes(token, {
      // The kind filter is what keeps this surface subject-only. Without it the
      // listing returns both kinds and every agent workspace would appear on two
      // pages at once.
      kind: "SCOPE_KIND_SUBJECT",
      pageSize,
    }),
    backend.listLocations(token),
  ]);

  let page: backend.ScopePage = { scopes: [], nextPageToken: "" };
  let loadError = false;
  let trialEnded = false;
  if (pageRes.status === "fulfilled") {
    page = pageRes.value;
  } else {
    // An empty list is a legitimate state here (subject access is default-deny and
    // nothing was backfilled with it), so a FAILED read must be distinguishable from
    // a successful empty one; the component renders them differently.
    loadError = true;
    // A lapsed trial rejects this read like any other RPC; say so instead of blaming
    // the platform. The shell's TrialBanner carries the full detail.
    trialEnded = backend.isTrialExpired(pageRes.reason);
  }

  // Narrowed to the places that serve AGENTS, which is what can host a memory scope
  // of either kind. The listing also covers dataset-only locations, and offering one
  // here would produce a create the platform rejects.
  let locations: backend.Location[] = [];
  let defaultRegion = "";
  if (locsRes.status === "fulfilled") {
    locations = backend.agentLocations(locsRes.value);
    defaultRegion = backend.defaultLocationFor(locations, "agents");
  }

  if (trialEnded) {
    return (
      <p className="muted" style={{ margin: 0 }}>
        Your trial has ended, so subjects cannot be listed. See the banner above for
        what to do next.
      </p>
    );
  }

  return (
    // Keyed on the size so a change restarts the walk: the loaded rows and the
    // continuation token belong to the previous size's keyset.
    <Subjects
      key={pageSize}
      pageSize={pageSize}
      initialScopes={page.scopes}
      initialPageToken={page.nextPageToken}
      loadError={loadError}
      canCreate={caps.createAgents}
      canManageAccess={caps.manageSubjectAccess}
      reach={reach}
      locations={locations}
      defaultRegion={defaultRegion}
    />
  );
}
