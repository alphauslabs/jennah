"use client";

import { useEffect, useState, type ReactNode } from "react";
import Link from "next/link";
import { useSearchParams } from "next/navigation";
import { Tabs } from "@base-ui/react/tabs";

export type SettingsTab = "general" | "keys" | "ai" | "cli";

function normalizeSettingsTab(raw?: string | null): SettingsTab {
  if (raw === "keys" || raw === "ai" || raw === "cli") return raw;
  return "general";
}

// Organizes the Settings page into focused horizontal tabs so General
// (enterprise, account, switcher), API keys, AI & memory (formation model
// + vocabulary), and CLI setup don't require scrolling a long vertical card
// stack, while linking directly to the /mcp host setup page.
export default function SettingsTabs({
  generalSlot,
  keysSlot,
  aiSlot,
  cliSlot,
}: {
  generalSlot: ReactNode;
  keysSlot: ReactNode;
  aiSlot: ReactNode;
  cliSlot: ReactNode;
}) {
  const searchParams = useSearchParams();
  const urlTab: SettingsTab =
    searchParams.get("error") === "switch_failed"
      ? "general"
      : normalizeSettingsTab(searchParams.get("tab"));
  const [tab, setTab] = useState<SettingsTab>(urlTab);

  useEffect(() => {
    setTab(urlTab);
  }, [urlTab]);

  function selectTab(next: SettingsTab) {
    setTab(next);
    if (typeof window !== "undefined") {
      const url = new URL(window.location.href);
      if (next === "general") url.searchParams.delete("tab");
      else url.searchParams.set("tab", next);
      window.history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
  }

  return (
    <Tabs.Root
      value={tab}
      onValueChange={(next) => selectTab(next as SettingsTab)}
    >
      <div className="page-tabs-bar">
        <Tabs.List className="page-tabs" aria-label="Settings sections">
          <Tabs.Tab value="general" className="page-tab">
            General
          </Tabs.Tab>
          <Tabs.Tab value="keys" className="page-tab">
            API keys
          </Tabs.Tab>
          <Tabs.Tab value="ai" className="page-tab">
            AI &amp; memory
          </Tabs.Tab>
          <Tabs.Tab value="cli" className="page-tab">
            CLI
          </Tabs.Tab>
        </Tabs.List>
        <Link className="page-tab-link" href="/mcp">
          Connect via MCP →
        </Link>
      </div>

      <Tabs.Panel value="general" keepMounted>
        {generalSlot}
      </Tabs.Panel>
      <Tabs.Panel value="keys" keepMounted>
        {keysSlot}
      </Tabs.Panel>
      <Tabs.Panel value="ai" keepMounted>
        {aiSlot}
      </Tabs.Panel>
      <Tabs.Panel value="cli" keepMounted>
        {cliSlot}
      </Tabs.Panel>
    </Tabs.Root>
  );
}
