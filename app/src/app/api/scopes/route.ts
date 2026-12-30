import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { scopeKindOf, validateScopeId } from "@/lib/memoryscopes";

// The memory-scope collection, addressed by SCOPE rather than by agent: one route
// serves both kinds, because they are one resource with a kind field and not two
// resources. The browser calls this BFF route (never the jennah backend directly);
// the access token stays server-side.
//
// Never cached: a listing must reflect the caller's own completed writes, and the
// platform reads it strongly for exactly that reason.
export const dynamic = "force-dynamic";

// GET /api/scopes?kind=&pageSize=&pageToken=
// One page of the enterprise's memory scopes, filtered by the caller's selectors in
// each row's own namespace.
//
// `pageToken` is an opaque backend cursor: forwarded verbatim, never inspected or
// constructed here, so a rejected token surfaces as a 400 the client handles by
// restarting the walk rather than as a silent restart at page one.
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const q = req.nextUrl.searchParams;
  const rawKind = q.get("kind")?.trim() ?? "";
  const pageSizeRaw = Number(q.get("pageSize"));
  const pageSize =
    Number.isFinite(pageSizeRaw) && pageSizeRaw > 0
      ? Math.min(Math.floor(pageSizeRaw), 200)
      : undefined;

  try {
    const page = await backend.listScopes(token, {
      // An absent kind means both kinds, which is the platform's own filter
      // semantics. It is NOT run through scopeKindOf: that resolves an absent kind
      // to agent, which is right for a stored scope and wrong for a filter, where
      // absent means "do not narrow".
      kind:
        rawKind === "SCOPE_KIND_SUBJECT" || rawKind === "SCOPE_KIND_AGENT"
          ? rawKind
          : undefined,
      pageSize,
      pageToken: q.get("pageToken")?.trim() || undefined,
    });
    return NextResponse.json(page);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid_cursor" }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

// POST /api/scopes  { scopeId, kind, scopeName?, region? }
// Creates a memory scope of an EXPLICIT kind.
//
// The kind is required and is never defaulted here. The platform rejects an
// unspecified kind rather than defaulting it, because the kind is fixed at creation
// and selects the selector namespace that governs the scope for its whole life; a
// route that supplied a default would decide an authorization regime on the caller's
// behalf.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let scopeId = "";
  let scopeName = "";
  let region = "";
  let rawKind = "";
  try {
    const body = await req.json();
    scopeId = String(body?.scopeId ?? "").trim();
    scopeName = String(body?.scopeName ?? "").trim();
    region = String(body?.region ?? "").trim();
    rawKind = String(body?.kind ?? "").trim();
  } catch {
    // fall through to the validation below.
  }

  if (!scopeId) {
    return NextResponse.json(
      { error: "invalid", code: "id_required" },
      { status: 400 },
    );
  }
  if (validateScopeId(scopeId)) {
    return NextResponse.json(
      { error: "invalid", code: "invalid_id" },
      { status: 400 },
    );
  }
  // A missing kind is refused rather than defaulted, and it is refused HERE so the
  // failure names the field instead of arriving as a generic platform rejection.
  if (rawKind !== "SCOPE_KIND_AGENT" && rawKind !== "SCOPE_KIND_SUBJECT") {
    return NextResponse.json(
      { error: "invalid", code: "kind_required" },
      { status: 400 },
    );
  }
  const kind = scopeKindOf(rawKind);

  try {
    const scope = await backend.createScope(token, {
      scopeId,
      kind,
      scopeName,
      region,
    });
    return NextResponse.json({ scope });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // Each status means something the others do not, and the form says something
      // different for each: a taken id is not a malformed one, and a refusal is
      // about reach in the requested kind's namespace.
      if (e.status === 409) {
        return NextResponse.json(
          { error: "conflict", code: "id_taken" },
          { status: 409 },
        );
      }
      if (e.status === 403) {
        return NextResponse.json(
          { error: "forbidden", code: "no_reach" },
          { status: 403 },
        );
      }
      if (e.status === 400) {
        return NextResponse.json(
          { error: "invalid", code: "invalid_request" },
          { status: 400 },
        );
      }
    }
    return NextResponse.json({ error: "create_failed" }, { status: 502 });
  }
}
