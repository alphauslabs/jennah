// Structural regression guards for Batch #2 console UX, accessibility, and bug fixes.
// Read from source because the node type-stripping runner does not resolve .tsx files.

import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readdirSync, readFileSync, statSync } from "node:fs";
import { join } from "node:path";

const APP_DIR = new URL("../app", import.meta.url).pathname;
const COMP_DIR = new URL(".", import.meta.url).pathname;
const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

function stripComments(src: string): string {
  return src.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
}

function walkFiles(dir: string, pred: (name: string) => boolean): string[] {
  const out: string[] = [];
  for (const entry of readdirSync(dir)) {
    const full = join(dir, entry);
    const st = statSync(full);
    if (st.isDirectory()) out.push(...walkFiles(full, pred));
    else if (pred(entry)) out.push(full);
  }
  return out;
}

test("App Router defines error, global-error, and not-found boundaries without root loading.tsx", () => {
  for (const f of ["error.tsx", "global-error.tsx", "not-found.tsx"]) {
    assert.ok(existsSync(join(APP_DIR, f)), `missing app/src/app/${f}`);
  }
  assert.ok(
    !existsSync(join(APP_DIR, "loading.tsx")),
    "root loading.tsx would replace AppShell on every client navigation",
  );
  const layout = readFileSync(join(APP_DIR, "layout.tsx"), "utf8");
  assert.match(layout, /template:\s*"%s — Jennah Console"/);
});

test("every console page route exports static metadata or generateMetadata", () => {
  const pages = walkFiles(APP_DIR, (n) => n === "page.tsx");
  assert.ok(pages.length >= 19, `expected at least 19 page routes, got ${pages.length}`);
  for (const p of pages) {
    const src = readFileSync(p, "utf8");
    assert.match(
      src,
      /export\s+(const\s+metadata\s*:|async\s+function\s+generateMetadata\b)/,
      `${p} must export metadata or generateMetadata`,
    );
  }
});

test("no console component or page uses blocking window.confirm()", () => {
  const files = [
    ...walkFiles(COMP_DIR, (n) => n.endsWith(".tsx")),
    ...walkFiles(APP_DIR, (n) => n.endsWith(".tsx")),
  ];
  for (const f of files) {
    const code = stripComments(readFileSync(f, "utf8"));
    assert.doesNotMatch(code, /\b(?:window\.)?confirm\s*\(/, `${f} still calls confirm()`);
  }
});

test("globals.css defines error/status tokens, avoids undefined --text, and handles mobile tables", () => {
  assert.match(CSS, /--danger:\s*#[0-9a-fA-F]{6};/);
  assert.match(CSS, /--warn:\s*#[0-9a-fA-F]{6};/);
  assert.doesNotMatch(CSS, /var\(--text\b/, "globals.css must use --fg, not undefined --text");
  assert.match(CSS, /\.auth-error,\s*\n\.error\s*\{/);
  assert.match(CSS, /\.ds-table-wrap\s*\{[^}]*overflow-x:\s*auto;/);

  const mobileIdx = CSS.indexOf("@media (max-width: 720px)");
  assert.ok(mobileIdx > 0);
  const mobileBlock = CSS.slice(mobileIdx, mobileIdx + 2200);
  for (const cls of [
    "member-cols",
    "invite-cols",
    "role-cols",
    "answer-cols",
    "approver-cols",
    "vocab-class-cols",
    "vocab-relation-cols",
    "guardrail-cols",
    "guardrail-event-cols",
    "guardrail-scope-cols",
  ]) {
    assert.match(mobileBlock, new RegExp(`\\.table-row\\.${cls}\\b`), `missing mobile rule for .${cls}`);
  }
});

test("interactive SVGs and skeletons preserve screen-reader semantics", () => {
  const chart = stripComments(readFileSync(join(COMP_DIR, "GatewayUsageChart.tsx"), "utf8"));
  const topo = stripComments(readFileSync(join(COMP_DIR, "GatewayTopology.tsx"), "utf8"));
  assert.doesNotMatch(chart, /role="img"/, "GatewayUsageChart SVG must not hide interactive bar buttons");
  assert.doesNotMatch(topo, /role="img"/, "GatewayTopology SVG must not hide interactive nodes");

  const skel = stripComments(readFileSync(join(COMP_DIR, "Skeletons.tsx"), "utf8"));
  assert.match(skel, /role="status" aria-busy="true"/);
  assert.doesNotMatch(
    skel,
    /<div[^>]*aria-busy="true"[^>]*aria-hidden="true"|<div[^>]*aria-hidden="true"[^>]*aria-busy="true"/,
    "Skeletons outer status container must not carry aria-hidden='true' over sr-only text",
  );
});

test("console component bug fixes hold structurally", () => {
  const subjects = stripComments(readFileSync(join(COMP_DIR, "Subjects.tsx"), "utf8"));
  assert.match(subjects, /j\.scope\.kind !== "SCOPE_KIND_SUBJECT"/);

  const inbox = stripComments(readFileSync(join(COMP_DIR, "ApprovalsInbox.tsx"), "utf8"));
  assert.match(inbox, /statusOverrides/);
  assert.match(inbox, /const effectiveStatus = overrideStatus \?\? status/);

  const gw = stripComments(readFileSync(join(COMP_DIR, "AgentGateway.tsx"), "utf8"));
  assert.match(gw, /async function viewCallerEvents/);
  assert.match(gw, /void viewCallerEvents\(callerValue\)/);
  assert.match(gw, /<form\s+className="gw-filters"/);
  assert.match(gw, /refreshLiveRef\.current/);
  assert.match(gw, /<CopyBlock code=\{curlSnippet\} \/>/);

  const users = stripComments(readFileSync(join(COMP_DIR, "GatewayUsers.tsx"), "utf8"));
  assert.match(users, /aria-modal="true"/);
  assert.match(users, /persistMetric=\{false\}/);
  assert.match(users, /allTimeFailed/);

  const decide = stripComments(readFileSync(join(COMP_DIR, "DecideApproval.tsx"), "utf8"));
  assert.match(decide, /tokenRef\.current \?\? readTokenFromFragment/);
  assert.match(decide, /new AbortController\(\)/);

  const confirmDlg = stripComments(readFileSync(join(COMP_DIR, "ConfirmDialog.tsx"), "utf8"));
  assert.match(confirmDlg, /getBoundingClientRect\(\)/);

  const mem = stripComments(readFileSync(join(COMP_DIR, "MemoryInspector.tsx"), "utf8"));
  assert.match(mem, /pollAbortRef\.current\.abort\(\);\s*pollAbortRef\.current = null;\s*fetching\.current = false;/);
});
