"use client";

import { useState } from "react";
import type { Membership } from "@/lib/backend";
import { membershipRoleLabel } from "@/lib/format";

// EnterpriseSwitcher renders the memberships list and its per-row Switch
// controls. The switch itself is a native form POST to /api/auth/switch (the
// server re-mints the session and redirects); re-minting the token plus the
// full-page navigation takes a beat, so we flag the clicked row busy on submit
// to show a spinner and disable every switch button until the browser
// navigates away. We don't preventDefault: the native POST still carries the
// request, and the new page render tears this component down, clearing state.
export default function EnterpriseSwitcher({
  memberships,
  active,
}: {
  memberships: Membership[];
  active: string;
}) {
  const [switching, setSwitching] = useState<string | null>(null);

  if (memberships.length === 0) {
    return (
      <p className="muted" style={{ marginBottom: 0 }}>
        No memberships found.
      </p>
    );
  }

  return (
    <>
      {memberships.map((m) => (
        <div className="row" key={m.enterpriseId}>
          <div>
            <div style={{ fontWeight: 600 }}>
              {m.enterpriseName || m.enterpriseId}
            </div>
            <p className="muted" style={{ margin: 0 }}>
              <code>{m.enterpriseId}</code>{" "}
              <span className="tag">{membershipRoleLabel(m)}</span>{" "}
              {m.enterpriseId === active && (
                <span className="tag tag-active">Active</span>
              )}
            </p>
          </div>
          {m.enterpriseId !== active && (
            <form
              action="/api/auth/switch"
              method="post"
              onSubmit={() => setSwitching(m.enterpriseId)}
            >
              <input type="hidden" name="enterprise_id" value={m.enterpriseId} />
              <div className="switch-action">
                <button
                  className="btn primary small"
                  type="submit"
                  disabled={switching !== null}
                >
                  {switching === m.enterpriseId ? "Switching…" : "Switch"}
                </button>
                {switching === m.enterpriseId && (
                  <span
                    className="spinner"
                    role="status"
                    aria-label="Switching enterprise"
                  />
                )}
              </div>
            </form>
          )}
        </div>
      ))}
    </>
  );
}
