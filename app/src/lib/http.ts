import { NextResponse, type NextRequest } from "next/server";
import {
  isSameOriginRequest,
  loginStateCookieName,
  resolveExternalOrigin,
  safeLocalPath,
  timingSafeEqualStrings,
} from "./httpcore";

export { loginStateCookieName, safeLocalPath, timingSafeEqualStrings };

// externalOrigin returns the public origin of this console, e.g.
// "https://app.jennah.example.com".
//
// Prefers configured UI_ORIGIN so client-controlled Host / X-Forwarded-Host
// headers cannot hijack redirects or bypass same-origin checks behind proxies
// such as Cloud Run. Falls back to sanitized request headers only when
// UI_ORIGIN is unset.
export function externalOrigin(req: NextRequest): string {
  return resolveExternalOrigin({
    uiOrigin: process.env.UI_ORIGIN,
    forwardedProto: req.headers.get("x-forwarded-proto"),
    forwardedHost: req.headers.get("x-forwarded-host"),
    host: req.headers.get("host"),
    fallbackOrigin: req.nextUrl.origin,
  });
}

// requireSameOrigin enforces same-origin CSRF protection on mutating BFF routes.
// Returns null when the request passes, or a 403 NextResponse to return directly.
export function requireSameOrigin(req: NextRequest): NextResponse | null {
  const ok = isSameOriginRequest({
    expectedOrigin: externalOrigin(req),
    origin: req.headers.get("origin"),
    referer: req.headers.get("referer"),
    secFetchSite: req.headers.get("sec-fetch-site"),
  });
  if (ok) return null;
  return NextResponse.json(
    { error: "cross_origin" },
    { status: 403, headers: { "Cache-Control": "no-store" } },
  );
}

// RETURN_TO_COOKIE holds the post-sign-in destination across the OAuth
// round-trip. Stashed in a short-lived first-party cookie set at login-start
// and consumed at the callback; lax sameSite so it survives the top-level
// navigation back from the provider/backend.
export const RETURN_TO_COOKIE = "jennah_return_to";
