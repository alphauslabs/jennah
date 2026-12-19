import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { DEFAULT_PAGE_SIZE } from "@/lib/paging";

export const dynamic = "force-dynamic";

// GET /api/approvals?page_token=&page_size=&awaiting_me=
//
// The next page of approvals, newest first, for "Load more" on /approvals. When
// awaiting_me=true, returns only requests waiting on this signed-in user (no
// permission needed). Otherwise, the backend widens the listing to the enterprise
// only for holders of approval.requests:read (others get just what is addressed to
// them). The continuation token is passed back as is, and an empty one means there
// are no older requests.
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
  const awaitingMe = req.nextUrl.searchParams.get("awaiting_me") === "true";
  const sizeRaw = Number(req.nextUrl.searchParams.get("page_size"));
  const pageSize =
    Number.isFinite(sizeRaw) && sizeRaw > 0
      ? Math.min(Math.floor(sizeRaw), 200)
      : DEFAULT_PAGE_SIZE;
  try {
    const page = await backend.listApprovals(token, { awaitingMe, pageSize, pageToken });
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
