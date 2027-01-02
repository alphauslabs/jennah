import type { Metadata } from "next";
import { Suspense } from "react";
import Link from "next/link";
import { requireIdentity } from "@/lib/guard";
import * as backend from "@/lib/backend";
import { capabilitiesFor } from "@/lib/perms";
import { datasetStatusLabel, geographyLabel } from "@/lib/format";
import DataBrowser from "@/components/DataBrowser";
import ConsoleIdentitySync from "@/components/ConsoleIdentitySync";
import DatasetSchema from "@/components/DatasetSchema";
import InlineCopy from "@/components/InlineCopy";
import LocalTime from "@/components/LocalTime";
import { LinesSkeleton } from "@/components/Skeletons";

export const dynamic = "force-dynamic";

export async function generateMetadata({
  params,
}: {
  params: Promise<{ datasetId: string }>;
}): Promise<Metadata> {
  const { datasetId } = await params;
  return { title: `${datasetId} — Datasets` };
}

// The dataset detail page: the dataset's own details, its schema, and its rows.
//
// Both the schema and the browser live UNDER the dataset (/datasets/{id}) rather than
// beside it, because they are properties OF a dataset rather than separate
// destinations. It is the same shape the platform's own routes take
// (/v1/datasets/{id}/schema, /v1/datasets/{id}/data:query).
//
// Each section is gated on the permission ITS call requires, separately: a caller may
// hold datastore.datasets:read and see this page while holding neither
// datastore.schema:read nor datastore.data:read. Such a caller gets a named reason
// per section rather than a section that renders and then 403s.
export default async function DatasetDetailPage({
  params,
}: {
  params: Promise<{ datasetId: string }>;
}) {
  const { datasetId } = await params;
  const { session, id } = await requireIdentity(`/datasets/${encodeURIComponent(datasetId)}`);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  const membership = id.memberships.find((m) => m.enterpriseId === active);
  const caps = capabilitiesFor(id.permissions, membership?.role ?? "ROLE_MEMBER");

  // Start the dataset, locations, and (when permitted) schema reads in parallel so
  // the page avoids a 3-hop sequential waterfall. Locations only names the geography
  // sentence and must never fail the page; schema streams under <Suspense> so the
  // shell and Details card flush as soon as the dataset read lands.
  const token = session.accessToken!;
  const schemaPromise =
    caps.readDatasets && caps.readDatasetSchema
      ? backend
          .getSchema(token, datasetId)
          .then((schema) => ({ schema, error: false as const }))
          .catch(() => ({ schema: null, error: true as const }))
      : null;

  let dataset: backend.Dataset | null = null;
  let locations: backend.Location[] = [];
  let notFound = false;
  let forbidden = false;
  let loadError = false;
  let trialEnded = false;
  if (caps.readDatasets) {
    const [datasetRes, locsRes] = await Promise.allSettled([
      backend.getDataset(token, datasetId),
      backend.listLocations(token).then((all) => backend.datasetLocations(all)),
    ]);
    if (datasetRes.status === "fulfilled") {
      dataset = datasetRes.value;
    } else {
      const e = datasetRes.reason;
      if (backend.isTrialExpired(e)) {
        trialEnded = true;
      } else if (e instanceof backend.BackendError && e.status === 404) {
        notFound = true;
      } else if (e instanceof backend.BackendError && e.status === 403) {
        // Naming a dataset gets an ANSWER rather than a filtered listing, so this is
        // specifically "your selectors do not cover this id": the caller already holds
        // datasets:read, or this page would not have read at all.
        forbidden = true;
      } else {
        loadError = true;
      }
    }
    if (locsRes.status === "fulfilled") {
      locations = locsRes.value;
    }
  }

  const here = dataset ? locations.find((l) => l.id === dataset.location) : undefined;

  return (
    <>
      <ConsoleIdentitySync id={id} activeEnterprise={active} />
      <header className="page-head">
        <Link className="back-link" href="/datasets">
          ← Datasets
        </Link>
        <div className="page-head-row">
          <div>
            <h1>{dataset?.displayName || datasetId}</h1>
            <p className="muted page-head-meta">
              <InlineCopy value={datasetId} label="dataset ID" />
            </p>
          </div>
          {dataset && (
            <div className="page-head-actions">
              <span className={`status status-${datasetStatusLabel(dataset.status)}`}>
                {datasetStatusLabel(dataset.status)}
              </span>
            </div>
          )}
        </div>
      </header>

      {!caps.readDatasets ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            You don&apos;t have the <code>datastore.datasets:read</code> permission in
            this enterprise.
          </p>
        </section>
      ) : trialEnded ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            Your free trial has ended, so this dataset can&apos;t be read. Nothing was
            deleted. See the notice above to continue on a paid plan.
          </p>
        </section>
      ) : forbidden ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            You don&apos;t reach <code>{datasetId}</code>. Dataset access is granted
            per dataset by a selector: ask an owner or admin of this enterprise to
            include this dataset in the selectors on your role.
          </p>
        </section>
      ) : loadError ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            The platform is temporarily unavailable. Please try again later.
          </p>
        </section>
      ) : notFound ? (
        <section className="card">
          <p className="muted" style={{ marginBottom: 0 }}>
            No dataset <code>{datasetId}</code> in this enterprise. It may have been
            deleted, or it belongs to a different enterprise.
          </p>
        </section>
      ) : (
        dataset && (
          <>
            <section className="card">
              <h2>Details</h2>
              <div className="detail-grid">
                <div className="detail-label">Status</div>
                <div>
                  <span
                    className={`status status-${datasetStatusLabel(dataset.status)}`}
                  >
                    {datasetStatusLabel(dataset.status)}
                  </span>
                  {dataset.statusDetail && (
                    <span className="muted" style={{ marginLeft: 8 }}>
                      {dataset.statusDetail}
                    </span>
                  )}
                </div>

                <div className="detail-label">Name</div>
                <div>{dataset.displayName || "-"}</div>

                <div className="detail-label">Location</div>
                <div>
                  {dataset.location || "-"}
                  {here && geographyLabel(here.geography) && (
                    <div className="muted" style={{ fontSize: 12 }}>
                      {geographyLabel(here.geography)}
                    </div>
                  )}
                </div>

                <div className="detail-label">Created</div>
                <div className="muted">
                  <LocalTime iso={dataset.createdAt} />
                </div>
              </div>
              <p className="muted ds-note">
                A dataset&apos;s location is fixed at creation and cannot be changed.
              </p>
            </section>

            {!caps.readDatasetSchema || !schemaPromise ? (
              <section className="card">
                <h2>Schema</h2>
                <p className="muted" style={{ marginBottom: 0 }}>
                  Reading a dataset&apos;s tables needs the{" "}
                  <code>datastore.schema:read</code> permission, which you don&apos;t
                  hold in this enterprise.
                  {caps.readDatasetData && (
                    <>
                      {" "}
                      The row browser also requires schema access to determine column types. To query rows without schema permissions, use the <code>jnh</code> CLI or SDK.
                    </>
                  )}
                </p>
              </section>
            ) : (
              <Suspense
                fallback={
                  <section className="card">
                    <h2>Schema</h2>
                    <LinesSkeleton lines={4} />
                  </section>
                }
              >
                <DatasetSchemaSection
                  datasetId={datasetId}
                  schemaPromise={schemaPromise}
                  canReadData={caps.readDatasetData}
                />
              </Suspense>
            )}
          </>
        )
      )}
    </>
  );
}

// DatasetSchemaSection awaits the pre-started schema read inside <Suspense> so the
// schema viewer and row browser share one read without blocking the Details card.
async function DatasetSchemaSection({
  datasetId,
  schemaPromise,
  canReadData,
}: {
  datasetId: string;
  schemaPromise: Promise<{ schema: backend.DatasetSchema | null; error: boolean }>;
  canReadData: boolean;
}) {
  const { schema, error } = await schemaPromise;
  if (error || !schema) {
    return (
      <section className="card">
        <h2>Schema</h2>
        <p className="muted" style={{ marginBottom: 0 }}>
          Couldn&apos;t read this dataset&apos;s schema. Reload to try again.
        </p>
      </section>
    );
  }
  return (
    <>
      <DatasetSchema datasetId={datasetId} initial={schema} />

      {canReadData ? (
        <DataBrowser datasetId={datasetId} schema={schema} />
      ) : (
        <section className="card">
          <h2>Rows</h2>
          <p className="muted" style={{ marginBottom: 0 }}>
            Reading rows needs the <code>datastore.data:read</code>{" "}
            permission, which you don&apos;t hold in this enterprise.
          </p>
        </section>
      )}
    </>
  );
}
