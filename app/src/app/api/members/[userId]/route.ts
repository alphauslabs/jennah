import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// DELETE /api/members/{userId}
// Removes a member from the active enterprise (and revokes their sessions for
// it). BFF-only; the browser never calls the jennah backend directly.
export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ userId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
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
    await backend.removeMember(token, userId);
    return NextResponse.json({ ok: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
      if (e.status === 400 || e.status === 404) {
        // FailedPrecondition (root cannot be removed) or not a member.
        return NextResponse.json({ error: "not_allowed" }, { status: e.status });
      }
    }
    return NextResponse.json({ error: "remove_failed" }, { status: 502 });
  }
}
