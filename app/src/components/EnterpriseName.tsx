"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import { showToast } from "@/lib/toast";
import InlineCopy from "@/components/InlineCopy";

// EnterpriseName is the admin-only rename control for the active enterprise. It
// POSTs to /api/enterprise, then router.refresh()es so the new name propagates
// everywhere it's shown (the sidebar switcher and the memberships list, both
// server-rendered from the identity). Non-admins never see this; the parent
// gates on role.
//
// It also owns the "You're working in X" line, so the section you just typed in
// always shows the name the backend confirmed. WhoAmI reads memberships at
// bounded staleness (15s by default), so the refresh right after a save can
// legitimately return the pre-rename name; `saved` covers that window. The
// sidebar and switcher still lag until the read catches up.
export default function EnterpriseName({
  initialName,
  enterpriseId,
}: {
  initialName: string;
  enterpriseId: string;
}) {
  const router = useRouter();
  const [name, setName] = useState(initialName);
  const [saved, setSaved] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Drop the optimistic name once the server's value moves: either it caught up
  // to our write, or someone else renamed the enterprise and their name wins.
  // Adjusting during render (rather than in an effect) keeps the stale value from
  // painting for a frame.
  const [prevInitial, setPrevInitial] = useState(initialName);
  if (prevInitial !== initialName) {
    setSaved(null);
    // Only follow the server into the input when there's no edit in progress.
    if (name === prevInitial) setName(initialName);
    setPrevInitial(initialName);
  }

  const current = saved ?? initialName;
  const trimmed = name.trim();
  const dirty = trimmed !== current && trimmed.length > 0;

  async function save(e: React.FormEvent) {
    e.preventDefault();
    if (!dirty || busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/enterprise", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: trimmed }),
      });
      if (!res.ok) {
        setError(
          res.status === 403
            ? "Only an enterprise admin can rename it."
            : "Could not save the name.",
        );
        return;
      }
      // The response carries the committed name, strictly fresher than anything
      // a bounded-staleness WhoAmI can return, so seed the display from it.
      const body = await res.json().catch(() => null);
      const confirmed = body?.enterprise?.name;
      setSaved(typeof confirmed === "string" && confirmed ? confirmed : trimmed);
      showToast("Enterprise name updated");
      router.refresh();
    } catch {
      setError("Could not save the name.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <div>
      <p className="muted" style={{ marginTop: 0 }}>
        You&apos;re working in <strong>{current || enterpriseId || "-"}</strong>{" "}
        (<InlineCopy value={enterpriseId} label="enterprise ID" />).
      </p>
      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 16 }}>
          {error}
        </div>
      )}
      <form className="key-create" onSubmit={save}>
        <input
          className="input enterprise-name-input"
          type="text"
          value={name}
          maxLength={256}
          aria-label={`Name for ${enterpriseId}`}
          onChange={(e) => setName(e.target.value)}
          disabled={busy}
        />
        <button className="btn primary" type="submit" disabled={!dirty || busy}>
          {busy ? "Saving…" : "Save"}
        </button>
      </form>
    </div>
  );
}
