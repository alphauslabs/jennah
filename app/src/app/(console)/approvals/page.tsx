import type { Metadata } from "next";
import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import { parsePageSize } from "@/lib/paging";
import ApprovalsInbox from "@/components/ApprovalsInbox";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import { TableSkeleton } from "@/components/Skeletons";

export const metadata: Metadata = { title: "Approvals" };
export const dynamic = "force-dynamic";

// /approvals is the signed-in view of human approvals, in two sections:
//
//   MY QUEUE is what is waiting on this person. Needs NO PERMISSION, because it
//   returns only what was addressed to them. A plain member with no approval
//   grants at all must be able to answer what they were asked, or the feature is
//   unusable by exactly the people it exists to ask.
//
//   THE ENTERPRISE'S REQUESTS is everything raised, for holders of
//   approval.requests:read. This is the section a permission widens to.
//
// Both are read here at the `size` query parameter (see @/lib/paging) rather than
// in a client component so the page frame renders at once and a caller without the
// permission never issues the request that would be denied.
export default async function ApprovalsPage({
  searchParams,
}: {
  searchParams: Promise<{ size?: string }>;
}) {
  const pageSize = parsePageSize((await searchParams).size);
  const { session, id } = await requireIdentity("/approvals");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Approvals</h1>
        <p className="muted">
          Requests put to a human before an agent acts. Jennah records the decision; acting on it
          is the requesting code&apos;s job.
        </p>
      </header>

      <Suspense
        fallback={
          <>
            <section className="card">
              <h2>Waiting on you</h2>
              <TableSkeleton
                headers={["Request", "Kind", "Deadline", "Status", ""]}
                rows={3}
                colClass="queue-cols"
              />
            </section>
            <section className="card">
              <h2>All requests</h2>
              <TableSkeleton
                headers={["Request", "Kind", "Deadline", "Status", "Approvers", ""]}
                rows={3}
                colClass="approval-cols"
              />
            </section>
          </>
        }
      >
        <ApprovalSections token={session.accessToken!} caps={caps} pageSize={pageSize} />
      </Suspense>
    </>
  );
}

async function ApprovalSections({
  token,
  caps,
  pageSize,
}: {
  token: string;
  caps: Capabilities;
  pageSize: number;
}) {
  // The personal queue is always read; the enterprise listing only when the
  // caller holds the permission, so an unprivileged caller issues one request
  // rather than one and a denial.
  const emptyPage: backend.ApprovalPage = { approvals: [], nextPageToken: "" };
  const [mineRes, allRes] = await Promise.allSettled([
    backend.listApprovals(token, { awaitingMe: true, pageSize }),
    caps.readApprovals
      ? backend.listApprovals(token, { pageSize })
      : Promise.resolve(emptyPage),
  ]);

  let mine: backend.Approval[] = [];
  let mineNext = "";
  let mineFailed = false;
  if (mineRes.status === "fulfilled") {
    mine = mineRes.value.approvals;
    mineNext = mineRes.value.nextPageToken;
  } else {
    mineFailed = true;
  }

  let all: backend.Approval[] = [];
  let allNext = "";
  let allFailed = false;
  if (allRes.status === "fulfilled") {
    all = allRes.value.approvals;
    allNext = allRes.value.nextPageToken;
  } else {
    allFailed = true;
  }

  return (
    // Keyed on the size so a change restarts both walks: loaded rows and
    // continuation tokens belong to the previous size's keyset.
    <ApprovalsInbox
      key={pageSize}
      pageSize={pageSize}
      mine={mine}
      mineNextPageToken={mineNext}
      all={all}
      allNextPageToken={allNext}
      canReadAll={caps.readApprovals}
      canCancel={caps.cancelApprovals}
      mineFailed={mineFailed}
      allFailed={allFailed}
    />
  );
}
