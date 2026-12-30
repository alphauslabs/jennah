import { randomBytes } from "node:crypto";
import { NextRequest, NextResponse } from "next/server";
import { loginRedirectURL, type Provider } from "@/lib/backend";
import { isLoginProviderEnabled } from "@/lib/authproviders";
import { getConfig, useSecureCookies } from "@/lib/config";
import {
  externalOrigin,
  loginStateCookieName,
  RETURN_TO_COOKIE,
  safeLocalPath,
} from "@/lib/http";

// GET /api/auth/login?provider=google|github|microsoft|oidc[&returnTo=/local/path]
// Starts the OAuth flow by 302'ing the browser to the backend login-start,
// requesting CODE response mode so tokens come back to this server, not the
// browser. A per-flow random state nonce is stored in an httpOnly cookie (with
// the __Host- prefix on HTTPS) and attached to redirect_uri so the callback
// verifies this browser initiated the login before redeeming the one-time code.
// An optional `returnTo` (validated local path) is stashed in a short-lived
// cookie so the callback can land the user where they started (e.g. /invite).
export async function GET(req: NextRequest) {
  const provider = req.nextUrl.searchParams.get("provider");
  if (provider !== "google" && provider !== "github" && provider !== "microsoft" && provider !== "oidc") {
    return NextResponse.redirect(new URL("/login?error=unknown_provider", externalOrigin(req)));
  }

  const cfg = getConfig();
  if (!isLoginProviderEnabled(cfg, provider)) {
    return NextResponse.redirect(new URL("/login?error=provider_disabled", externalOrigin(req)));
  }

  const secure = useSecureCookies(cfg);
  const state = randomBytes(32).toString("base64url");
  const res = NextResponse.redirect(loginRedirectURL(provider as Provider, cfg, state));
  res.cookies.set(loginStateCookieName(secure), state, {
    httpOnly: true,
    secure,
    sameSite: "lax",
    path: "/",
    maxAge: 600,
  });
  const returnTo = safeLocalPath(req.nextUrl.searchParams.get("returnTo"), "");
  if (returnTo) {
    res.cookies.set(RETURN_TO_COOKIE, returnTo, {
      httpOnly: true,
      secure,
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
