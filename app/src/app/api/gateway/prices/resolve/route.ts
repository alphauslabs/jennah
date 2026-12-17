import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// GET /api/gateway/prices/resolve?model=  The price one model gets.
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const model = req.nextUrl.searchParams.get("model")?.trim() ?? "";
  if (!model) {
    return NextResponse.json({ error: "model_required" }, { status: 400 });
  }
  try {
    return NextResponse.json(await backend.resolveGatewayPrice(token, model));
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "resolve_failed" }, { status: 502 });
  }
}
