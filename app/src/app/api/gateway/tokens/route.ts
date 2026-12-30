import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    return NextResponse.json({ tokens: await backend.listGatewayTokens(token) });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

// POST /api/gateway/tokens  { name, kind? }
// The only response that ever carries the raw token.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let name = "";
  let kind: "gateway" | "otlp" = "gateway";
  try {
    const body = (await req.json()) as { name?: unknown; kind?: unknown };
    name = String(body?.name ?? "").trim();
    if (body?.kind !== undefined && body?.kind !== null && String(body.kind).trim() !== "") {
      const rawKind = String(body.kind).trim().toLowerCase();
      if (rawKind === "gateway" || rawKind === "otlp") {
        kind = rawKind;
      } else {
        return NextResponse.json(
          { error: "invalid_kind", message: "Token kind must be gateway or otlp." },
          { status: 400 },
        );
      }
    }
  } catch {
    return NextResponse.json({ error: "invalid_json" }, { status: 400 });
  }
  if (!name) {
    return NextResponse.json({ error: "name_required", message: "Give the token a name." }, { status: 400 });
  }

  try {
    const created = await backend.createGatewayToken(token, name, kind);
    return NextResponse.json(created, { headers: { "Cache-Control": "no-store" } });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden", message: e.serverMessage }, { status: 403 });
      }
      // 400 is also how a plan without gateway governance is refused.
      if (e.status === 400) {
        return NextResponse.json({ error: "rejected", message: e.serverMessage }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "create_failed" }, { status: 502 });
  }
}
