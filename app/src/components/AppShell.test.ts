// Structural guards for the collapsible icon-rail sidebar, read from source
// because the node type-stripping test runner does not resolve React .tsx files.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const APP_SHELL = readFileSync(new URL("./AppShell.tsx", import.meta.url), "utf8");
const FRAME = readFileSync(new URL("./ConsoleFrame.tsx", import.meta.url), "utf8");
const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("AppShell reads the sidebar cookie on the server and labels links for the icon rail", () => {
  assert.match(APP_SHELL, /SIDEBAR_COOKIE_NAME/);
  assert.match(APP_SHELL, /parseSidebarCollapsed/);
  assert.match(APP_SHELL, /<ConsoleFrame\s+initialCollapsed=\{initialCollapsed\}/);

  const labelSpans = APP_SHELL.match(/className="nav-label"/g) ?? [];
  assert.ok(labelSpans.length >= 10, `expected nav-label spans for core, extension, and external links, got ${labelSpans.length}`);

  const ariaLabels = APP_SHELL.match(/aria-label=/g) ?? [];
  assert.ok(ariaLabels.length >= 11, "every nav link and sign-out button must carry an aria-label");
  assert.match(APP_SHELL, /<SidebarTooltip label="Agent gateway">/);
  assert.match(APP_SHELL, /<SidebarTooltip label=\{item\.label\}>/);
});

test("ConsoleFrame toggles is-collapsed, persists the cookie, and exposes aria-expanded", () => {
  assert.match(FRAME, /"use client"/);
  assert.match(FRAME, /serializeSidebarCookie/);
  assert.match(FRAME, /console is-collapsed/);
  assert.match(FRAME, /aria-expanded=\{!collapsed\}/);
  assert.match(FRAME, /className="sidebar-toggle"/);
});

test("globals.css scopes icon-rail collapse styles to desktop and hides toggle on mobile", () => {
  const desktopIdx = CSS.indexOf("@media (min-width: 721px)");
  assert.ok(desktopIdx > 0, "expected desktop min-width media query");
  const desktopBlock = CSS.slice(desktopIdx, CSS.indexOf("@media (prefers-reduced-motion: reduce)"));
  assert.match(desktopBlock, /\.console\.is-collapsed\s*\{[^}]*grid-template-columns:\s*64px 1fr/);
  assert.match(desktopBlock, /\.console\.is-collapsed\s+\.nav-label/);
  assert.match(desktopBlock, /\.console\.is-collapsed\s+\.foot-details/);
  assert.match(desktopBlock, /\.console\.is-collapsed\s+\.content\s*\{[^}]*max-width:\s*none/);

  const mobileIdx = CSS.indexOf("@media (max-width: 720px)");
  assert.ok(mobileIdx > 0, "expected mobile max-width media query");
  const mobileBlock = CSS.slice(mobileIdx, mobileIdx + 1500);
  assert.match(mobileBlock, /\.sidebar-toggle\s*\{\s*display:\s*none;/);
});
