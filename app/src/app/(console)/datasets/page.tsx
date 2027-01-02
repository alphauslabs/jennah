import type { Metadata } from "next";
import { Suspense } from "react";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor, type Capabilities } from "@/lib/perms";
import { datasetReach, type DatasetReach } from "@/lib/datastore";
import Datasets from "@/components/Datasets";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import { TableSkeleton } from "@/components/Skeletons";
import { parsePageSize } from "@/lib/paging";
import { consoleExtensions } from "@/extensions";

export const metadata: Metadata = { title: "Datasets" };
export const dynamic = "force-dynamic";

const DATASET_COLS = ["Dataset", "Name", "Location", "Status", "Created"];

// The first page of the list, read at the `size` query parameter (see
// @/lib/paging). Deliberately a page rather than everything: the listing is
// keyset-paged and the client walks it, so the initial render is one round trip
// regardless of how many datasets an enterprise has.
export default async function DatasetsPage({
  searchParams,
}: {
  searchParams: Promise<{ size?: string }>;
}) {
  const pageSize = parsePageSize((await searchParams).size);
  const { session, id } = await requireIdentity("/datasets");
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");
  // Reach is resolved from the membership rather than from the listing, because it
  // is what makes an EMPTY listing interpretable: the platform filters the list to
  // the caller's dataset selectors and so returns the same empty page whether the
  // caller reaches nothing or the enterprise holds nothing.
  const reach = datasetReach({
    role: membership?.role ?? "ROLE_MEMBER",
    customRoleId: membership?.customRoleId ?? "",
  });

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <h1>Datasets</h1>
        <p className="muted">
          The structured records your agents work on (such as users, orders, or
          documents), stored alongside agent memory and queried relationally and
          semantically in one place.
        </p>
      </header>

      <section className="card">
        <h2>Your datasets</h2>
        {caps.readDatasets ? (
          <Suspense
            fallback={
              // Same column template the resolved list will use, so the swap does
              // not shift the columns under the reader.
              <TableSkeleton
                headers={DATASET_COLS}
                rows={3}
                colClass={caps.deleteDatasets ? "dataset-cols" : ""}
              />
            }
          >
            <DatasetsSection
              token={session.accessToken!}
              caps={caps}
              reach={reach}
              pageSize={pageSize}
              // WhoAmI reports the EFFECTIVE tier, so a lapsed trial is already Free
              // here even before its billing record is updated.
              datastoreIncluded={id.entitlement.tier !== backend.TIER_FREE}
            />
          </Suspense>
        ) : (
          <p className="muted">
            You do not have the <code>datastore.datasets:read</code> permission in
            this enterprise, so datasets are not listed here.
          </p>
        )}
      </section>
    </>
  );
}

// DatasetsSection performs the listing read and hands the first page to the client
// component. Split out so the shell and the section frame render immediately from
// the identity we already have, and only this streams in.
async function DatasetsSection({
  token,
  caps,
  reach,
  datastoreIncluded,
  pageSize,
}: {
  token: string;
  caps: Capabilities;
  reach: DatasetReach;
  datastoreIncluded: boolean;
  pageSize: number;
}) {
  // Both reads in parallel, and a locations failure must NOT block the list: it
  // only degrades the location control to free text, exactly as it does on the
  // agents page.
  const [pageRes, locsRes] = await Promise.allSettled([
    backend.listDatasets(token, pageSize),
    backend.listLocations(token),
  ]);

  let page: backend.DatasetPage = { datasets: [], nextPageToken: "" };
  let loadError = false;
  if (pageRes.status === "fulfilled") {
    page = pageRes.value;
  } else {
    // An empty list is a legitimate state here (dataset access is default-deny),
    // so a FAILED read must be distinguishable from a successful empty one; the
    // component renders them differently.
    loadError = true;
  }

  // Narrowed to the places that serve DATASETS. The listing also covers agent-only
  // locations, and offering one here would produce a create the platform rejects.
  const locations =
    locsRes.status === "fulfilled" ? backend.datasetLocations(locsRes.value) : [];

  return (
    // Keyed on the size so a change restarts the walk: the loaded rows and the
    // continuation token belong to the previous size's keyset.
    <Datasets
      key={pageSize}
      pageSize={pageSize}
      initialDatasets={page.datasets}
      initialPageToken={page.nextPageToken}
      loadError={loadError}
      canCreate={caps.createDatasets}
      canDelete={caps.deleteDatasets}
      canMintKeys={caps.mintApiKeys}
      canManageAccess={caps.manageDatasetAccess}
      reach={reach}
      locations={locations}
      datastoreIncluded={datastoreIncluded}
      billingHref={consoleExtensions.billingHref}
    />
  );
}
