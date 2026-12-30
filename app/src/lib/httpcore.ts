// Pure, framework-free URL origin, redirect-target, and same-origin CSRF
// helpers. Kept separate from http.ts so Node's native TypeScript test runner
// can test the real logic directly without next/server.

import { timingSafeEqual } from "node:crypto";

const CONTROL_CHARS = /[\u0000-\u001f\u007f]/;

// loginStateCookieName returns the OAuth login-CSRF cookie name. On HTTPS we
// use the __Host- prefix so compromised sibling subdomains cannot cookie-toss a
// known state value onto the console origin.
export function loginStateCookieName(secure: boolean): string {
  return secure ? "__Host-jennah_login_state" : "jennah_login_state";
}

// timingSafeEqualStrings compares two non-empty secret tokens in constant time.
export function timingSafeEqualStrings(
  a: string | null | undefined,
  b: string | null | undefined,
): boolean {
  if (typeof a !== "string" || typeof b !== "string" || a.length === 0 || b.length === 0) {
    return false;
  }
  const bufA = Buffer.from(a, "utf8");
  const bufB = Buffer.from(b, "utf8");
  if (bufA.length !== bufB.length) return false;
  return timingSafeEqual(bufA, bufB);
}

// normalizeOrigin parses a URL or origin string and returns its canonical
// `scheme://host[:port]` form for http/https origins without credentials, or
// null for anything invalid (including `"null"`).
export function normalizeOrigin(raw: string | null | undefined): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed || CONTROL_CHARS.test(trimmed)) return null;
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") return null;
  if (parsed.username || parsed.password) return null;
  if (!parsed.hostname) return null;
  return parsed.origin;
}

function firstHeaderToken(raw: string | null | undefined): string {
  if (typeof raw !== "string") return "";
  return raw.split(",", 1)[0]?.trim() ?? "";
}

// resolveExternalOrigin returns the authoritative public origin of this console.
//
// When UI_ORIGIN is configured (the normal runtime requirement), it is used
// directly so an untrusted Host or X-Forwarded-Host header cannot hijack
// redirects or spoof same-origin checks. Only when UI_ORIGIN is absent (for
// example in minimal local tooling or tests) do we derive an origin from
// sanitized request headers.
export function resolveExternalOrigin(opts: {
  uiOrigin?: string | null;
  forwardedProto?: string | null;
  forwardedHost?: string | null;
  host?: string | null;
  fallbackOrigin: string;
}): string {
  const configured = normalizeOrigin(opts.uiOrigin);
  if (configured) return configured;

  const fallback = normalizeOrigin(opts.fallbackOrigin) ?? opts.fallbackOrigin;
  const rawProto = firstHeaderToken(opts.forwardedProto).toLowerCase();
  const fallbackProto = fallback.startsWith("http://") ? "http" : "https";
  const proto = rawProto === "http" || rawProto === "https" ? rawProto : fallbackProto;

  const candidateHost = firstHeaderToken(opts.host) || firstHeaderToken(opts.forwardedHost);
  if (candidateHost && !/[/@\\\s]/.test(candidateHost)) {
    const derived = normalizeOrigin(`${proto}://${candidateHost}`);
    if (derived) return derived;
  }

  return fallback;
}

// safeLocalPath returns `raw` only when it is a same-origin local path: an
// absolute path that is not protocol-relative (`//host`), backslash-relative
// (`/\host`), or smuggled via ASCII control characters (`/\t/host`, `/\n/host`)
// that WHATWG URL parsers strip before resolving. Otherwise returns `fallback`.
export function safeLocalPath(raw: string | null | undefined, fallback = "/"): string {
  if (
    typeof raw !== "string" ||
    !raw.startsWith("/") ||
    raw.startsWith("//") ||
    raw.startsWith("/\\") ||
    CONTROL_CHARS.test(raw)
  ) {
    return fallback;
  }
  try {
    const parsed = new URL(raw, "https://local.invalid");
    if (parsed.origin !== "https://local.invalid" || !parsed.pathname.startsWith("/")) {
      return fallback;
    }
  } catch {
    return fallback;
  }
  return raw;
}

// isSameOriginRequest validates that a state-changing browser request originated
// from `expectedOrigin`.
//
// - If `Origin` is present, it must match `expectedOrigin` exactly (`Origin: null`
//   is rejected).
// - Otherwise, if `Referer` is present, its origin must match `expectedOrigin`.
// - If neither is present, only `Sec-Fetch-Site: same-origin` is accepted; all
//   other requests fail closed.
export function isSameOriginRequest(opts: {
  expectedOrigin: string;
  origin?: string | null;
  referer?: string | null;
  secFetchSite?: string | null;
}): boolean {
  const expected = normalizeOrigin(opts.expectedOrigin);
  if (!expected) return false;

  if (typeof opts.origin === "string" && opts.origin.trim() !== "") {
    return normalizeOrigin(opts.origin) === expected;
  }

  if (typeof opts.referer === "string" && opts.referer.trim() !== "") {
    return normalizeOrigin(opts.referer) === expected;
  }

  return opts.secFetchSite?.trim().toLowerCase() === "same-origin";
}
