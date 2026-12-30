import { NextRequest, NextResponse } from "next/server";
import { useSecureCookies } from "@/lib/config";
import { getSession, isAuthenticated } from "@/lib/session";
import { applyTokens } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { externalOrigin, requireSameOrigin, safeLocalPath } from "@/lib/http";
import {
  formatEnterprisePref,
  PREF_ENTERPRISE_COOKIE,
  PREF_ENTERPRISE_MAX_AGE,
} from "@/lib/landing";

// POST /api/auth/switch
// Form fields:
//   enterprise_id  the target enterprise (required)
//   return_to      local path to land on (optional; defaults per caller, below)
//   from_prompt    "1" when posted by the post-login chooser
//   remember       present when the chooser's "remember" box was ticked
//
// Re-mints the session scoped to another enterprise the caller belongs to and
// updates the server-side session in place; the browser keeps the same cookie.
//
// Two callers: the Settings switcher and AcceptInvite (both omit the extra
// fields and keep the original behaviour: land on /settings, report errors
// there, leave any remembered enterprise alone), and the post-login chooser,
// which lands on its own `return_to` and owns the preference cookie.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const origin = externalOrigin(req);
  const session = await getSession();
  if (!isAuthenticated(session)) {
    return NextResponse.redirect(new URL("/login", origin), { status: 303 });
  }

  let form: FormData;
  try {
    form = await req.formData();
  } catch {
    return NextResponse.json({ error: "invalid_form" }, { status: 400 });
  }
  const enterpriseId = String(form.get("enterprise_id") || "");
  const fromPrompt = String(form.get("from_prompt") || "") === "1";
  const remember = form.get("remember") !== null;
  const returnTo = safeLocalPath(String(form.get("return_to") || ""), "");

  // Where a failure is reported: the page the form is on, so the user sees the
  // error next to the control they used.
  const failure = (code: string) => {
    if (!fromPrompt) {
      return NextResponse.redirect(new URL(`/settings?error=${code}`, origin), { status: 303 });
    }
    const u = new URL("/choose-enterprise", origin);
    u.searchParams.set("error", code);
    if (returnTo) u.searchParams.set("returnTo", returnTo);
    return NextResponse.redirect(u, { status: 303 });
  };

  if (!enterpriseId) return failure("missing_enterprise");

  // The chooser offers the already-active enterprise too ("keep working in this
  // one"), so a no-op selection is expected and must not spend a token mint.
  if (enterpriseId !== session.activeEnterpriseId) {
    try {
      const r = await backend.refresh(session.refreshToken!, enterpriseId);
      applyTokens(session, r, enterpriseId);
      await session.save();
    } catch {
      // A rejected switch (not a member / revoked) ends nothing; report it and
      // stay on the page the switch was requested from.
      return failure("switch_failed");
    }
  }

  const dest = returnTo || (fromPrompt ? "/" : "/settings");
  const res = NextResponse.redirect(new URL(dest, origin), { status: 303 });

  // Only the chooser touches the preference, and it always states it: ticked
  // records this enterprise, unticked clears whatever was remembered before (the
  // user just declined to be remembered). The Settings switcher passes neither
  // field, so a mid-session switch there never silently becomes a standing
  // preference.
  if (fromPrompt) {
    const pref = formatEnterprisePref(session.userId ?? "", enterpriseId);
    if (remember && pref) {
      res.cookies.set(PREF_ENTERPRISE_COOKIE, pref, {
        httpOnly: true,
        secure: useSecureCookies(),
        sameSite: "lax",
        path: "/",
        maxAge: PREF_ENTERPRISE_MAX_AGE,
      });
    } else {
      res.cookies.delete(PREF_ENTERPRISE_COOKIE);
    }
  }
  return res;
}
