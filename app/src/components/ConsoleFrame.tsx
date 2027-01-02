"use client";

import { useEffect, useState } from "react";
import { usePathname } from "next/navigation";
import { resolveConsoleRoute } from "@/lib/console-nav";
import { serializeSidebarCookie } from "@/lib/sidebar";
import {
  commandPaletteShortcutLabel,
  isApplePlatform,
} from "@/lib/command-palette";
import SearchShortcut from "@/components/SearchShortcut";
import CommandPalette, {
  type PaletteEnterprise,
  type PaletteNavItem,
} from "@/components/CommandPalette";
import Tooltip, { SidebarCollapsedProvider } from "@/components/Tooltip";

export default function ConsoleFrame({
  initialCollapsed,
  wide,
  canReadGateway = true,
  nav,
  footer,
  paletteNavItems = [],
  activeNavId,
  paletteEnterprises = [],
  activeEnterpriseId = "",
  children,
}: {
  initialCollapsed: boolean;
  wide?: boolean;
  canReadGateway?: boolean;
  nav: React.ReactNode;
  footer: React.ReactNode;
  paletteNavItems?: readonly PaletteNavItem[];
  activeNavId?: string;
  paletteEnterprises?: readonly PaletteEnterprise[];
  activeEnterpriseId?: string;
  children: React.ReactNode;
}) {
  const pathname = usePathname() ?? "/";
  const routeMeta = resolveConsoleRoute(pathname, paletteNavItems, { canReadGateway });
  const resolvedWide = wide ?? routeMeta.wide;
  const resolvedActiveNavId = activeNavId ?? routeMeta.activeNav;
  const [collapsed, setCollapsed] = useState(initialCollapsed);
  const [mobileOpen, setMobileOpen] = useState(false);
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [shortcut, setShortcut] = useState({
    badge: "⌘K",
    tooltip: "Quick jump (⌘K / Ctrl+K)",
  });

  useEffect(() => {
    const navObj = navigator as Navigator & { userAgentData?: { platform?: string } };
    const apple = isApplePlatform(
      navObj.userAgentData?.platform || navigator.platform,
      navigator.userAgent,
    );
    setShortcut(commandPaletteShortcutLabel(apple));
  }, []);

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
          <Tooltip content={label} side="right">
            <button
              type="button"
              className="sidebar-toggle"
              aria-label={label}
              aria-expanded={!collapsed}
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
          </Tooltip>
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

        <div className="sidebar-cmd-wrap">
          <Tooltip content={shortcut.tooltip} side="right" disabled={!collapsed}>
            <button
              type="button"
              className="sidebar-cmd-btn"
              aria-label="Open command palette"
              aria-keyshortcuts="Meta+K Control+K"
              onClick={() => {
                setMobileOpen(false);
                setPaletteOpen(true);
              }}
            >
              <svg
                className="nav-icon"
                viewBox="0 0 24 24"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.75"
                strokeLinecap="round"
                strokeLinejoin="round"
                aria-hidden="true"
              >
                <circle cx="11" cy="11" r="7" />
                <path d="M21 21l-4.35-4.35" />
              </svg>
              <span className="sidebar-cmd-label">Quick jump…</span>
              <kbd className="cmd-kbd sidebar-cmd-kbd">{shortcut.badge}</kbd>
            </button>
          </Tooltip>
        </div>

        <SidebarCollapsedProvider collapsed={collapsed}>
          <div
            className="sidebar-nav-wrap"
            onClick={(e) => {
              if ((e.target as HTMLElement | null)?.closest("a")) setMobileOpen(false);
            }}
          >
            {nav}
          </div>
          {footer}
        </SidebarCollapsedProvider>
      </aside>

      <main className={resolvedWide ? "content wide" : "content"}>{children}</main>
      <SearchShortcut />
      <CommandPalette
        open={paletteOpen}
        onOpenChange={setPaletteOpen}
        navItems={paletteNavItems}
        activeNavId={resolvedActiveNavId}
        enterprises={paletteEnterprises}
        activeEnterpriseId={activeEnterpriseId}
        shortcutBadge={shortcut.badge}
      />
    </div>
  );
}
