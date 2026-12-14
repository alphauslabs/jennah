import "server-only";
import { redirect } from "next/navigation";
import type { IronSession } from "iron-session";
import { getSession, isAuthenticated, type SessionData } from "./session";
import { accessTokenFresh } from "./auth";
import * as backend from "./backend";

// requireIdentity is the shared guard for authenticated console pages. It
// enforces the sign-in + transparent-refresh dance (pages can't mutate cookies,
// so a stale/rejected token bounces through the refresh route) and returns the
// live session plus the caller identity. `returnTo` is the local path to come
// back to after a refresh. Never returns when unauthenticated; it redirects.
export async function requireIdentity(
  returnTo: string,
): Promise<{ session: IronSession<SessionData>; id: backend.Identity }> {
  const session = await getSession();
  if (!isAuthenticated(session)) redirect("/login");
  if (!accessTokenFresh(session)) {
    redirect(`/api/auth/refresh?to=${encodeURIComponent(returnTo)}`);
  }
  try {
    const id = await backend.whoami(session.accessToken!);
    return { session, id };
  } catch {
    // Token likely rejected mid-flight; refresh and retry once via the route.
    redirect(`/api/auth/refresh?to=${encodeURIComponent(returnTo)}`);
  }
}
