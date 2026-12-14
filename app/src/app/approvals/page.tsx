import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import AppShell from "@/components/AppShell";
import ApprovalsInbox from "@/components/ApprovalsInbox";
import { TableSkeleton } from "@/components/Skeletons";

export const dynamic = "force-dynamic";

// The enterprise listing's page size, here and for "Load more" (/api/approvals).
const APPROVALS_PAGE = 100;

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
// Both are read here rather than in a client component so the page frame renders
// at once and a caller without the permission never issues the request that would
// be denied.
export default async function ApprovalsPage() {
  const { session, id } = await requireIdentity("/approvals");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;
  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  return (
    <AppShell active="approvals" id={id} activeEnterprise={active} caps={caps}>
      <header className="page-head">
        <h1>Approvals</h1>
        <p className="muted">
          Requests put to a human before an agent acts. Jennah records the decision; acting on it
          is the requesting code&apos;s job.
        </p>
      </header>

      <Suspense fallback={<TableSkeleton headers={["Request", "Deadline", "Status"]} />}>
        <ApprovalSections token={session.accessToken!} caps={caps} />
      </Suspense>
    </AppShell>
  );
}

async function ApprovalSections({ token, caps }: { token: string; caps: Capabilities }) {
  // The personal queue is always read; the enterprise listing only when the
  // caller holds the permission, so an unprivileged caller issues one request
  // rather than one and a denial.
  let mine: backend.Approval[] = [];
  let all: backend.Approval[] = [];
  let allNext = "";
  let mineFailed = false;
  let allFailed = false;

  try {
    mine = (await backend.listApprovals(token, { awaitingMe: true, pageSize: 100 })).approvals;
  } catch {
    mineFailed = true;
  }
  if (caps.readApprovals) {
    try {
      const page = await backend.listApprovals(token, { pageSize: APPROVALS_PAGE });
      all = page.approvals;
      allNext = page.nextPageToken;
    } catch {
      allFailed = true;
    }
  }

  return (
    <ApprovalsInbox
      mine={mine}
      all={all}
      allNextPageToken={allNext}
      canReadAll={caps.readApprovals}
      canCancel={caps.cancelApprovals}
      mineFailed={mineFailed}
      allFailed={allFailed}
    />
  );
}
