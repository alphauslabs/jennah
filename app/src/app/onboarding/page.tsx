import type { Metadata } from "next";
import { redirect } from "next/navigation";
import { getSession, isAuthenticated } from "@/lib/session";
import { accessTokenFresh } from "@/lib/auth";
import { refreshPagePath } from "@/lib/authcore";
import { safeLocalPath } from "@/lib/http";
import * as backend from "@/lib/backend";
import JoinableEnterprises from "@/components/JoinableEnterprises";

export const metadata: Metadata = { title: "Welcome" };
export const dynamic = "force-dynamic";

// Shown right after a first-time signup: the backend created the user's own
// enterprise and made them its root. Purely a welcome step; everything works
// without it. A `returnTo` (e.g. a pending /invite link) is carried through so
// "Continue" lands the new user where they were headed.
export default async function OnboardingPage({
  searchParams,
}: {
  searchParams: Promise<{ returnTo?: string }>;
}) {
  const { returnTo: rawReturnTo } = await searchParams;
  const returnTo = safeLocalPath(rawReturnTo, "");

  const session = await getSession();
  if (!isAuthenticated(session)) redirect("/login");
  if (!accessTokenFresh(session)) {
    const to = returnTo ? `/onboarding?returnTo=${encodeURIComponent(returnTo)}` : "/onboarding";
    redirect(refreshPagePath(to));
  }

  let id: backend.Identity | null = null;
  try {
    id = await backend.whoami(session.accessToken!);
  } catch {
    // non-fatal; still show the welcome
  }
  const joinable = await backend.listJoinableEnterprises(session.accessToken!).catch(() => []);
  const enterprise = session.activeEnterpriseId || id?.activeEnterpriseId || "";
  const enterpriseName =
    id?.memberships.find((m) => m.enterpriseId === enterprise)?.enterpriseName ?? "";
  const enterpriseLabel = enterpriseName || enterprise;

  return (
    <main className="shell">
      <div className="card banner">
        <h1>Welcome to Jennah</h1>
        <p style={{ marginBottom: 0 }}>
          We created your enterprise{enterpriseLabel ? " " : ""}
          {enterpriseLabel && <strong>{enterpriseLabel}</strong>}
          {enterpriseName && enterprise ? <> (<code>{enterprise}</code>)</> : null} and
          made you its <strong>root</strong>. You can invite teammates later.
        </p>
      </div>
      {joinable.length > 0 && (
        <div className="card">
          <JoinableEnterprises enterprises={joinable} returnTo={returnTo || "/"} />
        </div>
      )}
      <div className="card">
        <a className="btn primary" href={returnTo || "/"}>
          {returnTo ? "Continue" : "Continue to your console"}
        </a>
      </div>
    </main>
  );
}
