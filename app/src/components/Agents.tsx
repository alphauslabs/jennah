"use client";

import { useState } from "react";
import Link from "next/link";
import { useRouter } from "next/navigation";
import type { AgentInstance, Location, MemoryScope } from "@/lib/backend";
import { statusLabel } from "@/lib/format";
import { validateScopeId } from "@/lib/memoryscopes";
import { searchEscapeAction } from "@/lib/shortcuts";
import LocalTime from "@/components/LocalTime";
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
}: {
  initialAgents: AgentInstance[];
  initialPageToken: string;
  locations: Location[];
  // The page size the first page was read at; continuations use the same one.
  pageSize: number;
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

      <form onSubmit={open} style={{ marginBottom: 12 }}>
        <label className="field">
          <span className="field-label">Search agents</span>
          <input
            className="input"
            type="search"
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
            placeholder="ID, name, region, or status (Enter opens an exact ID)"
            autoComplete="off"
          />
        </label>
      </form>
      {lookupError && (
        <p className="muted" style={{ marginTop: 0, marginBottom: 12 }}>
          {lookupError}
        </p>
      )}

      <div className="table fit-cols">
        <div className="table-head">
          <span>Instance</span>
          <span>Name</span>
          <span>Region</span>
          <span>Status</span>
          <span>Created</span>
        </div>
        {shown.map((a) => (
          <div className="table-row" key={a.agentInstanceId}>
            {/* Titles on the cells that can ellipsize, so a clipped value is still
                readable on hover without opening the agent. */}
            <span title={a.agentInstanceId}>
              <Link href={`/memories/${encodeURIComponent(a.agentInstanceId)}`}>
                <code>{a.agentInstanceId}</code>
              </Link>
            </span>
            <span title={a.agentName || undefined}>{a.agentName || "-"}</span>
            <span
              title={
                a.region
                  ? [a.region, regionLocation.get(a.region)].filter(Boolean).join(" - ")
                  : undefined
              }
            >
              {a.region || "-"}
              {a.region && regionLocation.get(a.region) ? (
                <span className="muted" style={{ display: "block" }}>
                  {regionLocation.get(a.region)}
                </span>
              ) : null}
            </span>
            <span>
              <span className={`status status-${statusLabel(a.status)}`}>
                {statusLabel(a.status)}
              </span>
            </span>
            <span className="muted">
              <LocalTime iso={a.createdAt} />
            </span>
          </div>
        ))}
      </div>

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
