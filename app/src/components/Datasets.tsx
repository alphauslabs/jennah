"use client";

import Link from "next/link";
import { useRouter } from "next/navigation";
import { useState } from "react";
import type { Dataset, DeletionReceipt, Location } from "@/lib/backend";
import { datasetStatusLabel, geographyLabel, geographyShort } from "@/lib/format";
import { emptyDatasetKind, type DatasetReach } from "@/lib/datastore";
import { APP_KEY_SCOPES } from "@/lib/scopes";
import { validateDatasetId } from "@/lib/selectors";
import { searchEscapeAction } from "@/lib/shortcuts";
import DatasetsEmpty from "./DatasetsEmpty";
import FormDialog from "./FormDialog";
import LocalTime from "./LocalTime";
import PageSize from "./PageSize";
import Select from "./Select";
import SecretDialog from "./SecretDialog";
import { showToast } from "@/lib/toast";

// The scope set for a key that will also declare its own tables lives in
// @/lib/scopes: the settings page offers the same preset, and one definition is
// what keeps "an app key" meaning the same thing on both surfaces.

interface NewKey {
  datasetId: string;
  secret: string;
  keyId: string;
}

// Datasets is the dataset list plus the create and delete flows, driven entirely
// through the BFF's /api/datasets routes (the browser never touches the jennah
// backend directly). A freshly minted key secret is held only in component state
// and shown once.
export default function Datasets({
  initialDatasets,
  initialPageToken,
  loadError,
  canCreate,
  canDelete,
  canMintKeys,
  canManageAccess,
  reach,
  locations,
  datastoreIncluded = true,
  billingHref,
  pageSize,
}: {
  initialDatasets: Dataset[];
  initialPageToken: string;
  // The page size the first page was read at; continuations use the same one.
  pageSize: number;
  loadError: boolean;
  canCreate: boolean;
  canDelete: boolean;
  // canManageAccess is datastore.access:manage, used only by the empty state: it
  // decides whether "get a selector granted" is something the reader can do or
  // something they must ask for.
  canManageAccess: boolean;
  // reach is how much of the enterprise the caller's dataset selectors cover, which
  // is what makes an EMPTY list interpretable. See DatasetsEmpty.
  reach: DatasetReach;
  // canMintKeys is iam.apikeys:create. Without it the create-with-key checkbox is
  // disabled rather than hidden, because the reason it is unavailable is worth
  // stating: it is management-class, so it is admin-only and no API key can carry
  // it at all. Hiding it would make the console look inconsistent with the docs.
  canMintKeys: boolean;
  // locations are the places that serve DATASETS, narrowed by the caller from the
  // platform listing. Empty when the listing was unavailable, which degrades the
  // control to free text rather than blocking creation.
  locations: Location[];
  // datastoreIncluded is false on the Free plan, which has no application
  // datastore (add-free-tier): the create form is replaced by an upgrade notice,
  // while the list and its read and delete actions stay, since datasets made during
  // the trial remain readable and deletable.
  datastoreIncluded?: boolean;
  // billingHref links to the hosted billing page when registered by an extension.
  billingHref?: string;
}) {
  const router = useRouter();
  const [datasets, setDatasets] = useState<Dataset[]>(initialDatasets);
  const [pageToken, setPageToken] = useState(initialPageToken);
  const [exhausted, setExhausted] = useState(initialPageToken === "");

  const [datasetId, setDatasetId] = useState("");
  const [displayName, setDisplayName] = useState("");
  const [location, setLocation] = useState("");
  const [withKey, setWithKey] = useState(false);
  const [keyCanDeclare, setKeyCanDeclare] = useState(true);

  const [createOpen, setCreateOpen] = useState(false);
  const [dialogError, setDialogError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [newKey, setNewKey] = useState<NewKey | null>(null);
  const [receipt, setReceipt] = useState<{ id: string; r: DeletionReceipt } | null>(null);

  const [confirmId, setConfirmId] = useState<string | null>(null);
  const [typed, setTyped] = useState("");

  // The delete column exists only for a caller who can delete, so the grid template
  // is picked per caller rather than reserving a dead column: with no actions the
  // table is the agents list's own five content-fit columns, unmodified. Sits on the
  // table, not the rows, because the tracks are content-measured across every row
  // (see `.fit-cols` in globals.css).
  const cols = canDelete ? "action-col" : "";

  const idError = datasetId ? validateDatasetId(datasetId) : null;
  const hasLocations = locations.length > 0;
  const defaultLocation = locations.find((l) => l.datasets?.isDefault)?.id ?? "";
  // The geography of whatever is currently selected, so the trade shown is the
  // trade for THIS choice rather than a generic paragraph about both kinds.
  const chosen = locations.find((l) => l.id === (location || defaultLocation));
  // Location id to free-form description, so each row can show where its location
  // lives (e.g. "Tokyo, Japan"), as on the agents list. Empty when the locations read
  // failed.
  const locationDesc = new Map(locations.map((l) => [l.id, l.description]));

  // A POST-filter over the rows already loaded, not a search of the platform, as on
  // the agents and subjects lists; the count below says "loaded" so an unloaded page
  // does not read as "no match". Enter opens an exact id: there is no point-read
  // route here, so it navigates and lets the dataset page report a miss itself.
  const [filter, setFilter] = useState("");
  const [filterError, setFilterError] = useState<string | null>(null);
  const needle = filter.trim().toLowerCase();
  const shown = needle
    ? datasets.filter((d) =>
        [
          d.datasetId,
          d.displayName,
          d.location,
          locationDesc.get(d.location),
          datasetStatusLabel(d.status),
        ].some((v) => v?.toLowerCase().includes(needle)),
      )
    : datasets;

  function open(e: React.FormEvent) {
    e.preventDefault();
    const id = filter.trim();
    if (!id) return;
    const bad = validateDatasetId(id);
    if (bad) {
      setFilterError(bad);
      return;
    }
    router.push(`/datasets/${encodeURIComponent(id)}`);
  }

  function openCreate() {
    setConfirmId(null);
    setTyped("");
    setDatasetId("");
    setDisplayName("");
    setLocation("");
    setWithKey(false);
    setKeyCanDeclare(true);
    setDialogError(null);
    setError(null);
    setCreateOpen(true);
  }

  function closeCreate() {
    setDialogError(null);
    setCreateOpen(false);
  }

  async function create(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    const err = validateDatasetId(datasetId.trim());
    if (err) {
      setDialogError(err);
      return;
    }
    setDialogError(null);
    setBusy(true);
    try {
      const res = await fetch("/api/datasets", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          datasetId: datasetId.trim(),
          displayName: displayName.trim(),
          location: location.trim(),
          createApiKey: withKey,
          apiKeyScopes: withKey && keyCanDeclare ? APP_KEY_SCOPES : [],
        }),
      });
      if (!res.ok) {
        const j = (await res.json().catch(() => ({}))) as {
          error?: string;
          message?: string;
        };
        throw new Error(createMessage(res.status, j.error, j.message));
      }
      const j = (await res.json()) as {
        dataset: Dataset;
        apiKeySecret: string;
        apiKeyId: string;
      };
      setDatasets((prev) => [j.dataset, ...prev]);
      setCreateOpen(false);
      if (j.apiKeySecret) {
        setNewKey({
          datasetId: j.dataset.datasetId,
          secret: j.apiKeySecret,
          keyId: j.apiKeyId,
        });
      } else {
        showToast(`Dataset "${j.dataset.datasetId}" created`);
      }
      setDatasetId("");
      setDisplayName("");
      setLocation("");
      setWithKey(false);
      setKeyCanDeclare(true);
    } catch (err) {
      setDialogError(err instanceof Error ? err.message : "Could not create the dataset.");
    } finally {
      setBusy(false);
    }
  }

  async function loadMore() {
    if (busy || exhausted) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/datasets?page_size=${pageSize}&page_token=${encodeURIComponent(pageToken)}`,
      );
      if (!res.ok) throw new Error(`load failed (${res.status})`);
      const j = (await res.json()) as { datasets: Dataset[]; nextPageToken: string };
      setDatasets((prev) => [...prev, ...j.datasets]);
      setPageToken(j.nextPageToken);
      // An empty continuation token means EXHAUSTED, not "this page ended". The
      // distinction is what lets the button disappear honestly instead of
      // offering a click that would return nothing.
      setExhausted(j.nextPageToken === "");
    } catch {
      setError("Could not load more datasets.");
    } finally {
      setBusy(false);
    }
  }

  async function del(id: string) {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/datasets/${encodeURIComponent(id)}`, {
        method: "DELETE",
      });
      if (!res.ok && res.status !== 404) {
        throw new Error(`delete failed (${res.status})`);
      }
      const j = (await res.json().catch(() => ({}))) as { receipt?: DeletionReceipt };
      setDatasets((prev) => prev.filter((d) => d.datasetId !== id));
      if (j.receipt) setReceipt({ id, r: j.receipt });
      setConfirmId(null);
      setTyped("");
      showToast(`Dataset "${id}" deleted`);
    } catch {
      setError("Could not delete the dataset. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div>
      {newKey && (
        <SecretDialog
          title="Your dataset API key"
          secret={newKey.secret}
          wrap
          onClose={() => setNewKey(null)}
        >
          <p className="muted" style={{ marginTop: 0, marginBottom: 12 }}>
            Scoped only to <code>{newKey.datasetId}</code>. You can revoke it from
            Settings at any time without affecting the dataset. To rotate a key,
            create a new one and revoke the old one.
            {newKey.keyId && (
              <>
                {" "}
                Key ID: <code>{newKey.keyId}</code>. Save the secret below now, as it cannot be viewed again.
              </>
            )}
          </p>
        </SecretDialog>
      )}

      {receipt && (
        <div className="card" style={{ marginBottom: 16 }}>
          <div className="row" style={{ padding: 0, borderTop: 0 }}>
            <strong>
              Deleted <code>{receipt.id}</code>
            </strong>
            <button className="btn small" type="button" onClick={() => setReceipt(null)}>
              Dismiss
            </button>
          </div>
          <p className="muted" style={{ marginTop: 8 }}>
            {/* The receipt reports when the teardown committed and nothing more.
                Do NOT reconstruct a table or row count from the catalog here: a
                figure the console assembled itself would read as platform-attested
                evidence of an erasure the platform did not attest to. */}
            Every table it held was dropped
            {receipt.r.deletedAt ? ` at ${formatDeletedAt(receipt.r.deletedAt)}` : ""}.
          </p>
        </div>
      )}

      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
          {error}
        </div>
      )}

      {canCreate && datastoreIncluded && (
        <div className="list-actions-bar">
          <button className="btn primary small" type="button" disabled={busy} onClick={openCreate}>
            New dataset
          </button>
        </div>
      )}

      <form onSubmit={open} style={{ marginBottom: 12 }}>
        <label className="field">
          <span className="field-label">Search datasets</span>
          <input
            className="input"
            type="search"
            value={filter}
            onChange={(e) => {
              setFilter(e.target.value);
              setFilterError(null);
            }}
            onKeyDown={(e) => {
              if (e.key !== "Escape") return;
              e.preventDefault();
              if (searchEscapeAction(filter) === "clear") {
                setFilter("");
                setFilterError(null);
              } else {
                e.currentTarget.blur();
              }
            }}
            placeholder="ID, name, location, or status (Enter opens an exact ID)"
            autoComplete="off"
          />
        </label>
      </form>
      {filterError && (
        <p className="muted" style={{ marginTop: 0, marginBottom: 12 }}>
          {filterError}
        </p>
      )}

      {loadError ? (
        <p className="muted">Could not load datasets. Reload to try again.</p>
      ) : datasets.length === 0 ? (
        // A SUCCESSFUL empty read, which is the normal first experience under
        // default-deny and gets a designed view rather than one line. Reached only
        // when the read succeeded: loadError above is a different state and must not
        // be dressed up as an explanation of emptiness.
        <DatasetsEmpty
          kind={emptyDatasetKind(reach)}
          canCreate={canCreate && datastoreIncluded}
          canManageAccess={canManageAccess}
        />
      ) : (
        // Same grid table as the agents list, so the two top-level resource
        // listings read as one component. The difference is deliberate and is the
        // only one: an agent row is a link in its entirety, while here only the id
        // links, because a dataset row also carries the destructive action and a
        // row-wide link would swallow it (and make an errant click navigate).
        // `cols` only adds the sixth track when that action column exists; without
        // it the table is the agents template exactly.
        <div className={`table fit-cols ${cols}`.trim()}>
          <div className="table-head">
            <span>Dataset</span>
            <span>Name</span>
            <span>Location</span>
            <span>Status</span>
            <span>Created</span>
            {canDelete && <span />}
          </div>
          {shown.map((d) => (
            <div className="table-row" key={d.datasetId}>
              <span>
                {/* The id is the link to the dataset's schema and rows, which are
                    properties OF the dataset and live under it. */}
                <Link href={`/datasets/${encodeURIComponent(d.datasetId)}`}>
                  <code>{d.datasetId}</code>
                </Link>
              </span>
              <span>{d.displayName || "-"}</span>
              <span
                title={
                  d.location
                    ? [d.location, locationDesc.get(d.location)].filter(Boolean).join(" - ")
                    : undefined
                }
              >
                {d.location || "-"}
                {d.location && locationDesc.get(d.location) ? (
                  <span className="muted" style={{ display: "block" }}>
                    {locationDesc.get(d.location)}
                  </span>
                ) : null}
              </span>
              {/* Not a plain span: `.table-row span` clips with text-overflow,
                  which would cut the badge once a status detail sits under it. */}
              <span style={{ overflow: "visible", whiteSpace: "normal" }}>
                <span className={`status status-${datasetStatusLabel(d.status)}`}>
                  {datasetStatusLabel(d.status)}
                </span>
                {d.statusDetail && (
                  <span className="muted" style={{ display: "block", fontSize: 12 }}>
                    {d.statusDetail}
                  </span>
                )}
              </span>
              <span className="muted">
                <LocalTime iso={d.createdAt} />
              </span>
              {canDelete && (
                <span
                  style={{
                    display: "flex",
                    gap: 6,
                    alignItems: "center",
                    justifyContent: "flex-end",
                  }}
                >
                  {confirmId === d.datasetId ? (
                    <>
                      <input
                        className="input"
                        style={{ minWidth: 0, padding: "4px 8px" }}
                        placeholder={d.datasetId}
                        value={typed}
                        onChange={(e) => setTyped(e.target.value)}
                        autoComplete="off"
                        autoFocus
                      />
                      <button
                        className="btn danger small"
                        type="button"
                        disabled={busy || typed.trim() !== d.datasetId}
                        onClick={() => del(d.datasetId)}
                      >
                        Erase
                      </button>
                      <button
                        className="btn small"
                        type="button"
                        disabled={busy}
                        onClick={() => {
                          setConfirmId(null);
                          setTyped("");
                        }}
                      >
                        Cancel
                      </button>
                    </>
                  ) : (
                    <button
                      className="btn danger small"
                      type="button"
                      disabled={busy}
                      onClick={() => {
                        setConfirmId(d.datasetId);
                        setTyped("");
                      }}
                    >
                      Delete
                    </button>
                  )}
                </span>
              )}
            </div>
          ))}
        </div>
      )}

      {!loadError && datasets.length > 0 && (
        <div className="list-foot">
          <p className="muted">
            {needle && (
              <>
                {shown.length} of {datasets.length} loaded match.{" "}
              </>
            )}
            {exhausted ? (
              <>
                Showing all {datasets.length} accessible dataset
                {datasets.length === 1 ? "" : "s"}.
              </>
            ) : (
              <>
                Showing the first {datasets.length}. More remain.{" "}
                <button className="btn small" type="button" onClick={loadMore} disabled={busy}>
                  {busy ? "Loading" : "Load more"}
                </button>
              </>
            )}
          </p>
          <PageSize value={pageSize} />
        </div>
      )}

      {canCreate && !datastoreIncluded && (
        <div className="ds-form">
          <p className="muted">
            <strong>The Free plan doesn&apos;t include the application datastore.</strong>{" "}
            Upgrade to create datasets. Datasets you created during your trial stay
            here: you can still open, query, and delete them, but not add tables or
            rows.
          </p>
          {billingHref ? (
            <a className="btn primary" href={billingHref}>
              See plans →
            </a>
          ) : null}
        </div>
      )}

      {canCreate && datastoreIncluded && createOpen && (
        <FormDialog
          title="Create a dataset"
          subtitle="Location is chosen once and permanent after creation."
          busy={busy}
          onClose={closeCreate}
        >
          {dialogError && (
            <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
              {dialogError}
            </div>
          )}
          <form className="ds-form" onSubmit={create}>
            <label className="field">
              <span className="field-label">
                Dataset ID <span className="muted">(required)</span>
              </span>
              <input
                className="input"
                value={datasetId}
                onChange={(e) => setDatasetId(e.target.value)}
                placeholder="demo.dsnotes"
                autoComplete="off"
                data-autofocus
                required
              />
            </label>
            {idError && <p className="ds-form-error" role="alert">{idError}</p>}
            <p className="muted ds-form-help">
              &ldquo;.&rdquo; is the hierarchy separator used when granting access, so{" "}
              <code>demo.dsnotes</code> can be reached by the selector{" "}
              <code>demo.*</code>. Matching is segment-anchored: <code>demo.*</code>{" "}
              does not cover <code>demoX.anything</code>.
            </p>

            <label className="field">
              <span className="field-label">Display name (optional)</span>
              <input
                className="input"
                value={displayName}
                onChange={(e) => setDisplayName(e.target.value)}
                autoComplete="off"
              />
            </label>

            <label className="field">
              <span className="field-label">Location</span>
              {hasLocations ? (
                <Select
                  aria-label="Location"
                  value={location}
                  onChange={setLocation}
                  options={[
                    {
                      value: "",
                      label: defaultLocation
                        ? `Platform default (${defaultLocation})`
                        : "Platform default",
                    },
                    ...locations.map((l) => {
                      const geo = geographyShort(l.geography);
                      const parts = [l.id, l.description, geo].filter(Boolean);
                      return {
                        value: l.id,
                        label: `${parts.join(" - ")}${l.datasets?.isDefault ? " (default)" : ""}`,
                      };
                    }),
                  ]}
                />
              ) : (
                <input
                  className="input"
                  value={location}
                  onChange={(e) => setLocation(e.target.value)}
                  placeholder="platform default"
                  autoComplete="off"
                />
              )}
            </label>
            <p className="muted ds-form-help">
              <strong>Chosen once and permanent.</strong> A dataset cannot be moved
              after creation.
              {chosen && geographyLabel(chosen.geography)
                ? ` ${chosen.id} is ${geographyLabel(chosen.geography)}.`
                : " Leave this blank to accept the platform default."}
            </p>
            {chosen?.datasets && chosen.datasets.embeddingDimensions === 0 && (
              <p className="muted ds-form-help">
                No embedding model is registered here, so a table column cannot have
                its vector generated server-side at this location. You can still
                store vectors you generate yourself, at any width.
              </p>
            )}
            {chosen?.datasets && chosen.datasets.embeddingDimensions > 0 && (
              <p className="muted ds-form-help">
                A server-generated vector column in this dataset must declare
                exactly <code>{chosen.datasets.embeddingDimensions}</code>{" "}
                dimensions, the width of the embedding model registered at this
                location. Vector columns are optional, and a column you fill
                yourself may declare any width, which every value written to it
                must then match exactly.
              </p>
            )}

            <label className="perm-item">
              <input
                type="checkbox"
                checked={withKey}
                onChange={(e) => setWithKey(e.target.checked)}
                disabled={!canMintKeys}
              />
              <span>Also create an API key scoped to this dataset</span>
            </label>
            {!canMintKeys ? (
              <p className="muted ds-form-help">
                Requires the <code>iam.apikeys:create</code> permission (not included
                in the default member role). You can still create the dataset without
                an API key.
              </p>
            ) : (
              <>
                <p className="muted ds-form-help">
                  Grants access only to this dataset. The secret is shown once after
                  creation.
                </p>
                {withKey && (
                  // Indented because it is an option ON the key, not a fourth choice
                  // about the dataset: it appears only while the key box is checked,
                  // and the rule to its left says what it belongs to.
                  <div className="ds-form-sub">
                    <label className="perm-item">
                      <input
                        type="checkbox"
                        checked={keyCanDeclare}
                        onChange={(e) => setKeyCanDeclare(e.target.checked)}
                      />
                      <span>Let this key declare its own tables</span>
                    </label>
                    <p className="muted ds-form-help">
                      Adds <code>datastore.schema:manage</code> so the application can
                      create tables automatically. Leave unchecked to restrict the key
                      to reading and writing rows.
                    </p>
                  </div>
                )}
              </>
            )}

            <div className="form-dialog-actions">
              {busy && (
                <span className="spinner" role="status" aria-label="Creating dataset" />
              )}
              <button className="btn small" type="button" disabled={busy} onClick={closeCreate}>
                Cancel
              </button>
              <button
                className="btn primary small"
                type="submit"
                disabled={busy || !datasetId.trim()}
              >
                {busy ? "Creating…" : "Create dataset"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}
    </div>
  );
}

// createMessage turns a BFF error into something that names the actual problem.
// The two 403 shapes are distinguished because the remedies differ: one needs a
// role change, the other only blocks the key.
function createMessage(status: number, code?: string, message?: string): string {
  switch (code) {
    case "plan_required":
      return "Your plan doesn't include the application datastore. Upgrade to create datasets.";
    case "already_exists":
      return "A dataset with that ID already exists in this enterprise.";
    case "forbidden_with_key":
      return "Refused. Creating a dataset with a key needs both datastore.datasets:create and iam.apikeys:create; try again without the key.";
    case "forbidden":
      // Creation is the one dataset path where a 403 still means EITHER, and
      // deliberately so: a create names an id that need not exist, so its refusal
      // discloses nothing and was left as a permission denial when reads were narrowed
      // to a not-found (fix-scope-existence-disclosure). Both remedies are named because
      // both are live: a permission comes from a role change, reach from a selector.
      return "Refused. Creating a dataset needs datastore.datasets:create and a dataset selector covering the ID you chose; you are missing one of the two.";
    case "invalid_dataset_id":
    case "rejected":
      return message || "The dataset was rejected. Check the ID and location.";
    default:
      return `Could not create the dataset (${status}).`;
  }
}

// formatDeletedAt renders the teardown's commit instant in the reader's own locale
// and timezone. An unparseable value falls back to the raw string rather than to
// "Invalid Date", because the instant IS the receipt now and showing it verbatim is
// more useful than showing nothing.
function formatDeletedAt(iso: string): string {
  const at = new Date(iso);
  if (Number.isNaN(at.getTime())) return iso;
  return at.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
}
