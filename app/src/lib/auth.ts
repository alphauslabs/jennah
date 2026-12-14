import "server-only";
import type { IronSession } from "iron-session";
import { type SessionData, isAuthenticated } from "./session";
import * as backend from "./backend";

// Refresh slightly before actual expiry to avoid racing the boundary.
const REFRESH_SKEW_MS = 60_000;

// accessTokenFresh reports whether the session's access token is present and not
// yet within the refresh skew of expiry. Pages (which cannot mutate cookies)
// use this to decide whether to bounce through the refresh route handler.
export function accessTokenFresh(s: SessionData): boolean {
  return Boolean(s.accessToken) && Date.now() < (s.accessExpiresAt ?? 0) - REFRESH_SKEW_MS;
}

// freshAccessToken returns a valid access token for the session, transparently
// refreshing (in place, same active enterprise) when the current one is expired
// or near expiry. On refresh failure it clears the session and returns null so
// the caller treats the user as signed out. Never exposes the refresh token.
//
// `force` skips the not-yet-expired short-circuit. Expiry is not the only way a
// token stops working: the backend stamps an invalidation watermark on every tier
// change (authstore.SetTier) so a plan change takes effect at the next refresh
// rather than whenever the token happens to lapse. Such a token is REJECTED while
// still an hour from expiry, and without `force` this function would hand it back
// unchanged, which is how a page that bounces through the refresh route on a
// rejected token ends up in an infinite redirect loop.
export async function freshAccessToken(
  session: IronSession<SessionData>,
  opts: { force?: boolean } = {},
): Promise<string | null> {
  if (!isAuthenticated(session)) return null;

  const exped = session.accessExpiresAt ?? 0;
  if (!opts.force && session.accessToken && Date.now() < exped - REFRESH_SKEW_MS) {
    return session.accessToken;
  }

  try {
    const r = await backend.refresh(session.refreshToken!);
    applyTokens(session, {
      accessToken: r.accessToken,
      refreshToken: r.refreshToken,
      expiresIn: r.expiresIn,
    });
    await session.save();
    return session.accessToken!;
  } catch {
    session.destroy();
    return null;
  }
}

// applyTokens writes a freshly minted token set onto the session (in memory;
// caller saves). activeEnterpriseId, when given, records an enterprise switch.
export function applyTokens(
  session: IronSession<SessionData>,
  t: { accessToken: string; refreshToken: string; expiresIn: number },
  activeEnterpriseId?: string,
): void {
  session.accessToken = t.accessToken;
  session.refreshToken = t.refreshToken;
  session.accessExpiresAt = Date.now() + t.expiresIn * 1000;
  if (activeEnterpriseId !== undefined) session.activeEnterpriseId = activeEnterpriseId;
}
