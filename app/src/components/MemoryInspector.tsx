"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import { Tabs } from "@base-ui/react/tabs";
import { fmtDateLocal } from "@/lib/format";
import Select from "@/components/Select";
import Tooltip from "@/components/Tooltip";
import type { GraphEdge, GraphNode } from "@/lib/graph";
import {
  GRAPH_ABSENCE,
  LEXICOGRAPHIC_NOTE,
  MAX_FILTERS,
  MISSING_KEY_NOTE,
  NARROWING_RULE,
  NO_PAGING_NOTE,
  OPERATORS,
  PROPS_LABEL,
  SMALL_RESULT_NOTE,
  TAGS_LABEL,
  queryFailure,
  showPropsLabel,
  tagEntries,
  validateKey,
  type Tags,
} from "@/lib/memory";
import GraphCanvas from "./GraphCanvas";
import Markdown from "./Markdown";
import RefreshIcon from "./RefreshIcon";

// Shapes mirror lib/backend.MemoryInspection. They're redeclared here because
// lib/backend is "server-only" and cannot be imported into a client component;
// the BFF route (/api/scopes/{id}/memory) already normalizes the backend
// response into exactly this camelCase shape. The two graph shapes live in
// lib/graph, which the diagram view needs them for as well.
//
// Every kind carries `metadata`: its flat string tags, and the only half of an item
// a query can narrow on. It arrives with the item, so showing it costs no request.
interface LogStep {
  stepId: string;
  thoughtProcess: string;
  toolUsed: string;
  toolInput: string;
  toolOutput: string;
  timestamp: string;
  metadata: Tags;
}
interface VectorChunk {
  chunkId: string;
  rawContent: string;
  updatedAt: string;
  metadata: Tags;
}
interface Inspection {
  log: LogStep[];
  vectors: VectorChunk[];
  graphNodes: GraphNode[];
  graphEdges: GraphEdge[];
  readTimestamp: string;
  // Continuation tokens, one per listing. Empty means that listing is
  // EXHAUSTED (everything stored has been loaded) rather than just "this page
  // ended", so "Load more" can disappear honestly instead of dead-ending.
  nextChunkToken: string;
  nextNodeToken: string;
  nextEdgeToken: string;
  nextLogToken: string;
}

type Tab = "log" | "vectors" | "graph";

// Mode is which OPERATION the card is showing, and the two are not a control and a
// variant of it. "browse" lists what the scope holds (InspectMemory): it enumerates,
// it pages to exhaustion, and it takes no predicate of any kind. "narrow" reads it
// filtered by tag (QueryMemory): a bounded, ranked or recency-bounded slice with no
// paging at all.
//
// They are presented as two modes rather than as a filter box on the listing because
// a filter attached to the listing would inherit the listing's affordances — the
// pager, the "everything is shown" line — and neither would mean anything once a
// predicate was applied. A control that silently changes what the controls around it
// mean is worse than two modes, because the caller cannot see the change.
type Mode = "browse" | "narrow";

// NarrowResult is one narrowed read, in the shape the query BFF route returns. No
// continuation token, because a query has nothing to continue.
interface NarrowResult {
  semantic: {
    chunkId: string;
    rawContent: string;
    distance: number;
    scopeId: string;
    metadata: Tags;
  }[];
  log: LogStep[];
  readTimestamp: string;
}

// FilterRow is one editable predicate in the narrow form.
interface FilterRow {
  key: string;
  operator: string;
  value: string;
}

const LIMITS = [10, 20, 50, 100];

// Listing is a separately pageable listing. Nodes and edges page independently
// (a workspace usually holds far more edges than nodes), so the graph tab has
// two cursors rather than one.
type Listing = "log" | "vectors" | "nodes" | "edges";

const POLL_MS = 5_000;

// tokenFor returns the continuation token for one listing ("" once exhausted).
function tokenFor(d: Inspection, listing: Listing): string {
  switch (listing) {
    case "log":
      return d.nextLogToken;
    case "vectors":
      return d.nextChunkToken;
    case "nodes":
      return d.nextNodeToken;
    case "edges":
      return d.nextEdgeToken;
  }
}

// appendPage appends a page's rows to the accumulated rows, skipping ids already
// held. Keyset paging under a pinned `asOf` shouldn't repeat a row, but a
// restarted walk would, and a duplicate React key is worse than a wasted filter.
function appendPage<T>(prev: T[], page: T[], id: (row: T) => string): T[] {
  if (page.length === 0) return prev;
  const seen = new Set(prev.map(id));
  const fresh = page.filter((row) => !seen.has(id(row)));
  return fresh.length === 0 ? prev : [...prev, ...fresh];
}

// mergePage folds one listing's next page into the snapshot, touching only that
// listing. The response for a paged fetch carries just the section asked for, so
// the other listings' rows and tokens must be left exactly as they were.
function mergePage(prev: Inspection, listing: Listing, page: Inspection): Inspection {
  switch (listing) {
    case "log":
      return {
        ...prev,
        log: appendPage(prev.log, page.log, (s) => s.stepId),
        nextLogToken: page.nextLogToken,
      };
    case "vectors":
      return {
        ...prev,
        vectors: appendPage(prev.vectors, page.vectors, (c) => c.chunkId),
        nextChunkToken: page.nextChunkToken,
      };
    case "nodes":
      return {
        ...prev,
        graphNodes: appendPage(prev.graphNodes, page.graphNodes, (n) => n.nodeId),
        nextNodeToken: page.nextNodeToken,
      };
    case "edges":
      return {
        ...prev,
        graphEdges: appendPage(prev.graphEdges, page.graphEdges, (e) => e.edgeId),
        nextEdgeToken: page.nextEdgeToken,
      };
  }
}

// pageQuery builds the BFF query for one listing's next page. It requests only
// the owning section so paging the graph doesn't re-read the log, and pins the
// read to `asOf` so pages don't shift under a concurrent commit. Within the
// graph section the sibling listing can't be skipped, so it is held to a single
// row and its result discarded.
function pageQuery(listing: Listing, token: string, asOf: string): URLSearchParams {
  const q = new URLSearchParams({ asOf });
  switch (listing) {
    case "log":
      q.set("sections", "log");
      q.set("logToken", token);
      break;
    case "vectors":
      q.set("sections", "vectors");
      q.set("vectorToken", token);
      break;
    case "nodes":
      q.set("sections", "graph");
      q.set("nodeToken", token);
      q.set("graphEdgeLimit", "1");
      break;
    case "edges":
      q.set("sections", "graph");
      q.set("edgeToken", token);
      q.set("graphNodeLimit", "1");
      break;
  }
  return q;
}

// WHAT THE TWO REFUSALS MEAN, since the platform narrowed one of them
// (fix-scope-existence-disclosure). A 403 here can now ONLY be a missing permission:
// agent.memory:read authorizes the call, and a scope the caller cannot REACH is answered
// as a not-found so that a refusal discloses no scope's existence. So the 403 message
// names the permission and is precise, while the 404 covers two things at once, deleted
// or no longer reachable, which is why it says both instead of asserting deletion:
// telling someone whose reach was withdrawn that the agent no longer exists would report
// an erasure the platform never performed.
//
// The route does NOT collapse the 403 into the 404. That was tempting while a 403 could
// mean either, and it would now hide the one refusal a caller can act on.

// MemoryInspector is the near-real-time view of an agent's stored memory on the
// agent detail page. It polls the BFF's read-only inspect route on a fixed
// interval (pausing while the tab is hidden) and shows the
// execution log, vector chunks, and graph nodes/edges at the latest snapshot.
// Polling can be paused; each poll replaces the snapshot wholesale, so the live
// view always reflects one consistent read of the newest page.
//
// Beyond that first page each listing is walkable to exhaustion via "Load more".
// Loading more switches the card into a pinned historical read: it stops polling
// and pins `asOf` to the snapshot the walk started from, because a live poll
// would replace the accumulated pages and an unpinned walk would let a
// concurrent commit shift rows between pages. "Back to live" abandons the walk
// and resumes polling from the newest page.
export default function MemoryInspector({
  scopeId,
}: {
  // The SCOPE whose memory is being inspected, of either kind. Memory is held by a
  // scope and an agent workspace is one kind of scope, so this viewer is
  // scope-addressed and the agent detail page is one of its two callers.
  scopeId: string;
}) {
  const [data, setData] = useState<Inspection | null>(null);
  const [mode, setMode] = useState<Mode>("browse");
  const [tab, setTab] = useState<Tab>("log");
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(true);
  const [paused, setPaused] = useState(false);
  // pinnedAsOf is the read timestamp the current walk is pinned to, and null
  // whenever the card is showing a live (unpaged) snapshot.
  const [pinnedAsOf, setPinnedAsOf] = useState<string | null>(null);
  // Which listing has a "Load more" request in flight, for its button state.
  const [loadingMore, setLoadingMore] = useState<Listing | null>(null);
  // autoScroll (on by default) jumps the memory body back to the top whenever a
  // poll surfaces new entries, so the newest info stays in view hands-free.
  const [autoScroll, setAutoScroll] = useState(true);
  // fetching guards against overlapping polls if one request runs long.
  const fetching = useRef(false);
  const pollAbortRef = useRef<AbortController | null>(null);
  // The scrollable memory body; scrolled to top on new data when autoScroll is on.
  const bodyRef = useRef<HTMLDivElement>(null);
  // Signature of the newest entry per section; scroll only when it actually changes.
  const lastSig = useRef<string | null>(null);

  const poll = useCallback(async () => {
    if (fetching.current) return;
    fetching.current = true;
    const ctrl = new AbortController();
    pollAbortRef.current = ctrl;
    try {
      const res = await fetch(
        `/api/scopes/${encodeURIComponent(scopeId)}/memory`,
        { cache: "no-store", signal: ctrl.signal },
      );
      if (ctrl.signal.aborted) return;
      if (!res.ok) {
        const body = (await res.json().catch(() => ({}))) as {
          error?: string;
          retryAfter?: number;
        };
        if (res.status === 429) {
          setError(`Too many requests for your plan right now. Retrying in ${body.retryAfter || 1}s…`);
        } else if (res.status === 403) {
          setError("You don't have permission to inspect this agent's memory.");
        } else if (res.status === 404) {
          setError(
            "This memory is no longer readable. The scope may have been deleted, or your access to it may have been withdrawn.",
          );
        } else {
          setError("Couldn't load memory. Retrying…");
        }
        return;
      }
      const body = (await res.json()) as { memory: Inspection };
      if (ctrl.signal.aborted) return;
      // A live poll is one whole snapshot of the newest page, so it replaces any
      // accumulated pages and ends whatever walk was in progress.
      setData(body.memory);
      setPinnedAsOf(null);
      setError(null);
    } catch {
      if (!ctrl.signal.aborted) setError("Couldn't load memory. Retrying…");
    } finally {
      if (pollAbortRef.current === ctrl) {
        pollAbortRef.current = null;
        fetching.current = false;
      }
      if (!ctrl.signal.aborted) setLoading(false);
    }
  }, [scopeId]);

  // loadMore fetches one listing's next page and appends it. The first call
  // pins the walk (which also stops polling); an empty token means the listing
  // is already exhausted and there is nothing to fetch.
  const loadMore = useCallback(
    async (listing: Listing) => {
      if (!data || fetching.current) return;
      const token = tokenFor(data, listing);
      if (!token) return;
      const asOf = pinnedAsOf ?? data.readTimestamp;
      fetching.current = true;
      setLoadingMore(listing);
      try {
        const q = pageQuery(listing, token, asOf);
        const res = await fetch(
          `/api/scopes/${encodeURIComponent(scopeId)}/memory?${q}`,
          { cache: "no-store" },
        );
        if (!res.ok) {
          if (res.status === 400) {
            // The cursor or the pinned snapshot was rejected (an `asOf` older
            // than the backend's retention window does this on a slow walk).
            // Continuing from it would be a guess, so end the walk, but stay
            // paused rather than resuming, or the next poll would replace both
            // the loaded pages and this message before it could be read.
            setPinnedAsOf(null);
            setError(
              "This paged view expired. The pages below are no longer current; resume live updates to start again from the newest entries.",
            );
          } else if (res.status === 429) {
            const b = (await res.json().catch(() => ({}))) as { retryAfter?: number };
            setError(`Too many requests for your plan right now. Try again in ${b.retryAfter || 1}s.`);
          } else if (res.status === 403) {
            setError("You don't have permission to inspect this agent's memory.");
          } else if (res.status === 404) {
            setError(
              "This memory is no longer readable. The scope may have been deleted, or your access to it may have been withdrawn.",
            );
          } else {
            setError("Couldn't load more entries.");
          }
          return;
        }
        const body = (await res.json()) as { memory: Inspection };
        setPinnedAsOf(asOf);
        setPaused(true);
        setData((prev) => (prev ? mergePage(prev, listing, body.memory) : prev));
        setError(null);
      } catch {
        setError("Couldn't load more entries.");
      } finally {
        fetching.current = false;
        setLoadingMore(null);
      }
    },
    [scopeId, data, pinnedAsOf],
  );

  // backToLive abandons the walk and resumes polling, which repopulates the card
  // from the newest page on the next tick (immediately, since resuming polls).
  const backToLive = useCallback(() => {
    setPinnedAsOf(null);
    setPaused(false);
    setError(null);
  }, []);

  // Poll on an interval, skipping while paused or the tab is hidden. Also fires
  // an immediate poll on mount and whenever polling resumes, so the view never
  // waits a full interval to show fresh data.
  // The narrowed mode does not poll: it shows one read the caller asked for, and a
  // 5-second poll would either replace it with a listing or silently re-run a query
  // that costs a vector scan.
  useEffect(() => {
    if (paused || mode === "narrow") return;
    poll();
    const timer = setInterval(() => {
      if (document.visibilityState === "visible") poll();
    }, POLL_MS);
    return () => {
      clearInterval(timer);
      if (pollAbortRef.current) {
        pollAbortRef.current.abort();
        pollAbortRef.current = null;
        fetching.current = false;
      }
    };
  }, [poll, paused, mode]);

  // When a poll surfaces new entries and autoScroll is on, snap the body back to
  // the top (where the newest items render). We key off a signature of each
  // section's newest entry so we don't yank the scroll on unchanged polls, and
  // we skip the very first snapshot so mounting doesn't force a scroll.
  useEffect(() => {
    if (!data) return;
    const sig = [
      data.log.length,
      data.log[0]?.stepId,
      data.vectors.length,
      data.vectors[0]?.chunkId,
      data.graphNodes.length,
      data.graphNodes[0]?.nodeId,
      data.graphEdges.length,
      data.graphEdges[0]?.edgeId,
    ].join("|");
    const changed = lastSig.current !== null && sig !== lastSig.current;
    lastSig.current = sig;
    // Never snap during a walk: the rows that just arrived are older entries
    // appended at the bottom, and jumping to the top would fight the reader.
    if (changed && autoScroll && !pinnedAsOf) {
      bodyRef.current?.scrollTo({ top: 0, behavior: "smooth" });
    }
  }, [data, autoScroll, pinnedAsOf]);

  const counts = {
    log: data?.log.length ?? 0,
    vectors: data?.vectors.length ?? 0,
    graph: (data?.graphNodes.length ?? 0) + (data?.graphEdges.length ?? 0),
  };
  // A "+" marks a tab whose sections aren't fully loaded, so a count reads as
  // "at least this many" rather than as the total held.
  const more = {
    log: Boolean(data?.nextLogToken),
    vectors: Boolean(data?.nextChunkToken),
    graph: Boolean(data?.nextNodeToken) || Boolean(data?.nextEdgeToken),
  };

  const narrowing = mode === "narrow";

  return (
    <section className="card mem-inspect">
      <div className="mem-head">
        <div className="mem-title">
          <h2>Memory</h2>
          {narrowing ? (
            <Tooltip content="One narrowed read; not polled">
              <span className="mem-live is-pinned">
                <span className="mem-dot" aria-hidden="true" />
                Narrowed
              </span>
            </Tooltip>
          ) : (
            <Tooltip
              content={
                pinnedAsOf
                  ? `Paged view pinned at ${fmtDateLocal(pinnedAsOf)}; live updates off`
                  : paused
                    ? "Live updates paused"
                    : "Live, updating every 5s"
              }
            >
              <span
                className={`mem-live ${
                  pinnedAsOf ? "is-pinned" : paused ? "is-paused" : "is-live"
                }`}
              >
                <span className="mem-dot" aria-hidden="true" />
                {pinnedAsOf ? "Paged" : paused ? "Paused" : "Live"}
              </span>
            </Tooltip>
          )}
          {data?.readTimestamp && !loading && !narrowing && (
            <span className="muted mem-updated">
              {pinnedAsOf ? "pinned at " : "updated "}
              {fmtDateLocal(pinnedAsOf ?? data.readTimestamp)}
            </span>
          )}
        </div>
        {!narrowing && (
          <div className="mem-actions">
            <Tooltip
              content={
                pinnedAsOf
                  ? "Auto-scroll is off while paging back through memory"
                  : autoScroll
                    ? "Auto-scroll to newest is on"
                    : "Auto-scroll to newest is off"
              }
            >
              <span className="tooltip-trigger-wrap" tabIndex={pinnedAsOf ? 0 : undefined}>
                <button
                  className={`btn small ${autoScroll ? "is-on" : ""}`}
                  type="button"
                  aria-pressed={autoScroll}
                  onClick={() => setAutoScroll((a) => !a)}
                  disabled={Boolean(pinnedAsOf)}
                >
                  Auto-scroll: {autoScroll ? "On" : "Off"}
                </button>
              </span>
            </Tooltip>
            {pinnedAsOf ? (
              <Tooltip content="Discard the loaded pages and resume live updates">
                <button className="btn small" type="button" onClick={backToLive}>
                  Back to live
                </button>
              </Tooltip>
            ) : (
              <>
                <button
                  className="btn small with-icon"
                  type="button"
                  onClick={() => setPaused((p) => !p)}
                >
                  <PlayPauseIcon paused={paused} />
                  {paused ? "Resume" : "Pause"}
                </button>
                <Tooltip content="Refresh now">
                  <span className="tooltip-trigger-wrap" tabIndex={paused ? 0 : undefined}>
                    <button
                      className="btn small with-icon"
                      type="button"
                      onClick={() => poll()}
                      disabled={paused}
                    >
                      <RefreshIcon />
                      Refresh
                    </button>
                  </span>
                </Tooltip>
              </>
            )}
          </div>
        )}
      </div>

      {/* The mode switch. Two OPERATIONS, so two modes, rather than a filter box on
          the listing: see the Mode type for why a filter attached to the listing
          would leave the pager and the "everything is shown" line meaning nothing. */}
      <Tabs.Root value={mode} onValueChange={(next) => setMode(next as Mode)}>
        <Tabs.List className="mem-modes" aria-label="How to read this memory">
          {(
            [
              ["browse", "Browse"],
              ["narrow", "Narrow by tag"],
            ] as [Mode, string][]
          ).map(([key, label]) => (
            <Tabs.Tab
              key={key}
              value={key}
              className={`btn small ${mode === key ? "is-on" : ""}`}
            >
              {label}
            </Tabs.Tab>
          ))}
        </Tabs.List>

        <Tabs.Panel value="narrow">
          <NarrowView scopeId={scopeId} />
        </Tabs.Panel>

        <Tabs.Panel value="browse">
          <Tabs.Root value={tab} onValueChange={(next) => setTab(next as Tab)}>
            <Tabs.List className="mem-tabs" aria-label="Memory sections">
              {(
                [
                  ["log", "Execution log"],
                  ["vectors", "Vectors"],
                  ["graph", "Graph"],
                ] as [Tab, string][]
              ).map(([key, label]) => (
                <Tabs.Tab
                  key={key}
                  value={key}
                  className={`mem-tab ${tab === key ? "is-active" : ""}`}
                >
                  {label}
                  <span className="mem-count">
                    {counts[key]}
                    {more[key] ? "+" : ""}
                  </span>
                </Tabs.Tab>
              ))}
              <Tabs.Indicator className="mem-tab-indicator" />
            </Tabs.List>

            <p className="muted mem-note">
              {pinnedAsOf ? (
                <>
                  Newest entries appear first. Paging back through memory as it stood
                  at {fmtDateLocal(pinnedAsOf)}; live updates are off until you go back
                  to live.
                </>
              ) : (
                <>
                  Newest entries appear first. The view refreshes every 5 seconds and
                  shows the most recent 100 per section. A “+” on a tab means more is
                  stored, loadable from the bottom of the list.
                </>
              )}
            </p>

            {error && (
              <div className="auth-error" role="alert" style={{ margin: "12px 0 0" }}>
                {error}
              </div>
            )}

            {/* NO CLIENT-SIDE FILTER OVER THESE ROWS, and it is rejected rather than
                merely absent.
                A filter box here would be a POST-filter: the rows below are the page
                the platform chose, and narrowing them in the browser inverts the
                platform's own ordering guarantee. The most recent page of a busy log
                may contain none of the matching steps, so a post-filter shows "no
                results" exactly when another session has been busier — which is the
                failure the platform's narrow-before-select rule exists to prevent. It
                is the cheap thing to reach for, it demos perfectly on a small
                workspace, and it fails silently on a large one.
                Narrowing is the other mode, which asks the platform. If a
                filter-the-visible-rows convenience is ever wanted, it must say it
                filters THIS PAGE and must not sit anywhere a reader could take it for
                narrowing the scope. Prefer not having it. */}
            {paused && !data ? (
              <p className="muted mem-empty">Paused before memory loaded. Resume to load entries.</p>
            ) : loading && !data ? (
              <p className="muted mem-empty">Loading memory…</p>
            ) : (
              <div className="mem-body" ref={bodyRef}>
                <Tabs.Panel value="log">
                  <LogView
                    steps={data?.log ?? []}
                    hasMore={more.log}
                    loading={loadingMore === "log"}
                    onLoadMore={() => loadMore("log")}
                  />
                </Tabs.Panel>
                <Tabs.Panel value="vectors">
                  <VectorView
                    chunks={data?.vectors ?? []}
                    hasMore={more.vectors}
                    loading={loadingMore === "vectors"}
                    onLoadMore={() => loadMore("vectors")}
                  />
                </Tabs.Panel>
                <Tabs.Panel value="graph">
                  <GraphView
                    nodes={data?.graphNodes ?? []}
                    edges={data?.graphEdges ?? []}
                    hasMoreNodes={Boolean(data?.nextNodeToken)}
                    hasMoreEdges={Boolean(data?.nextEdgeToken)}
                    loadingNodes={loadingMore === "nodes"}
                    loadingEdges={loadingMore === "edges"}
                    onLoadMoreNodes={() => loadMore("nodes")}
                    onLoadMoreEdges={() => loadMore("edges")}
                  />
                </Tabs.Panel>
              </div>
            )}
          </Tabs.Root>
        </Tabs.Panel>
      </Tabs.Root>
    </section>
  );
}

// PlayPauseIcon is the glyph on the polling toggle. It shows what the click will
// do, not what the view is doing — the play triangle sits next to "Resume" — so it
// never contradicts the label beside it. Same inline 24-unit `currentColor` stroke
// as the console's other button glyphs, and aria-hidden because that label is
// already the accessible name.
function PlayPauseIcon({ paused }: { paused: boolean }) {
  return (
    <svg
      className="btn-icon"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.75"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      {paused ? (
        <path d="M7 4.5v15l13-7.5z" />
      ) : (
        <>
          <path d="M9 4v16" />
          <path d="M15 4v16" />
        </>
      )}
    </svg>
  );
}

// LoadMore is the footer under a listing. It renders only while that listing has
// a continuation token; an exhausted listing shows the "everything" line instead,
// so the reader can tell a complete read-out from a truncated one.
function LoadMore({
  hasMore,
  loading,
  onLoadMore,
  exhaustedLabel,
}: {
  hasMore: boolean;
  loading: boolean;
  onLoadMore: () => void;
  exhaustedLabel: string;
}) {
  if (!hasMore)
    return <p className="muted mem-exhausted">{exhaustedLabel}</p>;
  return (
    <div className="mem-more">
      <button
        className="btn small"
        type="button"
        onClick={onLoadMore}
        disabled={loading}
      >
        {loading ? "Loading…" : "Load more"}
      </button>
    </div>
  );
}

function LogView({
  steps,
  hasMore,
  loading,
  onLoadMore,
}: {
  steps: LogStep[];
  hasMore: boolean;
  loading: boolean;
  onLoadMore: () => void;
}) {
  return (
    <>
      {steps.length === 0 ? (
        <p className="muted mem-empty">No execution-log steps recorded yet.</p>
      ) : (
        <ol className="mem-log">
          {steps.map((s) => (
            <LogStepRow key={s.stepId} step={s} />
          ))}
        </ol>
      )}
      {steps.length > 0 && (
        <LoadMore
          hasMore={hasMore}
          loading={loading}
          onLoadMore={onLoadMore}
          exhaustedLabel="End of the execution log. Every recorded step is shown."
        />
      )}
    </>
  );
}

// LogStepRow is one execution-log step. Shared by the listing and the narrowed read,
// so a step looks the same however it was reached: the two operations differ in WHICH
// steps come back, not in what a step is. The thought is rendered as markdown, with
// its headings below the inspector's own; tool input and output are machine payloads
// and stay verbatim.
function LogStepRow({ step: s }: { step: LogStep }) {
  return (
    <li className="mem-log-step">
      <div className="mem-log-meta">
        <code className="mem-id">{s.stepId}</code>
        {s.toolUsed && <span className="mem-tool">{s.toolUsed}</span>}
        <span className="muted mem-time">{fmtDateLocal(s.timestamp)}</span>
      </div>
      {s.thoughtProcess && (
        <div className="mem-thought">
          <Markdown source={s.thoughtProcess} headingLevel={4} />
        </div>
      )}
      {s.toolInput && (
        <Field label="Input">
          <pre className="mem-pre">{s.toolInput}</pre>
        </Field>
      )}
      {s.toolOutput && (
        <Field label="Output">
          <pre className="mem-pre">{s.toolOutput}</pre>
        </Field>
      )}
      <TagList tags={s.metadata} />
    </li>
  );
}

function VectorView({
  chunks,
  hasMore,
  loading,
  onLoadMore,
}: {
  chunks: VectorChunk[];
  hasMore: boolean;
  loading: boolean;
  onLoadMore: () => void;
}) {
  return (
    <>
      {chunks.length === 0 ? (
        <p className="muted mem-empty">No vector chunks stored yet.</p>
      ) : (
        <ul className="mem-list">
          {chunks.map((c) => (
            <li key={c.chunkId} className="mem-item">
              <div className="mem-item-head">
                <code className="mem-id">{c.chunkId}</code>
                <span className="muted mem-time">{fmtDateLocal(c.updatedAt)}</span>
              </div>
              <p className="mem-content">{c.rawContent}</p>
              <TagList tags={c.metadata} />
            </li>
          ))}
        </ul>
      )}
      {chunks.length > 0 && (
        <LoadMore
          hasMore={hasMore}
          loading={loading}
          onLoadMore={onLoadMore}
          exhaustedLabel="End of the vector chunks. Every stored chunk is shown."
        />
      )}
    </>
  );
}

function GraphView({
  nodes,
  edges,
  hasMoreNodes,
  hasMoreEdges,
  loadingNodes,
  loadingEdges,
  onLoadMoreNodes,
  onLoadMoreEdges,
}: {
  nodes: GraphNode[];
  edges: GraphEdge[];
  hasMoreNodes: boolean;
  hasMoreEdges: boolean;
  loadingNodes: boolean;
  loadingEdges: boolean;
  onLoadMoreNodes: () => void;
  onLoadMoreEdges: () => void;
}) {
  // The diagram is the default: a node-link picture is what the graph actually
  // is. The lists stay one click away because they carry what the picture can't:
  // full property JSON on every row, the two paging cursors, and a read-out
  // that works without a pointer.
  const [mode, setMode] = useState<"diagram" | "lists">("diagram");

  if (nodes.length === 0 && edges.length === 0)
    return <p className="muted mem-empty">No graph nodes or edges stored yet.</p>;

  return (
    <Tabs.Root value={mode} onValueChange={(next) => setMode(next as "diagram" | "lists")}>
      <Tabs.List className="mem-viewtoggle" aria-label="Graph view">
        {(
          [
            ["diagram", "Diagram"],
            ["lists", "Lists"],
          ] as ["diagram" | "lists", string][]
        ).map(([key, label]) => (
          <Tabs.Tab
            key={key}
            value={key}
            className={`btn small ${mode === key ? "is-on" : ""}`}
          >
            {label}
          </Tabs.Tab>
        ))}
      </Tabs.List>
      <Tabs.Panel value="diagram">
        <GraphCanvas
          nodes={nodes}
          edges={edges}
          hasMoreNodes={hasMoreNodes}
          hasMoreEdges={hasMoreEdges}
        />
      </Tabs.Panel>
      <Tabs.Panel value="lists">
        <GraphLists
          nodes={nodes}
          edges={edges}
          hasMoreNodes={hasMoreNodes}
          hasMoreEdges={hasMoreEdges}
          loadingNodes={loadingNodes}
          loadingEdges={loadingEdges}
          onLoadMoreNodes={onLoadMoreNodes}
          onLoadMoreEdges={onLoadMoreEdges}
        />
      </Tabs.Panel>
    </Tabs.Root>
  );
}

// GraphLists is the textual read-out of the graph: every node and edge as a row,
// with the per-listing "Load more" controls.
function GraphLists({
  nodes,
  edges,
  hasMoreNodes,
  hasMoreEdges,
  loadingNodes,
  loadingEdges,
  onLoadMoreNodes,
  onLoadMoreEdges,
}: {
  nodes: GraphNode[];
  edges: GraphEdge[];
  hasMoreNodes: boolean;
  hasMoreEdges: boolean;
  loadingNodes: boolean;
  loadingEdges: boolean;
  onLoadMoreNodes: () => void;
  onLoadMoreEdges: () => void;
}) {
  return (
    <div className="mem-graph">
      <div className="mem-graph-col">
        <h3 className="mem-subhead">
          Nodes{" "}
          <span className="mem-count">
            {nodes.length}
            {hasMoreNodes ? "+" : ""}
          </span>
        </h3>
        {nodes.length === 0 ? (
          <p className="muted mem-empty">No nodes.</p>
        ) : (
          <>
            <ul className="mem-list">
              {nodes.map((n) => (
                <li key={n.nodeId} className="mem-item">
                  <div className="mem-item-head">
                    <code className="mem-id">{n.nodeId}</code>
                    {n.label && <span className="mem-tool">{n.label}</span>}
                    {/* The entity CLASS, and it is NOT the label beside it: the
                        label is the entity's NAME ("Acme Corp"), the class is what
                        kind of thing it is ("Organization"). Shown even when unset,
                        because a column that appears only when some node happens to
                        be classified makes two views of the same page incomparable,
                        and unlike the CLI there is no --fields here to reach a
                        hidden one. Unclassified is also the honest common state:
                        anything formed before a vocabulary existed reads that way. */}
                    <span className={n.nodeType ? "mem-class" : "mem-class muted"}>
                      {n.nodeType || "unclassified"}
                    </span>
                    <span className="muted mem-time">
                      {fmtDateLocal(n.updatedAt)}
                    </span>
                  </div>
                  <GraphRowFields properties={n.properties} tags={n.metadata} />
                </li>
              ))}
            </ul>
            <LoadMore
              hasMore={hasMoreNodes}
              loading={loadingNodes}
              onLoadMore={onLoadMoreNodes}
              exhaustedLabel="Every stored node is shown."
            />
          </>
        )}
      </div>
      <div className="mem-graph-col">
        <h3 className="mem-subhead">
          Edges{" "}
          <span className="mem-count">
            {edges.length}
            {hasMoreEdges ? "+" : ""}
          </span>
        </h3>
        {edges.length === 0 ? (
          <p className="muted mem-empty">No edges.</p>
        ) : (
          <>
            <ul className="mem-list">
              {edges.map((e) => (
                <li key={e.edgeId} className="mem-item">
                  <div className="mem-item-head">
                    <code className="mem-id">{e.edgeId}</code>
                    {e.relationshipType && (
                      <span className="mem-tool">{e.relationshipType}</span>
                    )}
                  </div>
                  <p className="mem-edge">
                    <code>{e.sourceNodeId}</code>
                    <span className="mem-arrow" aria-hidden="true">
                      →
                    </span>
                    <code>{e.targetNodeId}</code>
                  </p>
                  <GraphRowFields properties={e.properties} tags={e.metadata} />
                </li>
              ))}
            </ul>
            <LoadMore
              hasMore={hasMoreEdges}
              loading={loadingEdges}
              onLoadMore={onLoadMoreEdges}
              exhaustedLabel="Every stored edge is shown."
            />
          </>
        )}
      </div>
    </div>
  );
}

function Field({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="mem-field">
      <span className="mem-field-label">{label}</span>
      {children}
    </div>
  );
}

// GraphRowFields renders the two halves of a graph row, and owns the rule that they
// are labelled together or not at all.
//
// Keeping it in one component rather than at the call sites is the point: a row that
// labelled one half and not the other would be worse than either consistent choice,
// and with two call sites (nodes and edges) that is a drift waiting to happen.
function GraphRowFields({
  properties,
  tags,
}: {
  properties: Record<string, unknown>;
  tags: Tags;
}) {
  return (
    <>
      <Props properties={properties} labelled={showPropsLabel(tags)} />
      <TagList tags={tags} />
    </>
  );
}

// Props renders a graph row's free-form payload.
//
// `labelled` is what stops this from changing an untagged scope's view. The label
// exists to disambiguate the payload from the tags beside it, so it appears where
// there ARE tags beside it and not otherwise: a row with properties and no tags
// renders exactly the bare JSON block it rendered before tags were shown at all. See
// lib/memory's showPropsLabel for the two requirements that rule reconciles.
//
// Where the label does appear, it removes the actively misleading state this change
// exists for: a row that showed `properties` and nothing else taught a reader that the
// payload is what tags are and what a query narrows on. It is neither.
function Props({
  properties,
  labelled,
}: {
  properties: Record<string, unknown>;
  labelled: boolean;
}) {
  const keys = Object.keys(properties ?? {});
  if (keys.length === 0) return null;
  const block = <pre className="mem-pre">{JSON.stringify(properties, null, 2)}</pre>;
  if (!labelled) return block;
  return <Field label={PROPS_LABEL}>{block}</Field>;
}

// TagList renders an item's tags: the same compact key/value list on every kind, so
// one glance reads the same way on a chunk, a node, an edge and a step.
//
// On a graph row it sits BESIDE the payload with its own label rather than merged
// into it. The payload and the index of an item are two different things and only one
// of them can be queried on; showing them as one property bag would erase exactly the
// distinction a caller needs.
//
// An item with NO tags renders nothing at all — no label, no empty list — so a scope
// that tags nothing looks exactly as it did before tags were shown.
function TagList({ tags }: { tags: Tags }) {
  const entries = tagEntries(tags);
  if (entries.length === 0) return null;
  return (
    <Field label={TAGS_LABEL}>
      <ul className="mem-tags">
        {entries.map(([k, v]) => (
          <li key={k} className="mem-tag">
            <span className="mem-tag-k">{k}</span>
            <span className="mem-tag-v">{v}</span>
          </li>
        ))}
      </ul>
    </Field>
  );
}

// NarrowView is the narrowed read: ask the PLATFORM for the items carrying a tag,
// rather than filtering rows already fetched.
//
// What it must not grow, and why, in one place:
//
//   - NO PAGER. The platform does not page a query; it returns one bounded slice.
//     A pager that cannot deliver is worse than none, so the honest rendering of
//     "there may be more" is the maximum control, not a next-page button.
//   - NO "TRUNCATED" MARK on a short result. Fewer matches is the caller's own
//     narrowing and is reproducible from the filters they sent.
//   - NO GRAPH SECTION. The platform narrows graph elements inside a traversal and
//     this console has no traversal view, so the control is absent rather than
//     present and inert. A note says so, because a reader would otherwise hunt for
//     it; a note is not a control.
function NarrowView({ scopeId }: { scopeId: string }) {
  const nextFilterId = useRef(1);
  const [filters, setFilters] = useState<(FilterRow & { id: number })[]>([
    { id: 0, key: "", operator: "OPERATOR_EQUALS", value: "" },
  ]);
  const [text, setText] = useState("");
  const [semLimit, setSemLimit] = useState(10);
  const [wantLog, setWantLog] = useState(true);
  const [logLimit, setLogLimit] = useState(20);
  const [result, setResult] = useState<NarrowResult | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // What the displayed result was actually asked for, captured at request time. The
  // form stays editable afterwards, so reading the live state to describe a result
  // already on screen would misreport it.
  const [asked, setAsked] = useState<{ semantic: boolean; log: boolean } | null>(null);

  const wantSemantic = text.trim().length > 0;
  const runnable = wantSemantic || wantLog;

  async function run(e: React.FormEvent) {
    e.preventDefault();
    if (!runnable || busy) return;

    // A row with neither a key nor a value is an empty editor row, not a filter, and
    // is dropped. A row with one of the two is a mistake worth naming: silently
    // dropping it would run a WIDER query than the caller wrote.
    const used = filters.filter((f) => f.key.trim() || f.value);
    for (const f of used) {
      const bad = validateKey(f.key.trim());
      if (bad) {
        setError(bad);
        return;
      }
    }
    if (used.length > MAX_FILTERS) {
      setError(`At most ${MAX_FILTERS} filters per section.`);
      return;
    }
    const wire = used.map((f) => ({
      key: f.key.trim(),
      operator: f.operator,
      value: f.value,
    }));

    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/scopes/${encodeURIComponent(scopeId)}/memory/query`,
        {
          method: "POST",
          headers: { "content-type": "application/json" },
          cache: "no-store",
          body: JSON.stringify({
            semantic: wantSemantic
              ? { queryText: text, limit: semLimit, filters: wire }
              : undefined,
            log: wantLog ? { limit: logLimit, metadata: wire } : undefined,
          }),
        },
      );
      if (!res.ok) {
        const body = (await res.json().catch(() => ({}))) as { message?: string; retryAfter?: number };
        // Each status keeps its own meaning: an unimplemented operator is a real
        // answer the caller can act on, not a transient failure that will clear.
        setError(queryFailure(res.status, body.message ?? "", body.retryAfter ?? 0));
        setResult(null);
        return;
      }
      const body = (await res.json()) as { result: NarrowResult };
      setResult(body.result);
      setAsked({ semantic: wantSemantic, log: wantLog });
    } catch {
      setError("Couldn't reach the platform for that query.");
    } finally {
      setBusy(false);
    }
  }

  function update(id: number, patch: Partial<FilterRow>) {
    setFilters((prev) => prev.map((f) => (f.id === id ? { ...f, ...patch } : f)));
  }

  return (
    <div className="mem-narrow">
      <p className="muted mem-note">{NARROWING_RULE}</p>

      <form onSubmit={run} className="ds-query">
        <div className="ds-filters">
          <span className="field-label">Tag filters</span>
          {filters.map((f) => (
            <div className="ds-query-row" key={f.id}>
              <input
                className="input"
                value={f.key}
                onChange={(e) => update(f.id, { key: e.target.value })}
                placeholder="key (e.g. session)"
                autoComplete="off"
                style={{ flex: 1 }}
              />
              <Select
                aria-label="Filter operator"
                value={f.operator}
                onChange={(v) => update(f.id, { operator: v })}
                options={OPERATORS}
                style={{ width: 90 }}
              />
              <input
                className="input"
                value={f.value}
                onChange={(e) => update(f.id, { value: e.target.value })}
                placeholder="value (e.g. s-991)"
                autoComplete="off"
                style={{ flex: 1 }}
              />
              <button
                className="btn small"
                type="button"
                onClick={() => setFilters((prev) => prev.filter((row) => row.id !== f.id))}
              >
                Remove
              </button>
            </div>
          ))}
          {filters.length < MAX_FILTERS && (
            <button
              className="btn small"
              type="button"
              onClick={() => {
                const id = nextFilterId.current++;
                setFilters((prev) => [
                  ...prev,
                  { id, key: "", operator: "OPERATOR_EQUALS", value: "" },
                ]);
              }}
            >
              Add a filter
            </button>
          )}
        </div>

        <p className="muted mem-note">
          Filters combine with AND; there is no OR and no negation, so a bounded range
          is two filters on the same key. {LEXICOGRAPHIC_NOTE} {MISSING_KEY_NOTE}{" "}
          Filters apply to both sections below.
        </p>

        <div className="ds-query-row">
          <label className="field" style={{ flex: 1 }}>
            <span className="field-label">Semantic search text</span>
            <input
              className="input"
              value={text}
              onChange={(e) => setText(e.target.value)}
              placeholder="what to match against, e.g. what did alice ship?"
              autoComplete="off"
            />
          </label>
          <label className="field" style={{ width: 120 }}>
            <span className="field-label">Max chunks</span>
            <Select
              aria-label="Max chunks"
              value={String(semLimit)}
              onChange={(v) => setSemLimit(Number(v))}
              options={LIMITS.map((n) => ({ value: String(n), label: String(n) }))}
            />
          </label>
        </div>
        <p className="muted mem-note">
          Leave the search text empty to skip semantic search. Query text is embedded
          by the platform.
        </p>

        <div className="ds-query-row">
          <label className="field" style={{ flex: 1 }}>
            <span className="field-label">Execution log</span>
            <button
              className={`btn small ${wantLog ? "is-on" : ""}`}
              type="button"
              aria-pressed={wantLog}
              onClick={() => setWantLog((w) => !w)}
            >
              {wantLog ? "Included" : "Not included"}
            </button>
          </label>
          <label className="field" style={{ width: 120 }}>
            <span className="field-label">Max steps</span>
            <Select
              aria-label="Max steps"
              value={String(logLimit)}
              onChange={(v) => setLogLimit(Number(v))}
              disabled={!wantLog}
              options={LIMITS.map((n) => ({ value: String(n), label: String(n) }))}
            />
          </label>
        </div>

        {error && (
          <div className="auth-error" role="alert" style={{ margin: "0 0 12px" }}>
            {error}
          </div>
        )}

        <button className="btn" type="submit" disabled={busy || !runnable}>
          {busy ? "Reading" : "Read"}
        </button>
        {!runnable && (
          <p className="muted mem-note">
            Nothing to read: enter search text, include the execution log, or both.
          </p>
        )}
        <p className="muted mem-note">{NO_PAGING_NOTE}</p>
        <p className="muted mem-note">{GRAPH_ABSENCE}</p>
      </form>

      {result && (
        <div className="mem-body">
          <p className="muted mem-note">
            Read at {fmtDateLocal(result.readTimestamp)}. {SMALL_RESULT_NOTE}
          </p>
          {asked?.semantic && (
            <>
              <h3 className="mem-subhead">
                Semantic matches{" "}
                <span className="mem-count">{result.semantic.length}</span>
              </h3>
              {result.semantic.length === 0 ? (
                <p className="muted mem-empty">
                  No chunks matched these filters.
                </p>
              ) : (
                <ul className="mem-list">
                  {result.semantic.map((m) => (
                    <li key={m.chunkId} className="mem-item">
                      <div className="mem-item-head">
                        <code className="mem-id">{m.chunkId}</code>
                        <Tooltip content="Cosine distance; smaller is closer">
                          <span className="mem-tool">
                            {m.distance.toFixed(4)}
                          </span>
                        </Tooltip>
                      </div>
                      <p className="mem-content">{m.rawContent}</p>
                      <TagList tags={m.metadata} />
                    </li>
                  ))}
                </ul>
              )}
            </>
          )}
          {asked?.log && (
            <>
              <h3 className="mem-subhead">
                Execution-log steps{" "}
                <span className="mem-count">{result.log.length}</span>
              </h3>
              {result.log.length === 0 ? (
                <p className="muted mem-empty">
                  No steps matched these filters.
                </p>
              ) : (
                <ol className="mem-log">
                  {result.log.map((s) => (
                    <LogStepRow key={s.stepId} step={s} />
                  ))}
                </ol>
              )}
            </>
          )}
        </div>
      )}
    </div>
  );
}
