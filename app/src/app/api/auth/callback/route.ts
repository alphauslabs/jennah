import { NextRequest, NextResponse } from "next/server";
import * as backend from "@/lib/backend";
import { useSecureCookies } from "@/lib/config";
import {
  externalOrigin,
  loginStateCookieName,
  RETURN_TO_COOKIE,
  safeLocalPath,
  timingSafeEqualStrings,
} from "@/lib/http";
import { PREF_ENTERPRISE_COOKIE } from "@/lib/landing";
import { establishSession } from "@/lib/signin";

// GET /api/auth/callback?code=<one-time>&state=<nonce>
// The backend (CODE mode) redirected the browser here with only a single-use
// code and the state nonce sealed into redirect_uri at login-start. We verify
// the nonce against the httpOnly login-state cookie before redeeming the code
// server-to-server, establish the encrypted session, and land the user.
export async function GET(req: NextRequest) {
  const origin = externalOrigin(req);
  const secure = useSecureCookies();
  const stateCookie = loginStateCookieName(secure);
  const params = req.nextUrl.searchParams;

  // Where to land after sign-in, stashed at login-start (see RETURN_TO_COOKIE).
  const returnTo = safeLocalPath(req.cookies.get(RETURN_TO_COOKIE)?.value, "");

  const clearStateCookie = (res: NextResponse) => {
    // Match Secure and Path=/ explicitly so browsers clear __Host- cookies.
    res.cookies.set(stateCookie, "", {
      httpOnly: true,
      secure,
      sameSite: "lax",
      path: "/",
      maxAge: 0,
    });
  };

  // On any failure, bounce back to /login preserving returnTo so a retry still
  // lands the user where they started; RETURN_TO_COOKIE is left in place for
  // the retry (it self-expires in 10 minutes).
  const loginError = (code: string, clearState = false) => {
    const u = new URL("/login", origin);
    u.searchParams.set("error", code);
    if (returnTo) u.searchParams.set("returnTo", returnTo);
    const res = NextResponse.redirect(u);
    if (clearState) clearStateCookie(res);
    return res;
  };

  const err = params.get("error");
  if (err) {
    return loginError(err);
  }
  const code = params.get("code");
  if (!code) {
    return loginError("missing_code");
  }
  const expectedState = req.cookies.get(stateCookie)?.value;
  const gotState = params.get("state");
  if (!timingSafeEqualStrings(expectedState, gotState)) {
    return loginError("invalid_state");
  }

  let tokens: backend.TokenBundle;
  try {
    tokens = await backend.exchangeCode(code);
  } catch {
    return loginError("exchange_failed", true);
  }

  const dest = await establishSession({
    tokens,
    returnTo,
    prefCookie: req.cookies.get(PREF_ENTERPRISE_COOKIE)?.value,
  });

  const res = NextResponse.redirect(new URL(dest, origin));
  res.cookies.delete(RETURN_TO_COOKIE); // consumed
  clearStateCookie(res); // consumed
  return res;
}
