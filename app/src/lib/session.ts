import "server-only";
import { cache } from "react";
import { getIronSession, type IronSession, type SessionOptions } from "iron-session";
import { cookies } from "next/headers";
import { getConfig, useSecureCookies } from "./config";

// SessionData is the server-held session, sealed (AES) inside an httpOnly
// cookie. The jennah access + refresh tokens live here and NEVER reach the
// browser as readable values; the cookie is encrypted and httpOnly.
export interface SessionData {
  accessToken?: string;
  refreshToken?: string;
  activeEnterpriseId?: string;
  // Epoch milliseconds when the access token expires (for transparent refresh).
  accessExpiresAt?: number;
  // The caller's user id, recorded at sign-in from WhoAmI. Not needed to call the
  // backend (the token carries it); it is here so a route handler can scope the
  // remembered-enterprise cookie to this user without spending a WhoAmI on it.
  // Absent on sessions minted before this field existed; treat "" as "unknown".
  userId?: string;
}

function sessionOptions(): SessionOptions {
  const cfg = getConfig();
  return {
    password: cfg.sessionSecret,
    cookieName: cfg.sessionCookieName,
    cookieOptions: {
      httpOnly: true,
      secure: useSecureCookies(cfg),
      sameSite: "lax",
      path: "/",
    },
  };
}

// Memoized per React server render pass so layout, metadata, and page reads
// decrypt the session cookie once per request. Outside a React render (e.g.
// API route handlers), React.cache invokes the loader directly.
export const getSession = cache(async (): Promise<IronSession<SessionData>> => {
  return getIronSession<SessionData>(await cookies(), sessionOptions());
});

export function isAuthenticated(s: SessionData): boolean {
  return Boolean(s.accessToken && s.refreshToken);
}
