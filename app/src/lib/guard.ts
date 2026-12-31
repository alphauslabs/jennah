import "server-only";
import { cache } from "react";
import { redirect } from "next/navigation";
import type { IronSession } from "iron-session";
import { getSession, type SessionData } from "./session";
import { refreshPagePath, resolveIdentityWith } from "./authcore";
import * as backend from "./backend";

// Memoized per React server render pass so multiple callers in the same render
// (e.g. layout, generateMetadata, and page) share a single whoami round-trip
// regardless of their returnTo argument.
const resolveRequestIdentity = cache(async () => {
  const session = await getSession();
  const outcome = await resolveIdentityWith({
    session,
    whoami: (accessToken) => backend.whoami(accessToken),
    isUnauthorized: (e) => e instanceof backend.BackendError && e.status === 401,
  });
  return { session, outcome };
});

// requireIdentity is the shared guard for authenticated console pages. It
// enforces the sign-in + transparent-refresh dance (pages can't mutate cookies,
// so a stale or 401-rejected token bounces through the refresh route) and
// returns the live session plus the caller identity. Non-401 backend errors
// propagate instead of redirecting so transient failures never trip the retry
// cookie and clear a valid session. `returnTo` is the local path to come back
// to after a refresh. Never returns when unauthenticated; it redirects.
export async function requireIdentity(
  returnTo: string,
): Promise<{ session: IronSession<SessionData>; id: backend.Identity }> {
  const { session, outcome } = await resolveRequestIdentity();
  if (outcome.kind === "redirect-login") redirect("/login");
  if (outcome.kind === "redirect-refresh") {
    redirect(refreshPagePath(returnTo));
  }
  return { session, id: outcome.id };
}
