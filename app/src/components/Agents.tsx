"use client";

import { useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import type { AgentInstance, Location, MemoryScope } from "@/lib/backend";
import { statusLabel } from "@/lib/format";
import { validateScopeId } from "@/lib/memoryscopes";
import { searchEscapeAction } from "@/lib/shortcuts";
import PageSize from "@/components/PageSize";

// Agents is the agent listing: the paging walk, the search box (a filter over loaded
// rows that opens an exact identifier on Enter), and the table. It mirrors Subjects, because the platform's agent listing is
// keyset-paged the same way and offers no filter on id or name either.
//
// The first page arrives server-rendered; continuations come through the BFF, and the
// token is forwarded verbatim. An empty next token means EXHAUSTED rather than "this
// page ended", which is what lets the control disappear honestly instead of offering
// a click that returns nothing.
export default function Agents({
  initialAgents,
  initialPageToken,
  locations,
  pageSize,
  createAction,
}: {
  initialAgents: AgentInstance[];
  initialPageToken: string;
  locations: Location[];
  // The page size the first page was read at; continuations use the same one.
  pageSize: number;
  createAction?: React.ReactNode;
}) {
  const router = useRouter();
  const [agents, setAgents] = useState<AgentInstance[]>(initialAgents);
  const [pageToken, setPageToken] = useState(initialPageToken);
  const [exhausted, setExhausted] = useState(initialPageToken === "");

  const [lookupError, setLookupError] = useState<string | null>(null);

  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Region id to free-form description, so each row can show where its region lives
  // (e.g. "Tokyo, Japan"). Empty when the locations read failed.
  const regionLocation = new Map(locations.map((r) => [r.id, r.description]));

  // A POST-filter over the rows already loaded, not a search of the platform: the
  // listing offers no server-side filter, so the count below says "loaded" to keep an
  // unloaded page from reading as "no match". Enter on the same box runs the exact-id
  // lookup (open), which is what reaches an agent on a page not yet loaded.
  const [filter, setFilter] = useState("");
  const needle = filter.trim().toLowerCase();
  const shown = needle
    ? agents.filter((a) =>
        [
          a.agentInstanceId,
          a.agentName,
          a.region,
          regionLocation.get(a.region),
          statusLabel(a.status),
        ].some((v) => v?.toLowerCase().includes(needle)),
      )
    : agents;

  async function loadMore() {
    if (busy || exhausted) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/agents?pageSize=${pageSize}&pageToken=${encodeURIComponent(pageToken)}`,
      );
      if (!res.ok) throw new Error(`load failed (${res.status})`);
      const j = (await res.json()) as { agents: AgentInstance[]; nextPageToken: string };
      setAgents((prev) => [...prev, ...j.agents]);
      setPageToken(j.nextPageToken);
      setExhausted(j.nextPageToken === "");
    } catch {
      setError("Could not load more agent workspaces.");
    } finally {
      setBusy(false);
    }
  }

  // open resolves one identifier through the scope point read and navigates to it.
  // Agent and subject ids share one namespace, so the read can return a subject; that
  // is refused here with the same message as a miss, since this page only opens
  // agents. Not-found and unreachable are one outcome, deliberately, for the reason
  // given in Subjects: telling them apart would disclose what the caller cannot reach.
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
      "No agent workspace with that ID is accessible. It may not exist, or your account may lack access.";
    setBusy(true);
    try {
      const res = await fetch(`/api/scopes/${encodeURIComponent(id)}`);
      if (res.status === 404 || res.status === 403) {
        setLookupError(miss);
        return;
      }
      if (!res.ok) throw new Error(`lookup failed (${res.status})`);
      const j = (await res.json()) as { scope: MemoryScope };
      if (j.scope.kind !== "SCOPE_KIND_AGENT") {
        setLookupError(miss);
        return;
      }
      router.push(`/memories/${encodeURIComponent(id)}`);
    } catch {
      setLookupError("Could not look that ID up. Try again.");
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
              aria-label="Search agent workspaces"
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
        {createAction}
      </div>
      {lookupError && (
        <p className="ds-form-error" role="alert" style={{ marginTop: 0, marginBottom: 12 }}>
          {lookupError}
        </p>
      )}

      {shown.length === 0 ? (
        <div className="ds-no-match">
          <p style={{ margin: "0 0 6px" }}>
            No loaded agent workspaces match <strong>&ldquo;{filter.trim()}&rdquo;</strong>.
          </p>
          <p className="muted" style={{ margin: "0 0 12px", fontSize: 13 }}>
            {exhausted
              ? "Clear the filter to view all accessible agent workspaces."
              : "Press Enter (or click Open ID) to look up an exact instance ID, or load more rows."}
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
            <span>Instance</span>
            <span>Name</span>
            <span>Region</span>
            <span>Status</span>
          </div>
          {shown.map((a) => (
            <div className="table-row" key={a.agentInstanceId}>
              {/* Titles on the cells that can ellipsize, so a clipped value is still
                  readable on hover without opening the agent. */}
              <span title={a.agentInstanceId}>
                <Link
                  className="ds-id-link"
                  href={`/memories/${encodeURIComponent(a.agentInstanceId)}`}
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
                    <path d="M12 8V4H8" />
                    <rect x="4" y="8" width="16" height="12" rx="2" />
                    <path d="M2 14h2" />
                    <path d="M20 14h2" />
                    <path d="M9 13v2" />
                    <path d="M15 13v2" />
                  </svg>
                  <code>{a.agentInstanceId}</code>
                  <span className="ds-id-arrow" aria-hidden="true">
                    →
                  </span>
                </Link>
              </span>
              <span
                className={a.agentName ? undefined : "muted"}
                title={a.agentName || undefined}
              >
                {a.agentName || "-"}
              </span>
              <span
                title={
                  a.region
                    ? [a.region, regionLocation.get(a.region)].filter(Boolean).join(" - ")
                    : undefined
                }
              >
                {a.region || "-"}
                {a.region && regionLocation.get(a.region) ? (
                  <span className="muted" style={{ display: "block", fontSize: 12 }}>
                    {regionLocation.get(a.region)}
                  </span>
                ) : null}
              </span>
              <span style={{ overflow: "visible", whiteSpace: "normal" }}>
                <span className={`status status-${statusLabel(a.status)}`}>
                  {statusLabel(a.status)}
                </span>
                {a.statusDetail && (
                  <span className="muted" style={{ display: "block", fontSize: 12 }}>
                    {a.statusDetail}
                  </span>
                )}
              </span>
            </div>
          ))}
        </div>
      )}

      {/* The page boundary, said out loud, so the end of page one is never read as
          the whole set. */}
      <div className="list-foot">
        <p className="muted">
          {needle && (
            <>
              {shown.length} of {agents.length} loaded match.{" "}
            </>
          )}
          {exhausted ? (
            <>
              Showing all {agents.length} accessible agent{agents.length === 1 ? "" : "s"}.
            </>
          ) : (
            <>
              Showing the first {agents.length}. More remain.{" "}
              <button className="btn small" type="button" onClick={loadMore} disabled={busy}>
                {busy ? "Loading…" : "Load more"}
              </button>
            </>
          )}
        </p>
        <PageSize value={pageSize} />
      </div>
    </>
  );
}
