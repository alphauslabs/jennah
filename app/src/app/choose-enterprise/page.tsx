import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { requireIdentity } from "@/lib/guard";
import { safeLocalPath } from "@/lib/http";
import EnterprisePicker from "@/components/EnterprisePicker";

export const metadata: Metadata = { title: "Choose enterprise" };
export const dynamic = "force-dynamic";

// Shown right after sign-in to a user who belongs to more than one enterprise and
// has no remembered choice (see lib/landing). The backend scopes a login token to
// the enterprise you are root of (your own), so without this a member of someone
// else's enterprise had to walk to Settings and switch on every single login.
//
// Deliberately a page and not a modal over the console: the console's every read
// is enterprise-scoped, so rendering it behind a chooser would show the wrong
// agents, datasets and keys underneath the question. Same bare `.shell` as
// /onboarding, for the same reason: this is a gate, not a console section.
export default async function ChooseEnterprisePage({
  searchParams,
}: {
  searchParams: Promise<{ returnTo?: string; error?: string }>;
}) {
  const { returnTo: rawReturnTo, error } = await searchParams;
  const returnTo = safeLocalPath(rawReturnTo, "");

  const self = returnTo
    ? `/choose-enterprise?returnTo=${encodeURIComponent(returnTo)}`
    : "/choose-enterprise";
  const { session, id } = await requireIdentity(self);
  const active = session.activeEnterpriseId || id.activeEnterpriseId;

  // Nothing to choose between: reachable by typing the URL, or by losing a
  // membership between sign-in and here.
  if (id.memberships.length <= 1) redirect(returnTo || "/");

  return (
    <main className="shell">
      <div className="card">
        <h1>Choose an enterprise</h1>
        <p className="muted" style={{ marginBottom: 20 }}>
          You belong to {id.memberships.length} enterprises. Pick the one to work
          in; you can switch any time from Settings.
        </p>

        {error === "switch_failed" && (
          <div className="auth-error" role="alert">
            Could not open that enterprise. You may no longer be a member.
          </div>
        )}
        {error === "missing_enterprise" && (
          <div className="auth-error" role="alert">Select an enterprise to continue.</div>
        )}

        <EnterprisePicker
          memberships={id.memberships}
          active={active}
          returnTo={returnTo}
        />
      </div>
    </main>
  );
}
