"use client";

import { useState } from "react";
import { usePathname } from "next/navigation";
import { Popover } from "@base-ui/react/popover";
import { enterpriseSwitchReturnTo } from "@/lib/console-nav";
import type { PaletteEnterprise } from "@/components/CommandPalette";

// Inline sidebar enterprise switcher built on Base UI Popover. When the caller
// belongs to a single enterprise it renders a quiet read-only badge; with two
// or more enterprises it opens a popover to switch directly from any page via
// the same native POST /api/auth/switch flow used in Settings.
export default function SidebarEnterpriseSwitcher({
  enterprises,
  activeEnterpriseId,
  activeName,
}: {
  enterprises: readonly PaletteEnterprise[];
  activeEnterpriseId: string;
  activeName: string;
}) {
  const pathname = usePathname() ?? "/";
  const returnTo = enterpriseSwitchReturnTo(pathname);
  const [open, setOpen] = useState(false);
  const [switching, setSwitching] = useState<string | null>(null);

  if (enterprises.length <= 1) {
    return (
      <code className="foot-ent" title={activeEnterpriseId}>
        {activeName || "-"}
      </code>
    );
  }

  return (
    <Popover.Root open={open} onOpenChange={setOpen}>
      <Popover.Trigger
        type="button"
        className="foot-ent-trigger"
        title={`${activeName || activeEnterpriseId} (${activeEnterpriseId}) — click to switch`}
        aria-label={`Switch enterprise (current: ${activeName || activeEnterpriseId})`}
      >
        <span className="foot-ent-name">{activeName || activeEnterpriseId || "-"}</span>
        <svg
          className="foot-ent-chev"
          viewBox="0 0 12 12"
          width="12"
          height="12"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M3.5 4.75L6 2.25L8.5 4.75" />
          <path d="M3.5 7.25L6 9.75L8.5 7.25" />
        </svg>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Positioner side="top" align="start" sideOffset={6}>
          <Popover.Popup className="ent-switcher-popup" aria-label="Switch enterprise">
            <div className="ent-switcher-head">Switch enterprise</div>
            <div className="ent-switcher-list">
              {enterprises.map((ent) => {
                const isCurrent = ent.enterpriseId === activeEnterpriseId;
                const isBusy = switching === ent.enterpriseId;
                if (isCurrent) {
                  return (
                    <div
                      key={ent.enterpriseId}
                      className="ent-switcher-item is-current"
                      aria-current="true"
                    >
                      <span className="ent-switcher-item-main">
                        <span className="ent-switcher-item-name">{ent.enterpriseName}</span>
                        <span className="ent-switcher-item-meta">
                          {ent.roleLabel} · Active
                        </span>
                      </span>
                      <svg
                        viewBox="0 0 14 14"
                        width="14"
                        height="14"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="2"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                        aria-hidden="true"
                      >
                        <path d="M2.5 7.5L5.5 10.5L11.5 3.5" />
                      </svg>
                    </div>
                  );
                }
                return (
                  <form
                    key={ent.enterpriseId}
                    action="/api/auth/switch"
                    method="post"
                    onSubmit={() => setSwitching(ent.enterpriseId)}
                  >
                    <input type="hidden" name="enterprise_id" value={ent.enterpriseId} />
                    <input type="hidden" name="return_to" value={returnTo} />
                    <button
                      type="submit"
                      className="ent-switcher-item"
                      disabled={switching !== null}
                    >
                      <span className="ent-switcher-item-main">
                        <span className="ent-switcher-item-name">{ent.enterpriseName}</span>
                        <span className="ent-switcher-item-meta">
                          {isBusy ? "Switching…" : ent.roleLabel}
                        </span>
                      </span>
                    </button>
                  </form>
                );
              })}
            </div>
          </Popover.Popup>
        </Popover.Positioner>
      </Popover.Portal>
    </Popover.Root>
  );
}
