"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import { Dialog } from "@base-ui/react/dialog";
import GatewayRangePicker from "@/components/GatewayRangePicker";
import GatewayUsageChart from "@/components/GatewayUsageChart";
import Select from "@/components/Select";
import { searchEscapeAction } from "@/lib/shortcuts";
import {
  buildUserUsageCsv,
  fallbackUsersFromCallers,
  formatTokenCount,
  formatUsdMicros,
  gatewayWindowHeadingLabel,
  mergeTopCallers,
  monthOptionsFromEarliest,
  partitionUserSources,
  todayUtcDate,
  userSourceDisplayLabel,
  type GatewayApiKeyRef,
  type GatewayCustomRange,
  type GatewayUsage,
  type GatewayUsageGranularity,
  type GatewayUsageSeries,
  type GatewayUserUsage,
  type GatewayWindowRange,
} from "@/lib/gateway";

type ViewMode = "users" | "callers";
type SortCol = "usd" | "requests" | "input" | "output" | "cache" | "pct" | "name";
type SortDir = "asc" | "desc";

const PAGE_SIZE = 50;
const MAX_INLINE_ACTIVE_KEYS = 3;

function userKindLabel(kind: GatewayUserUsage["kind"]): string | null {
  switch (kind) {
    case "former_member":
      return "former member";
    case "unattributed_key":
      return "api key";
    case "member":
    case "external_actor":
      return null;
  }
}

interface Props {
  usage: GatewayUsage | null;
  usageLoading: boolean;
  apiKeys: GatewayApiKeyRef[];
  range: GatewayWindowRange;
  customRange?: GatewayCustomRange;
  selectedMonth: string;
  onRangeChange: (r: GatewayWindowRange, c?: GatewayCustomRange) => void;
  onMonthChange: (month: string) => void;
  onInspectTraffic?: (callerValue: string) => void;
}

export default function GatewayUsers({
  usage,
  usageLoading,
  apiKeys,
  range,
  customRange,
  selectedMonth,
  onRangeChange,
  onMonthChange,
  onInspectTraffic,
}: Props) {
  const [view, setView] = useState<ViewMode>("users");
  const [search, setSearch] = useState("");
  const [sortCol, setSortCol] = useState<SortCol>("usd");
  const [sortDir, setSortDir] = useState<SortDir>("desc");
  const [page, setPage] = useState(0);
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const [drawerUserKey, setDrawerUserKey] = useState<string | null>(null);
  const [drawerFallback, setDrawerFallback] = useState<GatewayUserUsage | null>(null);
  const [allTimeUsage, setAllTimeUsage] = useState<GatewayUsage | null>(null);
  const [allTimeFailed, setAllTimeFailed] = useState(false);
  const [drawerSeries, setDrawerSeries] = useState<GatewayUsageSeries | null>(null);
  const [drawerGran, setDrawerGran] = useState<GatewayUsageGranularity>("monthly");
  const [drawerSeriesLoading, setDrawerSeriesLoading] = useState(false);
  const [drawerSeriesUnavailable, setDrawerSeriesUnavailable] = useState(false);
  const drawerOpenerRef = useRef<HTMLElement | null>(null);

  const curMonth = todayUtcDate().slice(0, 7);
  const monthOptions = useMemo(
    () => monthOptionsFromEarliest(usage?.earliestMonth ?? ""),
    [usage?.earliestMonth],
  );
  const minDate = usage?.earliestMonth ? `${usage.earliestMonth}-01` : undefined;

  const userRows = useMemo<GatewayUserUsage[]>(() => {
    if (!usage) return [];
    if (usage.byUser.length > 0) return usage.byUser;
    return fallbackUsersFromCallers(usage.byKey, usage.byActor, apiKeys);
  }, [usage, apiKeys]);

  // Derive the open drawer user from the live userRows so switching ranges or
  // live polling updates the drawer instead of showing a stale snapshot.
  const drawerUser = useMemo<GatewayUserUsage | null>(() => {
    if (!drawerUserKey) return null;
    return userRows.find((u) => u.userKey === drawerUserKey) ?? drawerFallback;
  }, [drawerUserKey, userRows, drawerFallback]);

  function openDrawer(u: GatewayUserUsage) {
    drawerOpenerRef.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    if (drawerFallback?.userKey !== u.userKey) {
      setDrawerSeries(null);
      setDrawerSeriesUnavailable(false);
    }
    setDrawerFallback(u);
    setDrawerUserKey(u.userKey);
  }

  function closeDrawer() {
    if (drawerUser) setDrawerFallback(drawerUser);
    setDrawerUserKey(null);
  }

  const callerRows = useMemo(() => {
    if (!usage) return [];
    return mergeTopCallers(usage.byKey, usage.byActor, apiKeys);
  }, [usage, apiKeys]);

  const totalUsd = usage?.usdMicros ?? 0;

  const filteredUsers = useMemo(() => {
    const q = search.trim().toLowerCase();
    const list = q
      ? userRows.filter((u) => {
          if (u.displayName.toLowerCase().includes(q)) return true;
          if (u.userId.toLowerCase().includes(q)) return true;
          return u.sources.some(
            (s) =>
              s.keyId.toLowerCase().includes(q) ||
              s.keyLabel.toLowerCase().includes(q) ||
              s.actorId.toLowerCase().includes(q),
          );
        })
      : userRows.slice();
    list.sort((a, b) => {
      let cmp = 0;
      switch (sortCol) {
        case "usd":
        case "pct":
          cmp = a.usdMicros - b.usdMicros;
          break;
        case "requests":
          cmp = a.requestCount - b.requestCount;
          break;
        case "input":
          cmp = a.inputTokens - b.inputTokens;
          break;
        case "output":
          cmp = a.outputTokens - b.outputTokens;
          break;
        case "cache":
          cmp = a.cachedTokens + a.cacheWriteTokens - (b.cachedTokens + b.cacheWriteTokens);
          break;
        case "name":
          cmp = a.displayName.localeCompare(b.displayName);
          break;
      }
      if (cmp === 0) cmp = b.totalTokens - a.totalTokens;
      return sortDir === "asc" ? cmp : -cmp;
    });
    return list;
  }, [userRows, search, sortCol, sortDir]);

  const filteredCallers = useMemo(() => {
    const q = search.trim().toLowerCase();
    const list = q
      ? callerRows.filter(
          (r) =>
            r.label.toLowerCase().includes(q) ||
            r.keyId.toLowerCase().includes(q) ||
            r.actorId.toLowerCase().includes(q),
        )
      : callerRows.slice();
    list.sort((a, b) => {
      let cmp = 0;
      switch (sortCol) {
        case "usd":
        case "pct":
          cmp = a.usdMicros - b.usdMicros;
          break;
        case "requests":
          cmp = a.requestCount - b.requestCount;
          break;
        case "input":
          cmp = a.inputTokens - b.inputTokens;
          break;
        case "output":
          cmp = a.outputTokens - b.outputTokens;
          break;
        case "cache":
          cmp = a.cachedTokens + a.cacheWriteTokens - (b.cachedTokens + b.cacheWriteTokens);
          break;
        case "name":
          cmp = a.label.localeCompare(b.label);
          break;
      }
      if (cmp === 0) cmp = b.totalTokens - a.totalTokens;
      return sortDir === "asc" ? cmp : -cmp;
    });
    return list;
  }, [callerRows, search, sortCol, sortDir]);

  const activeCount = view === "users" ? filteredUsers.length : filteredCallers.length;
  const pageCount = Math.max(1, Math.ceil(activeCount / PAGE_SIZE));
  const safePage = Math.min(page, pageCount - 1);
  const pageUsers = filteredUsers.slice(safePage * PAGE_SIZE, (safePage + 1) * PAGE_SIZE);
  const pageCallers = filteredCallers.slice(safePage * PAGE_SIZE, (safePage + 1) * PAGE_SIZE);

  useEffect(() => {
    if (!drawerUserKey) return;
    if (range === "all" && !selectedMonth && usage) {
      setAllTimeUsage(usage);
      setAllTimeFailed(false);
      return;
    }
    if (allTimeUsage) return;
    const ctrl = new AbortController();
    setAllTimeFailed(false);
    fetch("/api/gateway/usage?allTime=true", { signal: ctrl.signal })
      .then(async (res) => {
        if (ctrl.signal.aborted) return;
        if (res.ok) {
          setAllTimeUsage((await res.json()) as GatewayUsage);
        } else {
          setAllTimeFailed(true);
        }
      })
      .catch(() => {
        if (!ctrl.signal.aborted) setAllTimeFailed(true);
      });
    return () => ctrl.abort();
  }, [drawerUserKey, range, selectedMonth, usage, allTimeUsage]);

  useEffect(() => {
    if (!drawerUser) return;
    const qs = new URLSearchParams();
    qs.set("granularity", drawerGran);
    if ((drawerUser.kind === "member" || drawerUser.kind === "former_member") && drawerUser.userId) {
      qs.set("userId", drawerUser.userId);
    } else {
      const kIds = drawerUser.sources.filter((s) => s.kind === "api_key" && s.keyId).map((s) => s.keyId);
      const aIds = drawerUser.sources.filter((s) => s.kind === "actor" && s.actorId).map((s) => s.actorId);
      if (kIds.length > 0) qs.set("keyIds", kIds.join(","));
      if (aIds.length > 0) qs.set("actorIds", aIds.join(","));
    }
    const ctrl = new AbortController();
    setDrawerSeriesLoading(true);
    setDrawerSeriesUnavailable(false);
    fetch(`/api/gateway/usage/series?${qs.toString()}`, { signal: ctrl.signal })
      .then(async (res) => {
        if (ctrl.signal.aborted) return;
        if (res.status === 400 || res.status === 501) {
          setDrawerSeriesUnavailable(true);
          setDrawerSeries(null);
        } else if (res.ok) {
          setDrawerSeries((await res.json()) as GatewayUsageSeries);
        }
      })
      .catch(() => {})
      .finally(() => {
        if (!ctrl.signal.aborted) setDrawerSeriesLoading(false);
      });
    return () => ctrl.abort();
  }, [drawerUser, drawerGran]);

  function toggleSort(col: SortCol) {
    if (sortCol === col) {
      setSortDir((d) => (d === "desc" ? "asc" : "desc"));
    } else {
      setSortCol(col);
      setSortDir(col === "name" ? "asc" : "desc");
    }
    setPage(0);
  }

  function sortIndicator(col: SortCol): string {
    if (sortCol !== col) return "";
    return sortDir === "asc" ? " ▲" : " ▼";
  }

  function toggleExpand(key: string) {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  }

  const allPageExpanded = pageUsers.length > 0 && pageUsers.every((u) => expanded.has(u.userKey));

  function toggleExpandAll() {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (allPageExpanded) {
        for (const u of pageUsers) next.delete(u.userKey);
      } else {
        for (const u of pageUsers) next.add(u.userKey);
      }
      return next;
    });
  }

  function exportCsv() {
    const csv = buildUserUsageCsv(filteredUsers, totalUsd);
    const blob = new Blob([csv], { type: "text/csv;charset=utf-8;" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    const suffix = selectedMonth || range;
    a.download = `jennah-gateway-users-${suffix}.csv`;
    a.click();
    URL.revokeObjectURL(url);
  }

  const periodLabel = selectedMonth
    ? `${selectedMonth} UTC${selectedMonth === curMonth ? " (in progress)" : ""}`
    : gatewayWindowHeadingLabel(range, customRange);

  const displayDrawerUser = drawerUser ?? drawerFallback;
  const drawerAllTimeRow = displayDrawerUser && allTimeUsage
    ? (allTimeUsage.byUser.length > 0
        ? allTimeUsage.byUser
        : fallbackUsersFromCallers(allTimeUsage.byKey, allTimeUsage.byActor, apiKeys)
      ).find((u) => u.userKey === displayDrawerUser.userKey) ?? null
    : null;

  const singleCallerFilter = displayDrawerUser && displayDrawerUser.sources.length === 1
    ? displayDrawerUser.sources[0].kind === "api_key"
      ? `k:${displayDrawerUser.sources[0].keyId}`
      : `a:${displayDrawerUser.sources[0].actorId}`
    : "";
  const drawerKindLabel = displayDrawerUser ? userKindLabel(displayDrawerUser.kind) : null;

  return (
    <div>
      <section className="card">
        <div className="gw-users-bar">
          <div>
            <h2 style={{ marginBottom: 2 }}>Users ({periodLabel})</h2>
            <span className="muted" style={{ fontSize: 12.5 }}>
              {usageLoading ? "Updating..." : `${activeCount.toLocaleString("en-US")} ${view === "users" ? "user" : "caller"}${activeCount === 1 ? "" : "s"}`}
            </span>
          </div>

          <div className="gw-users-controls">
            <GatewayRangePicker
              range={range}
              custom={customRange}
              disabled={usageLoading}
              minDate={minDate}
              onChange={(r, c) => {
                setPage(0);
                onRangeChange(r, c);
              }}
            />
            <Select
              size="small"
              className="gw-users-select"
              aria-label="Select UTC month"
              value={selectedMonth}
              disabled={usageLoading}
              onChange={(v) => {
                setPage(0);
                onMonthChange(v);
              }}
              options={[
                { value: "", label: "By month..." },
                ...monthOptions.map((m) => ({
                  value: m,
                  label: `${m} UTC${m === curMonth ? " (in progress)" : ""}`,
                })),
              ]}
            />
            <div className="gw-chart-toggle" role="group" aria-label="Grouping mode">
              <button
                type="button"
                className={`btn small${view === "users" ? " is-on" : ""}`}
                onClick={() => {
                  setView("users");
                  setPage(0);
                }}
              >
                By user
              </button>
              <button
                type="button"
                className={`btn small${view === "callers" ? " is-on" : ""}`}
                onClick={() => {
                  setView("callers");
                  setPage(0);
                }}
              >
                By caller
              </button>
            </div>
            <input
              type="search"
              className="input gw-users-search"
              placeholder="Search user, key, or actor"
              value={search}
              onChange={(e) => {
                setSearch(e.target.value);
                setPage(0);
              }}
              onKeyDown={(e) => {
                if (e.key !== "Escape") return;
                e.preventDefault();
                if (searchEscapeAction(search) === "clear") {
                  setSearch("");
                  setPage(0);
                } else {
                  e.currentTarget.blur();
                }
              }}
            />
            {view === "users" && (
              <button
                type="button"
                className="btn small"
                onClick={toggleExpandAll}
                disabled={pageUsers.length === 0}
              >
                {allPageExpanded ? "Collapse all" : "Expand all"}
              </button>
            )}
            {view === "users" && (
              <button type="button" className="btn small" onClick={exportCsv} disabled={filteredUsers.length === 0}>
                Export CSV
              </button>
            )}
          </div>
        </div>

        <div className="gw-table-wrap">
          <table className="gw-table">
            <thead>
              <tr>
                <th>
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("name")}>
                    {view === "users" ? "User" : "Caller"}{sortIndicator("name")}
                  </button>
                </th>
                <th className={view === "users" ? "gw-num" : undefined}>{view === "users" ? "Active keys" : "Type"}</th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("requests")}>
                    Requests{sortIndicator("requests")}
                  </button>
                </th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("input")}>
                    Input tokens{sortIndicator("input")}
                  </button>
                </th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("output")}>
                    Output tokens{sortIndicator("output")}
                  </button>
                </th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("cache")}>
                    Cache tokens{sortIndicator("cache")}
                  </button>
                </th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("pct")}>
                    % spend{sortIndicator("pct")}
                  </button>
                </th>
                <th className="gw-num">
                  <button type="button" className="gw-sort-btn" onClick={() => toggleSort("usd")}>
                    Estimated USD{sortIndicator("usd")}
                  </button>
                </th>
              </tr>
            </thead>
            <tbody>
              {view === "users" ? (
                pageUsers.length === 0 ? (
                  <tr>
                    <td colSpan={8} className="muted">
                      No user usage recorded in this window.
                    </td>
                  </tr>
                ) : (
                  pageUsers.flatMap((u) => {
                    const isOpen = expanded.has(u.userKey);
                    const breakdown = partitionUserSources(u.sources);
                    const activeKeyCount = breakdown.activeApiKeys.length;
                    const kindLabel = userKindLabel(u.kind);
                    const pct = totalUsd > 0 ? `${((u.usdMicros / totalUsd) * 100).toFixed(1)}%` : "0.0%";
                    const rows = [
                      <tr key={u.userKey}>
                        <td>
                          <div className="gw-user-primary">
                            <button
                              type="button"
                              className="gw-expand-btn"
                              aria-expanded={isOpen}
                              aria-label={isOpen ? `Collapse ${u.displayName}` : `Expand ${u.displayName}`}
                              onClick={() => toggleExpand(u.userKey)}
                            >
                              {isOpen ? "▾" : "▸"}
                            </button>{" "}
                            <button
                              type="button"
                              className="gw-link-btn"
                              onClick={() => openDrawer(u)}
                            >
                              {u.displayName}
                            </button>
                            {kindLabel && <span className="gw-pill gw-pill-muted">{kindLabel}</span>}
                          </div>
                          {!isOpen && u.kind !== "unattributed_key" && activeKeyCount > 0 && (
                            <div className="gw-user-keys">
                              <span className="gw-user-keys-label">via keys:</span>
                              {breakdown.activeApiKeys.slice(0, MAX_INLINE_ACTIVE_KEYS).map((k) => {
                                const label = userSourceDisplayLabel(k);
                                return (
                                  <span
                                    key={k.keyId}
                                    className="gw-key-chip"
                                    title={`${label}: ${k.requestCount.toLocaleString("en-US")} req, ${formatUsdMicros(k.usdMicros)}`}
                                  >
                                    <span className="gw-key-chip-name">{label}</span>
                                    <span className="gw-key-chip-usd">{formatUsdMicros(k.usdMicros)}</span>
                                  </span>
                                );
                              })}
                              {activeKeyCount > MAX_INLINE_ACTIVE_KEYS && (
                                <button
                                  type="button"
                                  className="gw-key-more-btn"
                                  onClick={() => toggleExpand(u.userKey)}
                                >
                                  +{(activeKeyCount - MAX_INLINE_ACTIVE_KEYS).toLocaleString("en-US")} more
                                </button>
                              )}
                              {breakdown.actors.length > 0 && (
                                <span className="gw-user-keys-extra">
                                  + direct ({formatUsdMicros(breakdown.actorsUsdMicros)})
                                </span>
                              )}
                              {breakdown.revokedApiKeys.length > 0 && (
                                <span className="gw-user-keys-extra">
                                  + {breakdown.revokedApiKeys.length.toLocaleString("en-US")} revoked ({formatUsdMicros(breakdown.revokedUsdMicros)})
                                </span>
                              )}
                            </div>
                          )}
                        </td>
                        <td
                          className="gw-num"
                          title={
                            u.sources.length !== activeKeyCount
                              ? `${u.sources.length.toLocaleString("en-US")} total source${u.sources.length === 1 ? "" : "s"}`
                              : undefined
                          }
                        >
                          {activeKeyCount > 0 ? activeKeyCount.toLocaleString("en-US") : "-"}
                        </td>
                        <td className="gw-num">{u.requestCount.toLocaleString("en-US")}</td>
                        <td className="gw-num">{formatTokenCount(u.inputTokens)}</td>
                        <td className="gw-num">{formatTokenCount(u.outputTokens)}</td>
                        <td className="gw-num">{formatTokenCount(u.cachedTokens + u.cacheWriteTokens)}</td>
                        <td className="gw-num">{pct}</td>
                        <td className="gw-num">
                          {formatUsdMicros(u.usdMicros)}
                          {u.hasUnpriced && (
                            <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                              unpriced
                            </span>
                          )}
                        </td>
                      </tr>,
                    ];
                    if (isOpen) {
                      for (let i = 0; i < breakdown.ordered.length; i++) {
                        const s = breakdown.ordered[i];
                        const sPct = totalUsd > 0 ? `${((s.usdMicros / totalUsd) * 100).toFixed(1)}%` : "0.0%";
                        rows.push(
                          <tr
                            key={`${u.userKey}:src:${i}`}
                            className={`gw-source-row${s.kind === "api_key" && s.keyRevoked ? " gw-source-row-revoked" : ""}`}
                          >
                            <td style={{ paddingLeft: 32 }}>
                              {s.kind === "api_key" ? (
                                <>
                                  {userSourceDisplayLabel(s)}{" "}
                                  <span className="gw-pill gw-pill-muted">API key</span>
                                  {s.keyRevoked && (
                                    <span className="gw-pill gw-pill-muted" style={{ marginLeft: 4 }}>
                                      revoked
                                    </span>
                                  )}
                                </>
                              ) : (
                                <>
                                  {s.actorId}{" "}
                                  <span className="gw-pill gw-pill-muted">{s.authType || "actor"}</span>
                                </>
                              )}
                            </td>
                            <td className="muted gw-num">
                              {s.kind === "api_key" ? (s.keyRevoked ? "revoked" : "active") : "direct"}
                            </td>
                            <td className="gw-num">{s.requestCount.toLocaleString("en-US")}</td>
                            <td className="gw-num">{formatTokenCount(s.inputTokens)}</td>
                            <td className="gw-num">{formatTokenCount(s.outputTokens)}</td>
                            <td className="gw-num">{formatTokenCount(s.cachedTokens + s.cacheWriteTokens)}</td>
                            <td className="gw-num">{sPct}</td>
                            <td className="gw-num">{formatUsdMicros(s.usdMicros)}</td>
                          </tr>,
                        );
                      }
                    }
                    return rows;
                  })
                )
              ) : pageCallers.length === 0 ? (
                <tr>
                  <td colSpan={8} className="muted">
                    No caller usage recorded in this window.
                  </td>
                </tr>
              ) : (
                pageCallers.map((r) => {
                  const pct = totalUsd > 0 ? `${((r.usdMicros / totalUsd) * 100).toFixed(1)}%` : "0.0%";
                  return (
                    <tr key={r.id}>
                      <td title={r.keyId || r.actorId || undefined}>
                        {r.label}
                        {r.revoked && (
                          <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                            revoked
                          </span>
                        )}
                      </td>
                      <td>
                        <span className="gw-pill gw-pill-muted">{r.isOtlp ? "OTLP" : r.kind === "key" ? "API key" : r.authType || "actor"}</span>
                      </td>
                      <td className="gw-num">{r.requestCount.toLocaleString("en-US")}</td>
                      <td className="gw-num">{formatTokenCount(r.inputTokens)}</td>
                      <td className="gw-num">{formatTokenCount(r.outputTokens)}</td>
                      <td className="gw-num">{formatTokenCount(r.cachedTokens + r.cacheWriteTokens)}</td>
                      <td className="gw-num">{pct}</td>
                      <td className="gw-num">
                        {formatUsdMicros(r.usdMicros)}
                        {r.hasUnpriced && (
                          <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                            unpriced
                          </span>
                        )}
                      </td>
                    </tr>
                  );
                })
              )}
            </tbody>
            {usage && (
              <tfoot>
                <tr className="gw-totals-row">
                  <td><strong>Period total</strong></td>
                  <td />
                  <td className="gw-num"><strong>{usage.totalRequests.toLocaleString("en-US")}</strong></td>
                  <td className="gw-num"><strong>{formatTokenCount(usage.inputTokens)}</strong></td>
                  <td className="gw-num"><strong>{formatTokenCount(usage.outputTokens)}</strong></td>
                  <td className="gw-num"><strong>{formatTokenCount(usage.cachedTokens + usage.cacheWriteTokens)}</strong></td>
                  <td className="gw-num"><strong>100.0%</strong></td>
                  <td className="gw-num"><strong>{formatUsdMicros(usage.usdMicros)}</strong></td>
                </tr>
              </tfoot>
            )}
          </table>
        </div>

        {pageCount > 1 && (
          <div className="gw-users-pager">
            <button
              type="button"
              className="btn small"
              disabled={safePage === 0}
              onClick={() => setPage((p) => Math.max(0, p - 1))}
            >
              Previous
            </button>
            <span className="muted" style={{ fontSize: 12.5 }}>
              Page {safePage + 1} of {pageCount}
            </span>
            <button
              type="button"
              className="btn small"
              disabled={safePage >= pageCount - 1}
              onClick={() => setPage((p) => Math.min(pageCount - 1, p + 1))}
            >
              Next
            </button>
          </div>
        )}
      </section>

      <Dialog.Root
        open={Boolean(drawerUserKey)}
        onOpenChange={(nextOpen) => {
          if (!nextOpen) closeDrawer();
        }}
        onOpenChangeComplete={(nextOpen) => {
          if (!nextOpen) {
            setDrawerFallback(null);
            setDrawerSeries(null);
            setDrawerSeriesUnavailable(false);
          }
        }}
      >
        <Dialog.Portal>
          <Dialog.Backdrop className="gw-users-drawer-backdrop" />
          <Dialog.Viewport className="gw-users-drawer-viewport">
            <Dialog.Popup
              render={<aside />}
              className="gw-users-drawer"
              aria-label={
                displayDrawerUser
                  ? `Usage details for ${displayDrawerUser.displayName}`
                  : "Usage details"
              }
              finalFocus={() => {
                const opener = drawerOpenerRef.current;
                drawerOpenerRef.current = null;
                return opener && opener.isConnected ? opener : true;
              }}
            >
              {displayDrawerUser && (
                <>
                  <div className="gw-users-drawer-head">
                    <div>
                      <Dialog.Title
                        render={<h2 style={{ marginBottom: drawerKindLabel ? 2 : 0 }} />}
                      >
                        {displayDrawerUser.displayName}
                      </Dialog.Title>
                      {drawerKindLabel && <span className="gw-pill gw-pill-muted">{drawerKindLabel}</span>}
                    </div>
                    <Dialog.Close className="btn small">Close</Dialog.Close>
                  </div>

                  <div className="gw-kpi-grid" style={{ marginTop: 12 }}>
                    <div className="gw-kpi">
                      <div className="gw-kpi-label">Selected period</div>
                      <div className="gw-kpi-value">{formatUsdMicros(displayDrawerUser.usdMicros)}</div>
                      <div className="gw-kpi-sub">
                        {displayDrawerUser.requestCount.toLocaleString("en-US")} req &middot; {formatTokenCount(displayDrawerUser.totalTokens)} tok
                      </div>
                    </div>
                    <div className="gw-kpi">
                      <div className="gw-kpi-label">All time</div>
                      <div className="gw-kpi-value">
                        {drawerAllTimeRow
                          ? formatUsdMicros(drawerAllTimeRow.usdMicros)
                          : allTimeFailed
                            ? "Unavailable"
                            : allTimeUsage
                              ? "$0.00"
                              : "..."}
                      </div>
                      <div className="gw-kpi-sub">
                        {drawerAllTimeRow
                          ? `${drawerAllTimeRow.requestCount.toLocaleString("en-US")} req · ${formatTokenCount(drawerAllTimeRow.totalTokens)} tok`
                          : allTimeFailed
                            ? "Could not load all-time usage"
                            : allTimeUsage
                              ? "0 req · 0 tok"
                              : "Loading..."}
                      </div>
                    </div>
                  </div>

                  {!drawerSeriesUnavailable && drawerSeries && (
                    <div style={{ marginTop: 12 }}>
                      <GatewayUsageChart
                        series={drawerSeries}
                        granularity={drawerGran}
                        loading={drawerSeriesLoading}
                        compact
                        persistMetric={false}
                        onGranularityChange={setDrawerGran}
                      />
                    </div>
                  )}

                  <h3 style={{ fontSize: 13.5, marginTop: 16, marginBottom: 6 }}>
                    Contributing sources ({displayDrawerUser.sources.length})
                  </h3>
                  <ul className="gw-drawer-sources">
                    {partitionUserSources(displayDrawerUser.sources).ordered.map((s) => (
                      <li key={s.kind === "api_key" ? `k:${s.keyId}` : `a:${s.actorId}`}>
                        <span>
                          {s.kind === "api_key"
                            ? `${userSourceDisplayLabel(s)}${s.keyRevoked ? " (revoked)" : ""}`
                            : `${s.actorId} (${s.authType || "actor"})`}
                        </span>
                        <span className="muted">
                          {s.requestCount.toLocaleString("en-US")} req &middot; {formatUsdMicros(s.usdMicros)}
                        </span>
                      </li>
                    ))}
                  </ul>

                  {singleCallerFilter && onInspectTraffic && (
                    <div style={{ marginTop: 12 }}>
                      <button
                        type="button"
                        className="btn small"
                        onClick={() => {
                          closeDrawer();
                          onInspectTraffic(singleCallerFilter);
                        }}
                      >
                        View recent traffic
                      </button>
                    </div>
                  )}
                </>
              )}
            </Dialog.Popup>
          </Dialog.Viewport>
        </Dialog.Portal>
      </Dialog.Root>
    </div>
  );
}
