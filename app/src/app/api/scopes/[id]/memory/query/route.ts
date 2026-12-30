import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { parseFilters } from "@/lib/memory";

// POST /api/scopes/{id}/memory/query
// One narrowed read of a memory SCOPE's semantic and execution-log memory
// (MemoryService.QueryMemory), tag-filtered.
//
// ITS OWN ROUTE, not a mode of ../route.ts, and deliberately. That route's every
// parameter is a LISTING concern (per-section limits, four continuation tokens, an
// `as_of` pin for a multi-page walk) because it serves InspectMemory, which takes no
// predicate at all. This one serves a different RPC with different guarantees: a
// bounded, ranked or recency-bounded slice, and no paging. One handler taking both
// sets of parameters is how the two operations get conflated in the interface too,
// and the interface is where the conflation would mislead: a caller who narrowed a
// listing would reasonably expect to page through every match.
//
// READ-ONLY, and the shape enforces it: this route can only build a QueryMemory
// request. Nothing here can write memory.
//
// Filters pass through as DATA. The BFF holds the access token server-side and
// relays; the platform owns what a filter MEANS. What this route does check is the
// SHAPE of what arrived (a published operator, a key in the published charset, no
// more filters than a section takes), so the only thing that can reach the platform
// is a request in a form the platform defines.
//
// NO GRAPH SECTION. The platform narrows graph elements only inside a traversal, and
// the console lists graph rows rather than walking them, so there is no view here for
// a graph query to answer. Absent rather than present-and-refusing.
export const dynamic = "force-dynamic";

// MAX_LIMIT bounds one narrowed read. The platform clamps to its own per-section
// ceiling and serves short rather than refusing, so this is not an authorization
// bound; it is what keeps a browser rendering a sane number of rows.
const MAX_LIMIT = 200;

export async function POST(
  req: NextRequest,
  { params }: { params: Promise<{ id: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { id } = await params;
  const scopeId = id.trim();
  if (!scopeId) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  let body: Record<string, unknown>;
  try {
    body = (await req.json()) as Record<string, unknown>;
  } catch {
    return NextResponse.json({ error: "invalid_body" }, { status: 400 });
  }

  let opts: backend.MemoryQueryOptions;
  try {
    opts = parseQuery(body);
  } catch (e) {
    return NextResponse.json(
      { error: "rejected", message: e instanceof Error ? e.message : "Bad query." },
      { status: 400 },
    );
  }
  if (!opts.semantic && !opts.log) {
    return NextResponse.json({ error: "no_section" }, { status: 400 });
  }

  try {
    const result = await backend.queryMemory(token, scopeId, opts);
    return NextResponse.json({ result });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // Each refusal keeps its OWN status and, where the backend wrote one, its own
      // words. The temptation on this path is to collapse them into one failure, and
      // add-scope-console 7.6 is the standing reason not to: a BFF turning a 403 into
      // a 404 was only caught in the deployed app, and it hid the one refusal a
      // caller could act on.
      // A plan limit (add-free-tier): the backend's message names the limit and when
      // it resets, and a per-second refusal carries a retry delay.
      if (e.status === 429) {
        return NextResponse.json(
          { error: "limited", message: e.serverMessage, retryAfter: e.retryAfterSeconds },
          { status: 429 },
        );
      }
      if (e.status === 403 || e.status === 404) {
        return NextResponse.json(
          { error: e.status === 403 ? "forbidden" : "not_found" },
          { status: e.status },
        );
      }
      if (e.status === 400) {
        // A filter key outside the charset, more filters than the section takes, a
        // semantic section with nothing to be near. The backend's own message names
        // which, so it is forwarded rather than reworded.
        return NextResponse.json(
          { error: "rejected", message: e.serverMessage },
          { status: 400 },
        );
      }
      if (e.status === 501) {
        // UNIMPLEMENTED, which on this path is a real answer rather than an outage:
        // an operator this platform version does not implement (refused, never
        // quietly downgraded to equality), or server-side query embedding not being
        // configured for the region. Forwarded with its own status so the view can
        // say which, instead of reporting a transient failure that will never clear.
        return NextResponse.json(
          { error: "unimplemented", message: e.serverMessage },
          { status: 501 },
        );
      }
    }
    return NextResponse.json({ error: "query_failed" }, { status: 502 });
  }
}

// parseQuery validates the two sections. Throws with a caller-facing reason;
// a section the body omits stays omitted rather than being sent empty, because an
// empty section is a request the platform must refuse.
function parseQuery(body: Record<string, unknown>): backend.MemoryQueryOptions {
  const out: backend.MemoryQueryOptions = {};

  const sem = asObject(body.semantic);
  if (sem) {
    const queryText = typeof sem.queryText === "string" ? sem.queryText : "";
    if (!queryText.trim()) {
      // Refused HERE rather than forwarded, because the reason is structural and
      // the console can say it better: the semantic section ranks by nearness, and
      // nearness is to something. A browser has no embedding model, so query text is
      // the only anchor it can supply, and a filter on its own is not a search.
      throw new Error("A semantic read needs some text to match against.");
    }
    out.semantic = {
      queryText,
      limit: clampLimit(sem.limit),
      filters: parseFilters(sem.filters),
    };
  }

  const log = asObject(body.log);
  if (log) {
    // Filters alone are a complete log request: recency is an ordering the platform
    // already has, so there is nothing else this section needs.
    const since = String(log.since ?? "").trim();
    out.log = {
      limit: clampLimit(log.limit),
      // Forwarded as-is. The platform decides whether a timestamp it cannot parse is
      // an error, which is the right place for that judgement.
      since: since || undefined,
      filters: parseFilters(log.metadata),
    };
  }

  return out;
}

function asObject(raw: unknown): Record<string, unknown> | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  return raw as Record<string, unknown>;
}

function clampLimit(raw: unknown): number {
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return 20;
  return Math.min(Math.floor(n), MAX_LIMIT);
}
