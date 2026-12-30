import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/invitations  { email, role }
// Creates a pending invitation into the active enterprise and returns the
// one-time invite token plus its non-secret metadata. The browser calls this
// BFF route (never the jennah backend directly); the access token stays
// server-side. role is normalized to a grantable wire enum.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let email = "";
  let role: backend.Role = "ROLE_MEMBER";
  try {
    const body = await req.json();
    email = String(body?.email ?? "").trim();
    role = body?.role === "ROLE_ADMIN" ? "ROLE_ADMIN" : "ROLE_MEMBER";
  } catch {
    // invalid body → empty email, default role; the backend rejects empty email.
  }
  if (!email) {
    return NextResponse.json({ error: "missing_email" }, { status: 400 });
  }

  try {
    const { token: inviteToken, invitation } = await backend.inviteMember(token, email, role);
    return NextResponse.json(
      { token: inviteToken, invitation },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // Surface a clean conflict (already a member / pending invite exists) or a
      // permission denial so the client can render a specific message.
      if (e.status === 409) return NextResponse.json({ error: "conflict" }, { status: 409 });
      if (e.status === 403) return NextResponse.json({ error: "forbidden" }, { status: 403 });
      if (e.status === 400) return NextResponse.json({ error: "invalid" }, { status: 400 });
    }
    return NextResponse.json({ error: "invite_failed" }, { status: 502 });
  }
}
