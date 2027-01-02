"use client";

import { useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import type { Location, MemoryScope } from "@/lib/backend";
import { statusLabel } from "@/lib/format";
import { createScopeFailure, validateScopeId } from "@/lib/memoryscopes";
import { emptyListingKind, type Reach } from "@/lib/reach";
import { searchEscapeAction } from "@/lib/shortcuts";
import FormDialog from "@/components/FormDialog";
import PageSize from "@/components/PageSize";
import Select from "@/components/Select";
import SubjectsEmpty from "@/components/SubjectsEmpty";
import { showToast } from "@/lib/toast";

// Subjects is the SUBJECT-kind view of memory scopes: the listing, the paging walk,
// the search box (a filter over loaded rows that opens an exact identifier on
// Enter), and the creation form.
//
// A subject stands for a person, so the population scales with the customer's user
// base. The platform's listing is keyset-paged and offers no filter on id or name,
// which is also why the search box's Enter lookup exists: paging to find one person
// is not a usable path, and a support person answering a request about one
// individual should not have to. The agents list (Agents.tsx) pages the same way.
//
// The first page arrives server-rendered; continuations come through the BFF, and the
// token is forwarded verbatim. An empty next token means EXHAUSTED rather than "this
// page ended", which is what lets the control disappear honestly instead of offering
// a click that returns nothing.
export default function Subjects({
  initialScopes,
  initialPageToken,
  loadError,
  canCreate,
  reach,
  locations,
  defaultRegion,
  canManageAccess,
  pageSize,
}: {
  initialScopes: MemoryScope[];
  initialPageToken: string;
  // The page size the first page was read at; continuations use the same one.
  pageSize: number;
  loadError: boolean;
  canCreate: boolean;
  // The caller's reach in the SUBJECT namespace, resolved from their membership
  // rather than from the listing: a filtered listing returns the same empty page
  // whether the caller reaches nothing or the enterprise holds nothing.
  reach: Reach;
  locations: Location[];
  defaultRegion: string;
  canManageAccess: boolean;
}) {
  const router = useRouter();
  const [scopes, setScopes] = useState<MemoryScope[]>(initialScopes);
  const [pageToken, setPageToken] = useState(initialPageToken);
  const [exhausted, setExhausted] = useState(initialPageToken === "");

  const [scopeId, setScopeId] = useState("");
  const [scopeName, setScopeName] = useState("");
  const [region, setRegion] = useState("");

  const [lookupError, setLookupError] = useState<string | null>(null);

  const [createOpen, setCreateOpen] = useState(false);
  const [dialogError, setDialogError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Live grammar check on the id, so a typo is refused as it is typed rather than
  // after a round trip. The backend re-validates; this only saves the trip.
  const idError = scopeId.trim() ? validateScopeId(scopeId.trim()) : null;

  // Region id to free-form description, so each row can show where its region lives
  // (e.g. "Tokyo, Japan"), as on the agents list. Empty when the locations read failed.
  const regionLocation = new Map(locations.map((l) => [l.id, l.description]));

  // A POST-filter over the rows already loaded, not a search of the platform: the
  // listing offers no server-side filter, so the count below says
  // "loaded" to keep an unloaded page from reading as "no match". Enter on the same
  // box runs the exact-id lookup (open), which remains the way to answer "does this
  // subject exist".
  const [filter, setFilter] = useState("");
  const needle = filter.trim().toLowerCase();
  const shown = needle
    ? scopes.filter((s) =>
        [
          s.scopeId,
          s.scopeName,
          s.region,
          regionLocation.get(s.region),
          statusLabel(s.status),
        ].some((v) => v?.toLowerCase().includes(needle)),
      )
    : scopes;

  async function loadMore() {
    if (busy || exhausted) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/scopes?kind=SCOPE_KIND_SUBJECT&pageSize=${pageSize}&pageToken=${encodeURIComponent(pageToken)}`,
      );
      if (!res.ok) throw new Error(`load failed (${res.status})`);
      const j = (await res.json()) as { scopes: MemoryScope[]; nextPageToken: string };
      setScopes((prev) => [...prev, ...j.scopes]);
      setPageToken(j.nextPageToken);
      setExhausted(j.nextPageToken === "");
    } catch {
      setError("Could not load more subjects.");
    } finally {
      setBusy(false);
    }
  }

  // open resolves one identifier through the point read and navigates to it.
  //
  // A not-found and an unreachable identifier are ONE outcome here, deliberately,
  // because distinguishing them would disclose the existence of a subject the caller
  // has no reach over. The BFF route is what makes them one: the PLATFORM answers 403
  // for the unreachable scope and 404 for the absent one. The 403 arm below is kept
  // as belt and braces, since a route that regressed would otherwise turn this
  // message back into an oracle silently. The message says both possibilities rather
  // than picking one.
  async function open(e: React.FormEvent) {
    e.preventDefault();
    const id = filter.trim();
    if (!id || busy) return;
    setLookupError(null);
    const bad = validateScopeId(id);
    if (bad) {
      setLookupError(bad);
      return;
    }
    const miss =
      "No subject with that ID is accessible. It may not exist, or your account may lack access.";
    setBusy(true);
    try {
      const res = await fetch(`/api/scopes/${encodeURIComponent(id)}`);
      if (res.status === 404 || res.status === 403) {
        setLookupError(miss);
        return;
      }
      if (!res.ok) throw new Error(`lookup failed (${res.status})`);
      const j = (await res.json()) as { scope: MemoryScope };
      if (j.scope.kind !== "SCOPE_KIND_SUBJECT") {
        setLookupError(miss);
        return;
      }
      router.push(`/subjects/${encodeURIComponent(id)}`);
    } catch {
      setLookupError("Could not look that ID up. Try again.");
    } finally {
      setBusy(false);
    }
  }

  function openCreate() {
    setScopeId("");
    setScopeName("");
    setRegion("");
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
    const id = scopeId.trim();
    const bad = validateScopeId(id);
    if (bad) {
      setDialogError(bad);
      return;
    }
    setBusy(true);
    setDialogError(null);
    try {
      const res = await fetch("/api/scopes", {
        method: "POST",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          scopeId: id,
          // Explicit, always. The kind decides which selector namespace governs the
          // scope for its whole life, and it cannot be changed afterwards, so no
          // surface may leave it to a default.
          kind: "SCOPE_KIND_SUBJECT",
          scopeName: scopeName.trim(),
          region,
        }),
      });
      if (!res.ok) {
        setDialogError(createScopeFailure(res.status, "SCOPE_KIND_SUBJECT"));
        return;
      }
      const j = (await res.json()) as { scope: MemoryScope };
      setScopes((prev) => [...prev, j.scope]);
      setCreateOpen(false);
      setScopeId("");
      setScopeName("");
      setRegion("");
      showToast(`Subject "${j.scope.scopeId}" created`);
    } catch {
      setDialogError("Could not create the subject. Try again.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
          {error}
        </div>
      )}

      {/* The search sits ABOVE the listing and is offered even when the listing is
          empty or failed, because its Enter lookup is the primary way in on a
          people-sized population and needs no permission the listing does not. */}
      <div className="ds-list-head">
        <form onSubmit={open} className="ds-search-bar">
          <div className="ds-search-wrap">
            <svg
              className="ds-search-icon"
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.75"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <circle cx="11" cy="11" r="7" />
              <path d="M21 21l-4.35-4.35" />
            </svg>
            <input
              className="input ds-search-input"
              type="search"
              aria-label="Search subjects"
              value={filter}
              onChange={(e) => {
                setFilter(e.target.value);
                setLookupError(null);
              }}
              onKeyDown={(e) => {
                if (e.key !== "Escape") return;
                e.preventDefault();
                if (searchEscapeAction(filter) === "clear") {
                  setFilter("");
                  setLookupError(null);
                } else {
                  e.currentTarget.blur();
                }
              }}
              placeholder="Filter by ID, name, region, or status — press Enter to open an exact ID"
              autoComplete="off"
            />
          </div>
          {filter.trim() && (
            <button className="btn small" type="submit" disabled={busy}>
              Open ID →
            </button>
          )}
        </form>
        {canCreate && (
          <button className="btn primary small" type="button" disabled={busy} onClick={openCreate}>
            New subject
          </button>
        )}
      </div>
      {lookupError && (
        <p className="ds-form-error" role="alert" style={{ marginTop: 0, marginBottom: 12 }}>
          {lookupError}
        </p>
      )}

      {loadError ? (
        <p className="muted">Could not load subjects. Reload to try again.</p>
      ) : scopes.length === 0 ? (
        // A SUCCESSFUL empty read, which is the normal first view under default-deny
        // and gets a designed view rather than one line. Reached only when the read
        // succeeded: loadError above is a different state and must not be dressed up
        // as an explanation of emptiness.
        <SubjectsEmpty
          kind={emptyListingKind(reach)}
          canCreate={canCreate}
          canManageAccess={canManageAccess}
        />
      ) : shown.length === 0 ? (
        <div className="ds-no-match">
          <p style={{ margin: "0 0 6px" }}>
            No loaded subjects match <strong>&ldquo;{filter.trim()}&rdquo;</strong>.
          </p>
          <p className="muted" style={{ margin: "0 0 12px", fontSize: 13 }}>
            {exhausted
              ? "Clear the filter to view all accessible subjects."
              : "Press Enter (or click Open ID) to look up an exact subject ID, or load more rows."}
          </p>
          <button
            className="btn small"
            type="button"
            onClick={() => {
              setFilter("");
              setLookupError(null);
            }}
          >
            Clear filter
          </button>
        </div>
      ) : (
        <div className="table fit-cols">
          <div className="table-head">
            <span>Subject</span>
            <span>Name</span>
            <span>Region</span>
            <span>Status</span>
          </div>
          {shown.map((s) => (
            <div className="table-row" key={s.scopeId}>
              {/* Titles on the cells that can ellipsize, so a clipped value is still
                  readable on hover without opening the subject. */}
              <span title={s.scopeId}>
                <Link
                  className="ds-id-link"
                  href={`/subjects/${encodeURIComponent(s.scopeId)}`}
                >
                  <svg
                    className="ds-tree-icon"
                    viewBox="0 0 24 24"
                    width="14"
                    height="14"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.75"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                    aria-hidden="true"
                  >
                    <circle cx="12" cy="8" r="3.5" />
                    <path d="M5 20a7 7 0 0 1 14 0" />
                  </svg>
                  <code>{s.scopeId}</code>
                  <span className="ds-id-arrow" aria-hidden="true">
                    →
                  </span>
                </Link>
              </span>
              <span
                className={s.scopeName ? undefined : "muted"}
                title={s.scopeName || undefined}
              >
                {s.scopeName || "-"}
              </span>
              <span
                title={
                  s.region
                    ? [s.region, regionLocation.get(s.region)].filter(Boolean).join(" - ")
                    : undefined
                }
              >
                {s.region || "-"}
                {s.region && regionLocation.get(s.region) ? (
                  <span className="muted" style={{ display: "block", fontSize: 12 }}>
                    {regionLocation.get(s.region)}
                  </span>
                ) : null}
              </span>
              <span style={{ overflow: "visible", whiteSpace: "normal" }}>
                <span className={`status status-${statusLabel(s.status)}`}>
                  {statusLabel(s.status)}
                </span>
                {s.statusDetail && (
                  <span className="muted" style={{ display: "block", fontSize: 12 }}>
                    {s.statusDetail}
                  </span>
                )}
              </span>
            </div>
          ))}
        </div>
      )}

      {/* The page boundary, said out loud. A page presented as the whole set is the
          failure this line exists to prevent, and it matters more here than on any
          other listing: someone checking whether a person's memory exists must not
          read the end of page one as an answer. */}
      {!loadError && scopes.length > 0 && (
        <div className="list-foot">
          <p className="muted">
            {needle && (
              <>
                {shown.length} of {scopes.length} loaded match.{" "}
              </>
            )}
            {exhausted ? (
              <>
                Showing all {scopes.length} accessible subject{scopes.length === 1 ? "" : "s"}.
              </>
            ) : (
              <>
                Showing the first {scopes.length}. More remain.{" "}
                <button className="btn small" type="button" onClick={loadMore} disabled={busy}>
                  {busy ? "Loading…" : "Load more"}
                </button>
              </>
            )}
          </p>
          <PageSize value={pageSize} />
        </div>
      )}

      {canCreate && createOpen && (
        <FormDialog
          title="Create a subject"
          subtitle="Region is permanent once created."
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
              <span className="field-label">Subject ID</span>
              <input
                className="input"
                value={scopeId}
                onChange={(e) => setScopeId(e.target.value)}
                placeholder="acme.user.4821"
                autoComplete="off"
                data-autofocus
                required
              />
            </label>
            {idError && <p className="ds-form-error" role="alert">{idError}</p>}
            <p className="muted ds-form-help">
              Dots act as hierarchy separators in access selectors (for example,{" "}
              <code>acme.user.*</code> matches <code>acme.user.4821</code>). IDs are shared
              with agent workspaces and must be unique.
            </p>

            <label className="field">
              <span className="field-label">Display name (optional)</span>
              <input
                className="input"
                value={scopeName}
                onChange={(e) => setScopeName(e.target.value)}
                autoComplete="off"
              />
            </label>

            <label className="field">
              <span className="field-label">Region</span>
              {locations.length > 0 ? (
                <Select
                  aria-label="Region"
                  value={region}
                  onChange={setRegion}
                  options={[
                    {
                      value: "",
                      label: defaultRegion
                        ? `Platform default (${defaultRegion})`
                        : "Platform default",
                    },
                    ...locations.map((l) => ({
                      value: l.id,
                      label: `${[l.id, l.description].filter(Boolean).join(" - ")}${l.agents?.isDefault ? " (default)" : ""}`,
                    })),
                  ]}
                />
              ) : (
                // The locations read failed. Free text rather than a blocked form: the
                // platform validates the region anyway, and an empty value takes its
                // default.
                <input
                  className="input"
                  value={region}
                  onChange={(e) => setRegion(e.target.value)}
                  placeholder="Platform default"
                  autoComplete="off"
                />
              )}
            </label>
            <p className="muted ds-form-help">
              {/* Said BEFORE the button, not in a confirmation after it: neither of
                  these is recoverable once the subject exists. */}
              Region is permanent once created. All agents will access this subject&apos;s
              memory in the selected region regardless of where the agent executes.
            </p>
            <p className="muted ds-form-help">
              Creating a subject requires a subject reach selector covering the chosen ID.
              Subject access is managed separately from agent access.
            </p>

            <div className="form-dialog-actions">
              <button className="btn small" type="button" disabled={busy} onClick={closeCreate}>
                Cancel
              </button>
              <button
                className="btn primary small"
                type="submit"
                disabled={busy || !scopeId.trim()}
              >
                {busy ? "Creating…" : "Create subject"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}
    </>
  );
}
