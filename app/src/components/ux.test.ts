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

  // Verify every table column variant has a @media (max-width: 720px) override
  // placed AFTER its desktop rule so equal-specificity rules cascade properly.
  const mobileBlocks: { start: number; body: string }[] = [];
  for (const m of CSS.matchAll(/@media\s*\(max-width:\s*720px\)\s*\{/g)) {
    const start = m.index ?? 0;
    let depth = 0;
    let end = start;
    for (let i = CSS.indexOf("{", start); i < CSS.length; i++) {
      if (CSS[i] === "{") depth++;
      else if (CSS[i] === "}") {
        depth--;
        if (depth === 0) {
          end = i + 1;
          break;
        }
      }
    }
    mobileBlocks.push({ start, body: CSS.slice(start, end) });
  }
  assert.ok(mobileBlocks.length >= 2, "expected mobile media query blocks");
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
    const desktopRe = new RegExp(`\\.table-head\\.${cls},\\s*\\n\\.table-row\\.${cls}\\s*\\{`);
    const desktopMatch = CSS.match(desktopRe);
    assert.ok(desktopMatch && desktopMatch.index !== undefined, `missing desktop rule for .${cls}`);
    const mobileRe = new RegExp(`\\.table-row\\.${cls}\\b`);
    const afterDesktop = mobileBlocks.some(
      (b) => b.start > desktopMatch.index! && mobileRe.test(b.body),
    );
    assert.ok(afterDesktop, `mobile override for .${cls} must appear after its desktop rule`);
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
  assert.match(gw, /sourceGenRef\.current/);
  assert.match(gw, /tabGenRef\.current/);
  assert.match(gw, /<CopyBlock code=\{curlSnippet\} \/>/);

  const users = stripComments(readFileSync(join(COMP_DIR, "GatewayUsers.tsx"), "utf8"));
  assert.match(users, /@base-ui\/react\/dialog/);
  assert.match(users, /<Dialog\.Root\b/);
  assert.match(users, /<Dialog\.Popup\b/);
  assert.match(users, /persistMetric=\{false\}/);
  assert.match(users, /allTimeFailed/);

  const decide = stripComments(readFileSync(join(COMP_DIR, "DecideApproval.tsx"), "utf8"));
  assert.match(decide, /tokenRef\.current \?\? readTokenFromFragment/);
  assert.match(decide, /new AbortController\(\)/);

  const confirmDlg = stripComments(readFileSync(join(COMP_DIR, "ConfirmDialog.tsx"), "utf8"));
  assert.match(confirmDlg, /@base-ui\/react\/alert-dialog/);
  assert.match(confirmDlg, /<AlertDialog\.Root\b/);

  const mem = stripComments(readFileSync(join(COMP_DIR, "MemoryInspector.tsx"), "utf8"));
  assert.match(mem, /pollAbortRef\.current\.abort\(\);\s*pollAbortRef\.current = null;\s*fetching\.current = false;/);
});

test("UI polish and interaction consistency guards hold structurally", () => {
  // ConfirmDialog guards on all destructive actions that previously ran on 1 click.
  for (const file of [
    "AgentGateway.tsx",
    "ConnectedMcpApps.tsx",
    "ApproverAllowlist.tsx",
    "ApprovalsInbox.tsx",
    "ApprovalCancel.tsx",
  ]) {
    const code = stripComments(readFileSync(join(COMP_DIR, file), "utf8"));
    assert.match(code, /<ConfirmDialog\b/, `${file} must confirm destructive actions with ConfirmDialog`);
  }

  const gw = stripComments(readFileSync(join(COMP_DIR, "AgentGateway.tsx"), "utf8"));
  assert.match(gw, /pendingDeletePolicy/);
  assert.match(gw, /pendingDeleteBudget/);
  assert.match(gw, /setPolicies\(\(prev\) => prev\.filter\(\(p\) => p\.policyId !== policyId\)\)/);
  assert.match(gw, /setBudgets\(\(prev\) => prev\.filter\(\(b\) => b\.budgetId !== budgetId\)\)/);
  assert.match(gw, /aria-pressed=\{autoRefresh\}/);
  assert.match(gw, /className="btn small with-icon"[\s\S]*?<RefreshIcon \/>/);
  assert.doesNotMatch(gw, /the Gateways tab/);
  assert.match(gw, /the Remote gateways tab/);
  assert.doesNotMatch(gw, /<pre className="gw-code"/);

  const remote = stripComments(readFileSync(join(COMP_DIR, "RemoteGateways.tsx"), "utf8"));
  assert.match(remote, /<CopyBlock\b/);
  assert.doesNotMatch(remote, /<pre className="gw-code"/);

  const mcp = stripComments(readFileSync(join(COMP_DIR, "ConnectedMcpApps.tsx"), "utf8"));
  assert.match(mcp, /<DeleteIconButton\b/);

  const domains = stripComments(readFileSync(join(COMP_DIR, "EnterpriseDomains.tsx"), "utf8"));
  assert.match(domains, /className="notice-box"/);
  assert.doesNotMatch(domains, /className="banner"/);
  assert.match(domains, /<DeleteIconButton\b[\s\S]*?Remove domain/);
  assert.match(CSS, /\.notice-box\s*\{/);
  assert.match(CSS, /\.btn-icon-danger\s*\{/);

  const picker = stripComments(readFileSync(join(COMP_DIR, "GatewayRangePicker.tsx"), "utf8"));
  assert.match(picker, /@base-ui\/react\/popover/);
  assert.match(picker, /<Popover\.Root\b/);
  assert.match(picker, /collisionPadding=\{16\}/);
  assert.match(picker, /initialFocus=/);
  assert.match(CSS, /\.gw-range-popover\s*\{[^}]*max-width:\s*calc\(100vw - 32px\);/);
});

test("Agent Gateway create and edit forms render inside Base UI FormDialog modals", () => {
  const formDlg = stripComments(readFileSync(join(COMP_DIR, "FormDialog.tsx"), "utf8"));
  assert.match(formDlg, /@base-ui\/react\/dialog/);
  assert.match(formDlg, /<Dialog\.Root\b/);
  assert.match(formDlg, /disablePointerDismissal=\{busy\}/);
  assert.match(formDlg, /eventDetails\.cancel\(\)/);
  assert.match(formDlg, /initialFocus=/);
  assert.match(formDlg, /aria-label="Close dialog"/);
  assert.match(formDlg, /disabled=\{busy\}/);

  const gw = stripComments(readFileSync(join(COMP_DIR, "AgentGateway.tsx"), "utf8"));
  assert.match(gw, /import FormDialog from "@\/components\/FormDialog"/);
  assert.match(gw, /<FormDialog\b[\s\S]*?polDialogMode === "edit"/);
  assert.match(gw, /<FormDialog\b[\s\S]*?bgtDialogMode === "edit"/);
  assert.match(gw, /polDialogError/);
  assert.match(gw, /bgtDialogError/);
  assert.match(gw, /polDialogMode === "create" && policies\.some\(/);
  assert.match(gw, /bgtDialogMode === "create" && budgets\.some\(/);
  assert.match(gw, /New policy/);
  assert.match(gw, /New budget/);
  assert.match(gw, /readOnly=\{polDialogMode === "edit"\}/);
  assert.match(gw, /readOnly=\{bgtDialogMode === "edit"\}/);

  const prices = stripComments(readFileSync(join(COMP_DIR, "ModelPrices.tsx"), "utf8"));
  assert.match(prices, /import FormDialog from "@\/components\/FormDialog"/);
  assert.match(prices, /<FormDialog\b/);
  assert.match(prices, /dialogError/);
  assert.match(prices, /!editing && prices\?\.some\(/);
  assert.match(prices, /Add price/);
  assert.match(prices, /readOnly=\{editing\}/);

  const remote = stripComments(readFileSync(join(COMP_DIR, "RemoteGateways.tsx"), "utf8"));
  assert.match(remote, /import FormDialog from "@\/components\/FormDialog"/);
  assert.match(remote, /<FormDialog\b/);
  assert.match(remote, /createError/);
  assert.match(remote, /Create token/);

  const secretDlgIdx = CSS.indexOf(".secret-dialog {");
  const formDlgIdx = CSS.indexOf(".secret-dialog.form-dialog {");
  const wideDlgIdx = CSS.indexOf(".secret-dialog.form-dialog--wide {");
  assert.ok(secretDlgIdx >= 0 && formDlgIdx > secretDlgIdx, ".secret-dialog.form-dialog must follow .secret-dialog");
  assert.ok(wideDlgIdx > formDlgIdx, ".secret-dialog.form-dialog--wide must follow .secret-dialog.form-dialog");
  assert.match(CSS, /\.form-dialog-close\s*\{/);
  assert.match(CSS, /\.form-dialog-actions\s*\{/);
  assert.match(CSS, /\.gw-card-head\s*\{/);
});

test("console create and edit forms for Roles, ApiKeys, Datasets, Subjects, CreateAgent, and Team use FormDialog", () => {
  for (const [file, trigger, errIdent] of [
    ["Roles.tsx", "New role", "dialogError"],
    ["ApiKeys.tsx", "New API key", "dialogError"],
    ["Datasets.tsx", "New dataset", "dialogError"],
    ["Subjects.tsx", "New subject", "dialogError"],
    ["CreateAgent.tsx", "New agent workspace", "error"],
    ["Team.tsx", "Invite teammate", "inviteError"],
  ] as const) {
    const code = stripComments(readFileSync(join(COMP_DIR, file), "utf8"));
    assert.match(code, /import FormDialog from "(?:@\/components\/FormDialog|\.\/FormDialog)"/, `${file} must import FormDialog`);
    assert.match(code, /<FormDialog\b/, `${file} must render FormDialog`);
    assert.match(code, new RegExp(trigger), `${file} must expose "${trigger}" trigger button`);
    assert.match(code, new RegExp(`\\b${errIdent}\\b`), `${file} must display modal error state`);
  }

  const apiKeys = stripComments(readFileSync(join(COMP_DIR, "ApiKeys.tsx"), "utf8"));
  assert.match(apiKeys, /if \(error\) revealBanner\(pageErrorRef\.current\)/);
  assert.match(apiKeys, /if \(dialogError\) revealBanner\(dialogErrorRef\.current\)/);

  assert.match(CSS, /\.form-dialog \.role-editor\s*\{/);
  assert.match(CSS, /\.form-dialog \.ds-form\s*\{/);
  assert.match(CSS, /\.list-actions-bar\s*\{/);
});

test("detail pages use .back-link pointing to their parent route and standardized .page-head-row", () => {
  for (const [rel, href, label] of [
    ["(console)/memories/[id]/page.tsx", "/memories", "Agent memory"],
    ["(console)/subjects/[id]/page.tsx", "/subjects", "Subjects"],
    ["(console)/datasets/[datasetId]/page.tsx", "/datasets", "Datasets"],
    ["(console)/approvals/[approvalId]/page.tsx", "/approvals", "Approvals"],
  ] as const) {
    const code = stripComments(readFileSync(join(APP_DIR, rel), "utf8"));
    const re = new RegExp(
      `<Link\\s+className="back-link"\\s+href="${href}">\\s*← ${label}\\s*<\\/Link>`,
    );
    assert.match(code, re, `${rel} must render .back-link to ${href}`);
    assert.match(code, /className="page-head-row"/, `${rel} must use .page-head-row`);
    assert.match(code, /className="page-head-actions"/, `${rel} must place status/actions in .page-head-actions`);
  }

  const mcp = stripComments(readFileSync(join(APP_DIR, "(console)/mcp/page.tsx"), "utf8"));
  assert.match(mcp, /<Link\s+className="back-link"\s+href="\/settings">\s*← Settings\s*<\/Link>/);
});

test("UI structure upgrades: persistent (console) layout, grouped sidebar, enterprise switcher, and page tabs", () => {
  const consoleLayout = stripComments(readFileSync(join(APP_DIR, "(console)/layout.tsx"), "utf8"));
  assert.match(consoleLayout, /<AppShell\b/);
  assert.match(consoleLayout, /resolveIdentityForLayout\(/);
  assert.match(consoleLayout, /<IdentitySyncProvider\b/);
  assert.doesNotMatch(
    consoleLayout,
    /requireIdentity\(/,
    "layout must not hardcode requireIdentity(\"/\") and clobber deep-link refresh redirects",
  );

  assert.ok(
    !existsSync(join(APP_DIR, "(console)/template.tsx")),
    "template.tsx Server Components do not re-run on sibling soft navigations; pages report identity drift directly",
  );

  const consoleLoading = stripComments(readFileSync(join(APP_DIR, "(console)/loading.tsx"), "utf8"));
  assert.match(consoleLoading, /skel-heading/);
  assert.doesNotMatch(consoleLoading, /<AppShell\b/, "content-only loading skeleton must not remount AppShell");

  const consolePages = walkFiles(join(APP_DIR, "(console)"), (n) => n === "page.tsx");
  assert.equal(consolePages.length, 12, "all 12 authenticated console pages must live under (console)/");
  for (const p of consolePages) {
    const code = stripComments(readFileSync(p, "utf8"));
    assert.doesNotMatch(code, /<AppShell\b/, `${p} should inherit AppShell from (console)/layout.tsx`);
    assert.match(code, /requireIdentity\(/, `${p} must call requireIdentity() with its own returnTo path`);
    assert.match(code, /<ConsoleIdentitySync\b/, `${p} must report fresh identity to keep the persistent layout synced`);
  }

  const appShell = stripComments(readFileSync(join(COMP_DIR, "AppShell.tsx"), "utf8"));
  assert.match(appShell, /className="nav-group"/);
  assert.match(appShell, /className="nav-group-label"/);
  assert.match(appShell, /<SidebarEnterpriseSwitcher\b/);
  assert.match(appShell, /<NavLink\b/);
  assert.match(appShell, /<ExtensionBanners\b/);
  assert.match(appShell, /canReadGateway=\{canReadGateway\}/);
  assert.doesNotMatch(appShell, /activeNav=\{active \?\? ""\}/);

  const switcher = stripComments(readFileSync(join(COMP_DIR, "SidebarEnterpriseSwitcher.tsx"), "utf8"));
  assert.match(switcher, /@base-ui\/react\/popover/);
  assert.match(switcher, /action="\/api\/auth\/switch"/);
  assert.match(switcher, /name="return_to"/);
  assert.match(switcher, /enterpriseSwitchReturnTo\(/);

  const datasetsEmpty = stripComments(readFileSync(join(COMP_DIR, "DatasetsEmpty.tsx"), "utf8"));
  assert.match(datasetsEmpty, /href="\/team\?tab=roles"/);
  assert.doesNotMatch(datasetsEmpty, /href="\/team"/);

  const subjectsEmpty = stripComments(readFileSync(join(COMP_DIR, "SubjectsEmpty.tsx"), "utf8"));
  assert.match(subjectsEmpty, /href="\/team\?tab=roles"/);
  assert.doesNotMatch(subjectsEmpty, /href="\/team"/);

  // Agent state consistency: Datasets, Subjects, and Agent memory share one
  // list toolbar/search/empty grammar (with Created moved to detail views) and
  // one header metadata strip + tabbed detail layout.
  for (const file of ["Datasets.tsx", "Subjects.tsx", "Agents.tsx"]) {
    const code = stripComments(readFileSync(join(COMP_DIR, file), "utf8"));
    assert.match(code, /className="ds-list-head"/, `${file} must use .ds-list-head`);
    assert.match(code, /className="ds-search-bar"/, `${file} must use .ds-search-bar`);
    assert.match(code, /className="ds-no-match"/, `${file} must render .ds-no-match on zero matches`);
    assert.match(code, /className="ds-id-link"/, `${file} must use .ds-id-link`);
    assert.doesNotMatch(code, /<span>Created<\/span>/, `${file} list table should omit Created`);
  }

  const datasets = stripComments(readFileSync(join(COMP_DIR, "Datasets.tsx"), "utf8"));
  assert.doesNotMatch(datasets, /title="Delete dataset"/, "dataset deletion lives on the detail page, not inline on the list");
  assert.doesNotMatch(datasets, /openDelete/);

  const destroyDataset = stripComments(readFileSync(join(COMP_DIR, "DestroyDataset.tsx"), "utf8"));
  assert.match(destroyDataset, /className="card danger-zone"/);
  assert.match(destroyDataset, /\/api\/datasets\//);
  assert.match(destroyDataset, /router\.push\("\/datasets"\)/);

  const datasetDetail = stripComments(
    readFileSync(join(APP_DIR, "(console)/datasets/[datasetId]/page.tsx"), "utf8"),
  );
  assert.match(datasetDetail, /<DatasetDetailTabs\b/);
  assert.match(datasetDetail, /<DestroyDataset\b/);
  assert.match(datasetDetail, /caps\.deleteDatasets/);

  const datasetTabs = stripComments(readFileSync(join(COMP_DIR, "DatasetDetailTabs.tsx"), "utf8"));
  assert.match(datasetTabs, /@base-ui\/react\/tabs/);
  assert.match(datasetTabs, /useSearchParams\(/);
  assert.match(datasetTabs, /className="page-tabs"/);
  assert.match(datasetTabs, /page-tab--danger/);
  assert.match(datasetTabs, /url\.searchParams\.set\("tab"/);

  const scopeTabs = stripComments(readFileSync(join(COMP_DIR, "ScopeDetailTabs.tsx"), "utf8"));
  assert.match(scopeTabs, /@base-ui\/react\/tabs/);
  assert.match(scopeTabs, /useSearchParams\(/);
  assert.match(scopeTabs, /className="page-tabs"/);
  assert.match(scopeTabs, /url\.searchParams\.set\("tab"/);

  for (const rel of [
    "(console)/datasets/[datasetId]/page.tsx",
    "(console)/subjects/[id]/page.tsx",
    "(console)/memories/[id]/page.tsx",
  ]) {
    const code = stripComments(readFileSync(join(APP_DIR, rel), "utf8"));
    assert.match(code, /ds-meta-strip/, `${rel} must render .ds-meta-strip header metadata`);
    assert.match(code, /Created <LocalTime/, `${rel} must display Created in detail metadata`);
  }

  const dsWorkbench = stripComments(readFileSync(join(COMP_DIR, "DatasetWorkbench.tsx"), "utf8"));
  assert.match(dsWorkbench, /@base-ui\/react\/tabs/);
  assert.match(dsWorkbench, /useSearchParams\(/);
  assert.match(dsWorkbench, /className="ds-studio"/);
  assert.match(dsWorkbench, /className="ds-explorer"/);
  assert.match(dsWorkbench, /aria-label="Dataset tables"/);
  assert.match(dsWorkbench, /className="page-tabs"/);
  assert.match(dsWorkbench, /url\.searchParams\.set\("view"/);

  const dsSchema = stripComments(readFileSync(join(COMP_DIR, "DatasetSchema.tsx"), "utf8"));
  assert.match(dsSchema, /@base-ui\/react\/collapsible/);
  assert.match(dsSchema, /className="ds-usage-grid"/);
  assert.match(dsSchema, /Query data →/);

  const dsBrowser = stripComments(readFileSync(join(COMP_DIR, "DataBrowser.tsx"), "utf8"));
  assert.match(dsBrowser, /@base-ui\/react\/dialog/);
  assert.match(dsBrowser, /className="ds-th-type"/);
  assert.match(dsBrowser, /RowInspectorDialog/);

  const settingsTabs = stripComments(readFileSync(join(COMP_DIR, "SettingsTabs.tsx"), "utf8"));
  assert.match(settingsTabs, /@base-ui\/react\/tabs/);
  assert.match(settingsTabs, /useSearchParams\(/);
  assert.match(settingsTabs, /className="page-tabs"/);
  assert.match(settingsTabs, /value="cli"/);
  assert.match(settingsTabs, /url\.searchParams\.set\("tab"/);

  const team = stripComments(readFileSync(join(COMP_DIR, "Team.tsx"), "utf8"));
  assert.match(team, /@base-ui\/react\/tabs/);
  assert.match(team, /useSearchParams\(/);
  assert.match(team, /onCountChange=\{setDomainCount\}/);
  assert.match(team, /onCountChange=\{setApproverCount\}/);
  assert.match(team, /className="page-tabs"/);
  assert.match(team, /url\.searchParams\.set\("tab"/);

  const gw = stripComments(readFileSync(join(COMP_DIR, "AgentGateway.tsx"), "utf8"));
  assert.match(gw, /className="gw-tabs-group"/);
  assert.match(gw, /className="gw-tabs-group-label"/);
  assert.match(gw, /className="gw-tabs-sep"/);

  assert.match(CSS, /\.nav-group-label\s*\{/);
  assert.match(CSS, /\.ent-switcher-popup\s*\{/);
  assert.match(CSS, /\.page-tabs-bar\s*\{/);
  assert.match(CSS, /\.page-head-row\s*\{/);
  assert.match(CSS, /\.skel-heading\s*\{/);
  assert.match(CSS, /\.gw-tabs-group\s*\{/);
});

test("console components use Base UI Checkbox, Switch, and Collapsible instead of native checkbox or details", () => {
  const checkboxSrc = stripComments(readFileSync(join(COMP_DIR, "Checkbox.tsx"), "utf8"));
  assert.match(checkboxSrc, /@base-ui\/react\/checkbox/);
  const switchSrc = stripComments(readFileSync(join(COMP_DIR, "Switch.tsx"), "utf8"));
  assert.match(switchSrc, /@base-ui\/react\/switch/);
  const apiKeysSrc = stripComments(readFileSync(join(COMP_DIR, "ApiKeys.tsx"), "utf8"));
  assert.match(apiKeysSrc, /@base-ui\/react\/collapsible/);
  assert.match(apiKeysSrc, /<Collapsible\.Trigger\s+type="button"/);

  const files = [
    ...walkFiles(COMP_DIR, (n) => n.endsWith(".tsx")),
    ...walkFiles(APP_DIR, (n) => n.endsWith(".tsx")),
  ];
  for (const f of files) {
    const code = stripComments(readFileSync(f, "utf8"));
    assert.doesNotMatch(code, /type=["']checkbox["']/, `${f} should use Base UI Checkbox or Switch`);
    assert.doesNotMatch(code, /<details\b/, `${f} should use Base UI Collapsible`);
  }
});
