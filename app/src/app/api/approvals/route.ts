import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// GET /api/approvals?page_token=&page_size=
//
// The next page of the enterprise's approvals, newest first, for "Load more" on
// /approvals. The backend widens the listing to the enterprise only for holders of
// approval.requests:read (others get just what is addressed to them), which is the
// same read the page itself made; the token is passed back as is, and an empty one
// means there are no older requests.
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const pageToken = req.nextUrl.searchParams.get("page_token") ?? "";
  if (!pageToken) {
    return NextResponse.json({ error: "page_token_required" }, { status: 400 });
  }
  const sizeRaw = Number(req.nextUrl.searchParams.get("page_size"));
  const pageSize = Number.isFinite(sizeRaw) && sizeRaw > 0 ? Math.min(sizeRaw, 100) : 100;
  try {
    const page = await backend.listApprovals(token, { pageSize, pageToken });
    return NextResponse.json(page);
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}
