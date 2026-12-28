import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import type { GatewayUsageGranularity } from "@/lib/gateway";

export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const sp = req.nextUrl.searchParams;
  const rawGranularity = (sp.get("granularity")?.trim().toLowerCase() || "daily");
  if (rawGranularity !== "daily" && rawGranularity !== "monthly") {
    return NextResponse.json({ error: "invalid_granularity" }, { status: 400 });
  }
  const granularity: GatewayUsageGranularity = rawGranularity;
  const since = sp.get("since")?.trim() || undefined;
  const until = sp.get("until")?.trim() || undefined;
  const model = sp.get("model")?.trim() || undefined;
  const keyId = sp.get("keyId")?.trim() || undefined;
  const actorId = sp.get("actorId")?.trim() || undefined;
  const userId = sp.get("userId")?.trim() || undefined;
  const parseList = (name: string): string[] | undefined => {
    const items = sp
      .getAll(name)
      .flatMap((v) => v.split(","))
      .map((v) => v.trim())
      .filter((v) => v.length > 0);
    return items.length > 0 ? items : undefined;
  };
  const keyIds = parseList("keyIds");
  const actorIds = parseList("actorIds");
  const freshParam = sp.get("fresh")?.trim().toLowerCase();
  const bypassCache = freshParam === "1" || freshParam === "true";

  try {
    const series = await backend.getGatewayUsageSeries(token, {
      granularity,
      since,
      until,
      model,
      keyId,
      actorId,
      keyIds,
      actorIds,
      userId,
      bypassCache,
    });
    return NextResponse.json(series);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid_window" }, { status: 400 });
      }
      if (e.status === 501 || e.status === 404) {
        return NextResponse.json({ error: "unimplemented" }, { status: 501 });
      }
    }
    return NextResponse.json({ error: "usage_series_failed" }, { status: 502 });
  }
}
