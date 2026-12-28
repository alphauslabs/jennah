import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

const UTC_MONTH_RE = /^\d{4}-(0[1-9]|1[0-2])$/;

export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const sp = req.nextUrl.searchParams;
  const allTimeParam = sp.get("allTime")?.trim().toLowerCase();
  const allTime = allTimeParam === "true" || allTimeParam === "1";
  const month = sp.get("month")?.trim() || undefined;
  const freshParam = sp.get("fresh")?.trim().toLowerCase();
  const bypassCache = freshParam === "1" || freshParam === "true";
  const since = sp.get("since")?.trim() || undefined;
  const until = sp.get("until")?.trim() || undefined;
  if (month) {
    if (!UTC_MONTH_RE.test(month)) {
      return NextResponse.json({ error: "invalid_month" }, { status: 400 });
    }
    if (allTime || since || until) {
      return NextResponse.json({ error: "invalid_window" }, { status: 400 });
    }
  }
  if (allTime && (since || until)) {
    return NextResponse.json({ error: "invalid_window" }, { status: 400 });
  }
  try {
    const usage = await backend.getGatewayUsage(
      token,
      month
        ? { month, bypassCache }
        : allTime
          ? { allTime: true, bypassCache }
          : { since, until, bypassCache },
    );
    return NextResponse.json(usage);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid_window" }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "usage_failed" }, { status: 502 });
  }
}
