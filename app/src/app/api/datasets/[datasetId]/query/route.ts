import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { isOperator, isValue } from "@/lib/datastore";

// POST /api/datasets/{dataset_id}/query
// Evaluates a read-only structured query against one dataset's tables and returns
// the rows. Requires datastore.data:read plus a dataset selector reaching the id.
//
// READ-ONLY on purpose, and the shape enforces it: this route can only build a
// QueryData request. CommitData is not reachable from the console at all, because a
// row write is transactional across tables and a browser form shows a caller fields
// rather than the operation that is atomic.
//
// The request the browser sends is already TYPED: each predicate carries a bound
// Value whose kind was resolved from the dataset's schema by the page that loaded
// it, never inferred from what the user typed. This route re-checks the SHAPE of
// what arrived (a published operator, a single-kind Value) rather than trusting it,
// so the only thing that can reach the platform is a request in a form the platform
// defines. It cannot re-check the TYPE against the column, which the platform does
// authoritatively from its own catalog: a value that does not match its column is
// refused there with INVALID_ARGUMENT, which this route forwards.
const MAX_PREDICATES = 16;

// MAX_LIMIT bounds one page of rows. The platform clamps to the tier's ceiling and
// serves short rather than refusing, so this is not an authorization bound; it is
// what keeps a table cell count sane in a browser.
const MAX_LIMIT = 200;

export async function POST(
  req: NextRequest,
  { params }: { params: Promise<{ datasetId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { datasetId } = await params;
  const id = datasetId.trim();
  if (!id) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  let body: Record<string, unknown>;
  try {
    body = (await req.json()) as Record<string, unknown>;
  } catch {
    return NextResponse.json({ error: "invalid_body" }, { status: 400 });
  }

  let relational: backend.RelationalQuery | undefined;
  let vector: backend.VectorQuery | undefined;
  try {
    relational = parseRelational(body.relational);
    vector = parseVector(body.vector);
  } catch (e) {
    return NextResponse.json(
      { error: "rejected", message: e instanceof Error ? e.message : "Bad query." },
      { status: 400 },
    );
  }
  if (!relational && !vector) {
    return NextResponse.json({ error: "no_section" }, { status: 400 });
  }

  // A pinned read timestamp keeps a paged walk stable (pages are independently
  // snapshotted otherwise). Forwarded as-is: the platform refuses one outside its
  // retention window, which is the right place for that judgement.
  const readTimestamp = String(body.readTimestamp ?? "").trim() || undefined;

  try {
    const result = await backend.queryRows(token, id, {
      relational,
      vector,
      readTimestamp,
    });
    return NextResponse.json(result);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // A plan limit (add-free-tier): data queries count against the same daily
      // allowance as memory queries. The backend's message names the limit and when
      // it resets; a per-second refusal carries a retry delay.
      if (e.status === 429) {
        return NextResponse.json(
          { error: "limited", message: e.serverMessage, retryAfter: e.retryAfterSeconds },
          { status: 429 },
        );
      }
      if (e.status === 404) {
        // The dataset, or a table or column the catalog does not hold. A logical
        // name absent from the catalog is a not-found rather than a fallthrough to
        // raw interpolation, so this is the normal answer for a stale schema.
        return NextResponse.json(
          { error: "not_found", message: e.serverMessage },
          { status: 404 },
        );
      }
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 400) {
        // Includes a rejected page token and a value whose type does not match its
        // column. The backend's own words are better than anything reconstructable
        // from the status, so they are forwarded.
        return NextResponse.json(
          { error: "rejected", message: e.serverMessage },
          { status: 400 },
        );
      }
    }
    return NextResponse.json({ error: "query_failed" }, { status: 502 });
  }
}

// parseRelational validates the relational section. Throws with a caller-facing
// reason; returns undefined when the section is absent.
function parseRelational(raw: unknown): backend.RelationalQuery | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const o = raw as Record<string, unknown>;
  const table = String(o.table ?? "").trim();
  if (!table) throw new Error("A relational query needs a table.");
  const q: backend.RelationalQuery = { table };
  const where = parsePredicates(o.where);
  if (where.length) q.where = where;
  if (Array.isArray(o.orderBy)) {
    q.orderBy = o.orderBy.slice(0, 4).map((t) => {
      const x = (t ?? {}) as Record<string, unknown>;
      const column = String(x.column ?? "").trim();
      if (!column) throw new Error("An ordering needs a column.");
      return { column, descending: x.descending === true };
    });
  }
  q.limit = clampLimit(o.limit);
  const pageToken = String(o.pageToken ?? "");
  // Forwarded verbatim, never re-encoded: the token is opaque and server-generated,
  // and one the server cannot interpret is REJECTED rather than silently restarting
  // the walk.
  if (pageToken) q.pageToken = pageToken;
  return q;
}

// parseVector validates the vector section. The console only ever sends query_text:
// a browser has no embedding model, and query_text is refused by the platform for a
// column that declares no source column, which is the same set the UI offers it for.
function parseVector(raw: unknown): backend.VectorQuery | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const o = raw as Record<string, unknown>;
  const table = String(o.table ?? "").trim();
  const column = String(o.column ?? "").trim();
  const queryText = String(o.queryText ?? "");
  if (!table || !column) throw new Error("A semantic search needs a table and a vector column.");
  if (!queryText.trim()) throw new Error("A semantic search needs some text to match against.");
  const v: backend.VectorQuery = { table, column, queryText };
  const where = parsePredicates(o.where);
  if (where.length) v.where = where;
  v.limit = clampLimit(o.limit);
  return v;
}

// parsePredicates checks every predicate against the published grammar: a known
// operator and a Value carrying exactly one declared kind. Anything else is refused
// here rather than forwarded to be interpreted.
function parsePredicates(raw: unknown): backend.WirePredicate[] {
  if (!Array.isArray(raw)) return [];
  if (raw.length > MAX_PREDICATES) {
    throw new Error(`At most ${MAX_PREDICATES} filters at a time.`);
  }
  return raw.map((p) => {
    const o = (p ?? {}) as Record<string, unknown>;
    const column = String(o.column ?? "").trim();
    if (!column) throw new Error("A filter needs a column.");
    const operator = String(o.operator ?? "");
    if (!isOperator(operator)) {
      // The set is the platform's, in full and with nothing added. An unknown
      // operator is a console bug or a hand-made request; neither should reach the
      // platform to be guessed at.
      throw new Error("That comparison is not one the platform supports.");
    }
    if (!isValue(o.value)) {
      throw new Error(`The filter on ${column} has no usable value.`);
    }
    return { column, operator, value: o.value as backend.WireValue };
  });
}

function clampLimit(raw: unknown): number {
  const n = Number(raw);
  if (!Number.isFinite(n) || n <= 0) return 25;
  return Math.min(Math.floor(n), MAX_LIMIT);
}
