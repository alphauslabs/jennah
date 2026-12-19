import "server-only";
import type { IronSession } from "iron-session";
import { type SessionData } from "./session";
import * as backend from "./backend";
import {
  accessTokenFresh as accessTokenFreshCore,
  applyTokens as applyTokensCore,
  freshAccessTokenWith,
  type TokenSet,
} from "./authcore";

// Process-local single-flight map keyed by refresh token so parallel requests
// routed to the same console instance share one backend refresh.
const inFlightRefreshes = new Map<string, Promise<TokenSet>>();

// accessTokenFresh reports whether the session's access token is present and not
// yet within the refresh skew of expiry. Pages (which cannot mutate cookies)
// use this to decide whether to bounce through the refresh route handler.
export function accessTokenFresh(s: SessionData): boolean {
  return accessTokenFreshCore(s);
}

// freshAccessToken returns a valid access token for the session, transparently
// refreshing (in place, same active enterprise) when the current one is expired
// or near expiry. On refresh failure it leaves the session cookie untouched and
// returns null so only the failing request errors. Never exposes the refresh
// token.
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
  return freshAccessTokenWith(session, (rt) => backend.refresh(rt), inFlightRefreshes, opts);
}

// applyTokens writes a freshly minted token set onto the session (in memory;
// caller saves). activeEnterpriseId, when given, records an enterprise switch.
export function applyTokens(
  session: IronSession<SessionData>,
  t: { accessToken: string; refreshToken: string; expiresIn: number },
  activeEnterpriseId?: string,
): void {
  applyTokensCore(session, t, activeEnterpriseId);
}
