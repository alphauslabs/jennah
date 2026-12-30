import { NextRequest, NextResponse } from "next/server";
import * as backend from "@/lib/backend";
import { externalOrigin, safeLocalPath, RETURN_TO_COOKIE, LOGIN_PENDING_COOKIE } from "@/lib/http";
import { PREF_ENTERPRISE_COOKIE } from "@/lib/landing";
import { establishSession } from "@/lib/signin";

// GET /api/auth/callback?code=<one-time>
// The backend (CODE mode) redirected the browser here with only a single-use
// code. We redeem it server-to-server for the tokens, establish the encrypted
// session, and land the user. No token is ever read by the browser.
export async function GET(req: NextRequest) {
  const origin = externalOrigin(req);
  const params = req.nextUrl.searchParams;

  // Where to land after sign-in, stashed at login-start (see RETURN_TO_COOKIE).
  const returnTo = safeLocalPath(req.cookies.get(RETURN_TO_COOKIE)?.value, "");

  // On any failure, bounce back to /login preserving returnTo so a retry still
  // lands the user where they started; the cookie is left in place for the
  // retry (it self-expires in 10 minutes).
  const loginError = (code: string) => {
    const u = new URL("/login", origin);
    u.searchParams.set("error", code);
    if (returnTo) u.searchParams.set("returnTo", returnTo);
    return NextResponse.redirect(u);
  };

  const err = params.get("error");
  if (err) {
    return loginError(err);
  }
  const code = params.get("code");
  if (!code) {
    return loginError("missing_code");
  }
  if (req.cookies.get(LOGIN_PENDING_COOKIE)?.value !== "1") {
    return loginError("invalid_state");
  }

  let tokens: backend.TokenBundle;
  try {
    tokens = await backend.exchangeCode(code);
  } catch {
    return loginError("exchange_failed");
  }

  const dest = await establishSession({
    tokens,
    returnTo,
    prefCookie: req.cookies.get(PREF_ENTERPRISE_COOKIE)?.value,
  });

  const res = NextResponse.redirect(new URL(dest, origin));
  res.cookies.delete(RETURN_TO_COOKIE); // consumed
  res.cookies.delete(LOGIN_PENDING_COOKIE); // consumed
  return res;
}
