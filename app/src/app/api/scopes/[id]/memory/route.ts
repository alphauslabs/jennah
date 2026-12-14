import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// GET /api/scopes/{id}/memory
// Read-only inspection of a memory SCOPE's stored memory (execution log, vector
// chunks, graph nodes/edges) at one read snapshot. Addressed by scope, so one route
// serves an agent workspace and a subject scope alike: the platform serves this
// operation under both `/v1/agents/{id}/...` and `/v1/scopes/{id}/...`, which are
// one operation reached two ways, and the scope-addressed spelling is the only one
// that reads a subject scope. The browser polls this BFF
// route for the near-real-time inspector (never the jennah backend directly);
// the access token stays server-side. Per-section limits and an optional log
// `since` recency bound come in as query params.
//
// Each listing pages independently: pass the prior response's `nextChunkToken` /
// `nextNodeToken` / `nextEdgeToken` / `nextLogToken` back as the matching
// `*Token` query param to fetch the next page. An empty next token means that
// listing is exhausted. Tokens are opaque backend cursors: this route forwards
// them verbatim and never inspects or builds one, so a rejected token surfaces
// as 400 rather than a silent restart at page 1.
//
// `sections` narrows which sections are read (default: all three), so paging one
// listing doesn't re-read the others. `asOf` pins every section to one
// historical instant, which is what keeps a multi-page walk consistent.
//
// Never cached: each poll must observe the latest snapshot.
export const dynamic = "force-dynamic";

// clampLimit parses a query-param integer into a sane per-section bound. Invalid
// or missing values fall back to the supplied default; the backend applies its
// own server max on top of whatever we send.
function clampLimit(raw: string | null, fallback: number): number {
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return fallback;
  return Math.min(Math.floor(n), 500);
}

// parseSections reads the `sections` param (comma-separated) into the set of
// sections to request. Unknown names are dropped; nothing recognizable falls
// back to all three, matching the un-paged poll.
function parseSections(raw: string | null): backend.MemorySection[] | undefined {
  if (!raw) return undefined;
  const all: backend.MemorySection[] = ["vectors", "graph", "log"];
  const want = raw
    .split(",")
    .map((s) => s.trim())
    .filter((s): s is backend.MemorySection =>
      (all as string[]).includes(s),
    );
  return want.length > 0 ? want : undefined;
}

export async function GET(
  req: NextRequest,
  { params }: { params: Promise<{ id: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { id } = await params;
  const scopeId = decodeURIComponent(id).trim();
  if (!scopeId) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  const q = req.nextUrl.searchParams;
  const logSince = q.get("logSince")?.trim() || undefined;

  try {
    const memory = await backend.inspectMemory(token, scopeId, {
      logLimit: clampLimit(q.get("logLimit"), 100),
      vectorLimit: clampLimit(q.get("vectorLimit"), 100),
      graphNodeLimit: clampLimit(q.get("graphNodeLimit"), 100),
      graphEdgeLimit: clampLimit(q.get("graphEdgeLimit"), 100),
      logSince,
      vectorPageToken: q.get("vectorToken")?.trim() || undefined,
      graphNodePageToken: q.get("nodeToken")?.trim() || undefined,
      graphEdgePageToken: q.get("edgeToken")?.trim() || undefined,
      logPageToken: q.get("logToken")?.trim() || undefined,
      asOf: q.get("asOf")?.trim() || undefined,
      sections: parseSections(q.get("sections")),
    });
    return NextResponse.json({ memory });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // Inspection is limited only by the plan's per-second rate (add-free-tier),
      // never by the daily allowance, so a 429 here always carries a retry delay.
      if (e.status === 429) {
        return NextResponse.json({ error: "limited", retryAfter: e.retryAfterSeconds }, { status: 429 });
      }
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 404) {
        return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
      // A rejected page token (or an `as_of` outside the retention window) is a
      // 400 the client must handle by restarting the walk, not a transient
      // failure worth retrying with the same cursor.
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid_cursor" }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "inspect_failed" }, { status: 502 });
  }
}
