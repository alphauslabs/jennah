import { NextRequest, NextResponse } from "next/server";
import { loginRedirectURL, type Provider } from "@/lib/backend";
import { isLoginProviderEnabled } from "@/lib/authproviders";
import { getConfig, useSecureCookies } from "@/lib/config";
import { externalOrigin, safeLocalPath, RETURN_TO_COOKIE, LOGIN_PENDING_COOKIE } from "@/lib/http";

// GET /api/auth/login?provider=google|github|microsoft|oidc[&returnTo=/local/path]
// Starts the OAuth flow by 302'ing the browser to the backend login-start,
// requesting CODE response mode so tokens come back to this server, not the
// browser. An optional `returnTo` (validated local path) is stashed in a
// short-lived cookie so the callback can land the user where they started
// (e.g. an /invite link) after the provider round-trip.
export async function GET(req: NextRequest) {
  const provider = req.nextUrl.searchParams.get("provider");
  if (provider !== "google" && provider !== "github" && provider !== "microsoft" && provider !== "oidc") {
    return NextResponse.redirect(new URL("/login?error=unknown_provider", externalOrigin(req)));
  }

  const cfg = getConfig();
  if (!isLoginProviderEnabled(cfg, provider)) {
    return NextResponse.redirect(new URL("/login?error=provider_disabled", externalOrigin(req)));
  }

  const res = NextResponse.redirect(loginRedirectURL(provider as Provider));
  res.cookies.set(LOGIN_PENDING_COOKIE, "1", {
    httpOnly: true,
    secure: useSecureCookies(cfg),
    sameSite: "lax",
    path: "/",
    maxAge: 600,
  });
  const returnTo = safeLocalPath(req.nextUrl.searchParams.get("returnTo"), "");
  if (returnTo) {
    res.cookies.set(RETURN_TO_COOKIE, returnTo, {
      httpOnly: true,
      secure: useSecureCookies(cfg),
      sameSite: "lax",
      path: "/",
      maxAge: 600, // 10 minutes: long enough for the OAuth round-trip.
    });
  } else {
    // Drop any stale value from a prior aborted attempt.
    res.cookies.delete(RETURN_TO_COOKIE);
  }
  return res;
}
