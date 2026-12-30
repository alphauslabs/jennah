import { NextRequest, NextResponse } from "next/server";
import { getSession, isAuthenticated } from "@/lib/session";
import * as backend from "@/lib/backend";
import { externalOrigin, requireSameOrigin } from "@/lib/http";

// POST /api/auth/logout
// Revokes the session server-side (best-effort) and clears the encrypted
// cookie, then returns the user to sign-in.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  if (isAuthenticated(session)) {
    try {
      await backend.logout(session.accessToken!, session.refreshToken!);
    } catch {
      // Best-effort: clear the local session even if server revocation failed.
    }
  }
  session.destroy();
  return NextResponse.redirect(new URL("/login", externalOrigin(req)), { status: 303 });
}
