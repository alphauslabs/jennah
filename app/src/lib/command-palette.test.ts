import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import {
  commandPaletteShortcutLabel,
  filterCommands,
  groupCommands,
  isApplePlatform,
  isCommandPaletteShortcut,
  nextCommandIndex,
  shouldToggleCommandPalette,
  type CommandItem,
} from "./command-palette";
import { OPEN_DIALOG_SELECTOR } from "./shortcuts";

const FORM_DIALOG = readFileSync(
  new URL("../components/FormDialog.tsx", import.meta.url),
  "utf8",
);
const TOOLTIP = readFileSync(
  new URL("../components/Tooltip.tsx", import.meta.url),
  "utf8",
);
const COMMAND_PALETTE = readFileSync(
  new URL("../components/CommandPalette.tsx", import.meta.url),
  "utf8",
);
const CONSOLE_FRAME = readFileSync(
  new URL("../components/ConsoleFrame.tsx", import.meta.url),
  "utf8",
);
const LAYOUT = readFileSync(
  new URL("../app/layout.tsx", import.meta.url),
  "utf8",
);
const SEARCH_SHORTCUT = readFileSync(
  new URL("../components/SearchShortcut.tsx", import.meta.url),
  "utf8",
);
const SELECT = readFileSync(
  new URL("../components/Select.tsx", import.meta.url),
  "utf8",
);

const SAMPLE_ITEMS: readonly CommandItem[] = [
  {
    id: "ext:docs",
    label: "Open Documentation",
    group: "Resources",
    subtitle: "getjennah.alphaus.cloud/docs/",
    keywords: ["help", "guide"],
    action: { kind: "navigate", href: "https://getjennah.alphaus.cloud/docs/", external: true },
  },
  {
    id: "nav:settings",
    label: "Settings",
    group: "Navigate",
    subtitle: "/settings",
    keywords: ["api keys", "enterprise"],
    action: { kind: "navigate", href: "/settings" },
  },
  {
    id: "theme:dark",
    label: "Switch to Dark theme",
    group: "Appearance",
    keywords: ["night", "color"],
    action: { kind: "theme", theme: "dark" },
  },
  {
    id: "ent:acme",
    label: "Acme Corp",
    group: "Switch enterprise",
    subtitle: "ent_acme",
    badge: "Admin",
    keywords: ["tenant"],
    action: { kind: "switch-enterprise", enterpriseId: "ent_acme" },
  },
];

test("isCommandPaletteShortcut matches Cmd+K and Ctrl+K without extra modifiers", () => {
  assert.equal(
    isCommandPaletteShortcut({ key: "k", metaKey: true, ctrlKey: false, altKey: false }),
    true,
  );
  assert.equal(
    isCommandPaletteShortcut({ key: "K", metaKey: false, ctrlKey: true, altKey: false }),
    true,
  );
  assert.equal(
    isCommandPaletteShortcut({ key: "k", metaKey: false, ctrlKey: false, altKey: false }),
    false,
  );
  assert.equal(
    isCommandPaletteShortcut({ key: "k", metaKey: true, ctrlKey: false, altKey: true }),
    false,
  );
  assert.equal(
    isCommandPaletteShortcut({
      key: "k",
      metaKey: true,
      ctrlKey: false,
      altKey: false,
      shiftKey: true,
    }),
    false,
  );
  assert.equal(
    isCommandPaletteShortcut({
      key: "k",
      metaKey: true,
      ctrlKey: false,
      altKey: false,
      defaultPrevented: true,
    }),
    false,
  );
  assert.equal(
    shouldToggleCommandPalette(
      { key: "k", metaKey: true, ctrlKey: false, altKey: false },
      true,
    ),
    false,
  );
  assert.equal(
    shouldToggleCommandPalette(
      { key: "k", metaKey: true, ctrlKey: false, altKey: false },
      false,
    ),
    true,
  );
});

test("filterCommands matches multi-token queries across label, subtitle, badge, and keywords", () => {
  assert.equal(filterCommands(SAMPLE_ITEMS, "").length, SAMPLE_ITEMS.length);
  assert.equal(filterCommands(SAMPLE_ITEMS, "   ").length, SAMPLE_ITEMS.length);

  assert.deepEqual(
    filterCommands(SAMPLE_ITEMS, "api keys").map((i) => i.id),
    ["nav:settings"],
  );
  assert.deepEqual(
    filterCommands(SAMPLE_ITEMS, "acme admin").map((i) => i.id),
    ["ent:acme"],
  );
  assert.deepEqual(
    filterCommands(SAMPLE_ITEMS, "NIGHT dark").map((i) => i.id),
    ["theme:dark"],
  );
  assert.deepEqual(filterCommands(SAMPLE_ITEMS, "nonexistent-xyz"), []);
});

test("groupCommands preserves canonical group ordering and omits empty groups", () => {
  const grouped = groupCommands(SAMPLE_ITEMS);
  assert.deepEqual(
    grouped.map((g) => g.group),
    ["Navigate", "Switch enterprise", "Appearance", "Resources"],
  );

  const subset = groupCommands(filterCommands(SAMPLE_ITEMS, "dark"));
  assert.deepEqual(
    subset.map((g) => g.group),
    ["Appearance"],
  );
});

test("nextCommandIndex wraps cleanly in both directions and handles empty lists", () => {
  assert.equal(nextCommandIndex(0, 1, 0), -1);
  assert.equal(nextCommandIndex(0, 1, 3), 1);
  assert.equal(nextCommandIndex(2, 1, 3), 0);
  assert.equal(nextCommandIndex(0, -1, 3), 2);
  assert.equal(nextCommandIndex(-1, 1, 3), 0);
  assert.equal(nextCommandIndex(-1, -1, 3), 2);
});

test("isApplePlatform and commandPaletteShortcutLabel adapt display for macOS vs Windows/Linux", () => {
  assert.equal(isApplePlatform("macOS"), true);
  assert.equal(isApplePlatform("MacIntel"), true);
  assert.equal(isApplePlatform("iPhone"), true);
  assert.equal(isApplePlatform("", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7)"), true);
  assert.equal(isApplePlatform("Windows"), false);
  assert.equal(isApplePlatform("Win32"), false);
  assert.equal(isApplePlatform("Linux x86_64"), false);
  assert.equal(isApplePlatform("", "Mozilla/5.0 (X11; Linux x86_64)"), false);

  assert.deepEqual(commandPaletteShortcutLabel(true), {
    badge: "⌘K",
    tooltip: "Quick jump (⌘K)",
  });
  assert.deepEqual(commandPaletteShortcutLabel(false), {
    badge: "Ctrl K",
    tooltip: "Quick jump (Ctrl+K)",
  });
});

test("Base UI Dialog, Tooltip, and CommandPalette are wired into the console", () => {
  assert.match(FORM_DIALOG, /@base-ui\/react\/dialog/);
  assert.match(FORM_DIALOG, /disablePointerDismissal=\{busy\}/);
  assert.match(FORM_DIALOG, /eventDetails\.cancel\(\)/);

  assert.match(TOOLTIP, /@base-ui\/react\/tooltip/);
  assert.match(LAYOUT, /<TooltipProvider>/);

  assert.match(COMMAND_PALETTE, /@base-ui\/react\/dialog/);
  assert.match(COMMAND_PALETTE, /hasOtherOpenDialog/);
  assert.match(CONSOLE_FRAME, /<CommandPalette\b/);
  assert.match(SEARCH_SHORTCUT, /OPEN_DIALOG_SELECTOR/);
  assert.match(OPEN_DIALOG_SELECTOR, /role="alertdialog"/);
  assert.match(SELECT, /@base-ui\/react\/select/);
  assert.match(SELECT, /alignItemWithTrigger=\{false\}/);
});
