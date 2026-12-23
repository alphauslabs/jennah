// Pure, framework-free session refresh and identity guard helpers.
// Kept separate from auth.ts, guard.ts, and route handlers so Node's native
// TypeScript test runner can test the real logic directly without Next.js.

// Refresh slightly before actual expiry to avoid racing the boundary.
export const REFRESH_SKEW_MS = 60_000;

export interface TokenSet {
  accessToken: string;
  refreshToken: string;
  expiresIn: number;
}

export interface SessionFields {
  accessToken?: string;
  refreshToken?: string;
  activeEnterpriseId?: string;
  accessExpiresAt?: number;
}

export interface RefreshSession extends SessionFields {
  save(): Promise<void>;
  destroy(): void;
}

export function isSessionAuthenticated(s: SessionFields): boolean {
  return Boolean(s.accessToken && s.refreshToken);
}

// accessTokenFresh reports whether the session's access token is present and not
// yet within the refresh skew of expiry.
export function accessTokenFresh(s: SessionFields, now: number = Date.now()): boolean {
  return Boolean(s.accessToken) && now < (s.accessExpiresAt ?? 0) - REFRESH_SKEW_MS;
}

// applyTokens writes a freshly minted token set onto the session (in memory;
// caller saves). activeEnterpriseId, when given, records an enterprise switch.
export function applyTokens(
  session: SessionFields,
  t: TokenSet,
  activeEnterpriseId?: string,
  now: number = Date.now(),
): void {
  session.accessToken = t.accessToken;
  session.refreshToken = t.refreshToken;
  session.accessExpiresAt = now + t.expiresIn * 1000;
  if (activeEnterpriseId !== undefined) session.activeEnterpriseId = activeEnterpriseId;
}

// freshAccessTokenWith returns a valid access token for the session, refreshing
// when expired, near expiry, or forced. Concurrent calls on the same process
// with the same refresh token share a single in-flight refresh promise to
// reduce redundant rotations and abandoned sibling rows.
//
// On refresh failure it returns null and leaves the session cookie untouched so
// one losing request never signs out a user whose parallel request succeeded.
export async function freshAccessTokenWith(
  session: RefreshSession,
  refreshFn: (refreshToken: string) => Promise<TokenSet>,
  inFlight: Map<string, Promise<TokenSet>>,
  opts: { force?: boolean; now?: number } = {},
): Promise<string | null> {
  if (!isSessionAuthenticated(session)) return null;

  const now = opts.now ?? Date.now();
  const exped = session.accessExpiresAt ?? 0;
  if (!opts.force && session.accessToken && now < exped - REFRESH_SKEW_MS) {
    return session.accessToken;
  }

  const rt = session.refreshToken!;
  let p = inFlight.get(rt);
  if (!p) {
    const created = refreshFn(rt);
    const cleanup = () => {
      if (inFlight.get(rt) === created) {
        inFlight.delete(rt);
      }
    };
    p = created;
    inFlight.set(rt, created);
    void created.then(cleanup, cleanup);
  }

  try {
    const r = await p;
    applyTokens(session, r, undefined, now);
    await session.save();
    return session.accessToken!;
  } catch {
    return null;
  }
}

export type RefreshRouteOutcome =
  | { kind: "redirect-login" }
  | { kind: "redirect-dest" }
  | { kind: "service-unavailable" };

// handleRefreshRoute classifies GET /api/auth/refresh outcomes:
// - Repeat arrival for the same destination clears the session and goes to /login
//   (otherwise /login sends a session holding both tokens straight back).
// - Backend 401 clears the session and goes to /login.
// - Any other backend failure keeps the session and returns 503.
export async function handleRefreshRoute(deps: {
  retryMatchesDest: boolean;
  authenticated: boolean;
  refreshToken?: string;
  refresh: (refreshToken: string) => Promise<TokenSet>;
  isUnauthorized: (err: unknown) => boolean;
  saveTokens: (tokens: TokenSet) => Promise<void>;
  destroySession: () => void;
}): Promise<RefreshRouteOutcome> {
  if (deps.retryMatchesDest) {
    deps.destroySession();
    return { kind: "redirect-login" };
  }
  if (!deps.authenticated || !deps.refreshToken) {
    return { kind: "redirect-login" };
  }
  try {
    const r = await deps.refresh(deps.refreshToken);
    await deps.saveTokens(r);
    return { kind: "redirect-dest" };
  } catch (err) {
    if (deps.isUnauthorized(err)) {
      deps.destroySession();
      return { kind: "redirect-login" };
    }
    return { kind: "service-unavailable" };
  }
}

export type IdentityOutcome<T> =
  | { kind: "redirect-login" }
  | { kind: "redirect-refresh" }
  | { kind: "ok"; id: T };

// resolveIdentityWith decides whether a page render proceeds, redirects to
// /login, or bounces through /api/auth/refresh. Only a 401 from whoami triggers
// a refresh redirect; transient errors propagate so they do not trip the
// refresh retry cookie and clear a valid session.
export async function resolveIdentityWith<T>(deps: {
  session: SessionFields;
  whoami: (accessToken: string) => Promise<T>;
  isUnauthorized: (err: unknown) => boolean;
  now?: number;
}): Promise<IdentityOutcome<T>> {
  if (!isSessionAuthenticated(deps.session)) {
    return { kind: "redirect-login" };
  }
  if (!accessTokenFresh(deps.session, deps.now)) {
    return { kind: "redirect-refresh" };
  }
  try {
    const id = await deps.whoami(deps.session.accessToken!);
    return { kind: "ok", id };
  } catch (err) {
    if (deps.isUnauthorized(err)) {
      return { kind: "redirect-refresh" };
    }
    throw err;
  }
}

export function escapeHtml(s: string): string {
  return s
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

// sanitizeRefreshTarget returns `raw` only when it is a safe same-origin local
// path that will not loop back into /auth/refresh or any /api route handler.
export function sanitizeRefreshTarget(
  raw: string | null | undefined,
  fallback = "/",
): string {
  if (
    typeof raw !== "string" ||
    !raw.startsWith("/") ||
    raw.startsWith("//") ||
    raw.startsWith("/\\")
  ) {
    return fallback;
  }
  const pathname = raw.split(/[?#]/, 1)[0];
  if (pathname === "/auth/refresh" || pathname === "/api" || pathname.startsWith("/api/")) {
    return fallback;
  }
  return raw;
}

// refreshPagePath builds the App Router bounce page URL for Server Component
// redirects. Server Components redirect here instead of directly to
// /api/auth/refresh because during client-side <Link> RSC navigation, bouncing
// through a Route Handler that returns 303 back to the same route segment
// leaves Next.js's RedirectErrorBoundary rendering null.
export function refreshPagePath(returnTo: string): string {
  return `/auth/refresh?to=${encodeURIComponent(sanitizeRefreshTarget(returnTo))}`;
}

// refreshApiPath builds the cookie-mutating Route Handler URL reached via a
// full browser navigation from the /auth/refresh bounce page.
export function refreshApiPath(returnTo: string): string {
  return `/api/auth/refresh?to=${encodeURIComponent(sanitizeRefreshTarget(returnTo))}`;
}
