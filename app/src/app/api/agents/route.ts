import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// Never cached: a listing must reflect the caller's own completed writes.
export const dynamic = "force-dynamic";

// GET /api/agents?pageSize=&pageToken=
// One page of the agent workspaces the caller can reach. The first page is
// server-rendered by the agents page; this serves the continuations.
//
// `pageToken` is an opaque backend cursor: forwarded verbatim, never inspected or
// constructed here, so a rejected token surfaces as a 400 rather than as a silent
// restart at page one.
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const q = req.nextUrl.searchParams;
  const pageSizeRaw = Number(q.get("pageSize"));
  const pageSize =
    Number.isFinite(pageSizeRaw) && pageSizeRaw > 0
      ? Math.min(Math.floor(pageSizeRaw), 200)
      : undefined;

  try {
    const page = await backend.listAgents(token, {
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

// POST /api/agents  { agentInstanceId, agentName?, region? }
// Creates an agent workspace in the active enterprise. The browser calls this
// BFF route (never the jennah backend directly); the access token stays
// server-side. Backend errors are mapped to a machine-readable `code` so the
// form can show a specific message.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let agentInstanceId = "";
  let agentName = "";
  let region = "";
  try {
    const body = await req.json();
    agentInstanceId = String(body?.agentInstanceId ?? "").trim();
    agentName = String(body?.agentName ?? "").trim();
    region = String(body?.region ?? "").trim();
  } catch {
    // fall through to the empty-id check below.
  }

  if (!agentInstanceId) {
    return NextResponse.json(
      { error: "invalid", code: "id_required" },
      { status: 400 },
    );
  }

  try {
    const agent = await backend.createAgent(token, {
      agentInstanceId,
      agentName,
      region,
    });
    return NextResponse.json({ agent });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 409) {
        return NextResponse.json(
          { error: "conflict", code: "id_taken" },
          { status: 409 },
        );
      }
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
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
