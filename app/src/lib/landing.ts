// Where a returning user lands after sign-in, and the "remember my enterprise"
// preference behind it.
//
// The backend scopes a login token to "the enterprise you are root of, else your
// first membership" (internal/authstore.activeEnterpriseInTxn) and does NOT
// remember what you last worked in. Every user is root of the enterprise created
// for them at signup, so someone who mostly works in a colleague's enterprise
// lands in their own on EVERY login. Rather than make them walk to Settings each
// time, the callback asks which enterprise to work in, once, and honours the
// answer on later logins.
//
// The rule lives here, pure, because the route handlers that use it can't be
// reached from the test harness (they pull in server-only modules).

// PREF_ENTERPRISE_COOKIE holds the remembered enterprise. It deliberately
// OUTLIVES the session cookie: its whole job is to survive sign-out so the next
// sign-in skips the prompt. It carries no credential (a preference the server
// re-validates against live memberships on every use), but it is httpOnly all the
// same, since nothing in the browser needs to read it.
export const PREF_ENTERPRISE_COOKIE = "jennah_pref_ent";
export const PREF_ENTERPRISE_MAX_AGE = 60 * 60 * 24 * 365; // one year

// Landing is what the callback should do with a signed-in returning user:
//   land:   go to the requested destination as-is
//   prompt: ask which enterprise to work in (/choose-enterprise)
//   switch: silently re-mint into the remembered enterprise, then land
export type Landing =
  | { kind: "land" }
  | { kind: "prompt" }
  | { kind: "switch"; enterpriseId: string };

// formatEnterprisePref encodes the cookie value. The user id is part of it so a
// shared browser never applies one account's preference to another's login;
// both halves are percent-encoded, which also escapes the ":" separator.
export function formatEnterprisePref(userId: string, enterpriseId: string): string {
  if (!userId || !enterpriseId) return "";
  return `${encodeURIComponent(userId)}:${encodeURIComponent(enterpriseId)}`;
}

// parseEnterprisePref returns the remembered enterprise id for `userId`, or ""
// when the cookie is absent, malformed, or belongs to a different user. Never
// throws: a hand-edited cookie must read as "no preference", not as a 500.
export function parseEnterprisePref(
  raw: string | null | undefined,
  userId: string,
): string {
  if (!raw || !userId) return "";
  const sep = raw.indexOf(":");
  if (sep < 0) return "";
  try {
    if (decodeURIComponent(raw.slice(0, sep)) !== userId) return "";
    return decodeURIComponent(raw.slice(sep + 1));
  } catch {
    return ""; // invalid percent-escape
  }
}

// loginLanding decides the landing for a returning user. `preferred` is the
// remembered enterprise (see parseEnterprisePref), "" when there is none.
//
// A preference that is no longer a membership (you left, or were removed) is
// treated as no preference at all: we ask again rather than silently attempt a
// switch the backend will reject.
export function loginLanding(args: {
  memberships: { enterpriseId: string }[];
  activeEnterpriseId: string;
  preferred: string;
}): Landing {
  const ids = args.memberships.map((m) => m.enterpriseId).filter(Boolean);
  // Nothing to choose between: one membership (or none, an edge the backend
  // rejects at login anyway) can only land.
  if (ids.length <= 1) return { kind: "land" };

  if (args.preferred && ids.includes(args.preferred)) {
    return args.preferred === args.activeEnterpriseId
      ? { kind: "land" }
      : { kind: "switch", enterpriseId: args.preferred };
  }
  return { kind: "prompt" };
}

// Destinations that must never be gated behind the prompt. Both carry a
// single-use handle and switch enterprise themselves as part of the flow: an
// invite accept re-mints into the enterprise just joined, and the AWS
// Marketplace return binds a subscription to the enterprise being set up.
// Interposing a chooser there asks the user to pick a context the flow is about
// to replace, and reads as a dead end.
const NO_PROMPT_PATHS = ["/invite", "/billing/aws/complete", "/oauth/consent"];

// promptSuppressed reports whether a pending post-login destination is one of
// those flows. Matched on path boundaries so "/invitees" is not "/invite".
export function promptSuppressed(returnTo: string): boolean {
  if (!returnTo) return false;
  return NO_PROMPT_PATHS.some(
    (p) =>
      returnTo === p ||
      returnTo.startsWith(`${p}/`) ||
      returnTo.startsWith(`${p}?`),
  );
}
