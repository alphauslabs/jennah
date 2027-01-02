"use client";

import type { ReactNode } from "react";
import { usePathname } from "next/navigation";
import { resolveConsoleRoute } from "@/lib/console-nav";

// Selects the server-rendered extension banner slot for the current pathname so
// private-build banners receive the real `activeNav` inside the persistent
// `(console)/layout.tsx` shell (and update across client-side navigations)
// without importing `consoleExtensions` into the client bundle.
export default function ExtensionBanners({
  slotsByNav,
  extensionItems,
}: {
  slotsByNav: Record<string, ReactNode>;
  extensionItems: readonly { id: string; href: string }[];
}) {
  const pathname = usePathname() ?? "/";
  const { activeNav } = resolveConsoleRoute(pathname, extensionItems);
  return <>{slotsByNav[activeNav] ?? slotsByNav[""] ?? null}</>;
}
