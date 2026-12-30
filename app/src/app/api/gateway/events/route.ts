import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const sp = req.nextUrl.searchParams;
  const pageSizeRaw = Number(sp.get("pageSize") ?? "50");
  const pageSize =
    Number.isFinite(pageSizeRaw) && pageSizeRaw > 0
      ? Math.min(Math.floor(pageSizeRaw), 200)
      : 50;
  const freshParam = sp.get("fresh")?.trim().toLowerCase();
  const bypassCache = freshParam === "1" || freshParam === "true";
  try {
    const page = await backend.listGatewayEvents(token, {
      pageSize,
      pageToken: sp.get("pageToken")?.trim() || undefined,
      outcome: sp.get("outcome")?.trim() || undefined,
      model: sp.get("model")?.trim() || undefined,
      mcpTool: sp.get("mcpTool")?.trim() || undefined,
      keyId: sp.get("keyId")?.trim() || undefined,
      actorId: sp.get("actorId")?.trim() || undefined,
      gatewayTokenId: sp.get("gatewayTokenId")?.trim() || undefined,
      since: sp.get("since")?.trim() || undefined,
      until: sp.get("until")?.trim() || undefined,
      bypassCache,
    });
    return NextResponse.json(page);
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}
