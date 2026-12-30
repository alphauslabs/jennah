import { NextRequest, NextResponse } from "next/server";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { getSession } from "@/lib/session";

export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const includeEnterprise = req.nextUrl.searchParams.get("enterprise") === "true";
  try {
    const grants = await backend.listOAuthGrants(token, includeEnterprise);
    return NextResponse.json({ grants });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status >= 400 && e.status < 500) {
      return NextResponse.json(
        { error: "list_failed", message: e.serverMessage },
        { status: e.status },
      );
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}
