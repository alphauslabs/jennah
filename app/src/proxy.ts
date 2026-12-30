import { NextRequest, NextResponse } from "next/server";
import { externalOrigin, safeLocalPath } from "@/lib/http";

// Fast-path guard: if the session cookie is absent on a protected page, redirect
// to sign-in before rendering. This is a UX optimization; the page server
// components remain the authoritative guard (a present-but-invalid cookie is
// caught there and in the backend calls). Cookie presence only; no decryption.
const COOKIE = process.env.SESSION_COOKIE_NAME || "jennah_session";

export function proxy(req: NextRequest) {
  if (!req.cookies.has(COOKIE)) {
    const url = new URL("/login", externalOrigin(req));
    const dest = safeLocalPath(`${req.nextUrl.pathname}${req.nextUrl.search}`, "");
    if (
      dest &&
      dest !== "/" &&
      !dest.startsWith("/choose-enterprise") &&
      !dest.startsWith("/onboarding")
    ) {
      url.searchParams.set("returnTo", dest);
    }
    return NextResponse.redirect(url);
  }
  return NextResponse.next();
}

// Guard only the authenticated pages. /login, /api/*, and static assets are
// excluded so the OAuth callback and sign-in always work.
//
// Two entries are listed WITHOUT a :path* wildcard, deliberately, and for the
// same reason.
//
// "/approvals" guards the signed-in inbox while leaving /approvals/decide public.
// That page is what an emailed approval link opens, and the approver may have no
// jennah account at all — an external approver at another company is an ordinary
// case. Worse, the capability token lives in the URL FRAGMENT, which a redirect
// would silently drop: the approver would arrive at a login screen they cannot
// pass, holding a link that is now spent of its only credential.
//
// "/billing" is listed WITHOUT a :path* wildcard for the same shape of reason.
// /billing/aws/complete must stay reachable with no session: AWS sends a buyer
// there straight after purchase, carrying a single-use handle, and that buyer may
// have no account at all. Redirecting them to a bare /login would discard the
// handle, and it is short-lived enough that they could not recover it. The page
// itself sends them through sign-in with the handle preserved in returnTo.
export const config = {
  matcher: [
    "/",
    "/memories/:path*",
    "/subjects/:path*",
    "/datasets/:path*",
    "/team/:path*",
    "/mcp/:path*",
    "/settings/:path*",
    "/onboarding/:path*",
    "/choose-enterprise",
    "/billing",
    "/approvals",
  ],
};
