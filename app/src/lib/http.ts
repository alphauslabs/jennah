import type { NextRequest } from "next/server";

// externalOrigin returns the public origin the browser actually used, e.g.
// "https://app.jennah.example.com".
//
// Why not req.nextUrl.origin: behind Cloud Run / a reverse proxy, the Next
// standalone server builds req.nextUrl from its BOUND address (HOSTNAME=0.0.0.0,
// PORT=8080), so redirects built from it send the browser to 0.0.0.0:8080. The
// real host is in the forwarded/Host headers, which the proxy sets. This is
// edge-safe (headers only) so middleware can use it too.
export function externalOrigin(req: NextRequest): string {
  const proto =
    req.headers.get("x-forwarded-proto") ??
    req.nextUrl.protocol.replace(/:$/, "") ??
    "https";
  const host = req.headers.get("x-forwarded-host") ?? req.headers.get("host");
  return host ? `${proto}://${host}` : req.nextUrl.origin;
}

// RETURN_TO_COOKIE holds the post-sign-in destination across the OAuth
// round-trip. The backend login flow doesn't round-trip an OAuth `state`, so we
// stash the (validated) local path in a short-lived first-party cookie set at
// login-start and consumed at the callback. lax sameSite so it survives the
// top-level navigation back from the provider/backend.
export const RETURN_TO_COOKIE = "jennah_return_to";

// safeLocalPath returns `raw` only when it is a same-origin local path: an
// absolute path that is not protocol-relative (`//host`) or a backslash trick
// (`/\host`, which some browsers treat as protocol-relative). Otherwise it
// returns `fallback`. This is the single guard against open redirects for every
// caller-supplied return target; pass fallback "" to detect absence.
export function safeLocalPath(raw: string | null | undefined, fallback = "/"): string {
  return typeof raw === "string" &&
    raw.startsWith("/") &&
    !raw.startsWith("//") &&
    !raw.startsWith("/\\")
    ? raw
    : fallback;
}
