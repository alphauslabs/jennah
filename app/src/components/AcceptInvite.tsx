"use client";

import { useState } from "react";

type Result = { enterpriseId: string; role: string; alreadyMember: boolean };

// AcceptInvite accepts a shared invite token for the signed-in caller via the
// BFF's /api/invitations/accept route (the browser never calls the jennah
// backend directly). On success it offers to switch the active enterprise into
// the newly joined one (a form POST to /api/auth/switch).
export default function AcceptInvite({ token }: { token: string }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<Result | null>(null);

  async function accept() {
    if (busy) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch("/api/invitations/accept", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ token }),
      });
      if (res.status === 404) throw new Error("This invitation is invalid, expired, or already used.");
      if (res.status === 401) throw new Error("Your session expired. Please sign in again.");
      if (!res.ok) throw new Error(`Could not accept the invitation (${res.status}).`);
      setResult((await res.json()) as Result);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not accept the invitation.");
    } finally {
      setBusy(false);
    }
  }

  if (result) {
    return (
      <div>
        <p className="auth-sub">
          {result.alreadyMember
            ? "You're already a member of this enterprise."
            : "You've joined the enterprise."}
        </p>
        <div className="stack">
          {/* Switch the active session into the joined enterprise. */}
          <form action="/api/auth/switch" method="post">
            <input type="hidden" name="enterprise_id" value={result.enterpriseId} />
            <button className="btn primary" type="submit" style={{ width: "100%" }}>
              Switch to this enterprise
            </button>
          </form>
          <a className="btn" href="/">
            Go to the console
          </a>
        </div>
      </div>
    );
  }

  return (
    <div>
      <p className="auth-sub">
        Accept this invitation to join the enterprise with your current account.
      </p>
      {error && <div className="auth-error" role="alert">{error}</div>}
      <div className="stack">
        <button className="btn primary" type="button" onClick={accept} disabled={busy}>
          {busy ? "Working…" : "Accept invitation"}
        </button>
      </div>
    </div>
  );
}
