import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// POST /api/invitations/accept  { token }
// Accepts an invitation for the signed-in caller, joining the invitation's
// enterprise. The target enterprise comes from the invite (not the session), so
// this is available to any authenticated caller. Returns the joined enterprise
// and granted role; the caller then switches into it via /api/auth/switch.
export async function POST(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let inviteToken = "";
  try {
    const body = await req.json();
    inviteToken = String(body?.token ?? "").trim();
  } catch {
    // invalid body → empty token; rejected below.
  }
  if (!inviteToken) {
    return NextResponse.json({ error: "missing_token" }, { status: 400 });
  }

  try {
    const r = await backend.acceptInvitation(token, inviteToken);
    return NextResponse.json(r);
  } catch (e) {
    // A missing/expired/revoked/used invite is a clean 404 from the backend.
    if (e instanceof backend.BackendError && e.status === 404) {
      return NextResponse.json({ error: "invalid_invite" }, { status: 404 });
    }
    return NextResponse.json({ error: "accept_failed" }, { status: 502 });
  }
}
