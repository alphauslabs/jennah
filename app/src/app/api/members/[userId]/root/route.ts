import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// POST /api/members/{userId}/root
// Transfers ownership of the active enterprise to {userId}: they become the owner
// (ROLE_ROOT) and the caller becomes an admin. BFF-only.
//
// Authorization is entirely the backend's: only the current owner may do this, and
// that is checked against live state inside the backend's transaction. This route
// deliberately performs no role check of its own: a client-side or BFF-side check
// would be advisory at best, and duplicating it here invites the two from drifting.
export async function POST(
  _req: NextRequest,
  { params }: { params: Promise<{ userId: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { userId } = await params;
  if (!userId) {
    return NextResponse.json({ error: "missing_user_id" }, { status: 400 });
  }

  try {
    await backend.transferRoot(token, userId);
    return NextResponse.json({ ok: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      switch (e.status) {
        case 400:
          // InvalidArgument: target is already the owner, or no user id was sent.
          return NextResponse.json({ error: "not_allowed" }, { status: 400 });
        case 403:
          // Caller is not the owner (an admin lands here), or is an API key.
          return NextResponse.json({ error: "forbidden" }, { status: 403 });
        case 404:
          return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
    }
    // Anything else is unexpected. Forward the backend's own message rather than
    // swallowing it: an opaque status code here is what made the first 404 in
    // testing look like a permissions bug instead of a stale member row.
    const detail = e instanceof backend.BackendError ? e.message : String(e);
    console.error(`transferRoot(${userId}) failed: ${detail}`);
    return NextResponse.json({ error: "transfer_root_failed", message: detail }, { status: 502 });
  }
}
