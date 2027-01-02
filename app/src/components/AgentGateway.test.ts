// Structural guards for AgentGateway.tsx, read from source because the node
// type-stripping test runner does not resolve React .tsx components.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const SRC = readFileSync(new URL("./AgentGateway.tsx", import.meta.url), "utf8");
const CODE = SRC.replace(/\/\*[\s\S]*?\*\//g, "").replace(/^\s*\/\/.*$/gm, "");
const CSS = readFileSync(new URL("../app/globals.css", import.meta.url), "utf8");

test("Top callers renders directly above Top models using byUser with N-1 fallback", () => {
  const callersGate = CODE.indexOf("usage && (usage.byUser.length > 0 || usage.byKey.length > 0 || usage.byActor.length > 0)");
  const callersHeading = CODE.indexOf('<h2 style={{ margin: 0 }}>Top callers ({gatewayWindowHeadingLabel(range, customRange)})</h2>');
  const modelsGate = CODE.indexOf("usage && usage.byModel.length > 0");
  const modelsHeading = CODE.indexOf("<h2>Top models ({gatewayWindowHeadingLabel(range, customRange)})</h2>");

  assert.ok(callersGate > 0, "Top callers must be gated on usage with byUser/byKey/byActor");
  assert.ok(callersHeading > callersGate, "Top callers heading must be inside its gate");
  assert.ok(modelsGate > callersHeading, "Top callers must render before Top models");
  assert.ok(modelsHeading > modelsGate, "Top models heading must be inside its gate");

  const section = CODE.slice(callersGate, modelsGate);
  assert.match(CODE, /fallbackUsersFromCallers\(usage\.byKey,\s*usage\.byActor,\s*apiKeys\)/);
  assert.match(section, /resolvedUsers\.slice\(0,\s*10\)/);
  assert.match(section, /View all users/);
  assert.match(section, /topCallerBadge\(row\)/);
  assert.match(section, /<th>Caller<\/th>/);
  assert.match(section, /<th>Requests<\/th>/);
  assert.match(section, /<th>Input tokens<\/th>/);
  assert.match(section, /<th>Output tokens<\/th>/);
  assert.match(section, /<th>Cache tokens<\/th>/);
  assert.match(section, /formatTokenCount\(row\.cachedTokens \+ row\.cacheWriteTokens\)/);
  assert.match(section, /<th>Estimated USD<\/th>/);
  assert.match(section, /row\.hasUnpriced/);
  assert.match(section, /unpriced/);
});

test("Top callers and Top models share fixed breakdown column widths", () => {
  const callersGate = CODE.indexOf("usage && (usage.byUser.length > 0 || usage.byKey.length > 0 || usage.byActor.length > 0)");
  const modelsGate = CODE.indexOf("usage && usage.byModel.length > 0");
  const trafficHeading = CODE.indexOf("<h2>Recent traffic</h2>");

  const callersSection = CODE.slice(callersGate, modelsGate);
  const modelsSection = CODE.slice(modelsGate, trafficHeading);

  assert.match(callersSection, /className="gw-table gw-table-breakdown"/);
  assert.match(modelsSection, /className="gw-table gw-table-breakdown"/);
  assert.match(modelsSection, /<th>Cache tokens<\/th>/);
  assert.match(modelsSection, /formatTokenCount\(m\.cachedTokens \+ m\.cacheWriteTokens\)/);
  assert.match(CSS, /\.gw-table-breakdown\s*\{[^}]*table-layout:\s*fixed;/);
  for (const col of [1, 2, 3, 4, 5, 6]) {
    assert.match(CSS, new RegExp(`\\.gw-table-breakdown th:nth-child\\(${col}\\),\\s*\\.gw-table-breakdown td:nth-child\\(${col}\\)\\s*\\{[^}]*width:\\s*\\d+%;`));
  }
});

test("GatewayUsageChart renders between KPI grid and Top callers, supports user filter, and degrades on 501", () => {
  const kpiIdx = CODE.indexOf('className="gw-kpi-grid"');
  const chartGate = CODE.indexOf("{usageSeries && (");
  const chartIdx = CODE.indexOf("<GatewayUsageChart");
  const callersGate = CODE.indexOf("usage && (usage.byUser.length > 0 || usage.byKey.length > 0 || usage.byActor.length > 0)");

  assert.ok(kpiIdx > 0, "KPI grid must exist");
  assert.ok(chartGate > kpiIdx, "usage chart gate must render after KPI grid");
  assert.ok(chartIdx > chartGate, "GatewayUsageChart must render inside usageSeries gate");
  assert.ok(callersGate > chartIdx, "usage chart must render before Top callers");
  assert.match(CODE, /\/api\/gateway\/usage\/series\?granularity=/);
  assert.match(CODE, /onUserFilterChange=/);
  assert.match(CODE, /onSelectMonth=/);
  assert.match(CODE, /res\.status === 501/);
  assert.match(CODE, /setUsageSeries\(null\)/);
});

test("AgentGateway defaults auto-refresh off, persists in cookie, polls at 30s, and forces fresh reads on Refresh", () => {
  const pageSrc = readFileSync(new URL("../app/(console)/page.tsx", import.meta.url), "utf8");
  assert.match(CODE, /useState\(props\.initialAutoRefresh \?\? false\)/, "autoRefresh must hydrate from cookie and default to false");
  assert.match(CODE, /document\.cookie = serializeGatewayAutoRefreshCookie\(next, window\.location\.protocol === "https:"\)/);
  assert.match(pageSrc, /GATEWAY_AUTO_REFRESH_COOKIE_NAME/);
  assert.match(pageSrc, /initialAutoRefresh=\{initialAutoRefresh\}/);
  assert.match(CODE, /setInterval\(tick,\s*30_000\)/, "autoRefresh must poll every 30s");
  assert.match(CODE, /Auto-refresh: \{autoRefresh \? "30s" : "off"\}/);
  assert.match(CODE, /onClick=\{\(\) => void refreshLive\(\{ fresh: true \}\)\}/);
  assert.match(CODE, /disabled=\{refreshing \|\| usageLoading \|\| eventsLoading \|\| seriesLoading\}/);
  assert.match(CODE, /usage\?\.cachedAt/);
  assert.match(CODE, /usage\?\.fromCache \? " \(cached\)" : ""/);
});

test("AgentGateway and GatewayUsageChart persist range, granularity, and metric cookies", () => {
  const pageSrc = readFileSync(new URL("../app/(console)/page.tsx", import.meta.url), "utf8");
  const chartSrc = readFileSync(new URL("./GatewayUsageChart.tsx", import.meta.url), "utf8");

  assert.match(pageSrc, /GATEWAY_RANGE_COOKIE_NAME/);
  assert.match(pageSrc, /GATEWAY_SERIES_GRANULARITY_COOKIE_NAME/);
  assert.match(pageSrc, /GATEWAY_SERIES_METRIC_COOKIE_NAME/);
  assert.match(pageSrc, /resolveGatewayWindow\(initialRange,\s*initialCustomRange\)/);
  assert.match(pageSrc, /granularity: initialSeriesGranularity/);
  assert.match(pageSrc, /initialRange=\{initialRange\}/);
  assert.match(pageSrc, /initialCustomRange=\{initialCustomRange\}/);
  assert.match(pageSrc, /initialSeriesGranularity=\{initialSeriesGranularity\}/);
  assert.match(pageSrc, /initialSeriesMetric=\{initialSeriesMetric\}/);

  assert.match(CODE, /useState<GatewayWindowRange>\(props\.initialRange \?\? "mtd"\)/);
  assert.match(CODE, /useState<GatewayUsageGranularity>\(props\.initialSeriesGranularity \?\? "daily"\)/);
  assert.match(CODE, /serializeGatewayRangeCookie\(/);
  assert.match(CODE, /serializeGatewaySeriesGranularityCookie\(nextGranularity, window\.location\.protocol === "https:"\)/);
  assert.match(CODE, /initialMetric=\{props\.initialSeriesMetric\}/);
  assert.match(CODE, /<GatewayRangePicker/);
  assert.match(CODE, /<GatewayUsers/);

  const pickerSrc = readFileSync(new URL("./GatewayRangePicker.tsx", import.meta.url), "utf8");
  assert.match(pickerSrc, /gw-range-icon/);
  assert.match(pickerSrc, /gw-range-chevron/);
  assert.match(pickerSrc, /is-open/);

  const topoSrc = readFileSync(new URL("./GatewayTopology.tsx", import.meta.url), "utf8");
  assert.match(topoSrc, /BOUNDED_RANGES: readonly GatewayWindowRange\[\] = \["24h", "mtd", "last_month"\]/);
  assert.match(topoSrc, /isRangeWithinRetention/);

  assert.match(chartSrc, /useState<GatewayUsageMetric>\(initialMetric \?\? "usd"\)/);
  assert.match(chartSrc, /serializeGatewaySeriesMetricCookie\(next, window\.location\.protocol === "https:"\)/);
});

test("AgentGateway refreshes API keys live with 403 latch, retains observed callers, and filters by actorId", () => {
  assert.match(CODE, /useState<GatewayApiKeyRef\[\]>\(props\.initialApiKeys\)/);
  assert.match(CODE, /apiKeysForbiddenRef = useRef\(false\)/);
  assert.match(CODE, /fetch\("\/api\/apikeys"\)/);
  assert.match(CODE, /res\.status === 403[\s\S]*apiKeysForbiddenRef\.current = true/);
  assert.match(CODE, /mergeObservedCallers\(new Map\(\), props\.initialEvents, props\.initialUsage\?\.byKey \?\? \[\], props\.initialUsage\?\.byActor \?\? \[\]\)/);
  assert.match(CODE, /setObservedCallers\(\(prev\) => mergeObservedCallers\(prev, events, usage\?\.byKey \?\? \[\], usage\?\.byActor \?\? \[\]\)\)/);
  assert.match(CODE, /buildCallerFilterOptions\(observedCallers\.values\(\), apiKeys\)/);
  assert.match(CODE, /hasCallerOptions \?/);
  assert.match(CODE, /label: "Observed callers"/);
  assert.match(CODE, /label: "Other API keys"/);
  assert.match(CODE, /parseCallerFilterValue\(filterCaller\)/);
  assert.match(CODE, /qs\.set\("keyId", callerFilter\.keyId\)/);
  assert.match(CODE, /qs\.set\("actorId", callerFilter\.actorId\)/);
  const trafficIdx = CODE.indexOf("<h2>Recent traffic</h2>");
  const policiesIdx = CODE.indexOf('<Tabs.Panel value="policies">', trafficIdx);
  assert.ok(trafficIdx > 0 && policiesIdx > trafficIdx);
  const trafficSection = CODE.slice(trafficIdx, policiesIdx);
  assert.match(trafficSection, /callerLabel\(ev, apiKeys\)/);
  assert.match(trafficSection, /ev\.keyId && apiKeys\.find\(\(a\) => a\.keyId === ev\.keyId\)\?\.revokedAt/);
});

test("Gateway Overview, Users, and Model prices tables right-align numeric columns and format counts consistently", () => {
  assert.match(CSS, /\.gw-table th\.gw-num,\s*\.gw-table td\.gw-num\s*\{[^}]*text-align:\s*right;[^}]*font-variant-numeric:\s*tabular-nums;/);
  assert.match(CSS, /\.gw-table-breakdown th:nth-child\(n \+ 2\),\s*\.gw-table-breakdown td:nth-child\(n \+ 2\)\s*\{[^}]*text-align:\s*right;[^}]*font-variant-numeric:\s*tabular-nums;/);
  assert.match(CSS, /\.gw-sort-btn\s*\{[^}]*text-align:\s*inherit;/);

  assert.match(CODE, /<th className="gw-num">HTTP<\/th>/);
  assert.match(CODE, /<th className="gw-num">Tokens<\/th>/);
  assert.match(CODE, /<th className="gw-num">USD<\/th>/);
  assert.match(CODE, /<th className="gw-num">Latency<\/th>/);
  assert.match(CODE, /ev\.latencyMs\.toLocaleString\("en-US"\)/);
  assert.match(CODE, /usage\.unpricedRequests\.toLocaleString\("en-US"\)/);

  const usersSrc = readFileSync(new URL("./GatewayUsers.tsx", import.meta.url), "utf8");
  assert.match(usersSrc, /<th className=\{view === "users" \? "gw-num" : undefined\}>\{view === "users" \? "Active keys" : "Type"\}<\/th>/);
  assert.match(usersSrc, /activeKeyCount > 0 \? activeKeyCount\.toLocaleString\("en-US"\) : "-"/);
  assert.match(usersSrc, /!isOpen && u\.kind !== "unattributed_key" && activeKeyCount > 0[\s\S]*className="gw-user-keys"/);
  assert.match(usersSrc, /function toggleExpandAll\(\)/);
  assert.match(usersSrc, /allPageExpanded \? "Collapse all" : "Expand all"/);
  assert.match(usersSrc, /partitionUserSources\(u\.sources\)/);
  assert.match(usersSrc, /partitionUserSources\(displayDrawerUser\.sources\)\.ordered/);
  assert.match(CSS, /\.gw-user-keys\s*\{/);
  assert.match(CSS, /\.gw-key-chip\s*\{/);
  for (const label of ["Requests", "Input tokens", "Output tokens", "Cache tokens", "% spend", "Estimated USD"]) {
    assert.match(usersSrc, new RegExp(`<th className="gw-num">\\s*<button[^>]*onClick=\\{\\(\\) => toggleSort\\([^)]+\\)\\}>\\s*${label}`));
  }

  const pricesSrc = readFileSync(new URL("./ModelPrices.tsx", import.meta.url), "utf8");
  assert.match(pricesSrc, /<th className="gw-num">Input<\/th>/);
  assert.match(pricesSrc, /<th className="gw-num">Cached input<\/th>/);
  assert.match(pricesSrc, /<th className="gw-num">Cache write<\/th>/);
  assert.match(pricesSrc, /<th className="gw-num">Output<\/th>/);
  assert.match(pricesSrc, /<td className="gw-num">\{formatRate\(p\.terms\.rates\.inputMicros\)\}<\/td>/);
  assert.match(pricesSrc, /<td className="gw-num">\{formatRate\(p\.terms\.rates\.cachedInputMicros \|\| p\.terms\.rates\.inputMicros\)\}<\/td>/);
  assert.match(pricesSrc, /<td className="gw-num">\{formatRate\(p\.terms\.rates\.cacheWriteInputMicros \|\| p\.terms\.rates\.inputMicros\)\}<\/td>/);
  assert.match(pricesSrc, /<td className="gw-num">\{formatRate\(p\.terms\.rates\.outputMicros\)\}<\/td>/);
});

test("GatewayUsers omits member and external pills while keeping former member and api key labels", () => {
  const usersSrc = readFileSync(new URL("./GatewayUsers.tsx", import.meta.url), "utf8");
  const fnMatch = usersSrc.match(/function userKindLabel[\s\S]*?\n\}/);
  assert.ok(fnMatch, "userKindLabel helper must exist in GatewayUsers.tsx");
  const fnBody = fnMatch[0];

  assert.match(fnBody, /case "former_member":\s*return "former member";/);
  assert.match(fnBody, /case "unattributed_key":\s*return "api key";/);
  assert.match(fnBody, /case "member":\s*case "external_actor":\s*return null;/);
  assert.doesNotMatch(fnBody, /return "member"/);
  assert.doesNotMatch(fnBody, /return "external"/);

  assert.match(usersSrc, /\{kindLabel && <span className="gw-pill gw-pill-muted">\{kindLabel\}<\/span>\}/);
  assert.match(usersSrc, /\{drawerKindLabel && <span className="gw-pill gw-pill-muted">\{drawerKindLabel\}<\/span>\}/);
});
