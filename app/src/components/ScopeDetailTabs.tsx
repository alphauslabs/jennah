"use client";

import { useEffect, useState, type ReactNode } from "react";
import { useSearchParams } from "next/navigation";
import { Tabs } from "@base-ui/react/tabs";

export type ScopeDetailTab = "memory" | "vocabulary" | "connect" | "danger";

function normalizeScopeTab(
  raw: string | null | undefined,
  available: readonly ScopeDetailTab[],
): ScopeDetailTab {
  if (raw && available.includes(raw as ScopeDetailTab)) {
    return raw as ScopeDetailTab;
  }
  return available[0] ?? "vocabulary";
}

// Shared tabbed workspace for Agent memory and Subject detail pages, matching
// the horizontal Base UI Tabs grammar used across Datasets, Settings, and Team
// so Memory inspection starts immediately above the fold.
export default function ScopeDetailTabs({
  memorySlot,
  vocabularySlot,
  connectSlot,
  dangerSlot,
}: {
  memorySlot?: ReactNode;
  vocabularySlot: ReactNode;
  connectSlot?: ReactNode;
  dangerSlot?: ReactNode;
}) {
  const available: ScopeDetailTab[] = [
    ...(memorySlot ? (["memory"] as const) : []),
    "vocabulary",
    ...(connectSlot ? (["connect"] as const) : []),
    ...(dangerSlot ? (["danger"] as const) : []),
  ];
  const defaultTab = available[0] ?? "vocabulary";

  const searchParams = useSearchParams();
  const urlTab = normalizeScopeTab(searchParams.get("tab"), available);
  const [tab, setTab] = useState<ScopeDetailTab>(urlTab);

  useEffect(() => {
    setTab(urlTab);
  }, [urlTab]);

  function selectTab(next: ScopeDetailTab) {
    setTab(next);
    if (typeof window !== "undefined") {
      const url = new URL(window.location.href);
      if (next === defaultTab) url.searchParams.delete("tab");
      else url.searchParams.set("tab", next);
      window.history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
  }

  return (
    <Tabs.Root
      value={tab}
      onValueChange={(next) => selectTab(next as ScopeDetailTab)}
    >
      <div className="page-tabs-bar">
        <Tabs.List className="page-tabs" aria-label="Scope sections">
          {memorySlot && (
            <Tabs.Tab value="memory" className="page-tab">
              Memory
            </Tabs.Tab>
          )}
          <Tabs.Tab value="vocabulary" className="page-tab">
            Vocabulary
          </Tabs.Tab>
          {connectSlot && (
            <Tabs.Tab value="connect" className="page-tab">
              Connect
            </Tabs.Tab>
          )}
          {dangerSlot && (
            <Tabs.Tab value="danger" className="page-tab page-tab--danger">
              Danger zone
            </Tabs.Tab>
          )}
        </Tabs.List>
      </div>

      {memorySlot && (
        <Tabs.Panel value="memory" keepMounted>
          {memorySlot}
        </Tabs.Panel>
      )}
      <Tabs.Panel value="vocabulary" keepMounted>
        {vocabularySlot}
      </Tabs.Panel>
      {connectSlot && (
        <Tabs.Panel value="connect" keepMounted>
          {connectSlot}
        </Tabs.Panel>
      )}
      {dangerSlot && (
        <Tabs.Panel value="danger" keepMounted>
          {dangerSlot}
        </Tabs.Panel>
      )}
    </Tabs.Root>
  );
}
