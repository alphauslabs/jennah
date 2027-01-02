"use client";

import { useState } from "react";
import type { Membership } from "@/lib/backend";
import { membershipRoleLabel } from "@/lib/format";
import Checkbox from "@/components/Checkbox";

// EnterprisePicker is the post-login chooser: one radio per membership, a
// "remember" box, and a single Continue button that POSTs to /api/auth/switch.
//
// One form with radios rather than a Switch button per row (the Settings
// switcher's shape): the remember box applies to whichever enterprise is chosen,
// and an unchecked box must submit WITH the choice; a control outside the row's
// form could not. It also lets the active enterprise be a real option ("keep
// working in this one"), which is what makes the prompt answerable in one click
// without a separate dismiss.
//
// The submit is a native form POST, like every other mutation in this console: the
// server re-mints the session and redirects, so we only flag the form busy so the
// button can't be pressed twice while the browser navigates away.
export default function EnterprisePicker({
  memberships,
  active,
  returnTo,
}: {
  memberships: Membership[];
  active: string;
  returnTo: string;
}) {
  const [choice, setChoice] = useState(
    // Default to the enterprise the login already landed in, so Continue with no
    // interaction is a no-op rather than a surprise switch.
    memberships.some((m) => m.enterpriseId === active)
      ? active
      : (memberships[0]?.enterpriseId ?? ""),
  );
  const [busy, setBusy] = useState(false);

  return (
    <form action="/api/auth/switch" method="post" onSubmit={() => setBusy(true)}>
      <input type="hidden" name="from_prompt" value="1" />
      {returnTo && <input type="hidden" name="return_to" value={returnTo} />}

      {/* NEVER disable these inputs on submit. React flushes the onSubmit state
          update synchronously during the discrete submit event, so `disabled`
          would land on the DOM BEFORE the browser serializes the form — and a
          disabled control is omitted from the submission. Doing that dropped
          enterprise_id and remember entirely and the route answered
          missing_enterprise. The busy lock is the submit button plus
          .picker-lock (pointer-events, which does not affect serialization). */}
      <div className={busy ? "picker picker-lock" : "picker"}>
        {memberships.map((m) => (
          <label className="picker-row" key={m.enterpriseId}>
            <input
              type="radio"
              name="enterprise_id"
              value={m.enterpriseId}
              checked={choice === m.enterpriseId}
              onChange={() => setChoice(m.enterpriseId)}
            />
            <span className="picker-body">
              <span className="picker-name">
                {m.enterpriseName || m.enterpriseId}
              </span>
              <span className="muted picker-meta">
                <code>{m.enterpriseId}</code>{" "}
                <span className="tag">{membershipRoleLabel(m)}</span>{" "}
                {m.enterpriseId === active && (
                  <span className="tag tag-active">Signed in here</span>
                )}
              </span>
            </span>
          </label>
        ))}
      </div>

      <label
        className={
          busy ? "perm-item picker-remember picker-lock" : "perm-item picker-remember"
        }
      >
        <Checkbox name="remember" value="1" />
        <span>Remember this choice and skip this step next time</span>
      </label>

      <div className="switch-action picker-actions">
        <button className="btn primary" type="submit" disabled={busy || !choice}>
          {busy ? "Continuing…" : "Continue"}
        </button>
        {busy && (
          <span className="spinner" role="status" aria-label="Opening enterprise" />
        )}
      </div>
    </form>
  );
}
