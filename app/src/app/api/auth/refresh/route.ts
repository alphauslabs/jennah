import { NextRequest, NextResponse } from "next/server";
import { useSecureCookies } from "@/lib/config";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { externalOrigin, safeLocalPath } from "@/lib/http";

// GET /api/auth/refresh?to=<local-path>
// Refreshes the access token in place (route handlers may set cookies, page
// renders may not) then redirects back to `to`. On refresh failure the session
// is cleared and the user is sent to sign-in.
//
// The refresh is FORCED. Anything that redirects here has already concluded the
// current token is unusable, and a token can be unusable while still unexpired:
// a tier change stamps an invalidation watermark so the new plan applies at the
// next refresh. Refreshing only on imminent expiry would return the same rejected
// token and send the caller straight back here.
//
// RETRY_COOKIE breaks the remaining loop. If a caller arrives here twice for the
// same destination, refreshing is not the fix (the backend may be down, or the
// enterprise gone), so the second arrival goes to sign-in rather than cycling.
const RETRY_COOKIE = "jennah_refresh_retry";

export async function GET(req: NextRequest) {
  const origin = externalOrigin(req);
  const session = await getSession();
  const dest0 = safeLocalPath(req.nextUrl.searchParams.get("to"));

  if (req.cookies.get(RETRY_COOKIE)?.value === dest0) {
    const res = NextResponse.redirect(new URL("/login", origin), { status: 303 });
    res.cookies.delete(RETRY_COOKIE);
    return res;
  }

  const token = await freshAccessToken(session, { force: true });
  if (!token) {
    const res = NextResponse.redirect(new URL("/login", origin), { status: 303 });
    res.cookies.delete(RETRY_COOKIE);
    return res;
  }

  // Only allow same-origin local paths as the return target (no open redirect).
  const res = NextResponse.redirect(new URL(dest0, origin), { status: 303 });
  // Short-lived breadcrumb: if the destination bounces straight back here, the
  // next arrival gives up and signs the user in again instead of looping.
  res.cookies.set(RETRY_COOKIE, dest0, {
    httpOnly: true,
    secure: useSecureCookies(),
    sameSite: "lax",
    path: "/",
    maxAge: 30,
  });
  return res;
}
