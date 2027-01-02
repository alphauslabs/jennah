"use client";

import { useEffect, useId, useMemo, useRef, useState } from "react";
import { usePathname, useRouter } from "next/navigation";
import { Dialog } from "@base-ui/react/dialog";
import { enterpriseSwitchReturnTo } from "@/lib/console-nav";
import {
  filterCommands,
  groupCommands,
  nextCommandIndex,
  shouldToggleCommandPalette,
  type CommandItem,
} from "@/lib/command-palette";
import { OPEN_DIALOG_SELECTOR } from "@/lib/shortcuts";
import { serializeThemeCookie, type ThemePreference } from "@/lib/theme";
import { showToast } from "@/lib/toast";

export interface PaletteNavItem {
  id: string;
  label: string;
  href: string;
  keywords?: readonly string[];
}

export interface PaletteEnterprise {
  enterpriseId: string;
  enterpriseName: string;
  roleLabel: string;
}

function themeLabel(theme: ThemePreference): string {
  if (theme === "light") return "Light";
  if (theme === "dark") return "Dark";
  return "System";
}

function hasOtherOpenDialog(ownPopup: HTMLElement | null): boolean {
  const dialogs = document.querySelectorAll<HTMLElement>(OPEN_DIALOG_SELECTOR);
  for (const el of dialogs) {
    if (ownPopup && (el === ownPopup || ownPopup.contains(el))) continue;
    return true;
  }
  return false;
}

export default function CommandPalette({
  open,
  onOpenChange,
  navItems,
  activeNavId,
  enterprises,
  activeEnterpriseId,
  shortcutBadge = "⌘K",
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  navItems: readonly PaletteNavItem[];
  activeNavId: string;
  enterprises: readonly PaletteEnterprise[];
  activeEnterpriseId: string;
  shortcutBadge?: string;
}) {
  const router = useRouter();
  const pathname = usePathname() ?? "/";
  const switchReturnTo = enterpriseSwitchReturnTo(pathname);
  const [query, setQuery] = useState("");
  const [activeIndex, setActiveIndex] = useState(0);
  const inputRef = useRef<HTMLInputElement>(null);
  const popupRef = useRef<HTMLDivElement>(null);
  const switchFormRef = useRef<HTMLFormElement>(null);
  const switchInputRef = useRef<HTMLInputElement>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const listboxId = useId();

  useEffect(() => {
    function onKeyDown(e: KeyboardEvent) {
      if (!shouldToggleCommandPalette(e, hasOtherOpenDialog(popupRef.current))) return;
      e.preventDefault();
      onOpenChange(!open);
    }
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [open, onOpenChange]);

  const allItems = useMemo<CommandItem[]>(() => {
    const items: CommandItem[] = navItems.map((nav) => ({
      id: `nav:${nav.id}`,
      label: nav.label,
      group: "Navigate",
      subtitle: nav.href,
      keywords: nav.keywords,
      badge: nav.id === activeNavId ? "Current" : undefined,
      action: { kind: "navigate", href: nav.href },
    }));

    if (enterprises.length > 1) {
      for (const ent of enterprises) {
        if (ent.enterpriseId === activeEnterpriseId) continue;
        items.push({
          id: `ent:${ent.enterpriseId}`,
          label: ent.enterpriseName || ent.enterpriseId,
          group: "Switch enterprise",
          subtitle: ent.enterpriseId,
          badge: ent.roleLabel,
          keywords: ["enterprise", "switch", "tenant", "org", ent.enterpriseId, ent.roleLabel],
          action: { kind: "switch-enterprise", enterpriseId: ent.enterpriseId },
        });
      }
    }

    items.push(
      {
        id: "theme:light",
        label: "Switch to Light theme",
        group: "Appearance",
        keywords: ["theme", "color", "light", "bright", "day"],
        action: { kind: "theme", theme: "light" },
      },
      {
        id: "theme:dark",
        label: "Switch to Dark theme",
        group: "Appearance",
        keywords: ["theme", "color", "dark", "night"],
        action: { kind: "theme", theme: "dark" },
      },
      {
        id: "theme:system",
        label: "Follow System theme",
        group: "Appearance",
        keywords: ["theme", "color", "system", "auto", "os"],
        action: { kind: "theme", theme: "system" },
      },
      {
        id: "ext:docs",
        label: "Open Documentation",
        group: "Resources",
        subtitle: "getjennah.alphaus.cloud/docs/",
        badge: "↗",
        keywords: ["docs", "help", "guide", "manual"],
        action: {
          kind: "navigate",
          href: "https://getjennah.alphaus.cloud/docs/",
          external: true,
        },
      },
      {
        id: "ext:api",
        label: "Open API Reference",
        group: "Resources",
        subtitle: "getjennah.alphaus.cloud/api/",
        badge: "↗",
        keywords: ["api", "reference", "openapi", "sdk", "rest", "grpc"],
        action: {
          kind: "navigate",
          href: "https://getjennah.alphaus.cloud/api/",
          external: true,
        },
      },
    );

    return items;
  }, [navItems, activeNavId, enterprises, activeEnterpriseId]);

  const filtered = useMemo(() => filterCommands(allItems, query), [allItems, query]);
  const grouped = useMemo(() => groupCommands(filtered), [filtered]);
  const clampedIndex = filtered.length === 0 ? -1 : Math.min(activeIndex, filtered.length - 1);

  useEffect(() => {
    if (!open) {
      setQuery("");
      setActiveIndex(0);
    }
  }, [open]);

  useEffect(() => {
    if (!open || clampedIndex < 0) return;
    const item = filtered[clampedIndex];
    if (!item || !listRef.current) return;
    const el = listRef.current.querySelector<HTMLElement>(
      `[data-cmd-id="${CSS.escape(item.id)}"]`,
    );
    el?.scrollIntoView({ block: "nearest" });
  }, [open, clampedIndex, filtered]);

  function execute(item: CommandItem) {
    onOpenChange(false);
    switch (item.action.kind) {
      case "navigate":
        if (item.action.external) {
          window.open(item.action.href, "_blank", "noopener,noreferrer");
        } else {
          router.push(item.action.href);
        }
        return;
      case "theme": {
        const next = item.action.theme;
        document.documentElement.dataset.theme = next;
        document.cookie = serializeThemeCookie(next, window.location.protocol === "https:");
        window.dispatchEvent(new CustomEvent("jennah:theme-change", { detail: next }));
        showToast(`Theme set to ${themeLabel(next)}`, "info");
        return;
      }
      case "switch-enterprise": {
        if (switchInputRef.current && switchFormRef.current) {
          switchInputRef.current.value = item.action.enterpriseId;
          switchFormRef.current.submit();
        }
        return;
      }
    }
  }

  let flatIdx = 0;

  return (
    <>
      <form
        ref={switchFormRef}
        action="/api/auth/switch"
        method="post"
        style={{ display: "none" }}
        aria-hidden="true"
      >
        <input ref={switchInputRef} type="hidden" name="enterprise_id" defaultValue="" />
        <input type="hidden" name="return_to" value={switchReturnTo} />
      </form>

      <Dialog.Root open={open} onOpenChange={onOpenChange}>
        <Dialog.Portal>
          <Dialog.Backdrop className="dialog-backdrop" />
          <Dialog.Viewport className="dialog-viewport cmd-viewport">
            <Dialog.Popup
              ref={popupRef}
              className="cmd-dialog"
              initialFocus={inputRef}
              aria-label="Command palette"
            >
              <Dialog.Title className="sr-only">Command palette</Dialog.Title>
              <div className="cmd-input-row">
                <svg
                  className="cmd-search-icon"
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
                <input
                  ref={inputRef}
                  type="text"
                  className="cmd-input"
                  placeholder="Jump to page, switch enterprise, or change theme…"
                  aria-label="Filter commands"
                  aria-controls={listboxId}
                  aria-activedescendant={
                    clampedIndex >= 0 && filtered[clampedIndex]
                      ? `${listboxId}-${filtered[clampedIndex].id}`
                      : undefined
                  }
                  value={query}
                  onChange={(e) => {
                    setQuery(e.target.value);
                    setActiveIndex(0);
                  }}
                  onKeyDown={(e) => {
                    if (e.key === "ArrowDown") {
                      e.preventDefault();
                      setActiveIndex((idx) => nextCommandIndex(idx, 1, filtered.length));
                    } else if (e.key === "ArrowUp") {
                      e.preventDefault();
                      setActiveIndex((idx) => nextCommandIndex(idx, -1, filtered.length));
                    } else if (e.key === "Enter") {
                      if (clampedIndex >= 0 && filtered[clampedIndex]) {
                        e.preventDefault();
                        execute(filtered[clampedIndex]);
                      }
                    }
                  }}
                />
                <kbd className="cmd-kbd">Esc</kbd>
              </div>

              <div
                ref={listRef}
                id={listboxId}
                className="cmd-list"
                role="listbox"
                aria-label="Commands"
              >
                {grouped.length === 0 ? (
                  <div className="cmd-empty muted">No matching commands for &ldquo;{query}&rdquo;.</div>
                ) : (
                  grouped.map(({ group, items }) => (
                    <div key={group} className="cmd-group">
                      <div className="cmd-group-label">{group}</div>
                      {items.map((item) => {
                        const idx = flatIdx++;
                        const isActive = idx === clampedIndex;
                        return (
                          <button
                            key={item.id}
                            id={`${listboxId}-${item.id}`}
                            data-cmd-id={item.id}
                            type="button"
                            role="option"
                            aria-selected={isActive}
                            className={isActive ? "cmd-item is-active" : "cmd-item"}
                            onMouseEnter={() => setActiveIndex(idx)}
                            onClick={() => execute(item)}
                          >
                            <span className="cmd-item-main">
                              <span className="cmd-item-label">{item.label}</span>
                              {item.subtitle && (
                                <span className="cmd-item-sub">{item.subtitle}</span>
                              )}
                            </span>
                            {item.badge && <span className="cmd-item-badge">{item.badge}</span>}
                          </button>
                        );
                      })}
                    </div>
                  ))
                )}
              </div>

              <div className="cmd-foot">
                <span>
                  <kbd className="cmd-kbd">↑</kbd> <kbd className="cmd-kbd">↓</kbd> Navigate
                </span>
                <span>
                  <kbd className="cmd-kbd">↵</kbd> Select
                </span>
                <span>
                  <kbd className="cmd-kbd">{shortcutBadge}</kbd> Toggle
                </span>
              </div>
            </Dialog.Popup>
          </Dialog.Viewport>
        </Dialog.Portal>
      </Dialog.Root>
    </>
  );
}
