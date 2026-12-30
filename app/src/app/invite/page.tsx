import type { Metadata } from "next";
import Link from "next/link";
import { getSession, isAuthenticated } from "@/lib/session";
import AcceptInvite from "@/components/AcceptInvite";

export const metadata: Metadata = { title: "Join enterprise" };
export const dynamic = "force-dynamic";

// /invite?token=... is the invitee's landing page for a shared invite link. The
// invitee must be signed in (into whichever account they want to join with); the
// token is the capability, and acceptance happens through the BFF accept route.
export default async function InvitePage({
  searchParams,
}: {
  searchParams: Promise<{ token?: string }>;
}) {
  const { token } = await searchParams;
  const session = await getSession();
  const authed = isAuthenticated(session);

  return (
    <main className="auth shell">
      <div className="auth-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>

        <h1 className="auth-title">Join an enterprise</h1>

        {!token ? (
          <p className="auth-sub">
            This invitation link is missing its token. Ask whoever invited you to
            share the full link again.
          </p>
        ) : !authed ? (
          <>
            <p className="auth-sub">
              Sign in with the account you want to join with. We&apos;ll bring
              you right back here to accept.
            </p>
            <div className="stack">
              <Link
                className="btn provider"
                href={`/login?returnTo=${encodeURIComponent(`/invite?token=${token}`)}`}
              >
                Sign in to continue
              </Link>
            </div>
          </>
        ) : (
          <AcceptInvite token={token} />
        )}
      </div>
    </main>
  );
}
