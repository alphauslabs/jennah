"use client";

import { useRef, useState } from "react";
import type { JoinableEnterprise } from "@/lib/backend";

interface Props {
  enterprises: JoinableEnterprise[];
  title?: string;
  returnTo?: string;
}

export default function JoinableEnterprises({
  enterprises,
  title = "Teams you can join",
  returnTo,
}: Props) {
  const [joining, setJoining] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [joinedId, setJoinedId] = useState<string | null>(null);
  const switchFormRef = useRef<HTMLFormElement | null>(null);

  if (enterprises.length === 0) return null;

  async function join(ent: JoinableEnterprise) {
    if (joining) return;
    setError(null);
    setJoining(ent.enterpriseId);
    try {
      const res = await fetch(
        `/api/joinable-enterprises/${encodeURIComponent(ent.enterpriseId)}/join`,
        { method: "POST" },
      );
      const j = (await res.json().catch(() => ({}))) as { message?: string };
      if (!res.ok) {
        throw new Error(
          j.message ||
            "Could not join this enterprise. Ask an enterprise administrator for help.",
        );
      }
      setJoinedId(ent.enterpriseId);
      // Wait a tick so the hidden input carries the joined enterprise_id, then
      // reuse the existing /api/auth/switch flow to re-mint the session cookie.
      requestAnimationFrame(() => {
        switchFormRef.current?.submit();
      });
    } catch (err) {
      setError(
        err instanceof Error
          ? err.message
          : "Could not join this enterprise. Ask an enterprise administrator for help.",
      );
      setJoining(null);
    }
  }

  return (
    <div style={{ marginTop: 16 }}>
      <h3>{title}</h3>
      <p className="muted" style={{ marginTop: 0 }}>
        Verified enterprises matching your organization domain. Joining adds you as a{" "}
        <code>member</code>.
      </p>
      {error && <p className="auth-error" role="alert">{error}</p>}
      {enterprises.map((ent) => (
        <div className="row" key={ent.enterpriseId}>
          <div>
            <div style={{ fontWeight: 600 }}>{ent.name || ent.enterpriseId}</div>
            <p className="muted" style={{ margin: 0 }}>
              <code>{ent.enterpriseId}</code> · {ent.domain}
            </p>
          </div>
          <button
            className="btn primary small"
            type="button"
            onClick={() => join(ent)}
            disabled={joining !== null}
          >
            {joining === ent.enterpriseId ? "Joining…" : "Join"}
          </button>
        </div>
      ))}
      <form ref={switchFormRef} action="/api/auth/switch" method="post" style={{ display: "none" }}>
        <input type="hidden" name="enterprise_id" value={joinedId ?? ""} />
        {returnTo ? <input type="hidden" name="return_to" value={returnTo} /> : null}
      </form>
    </div>
  );
}
