"use client";

import { useState } from "react";
import { serializeSidebarCookie } from "@/lib/sidebar";

export default function ConsoleFrame({
  initialCollapsed,
  wide,
  nav,
  footer,
  children,
}: {
  initialCollapsed: boolean;
  wide?: boolean;
  nav: React.ReactNode;
  footer: React.ReactNode;
  children: React.ReactNode;
}) {
  const [collapsed, setCollapsed] = useState(initialCollapsed);

  function toggle() {
    const next = !collapsed;
    setCollapsed(next);
    document.cookie = serializeSidebarCookie(next, window.location.protocol === "https:");
  }

  const label = collapsed ? "Expand menu" : "Collapse menu";

  return (
    <div className={collapsed ? "console is-collapsed" : "console"}>
      <aside className="sidebar" aria-label="Console navigation">
        <div className="sidebar-brand">
          <span className="brand-mark" aria-hidden="true" />
          <span className="brand-name">Jennah</span>
          <button
            type="button"
            className="sidebar-toggle"
            aria-label={label}
            aria-expanded={!collapsed}
            title={label}
            onClick={toggle}
          >
            <svg
              viewBox="0 0 24 24"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.75"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <rect x="3" y="4" width="18" height="16" rx="2" />
              <path d="M9 4v16" />
              {collapsed ? <path d="M14 9l3 3-3 3" /> : <path d="M16 9l-3 3 3 3" />}
            </svg>
          </button>
        </div>

        {nav}
        {footer}
      </aside>

      <main className={wide ? "content wide" : "content"}>{children}</main>
    </div>
  );
}
