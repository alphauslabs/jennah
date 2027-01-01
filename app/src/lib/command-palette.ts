import type { ThemePreference } from "./theme";

export type CommandGroup =
  | "Navigate"
  | "Switch enterprise"
  | "Appearance"
  | "Resources";

export type CommandAction =
  | { kind: "navigate"; href: string; external?: boolean }
  | { kind: "switch-enterprise"; enterpriseId: string }
  | { kind: "theme"; theme: ThemePreference };

export interface CommandItem {
  id: string;
  label: string;
  group: CommandGroup;
  subtitle?: string;
  keywords?: readonly string[];
  badge?: string;
  action: CommandAction;
}

export interface PaletteShortcutEventLike {
  key: string;
  metaKey: boolean;
  ctrlKey: boolean;
  altKey: boolean;
  shiftKey?: boolean;
  defaultPrevented?: boolean;
}

const GROUP_ORDER: readonly CommandGroup[] = [
  "Navigate",
  "Switch enterprise",
  "Appearance",
  "Resources",
];

export function isCommandPaletteShortcut(event: PaletteShortcutEventLike): boolean {
  if (event.defaultPrevented) return false;
  if (!(event.metaKey || event.ctrlKey)) return false;
  if (event.altKey || event.shiftKey) return false;
  return event.key.toLowerCase() === "k";
}

export function shouldToggleCommandPalette(
  event: PaletteShortcutEventLike,
  hasOtherOpenDialog: boolean,
): boolean {
  if (hasOtherOpenDialog) return false;
  return isCommandPaletteShortcut(event);
}

export function isApplePlatform(platform?: string, userAgent?: string): boolean {
  const source = (platform || userAgent || "").toLowerCase();
  return /(^|[^a-z])(mac|iphone|ipad|ipod|ios|darwin)/.test(source);
}

export function commandPaletteShortcutLabel(isApple: boolean): {
  badge: string;
  tooltip: string;
} {
  return isApple
    ? { badge: "⌘K", tooltip: "Quick jump (⌘K)" }
    : { badge: "Ctrl K", tooltip: "Quick jump (Ctrl+K)" };
}

export function filterCommands(
  items: readonly CommandItem[],
  query: string,
): CommandItem[] {
  const tokens = query
    .trim()
    .toLowerCase()
    .split(/\s+/)
    .filter(Boolean);
  if (tokens.length === 0) return [...items];

  return items.filter((item) => {
    const haystack = [
      item.label,
      item.subtitle ?? "",
      item.group,
      item.badge ?? "",
      ...(item.keywords ?? []),
    ]
      .join(" ")
      .toLowerCase();
    return tokens.every((token) => haystack.includes(token));
  });
}

export function groupCommands(
  items: readonly CommandItem[],
): { group: CommandGroup; items: CommandItem[] }[] {
  const byGroup = new Map<CommandGroup, CommandItem[]>();
  for (const item of items) {
    const bucket = byGroup.get(item.group);
    if (bucket) {
      bucket.push(item);
    } else {
      byGroup.set(item.group, [item]);
    }
  }
  const result: { group: CommandGroup; items: CommandItem[] }[] = [];
  for (const group of GROUP_ORDER) {
    const bucket = byGroup.get(group);
    if (bucket && bucket.length > 0) {
      result.push({ group, items: bucket });
    }
  }
  return result;
}

export function nextCommandIndex(
  current: number,
  delta: 1 | -1,
  total: number,
): number {
  if (total <= 0) return -1;
  if (current < 0 || current >= total) {
    return delta === 1 ? 0 : total - 1;
  }
  return (current + delta + total) % total;
}
