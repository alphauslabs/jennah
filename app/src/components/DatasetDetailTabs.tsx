"use client";

import { useEffect, useState, type ReactNode } from "react";
import { useSearchParams } from "next/navigation";
import { Tabs } from "@base-ui/react/tabs";

export type DatasetDetailTab = "explorer" | "danger";

function normalizeDatasetTab(
  raw: string | null | undefined,
  hasDanger: boolean,
): DatasetDetailTab {
  if (raw === "danger" && hasDanger) return "danger";
  return "explorer";
}

// Top-level tabbed workspace for Dataset detail pages, matching ScopeDetailTabs
// on Agent memory and Subject detail pages so all three Agent state resources
// share the same horizontal page tabs and Danger zone placement.
export default function DatasetDetailTabs({
  explorerSlot,
  dangerSlot,
}: {
  explorerSlot: ReactNode;
  dangerSlot?: ReactNode;
}) {
  const hasDanger = Boolean(dangerSlot);
  const searchParams = useSearchParams();
  const urlTab = normalizeDatasetTab(searchParams.get("tab"), hasDanger);
  const [tab, setTab] = useState<DatasetDetailTab>(urlTab);

  useEffect(() => {
    setTab(urlTab);
  }, [urlTab]);

  function selectTab(next: DatasetDetailTab) {
    setTab(next);
    if (typeof window !== "undefined") {
      const url = new URL(window.location.href);
      if (next === "explorer") {
        if (url.searchParams.get("tab") === "danger") {
          url.searchParams.delete("tab");
        }
      } else {
        url.searchParams.set("tab", next);
      }
      window.history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
  }

  return (
    <Tabs.Root
      value={tab}
      onValueChange={(next) => selectTab(next as DatasetDetailTab)}
    >
      <div className="page-tabs-bar">
        <Tabs.List className="page-tabs" aria-label="Dataset sections">
          <Tabs.Tab value="explorer" className="page-tab">
            Explorer
          </Tabs.Tab>
          {dangerSlot && (
            <Tabs.Tab value="danger" className="page-tab page-tab--danger">
              Danger zone
            </Tabs.Tab>
          )}
        </Tabs.List>
      </div>

      <Tabs.Panel value="explorer" keepMounted>
        {explorerSlot}
      </Tabs.Panel>
      {dangerSlot && (
        <Tabs.Panel value="danger" keepMounted>
          {dangerSlot}
        </Tabs.Panel>
      )}
    </Tabs.Root>
  );
}
