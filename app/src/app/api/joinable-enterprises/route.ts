import { NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

export async function GET() {
  const token = await freshAccessToken(await getSession());
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const enterprises = await backend.listJoinableEnterprises(token);
    return NextResponse.json({ enterprises });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      return NextResponse.json(
        { error: "list_joinable_failed", reason: e.reason, message: e.serverMessage },
        { status: e.status || 502 },
      );
    }
    return NextResponse.json({ error: "list_joinable_failed", reason: "", message: "" }, { status: 502 });
  }
}
