import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import {
  nextThemePreference,
  parseThemePreference,
  readThemeCookie,
  serializeThemeCookie,
  THEME_COOKIE_MAX_AGE,
  THEME_COOKIE_NAME,
} from "./theme";
import { labelColors } from "./graph";

const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");
const LAYOUT = readFileSync(new URL("../app/layout.tsx", import.meta.url), "utf8");
const APP_SHELL = readFileSync(new URL("../components/AppShell.tsx", import.meta.url), "utf8");
const TOGGLE = readFileSync(new URL("../components/ThemeToggle.tsx", import.meta.url), "utf8");
const GLOBAL_ERROR = readFileSync(new URL("../app/global-error.tsx", import.meta.url), "utf8");

function normalizeBlock(body: string): string {
  return body
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line.length > 0)
    .join("\n");
}

function extractRuleBody(css: string, selectorRe: RegExp): string {
  const m = css.match(selectorRe);
  assert.ok(m && m.index !== undefined, `missing selector matching ${selectorRe}`);
  const open = css.indexOf("{", m.index);
  assert.ok(open >= 0);
  let depth = 0;
  for (let i = open; i < css.length; i++) {
    if (css[i] === "{") depth++;
    else if (css[i] === "}") {
      depth--;
      if (depth === 0) return css.slice(open + 1, i);
    }
  }
  assert.fail(`unterminated block for ${selectorRe}`);
}

function extractTokenNames(body: string): string[] {
  return [...body.matchAll(/(--[a-z0-9-]+)\s*:/g)].map((m) => m[1]).sort();
}

test("parseThemePreference accepts light/dark and defaults everything else to system", () => {
  assert.equal(parseThemePreference("light"), "light");
  assert.equal(parseThemePreference("dark"), "dark");
  assert.equal(parseThemePreference("system"), "system");
  assert.equal(parseThemePreference(undefined), "system");
  assert.equal(parseThemePreference(""), "system");
  assert.equal(parseThemePreference("sepia"), "system");
});

test("serializeThemeCookie encodes preference, path, max-age, SameSite, and optional Secure", () => {
  assert.equal(
    serializeThemeCookie("dark"),
    `${THEME_COOKIE_NAME}=dark; Path=/; Max-Age=${THEME_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
  assert.equal(
    serializeThemeCookie("light", true),
    `${THEME_COOKIE_NAME}=light; Path=/; Max-Age=${THEME_COOKIE_MAX_AGE}; SameSite=Lax; Secure`,
  );
  assert.equal(
    serializeThemeCookie("system", false),
    `${THEME_COOKIE_NAME}=system; Path=/; Max-Age=${THEME_COOKIE_MAX_AGE}; SameSite=Lax`,
  );
});

test("nextThemePreference cycles system -> light -> dark -> system", () => {
  assert.equal(nextThemePreference("system"), "light");
  assert.equal(nextThemePreference("light"), "dark");
  assert.equal(nextThemePreference("dark"), "system");
});

test("readThemeCookie extracts jennah_theme from document.cookie strings", () => {
  assert.equal(readThemeCookie(""), "system");
  assert.equal(readThemeCookie("foo=bar; jennah_theme=dark; baz=1"), "dark");
  assert.equal(readThemeCookie("jennah_theme=light"), "light");
  assert.equal(readThemeCookie("other_jennah_theme=dark; jennah_theme=light"), "light");
  assert.equal(readThemeCookie("jennah_theme=invalid"), "system");
});

test("SSR RootLayout, AppShell, and ThemeToggle wire theme preference without FOUT", () => {
  assert.match(LAYOUT, /THEME_COOKIE_NAME/);
  assert.match(LAYOUT, /parseThemePreference/);
  assert.match(LAYOUT, /<html lang="en" data-theme=\{theme\}>/);

  assert.match(APP_SHELL, /THEME_COOKIE_NAME/);
  assert.match(APP_SHELL, /<ThemeToggle initialTheme=\{initialTheme\} \/>/);

  assert.match(TOGGLE, /"use client"/);
  assert.match(TOGGLE, /document\.documentElement\.dataset\.theme = next/);
  assert.match(TOGGLE, /serializeThemeCookie/);
  assert.match(TOGGLE, /aria-pressed=\{theme === opt\.value\}/);
  assert.match(TOGGLE, /className="btn small theme-cycle-btn"/);
  assert.match(GLOBAL_ERROR, /readThemeCookie\(document\.cookie\)/);
  assert.match(GLOBAL_ERROR, /<html lang="en" data-theme=\{theme\}>/);
  assert.match(GLOBAL_ERROR, /:root\[data-theme="dark"\]/);
  assert.match(GLOBAL_ERROR, /:root:not\(\[data-theme="light"\]\)/);
  assert.ok(
    existsSync(new URL("../../public/jennah-logo-dark.svg", import.meta.url)),
    "dark-mode brand mark SVG must exist in app/public/",
  );
});

test("globals.css keeps explicit dark and prefers-color-scheme dark tokens in exact parity", () => {
  const lightBody = extractRuleBody(CSS, /:root\s*\{/);
  const explicitDarkBody = extractRuleBody(CSS, /:root\[data-theme="dark"\]\s*\{/);
  const mediaBlock = extractRuleBody(CSS, /@media\s*\(prefers-color-scheme:\s*dark\)\s*\{/);
  const systemDarkBody = extractRuleBody(mediaBlock, /:root:not\(\[data-theme="light"\]\)\s*\{/);

  assert.equal(
    normalizeBlock(explicitDarkBody),
    normalizeBlock(systemDarkBody),
    ":root[data-theme='dark'] and @media (prefers-color-scheme: dark) blocks must stay identical",
  );
  assert.deepEqual(
    extractTokenNames(explicitDarkBody),
    extractTokenNames(lightBody),
    "dark mode must override the exact same CSS custom properties as light mode",
  );
  assert.match(explicitDarkBody, /color-scheme:\s*dark;/);
  assert.match(lightBody, /color-scheme:\s*light;/);

  // Collapsed desktop icon rail hides the 3-way switch and shows the single cycle button.
  const desktopIdx = CSS.indexOf("@media (min-width: 721px)");
  const desktopBlock = CSS.slice(desktopIdx, CSS.indexOf("@media (prefers-reduced-motion: reduce)"));
  assert.match(desktopBlock, /\.console\.is-collapsed\s+\.theme-switch\s*\{[^}]*display:\s*none;/);
  assert.match(desktopBlock, /\.console\.is-collapsed\s+\.theme-cycle-btn\s*\{[^}]*display:\s*inline-flex;/);
});

test("graph labelColors uses theme CSS custom properties for dark-mode adaptability", () => {
  const empty = labelColors("");
  assert.match(empty.fill, /^var\(--graph-fallback-fill/);
  assert.match(empty.stroke, /^var\(--graph-fallback-stroke/);
  assert.match(empty.ink, /^var\(--graph-fallback-ink/);

  const person = labelColors("Person");
  assert.match(person.fill, /var\(--graph-node-fill-l/);
  assert.match(person.stroke, /var\(--graph-node-stroke-l/);
  assert.match(person.ink, /var\(--graph-node-ink-l/);
});
