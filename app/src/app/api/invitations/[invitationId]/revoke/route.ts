import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/invitations/{invitationId}/revoke
// Revokes a pending invitation in the active enterprise. BFF-only; the browser
// never calls the jennah backend directly.
export async function POST(
  req: NextRequest,
  { params }: { params: Promise<{ invitationId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { invitationId } = await params;
  if (!invitationId) {
    return NextResponse.json({ error: "missing_invitation_id" }, { status: 400 });
  }

  try {
    await backend.revokeInvitation(token, invitationId);
    return NextResponse.json({ ok: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) return NextResponse.json({ error: "forbidden" }, { status: 403 });
      if (e.status === 404) return NextResponse.json({ error: "not_found" }, { status: 404 });
    }
    return NextResponse.json({ error: "revoke_failed" }, { status: 502 });
  }
}
