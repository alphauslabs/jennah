import "server-only";
import { getSession } from "./session";
import { applyTokens } from "./auth";
import * as backend from "./backend";
import { loginLanding, parseEnterprisePref, promptSuppressed } from "./landing";

// establishSession turns a redeemed token bundle into the signed-in session and
// returns the local path to land on. Shared by every sign-in route: the OAuth
// callback and the Ripple form (add-ripple-login) differ only in how they got
// the tokens.
//
// onboardNewUser decides whether a first sign-in shows the onboarding welcome,
// which tells the user "we created your enterprise and made you its root". That
// is true of every OAuth signup, but not of a Ripple sub-user who joined their
// org's existing enterprise, so the Ripple route passes its own answer.
export async function establishSession(args: {
  tokens: backend.TokenBundle;
  returnTo: string;
  prefCookie: string | undefined;
  onboardNewUser?: (id: backend.Identity | null) => boolean;
}): Promise<string> {
  const { tokens, returnTo, prefCookie } = args;
  const session = await getSession();
  applyTokens(session, tokens);

  // Best-effort: record the active enterprise (and user) from WhoAmI so the shell
  // can show it immediately, and so the landing decision below has memberships to
  // work with. The page re-fetches WhoAmI regardless, so a failure here is
  // non-fatal; it just costs the enterprise prompt, and the user can still
  // switch from Settings.
  let id: backend.Identity | null = null;
  try {
    id = await backend.whoami(tokens.accessToken);
    session.activeEnterpriseId = id.activeEnterpriseId || undefined;
    session.userId = id.userId || undefined;
  } catch {
    // ignore; page will fetch WhoAmI
  }

  const onboard = args.onboardNewUser ? args.onboardNewUser(id) : tokens.isNewUser;
  let dest: string;
  if (onboard) {
    // New users still get the onboarding welcome; it forwards to `returnTo` on
    // continue. They have exactly one membership (the enterprise just created for
    // them), so there is nothing to choose between.
    dest = returnTo ? `/onboarding?returnTo=${encodeURIComponent(returnTo)}` : "/onboarding";
  } else {
    dest = await landReturningUser(session, id, returnTo, prefCookie);
  }
  await session.save();
  return dest;
}

// landReturningUser resolves where a signed-in returning user goes, and performs
// the silent switch when they have a remembered enterprise. The session is
// mutated in place (the caller saves it); the returned path is local.
//
// Why here and not on a page: only a route handler can write the session, and
// re-minting at sign-in means the user's first rendered page is already the
// right enterprise: no flash of the wrong one, no second round-trip.
async function landReturningUser(
  session: Awaited<ReturnType<typeof getSession>>,
  id: backend.Identity | null,
  returnTo: string,
  prefCookie: string | undefined,
): Promise<string> {
  const home = returnTo || "/";
  if (!id) return home; // WhoAmI failed; land and let the page sort it out

  const chooser = returnTo
    ? `/choose-enterprise?returnTo=${encodeURIComponent(returnTo)}`
    : "/choose-enterprise";

  const decision = loginLanding({
    memberships: id.memberships,
    activeEnterpriseId: session.activeEnterpriseId ?? "",
    preferred: parseEnterprisePref(prefCookie, id.userId),
  });

  switch (decision.kind) {
    case "land":
      return home;
    case "prompt":
      return promptSuppressed(returnTo) ? home : chooser;
    case "switch":
      try {
        const r = await backend.refresh(session.refreshToken!, decision.enterpriseId);
        applyTokens(session, r, decision.enterpriseId);
        return home;
      } catch {
        // The remembered enterprise was refused even though it is still a
        // membership (revoked grant, or a backend refusal we can't distinguish).
        // The original tokens are untouched, so the session stays usable; ask
        // rather than land somewhere the user didn't choose.
        return promptSuppressed(returnTo) ? home : chooser;
      }
  }
}
