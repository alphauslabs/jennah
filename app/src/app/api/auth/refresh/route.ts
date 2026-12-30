import { NextRequest, NextResponse } from "next/server";
import { useSecureCookies } from "@/lib/config";
import { getSession, isAuthenticated } from "@/lib/session";
import { applyTokens } from "@/lib/auth";
import { escapeHtml, handleRefreshRoute, sanitizeRefreshTarget } from "@/lib/authcore";
import * as backend from "@/lib/backend";
import { externalOrigin } from "@/lib/http";

// GET /api/auth/refresh?to=<local-path>
// Refreshes the access token in place (route handlers may set cookies, page
// renders may not) then redirects back to `to`.
//
// The refresh is FORCED. Anything that redirects here has already concluded the
// current token is unusable, and a token can be unusable while still unexpired:
// a tier change stamps an invalidation watermark so the new plan applies at the
// next refresh.
//
// This route calls backend.refresh directly so it can distinguish a 401
// (invalid, expired, or revoked token: clear session and go to /login) from a
// transient failure (unreachable backend or 5xx: keep the session and return
// 503 with a retry link).
//
// RETRY_COOKIE breaks the remaining loop. If a caller arrives here twice for the
// same destination, refreshing is not the fix, so the second arrival clears the
// session before redirecting to /login (otherwise /login sends a session holding
// both tokens straight back to its destination).
const RETRY_COOKIE = "jennah_refresh_retry";

export async function GET(req: NextRequest) {
  const origin = externalOrigin(req);
  const session = await getSession();
  const dest0 = sanitizeRefreshTarget(req.nextUrl.searchParams.get("to"));

  const outcome = await handleRefreshRoute({
    retryMatchesDest: req.cookies.get(RETRY_COOKIE)?.value === dest0,
    authenticated: isAuthenticated(session),
    refreshToken: session.refreshToken,
    refresh: (rt) => backend.refresh(rt),
    isUnauthorized: (e) => e instanceof backend.BackendError && e.status === 401,
    saveTokens: async (tokens) => {
      applyTokens(session, tokens);
      await session.save();
    },
    destroySession: () => {
      session.destroy();
    },
  });

  if (outcome.kind === "redirect-login") {
    const res = NextResponse.redirect(new URL("/login", origin), { status: 303 });
    res.cookies.delete(RETRY_COOKIE);
    return res;
  }

  if (outcome.kind === "service-unavailable") {
    const safeHref = escapeHtml(dest0);
    const html = `<!doctype html>
<html lang="en">
  <head><meta charset="utf-8"><title>Temporarily unavailable</title></head>
  <body>
    <main>
      <h1>Sign-in service temporarily unavailable</h1>
      <p>Your session was kept. Please try again in a moment.</p>
      <p><a href="${safeHref}">Try again</a></p>
    </main>
  </body>
</html>`;
    return new NextResponse(html, {
      status: 503,
      headers: {
        "Content-Type": "text/html; charset=utf-8",
        "Cache-Control": "no-store",
      },
    });
  }

  // Only allow same-origin local paths as the return target (no open redirect).
  const res = NextResponse.redirect(new URL(dest0, origin), { status: 303 });
  // Short-lived breadcrumb: if the destination bounces straight back here, the
  // next arrival clears the session and sends the user to /login instead of looping.
  res.cookies.set(RETRY_COOKIE, dest0, {
    httpOnly: true,
    secure: useSecureCookies(),
    sameSite: "lax",
    path: "/",
    maxAge: 30,
  });
  return res;
}
