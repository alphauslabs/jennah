"use client";

import { useEffect } from "react";
import { refreshApiPath } from "@/lib/authcore";

export default function RefreshBounce({ to }: { to: string }) {
  const href = refreshApiPath(to);

  useEffect(() => {
    window.location.replace(href);
  }, [href]);

  return (
    <main className="auth shell">
      <div className="auth-card">
        <div className="brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
        </div>
        <p className="muted" style={{ margin: "12px 0 0" }}>
          Refreshing your session...
        </p>
        <noscript>
          <p className="muted" style={{ margin: "12px 0 0" }}>
            <a href={href}>Continue</a>
          </p>
        </noscript>
      </div>
    </main>
  );
}
