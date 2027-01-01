"use client";

import { useState } from "react";
import { serializeSidebarCookie } from "@/lib/sidebar";
import SearchShortcut from "@/components/SearchShortcut";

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
  const [mobileOpen, setMobileOpen] = useState(false);

  function toggle() {
    const next = !collapsed;
    setCollapsed(next);
    document.cookie = serializeSidebarCookie(next, window.location.protocol === "https:");
  }

  const label = collapsed ? "Expand menu" : "Collapse menu";
  const mobileLabel = mobileOpen ? "Close navigation menu" : "Open navigation menu";

  return (
    <div className={collapsed ? "console is-collapsed" : "console"}>
      <aside
        className={mobileOpen ? "sidebar is-mobile-open" : "sidebar"}
        aria-label="Console navigation"
      >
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
          <button
            type="button"
            className="mobile-nav-toggle"
            aria-label={mobileLabel}
            aria-expanded={mobileOpen}
            title={mobileLabel}
            onClick={() => setMobileOpen((o) => !o)}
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
              {mobileOpen ? (
                <>
                  <path d="M18 6L6 18" />
                  <path d="M6 6l12 12" />
                </>
              ) : (
                <>
                  <path d="M4 7h16" />
                  <path d="M4 12h16" />
                  <path d="M4 17h16" />
                </>
              )}
            </svg>
          </button>
        </div>

        <div
          className="sidebar-nav-wrap"
          onClick={(e) => {
            if ((e.target as HTMLElement | null)?.closest("a")) setMobileOpen(false);
          }}
        >
          {nav}
        </div>
        {footer}
      </aside>

      <main className={wide ? "content wide" : "content"}>{children}</main>
      <SearchShortcut />
    </div>
  );
}
