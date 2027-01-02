"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Tabs } from "@base-ui/react/tabs";
import Checkbox from "@/components/Checkbox";
import ConfirmDialog from "@/components/ConfirmDialog";
import CopyBlock from "@/components/CopyBlock";
import FormDialog from "@/components/FormDialog";
import GatewayRangePicker from "@/components/GatewayRangePicker";
import GatewayUsageChart from "@/components/GatewayUsageChart";
import GatewayUsers from "@/components/GatewayUsers";
import LocalTime from "@/components/LocalTime";
import ModelPrices from "@/components/ModelPrices";
import RefreshIcon from "@/components/RefreshIcon";
import RemoteGateways from "@/components/RemoteGateways";
import Select, { type SelectOptionGroup } from "@/components/Select";
import Switch from "@/components/Switch";
import {
  GATEWAY_GUIDE_URL,
  budgetPercent,
  budgetState,
  buildCallerFilterOptions,
  callerLabel,
  eventTotalTokens,
  fallbackUsersFromCallers,
  formatHours,
  formatTokenCount,
  formatUsdMicros,
  gatewayName,
  gatewayUsageMonthQueryString,
  gatewayUsageQueryString,
  gatewayWindowHeadingLabel,
  isPassiveOtlpEvent,
  mergeObservedCallers,
  needsApprovers,
  parseCallerFilterValue,
  parseCommaPatterns,
  serializeGatewayAutoRefreshCookie,
  serializeGatewayRangeCookie,
  serializeGatewaySeriesGranularityCookie,
  topCallerBadge,
  type GatewayApiKeyRef,
  type GatewayApprovalQuorum,
  type GatewayBudget,
  type GatewayBudgetPeriod,
  type GatewayBudgetScope,
  type GatewayCustomRange,
  type GatewayEffect,
  type GatewayEvent,
  type GatewayPolicy,
  type GatewayPrice,
  type GatewayStatus,
  type GatewayToken,
  type GatewayUsage,
  type GatewayUsageGranularity,
  type GatewayUsageMetric,
  type GatewayUsageSeries,
  type GatewayUserUsage,
  type GatewayWindowRange,
  type ObservedCaller,
  showGetStarted,
} from "@/lib/gateway";
import { fmtTimeLocal } from "@/lib/format";
import { showToast } from "@/lib/toast";

interface Props {
  status: GatewayStatus;
  initialUsage: GatewayUsage | null;
  initialUsageSeries: GatewayUsageSeries | null;
  initialAutoRefresh?: boolean;
  initialRange?: GatewayWindowRange;
  initialCustomRange?: GatewayCustomRange;
  initialSeriesGranularity?: GatewayUsageGranularity;
  initialSeriesMetric?: GatewayUsageMetric;
  initialPolicies: GatewayPolicy[];
  initialOperatorPolicies: GatewayPolicy[];
  initialBudgets: GatewayBudget[];
  initialEvents: GatewayEvent[];
  initialNextPageToken: string;
  // null when the tokens could not be loaded.
  initialTokens: GatewayToken[] | null;
  // null when the prices could not be loaded.
  initialPrices: GatewayPrice[] | null;
  initialApiKeys: GatewayApiKeyRef[];
  gatewayPublicURL: string;
  // The backend refuses writes other than deletes on a plan without the feature.
  planIncludesIt: boolean;
  billingHref?: string;
  canReadPolicies: boolean;
  canManagePolicies: boolean;
  canReadBudgets: boolean;
  canManageBudgets: boolean;
  canReadEvents: boolean;
}

type Tab = "overview" | "users" | "policies" | "budgets" | "prices" | "gateways" | "connect";

export default function AgentGateway(props: Props) {
  const defaultTab: Tab = props.canReadEvents
    ? "overview"
    : props.canReadPolicies
      ? "policies"
      : props.canReadBudgets
        ? "budgets"
        : "connect";

  const [tab, setTab] = useState<Tab>(defaultTab);
  const [autoRefresh, setAutoRefresh] = useState(props.initialAutoRefresh ?? false);
  const [refreshing, setRefreshing] = useState(false);

  function toggleAutoRefresh() {
    const next = !autoRefresh;
    setAutoRefresh(next);
    document.cookie = serializeGatewayAutoRefreshCookie(next, window.location.protocol === "https:");
  }
  const [lastRefreshed, setLastRefreshed] = useState<string>("");
  const [pagedEvents, setPagedEvents] = useState(false);
  const [range, setRange] = useState<GatewayWindowRange>(props.initialRange ?? "mtd");
  const [customRange, setCustomRange] = useState<GatewayCustomRange | undefined>(props.initialCustomRange);
  const [usersMonth, setUsersMonth] = useState("");
  const [usage, setUsage] = useState<GatewayUsage | null>(props.initialUsage);
  const [usageLoading, setUsageLoading] = useState(false);
  const [usageSeries, setUsageSeries] = useState<GatewayUsageSeries | null>(props.initialUsageSeries);
  const [seriesUnsupported, setSeriesUnsupported] = useState(props.initialUsageSeries === null);
  const [seriesGranularity, setSeriesGranularity] = useState<GatewayUsageGranularity>(props.initialSeriesGranularity ?? "daily");
  const [seriesUserKey, setSeriesUserKey] = useState("");
  const [seriesLoading, setSeriesLoading] = useState(false);

  const [events, setEvents] = useState<GatewayEvent[]>(props.initialEvents);
  const [nextPageToken, setNextPageToken] = useState(props.initialNextPageToken);
  const [eventsLoading, setEventsLoading] = useState(false);
  const [overviewErrors, setOverviewErrors] = useState<Partial<Record<"usage" | "series" | "events" | "refresh", string>>>({});
  const overviewError = Object.values(overviewErrors).filter(Boolean).join(" ");
  const tabGenRef = useRef(0);
  const sourceGenRef = useRef<Record<"usage" | "series" | "events" | "refresh", number>>({
    usage: 0,
    series: 0,
    events: 0,
    refresh: 0,
  });
  const beginSourceFetch = useCallback((source: "usage" | "series" | "events" | "refresh") => {
    const tabGen = tabGenRef.current;
    const srcGen = ++sourceGenRef.current[source];
    setOverviewErrors((prev) => (prev[source] ? { ...prev, [source]: undefined } : prev));
    return { tabGen, srcGen };
  }, []);
  const setSourceError = useCallback(
    (source: "usage" | "series" | "events" | "refresh", token: { tabGen: number; srcGen: number }, message: string) => {
      if (tabGenRef.current !== token.tabGen || sourceGenRef.current[source] !== token.srcGen) return;
      setOverviewErrors((prev) => ({ ...prev, [source]: message }));
    },
    [],
  );
  const clearSourceError = useCallback(
    (source: "usage" | "series" | "events" | "refresh", token: { tabGen: number; srcGen: number }) => {
      if (tabGenRef.current !== token.tabGen || sourceGenRef.current[source] !== token.srcGen) return;
      setOverviewErrors((prev) => (prev[source] ? { ...prev, [source]: undefined } : prev));
    },
    [],
  );
  const [filterOutcome, setFilterOutcome] = useState("");
  const [filterModel, setFilterModel] = useState("");
  const [filterCaller, setFilterCaller] = useState("");
  const [filterGateway, setFilterGateway] = useState("");

  const [tokens, setTokens] = useState<GatewayToken[]>(props.initialTokens ?? []);
  const [apiKeys, setApiKeys] = useState<GatewayApiKeyRef[]>(props.initialApiKeys);
  const apiKeysForbiddenRef = useRef(false);
  const [observedCallers, setObservedCallers] = useState<Map<string, ObservedCaller>>(() =>
    mergeObservedCallers(new Map(), props.initialEvents, props.initialUsage?.byKey ?? [], props.initialUsage?.byActor ?? []),
  );
  useEffect(() => {
    setObservedCallers((prev) => mergeObservedCallers(prev, events, usage?.byKey ?? [], usage?.byActor ?? []));
  }, [events, usage]);
  const callerOptions = useMemo(
    () => buildCallerFilterOptions(observedCallers.values(), apiKeys),
    [observedCallers, apiKeys],
  );
  const hasCallerOptions = callerOptions.observed.length > 0 || callerOptions.otherApiKeys.length > 0;
  const activeTokens = tokens.filter((t) => !t.revokedAt).length;
  const [prices, setPrices] = useState<GatewayPrice[] | null>(props.initialPrices);
  // The unpriced model whose price the prices tab opens with.
  const [priceModel, setPriceModel] = useState("");
  const canWritePolicies = props.canManagePolicies && props.planIncludesIt;
  const canWriteBudgets = props.canManageBudgets && props.planIncludesIt;

  const [policies, setPolicies] = useState<GatewayPolicy[]>(props.initialPolicies);
  const [operatorPolicies] = useState<GatewayPolicy[]>(props.initialOperatorPolicies);
  const [polId, setPolId] = useState("");
  const [polPriority, setPolPriority] = useState("100");
  const [polEffect, setPolEffect] = useState<GatewayEffect>("deny");
  const [polEnabled, setPolEnabled] = useState(true);
  const [polDescription, setPolDescription] = useState("");
  const [polModels, setPolModels] = useState("");
  const [polRoles, setPolRoles] = useState("");
  const [polKeyIds, setPolKeyIds] = useState("");
  const [polMcpTools, setPolMcpTools] = useState("");
  const [polPaths, setPolPaths] = useState("");
  const [polRequireApproval, setPolRequireApproval] = useState(false);
  const [polApprovers, setPolApprovers] = useState("");
  const [polQuorum, setPolQuorum] = useState<GatewayApprovalQuorum>("any");
  const [polTtlHours, setPolTtlHours] = useState("72");
  const [polCaptureDataset, setPolCaptureDataset] = useState("");
  const [polCaptureBodies, setPolCaptureBodies] = useState(false);
  const [polSaving, setPolSaving] = useState(false);
  const [polDeleting, setPolDeleting] = useState(false);
  const [polDialogMode, setPolDialogMode] = useState<"create" | "edit" | null>(null);
  const [polDialogError, setPolDialogError] = useState("");
  const [pendingDeletePolicy, setPendingDeletePolicy] = useState<string | null>(null);
  const [polError, setPolError] = useState("");

  const [budgets, setBudgets] = useState<GatewayBudget[]>(props.initialBudgets);
  const [bgtId, setBgtId] = useState("");
  const [bgtScope, setBgtScope] = useState<GatewayBudgetScope>("enterprise");
  const [bgtScopeId, setBgtScopeId] = useState("");
  const [bgtPeriod, setBgtPeriod] = useState<GatewayBudgetPeriod>("daily");
  const [bgtMaxTokens, setBgtMaxTokens] = useState("");
  const [bgtMaxUsd, setBgtMaxUsd] = useState("");
  const [bgtEnabled, setBgtEnabled] = useState(true);
  const [bgtSaving, setBgtSaving] = useState(false);
  const [bgtDeleting, setBgtDeleting] = useState(false);
  const [bgtDialogMode, setBgtDialogMode] = useState<"create" | "edit" | null>(null);
  const [bgtDialogError, setBgtDialogError] = useState("");
  const [pendingDeleteBudget, setPendingDeleteBudget] = useState<string | null>(null);
  const [bgtError, setBgtError] = useState("");

  const resolvedUsers = useMemo<GatewayUserUsage[]>(() => {
    if (!usage) return [];
    if (usage.byUser.length > 0) return usage.byUser;
    return fallbackUsersFromCallers(usage.byKey, usage.byActor, apiKeys);
  }, [usage, apiKeys]);

  const seriesFilterQuery = useCallback(
    (userKey: string): string => {
      if (!userKey) return "";
      const u = resolvedUsers.find((r) => r.userKey === userKey);
      if (!u) return "";
      if ((u.kind === "member" || u.kind === "former_member") && u.userId) {
        return `&userId=${encodeURIComponent(u.userId)}`;
      }
      const parts: string[] = [];
      const kIds = u.sources.filter((s) => s.kind === "api_key" && s.keyId).map((s) => s.keyId);
      const aIds = u.sources.filter((s) => s.kind === "actor" && s.actorId).map((s) => s.actorId);
      if (kIds.length > 0) parts.push(`keyIds=${encodeURIComponent(kIds.join(","))}`);
      if (aIds.length > 0) parts.push(`actorIds=${encodeURIComponent(aIds.join(","))}`);
      return parts.length > 0 ? `&${parts.join("&")}` : "";
    },
    [resolvedUsers],
  );

  const refreshLive = useCallback(async (opts?: { fresh?: boolean }) => {
    const fresh = opts?.fresh === true;
    const tabGen = tabGenRef.current;
    const usageGen = sourceGenRef.current.usage;
    const seriesGen = sourceGenRef.current.series;
    const eventsGen = sourceGenRef.current.events;
    let failures = 0;
    const tasks: Promise<void>[] = [];
    if (tab === "overview" && props.canReadEvents) {
      if (props.canReadPolicies) {
        tasks.push(
          fetch("/api/gateway/tokens")
            .then(async (res) => {
              if (res.ok) {
                const data = (await res.json()) as { tokens?: GatewayToken[] };
                if (Array.isArray(data.tokens)) setTokens(data.tokens);
              } else {
                failures++;
              }
            })
            .catch(() => {
              failures++;
            }),
        );
      }
      const usageQs = usersMonth ? gatewayUsageMonthQueryString(usersMonth) : gatewayUsageQueryString(range, customRange);
      tasks.push(
        fetch(`/api/gateway/usage?${usageQs}${fresh ? "&fresh=1" : ""}`)
          .then(async (res) => {
            if (res.ok) {
              const data = (await res.json()) as GatewayUsage;
              if (sourceGenRef.current.usage === usageGen) {
                setUsage(data);
                clearSourceError("usage", { tabGen, srcGen: usageGen });
              }
            } else {
              failures++;
            }
          })
          .catch(() => {
            failures++;
          }),
      );
      if (!seriesUnsupported) {
        const userQs = seriesFilterQuery(seriesUserKey);
        tasks.push(
          fetch(`/api/gateway/usage/series?granularity=${seriesGranularity}${userQs}${fresh ? "&fresh=1" : ""}`)
            .then(async (res) => {
              if (res.status === 501) {
                if (sourceGenRef.current.series === seriesGen) {
                  setSeriesUnsupported(true);
                  setUsageSeries(null);
                  clearSourceError("series", { tabGen, srcGen: seriesGen });
                }
              } else if (res.ok) {
                const data = (await res.json()) as GatewayUsageSeries;
                if (sourceGenRef.current.series === seriesGen) {
                  setUsageSeries(data);
                  clearSourceError("series", { tabGen, srcGen: seriesGen });
                }
              } else {
                failures++;
              }
            })
            .catch(() => {
              failures++;
            }),
        );
      }
      if (!apiKeysForbiddenRef.current) {
        tasks.push(
          fetch("/api/apikeys")
            .then(async (res) => {
              if (res.status === 403) {
                apiKeysForbiddenRef.current = true;
              } else if (res.ok) {
                const data = (await res.json()) as { keys?: GatewayApiKeyRef[] };
                if (Array.isArray(data.keys)) setApiKeys(data.keys);
              } else {
                failures++;
              }
            })
            .catch(() => {
              failures++;
            }),
        );
      }
      if (!pagedEvents) {
        const qs = new URLSearchParams();
        qs.set("pageSize", "50");
        if (filterOutcome) qs.set("outcome", filterOutcome);
        if (filterModel.trim()) qs.set("model", filterModel.trim());
        const callerFilter = parseCallerFilterValue(filterCaller);
        if (callerFilter.keyId) qs.set("keyId", callerFilter.keyId);
        if (callerFilter.actorId) qs.set("actorId", callerFilter.actorId);
        if (filterGateway) qs.set("gatewayTokenId", filterGateway);
        if (fresh) qs.set("fresh", "1");
        tasks.push(
          fetch(`/api/gateway/events?${qs.toString()}`)
            .then(async (res) => {
              if (res.ok) {
                const page = (await res.json()) as { events: GatewayEvent[]; nextPageToken: string };
                if (sourceGenRef.current.events === eventsGen) {
                  setEvents(page.events);
                  setNextPageToken(page.nextPageToken || "");
                  clearSourceError("events", { tabGen, srcGen: eventsGen });
                }
              } else {
                failures++;
              }
            })
            .catch(() => {
              failures++;
            }),
        );
      }
    } else if (tab === "budgets" && props.canReadBudgets) {
      tasks.push(
        fetch("/api/gateway/budgets")
          .then(async (res) => {
            if (res.ok) {
              const data = (await res.json()) as { budgets: GatewayBudget[] };
              setBudgets(data.budgets ?? []);
            } else {
              failures++;
            }
          })
          .catch(() => {
            failures++;
          }),
      );
    }
    if (tasks.length > 0) {
      const token = {
        tabGen,
        srcGen: ++sourceGenRef.current.refresh,
      };
      if (fresh) {
        setRefreshing(true);
        setOverviewErrors({});
      }
      try {
        await Promise.all(tasks);
        if (failures > 0) {
          setSourceError("refresh", token, "Could not refresh some gateway data. Please try again.");
        } else {
          clearSourceError("refresh", token);
          setLastRefreshed(fmtTimeLocal(new Date()));
        }
      } finally {
        if (fresh) setRefreshing(false);
      }
    }
  }, [tab, range, customRange, usersMonth, seriesGranularity, seriesUserKey, seriesFilterQuery, seriesUnsupported, pagedEvents, filterOutcome, filterModel, filterCaller, filterGateway, props.canReadEvents, props.canReadBudgets, props.canReadPolicies, setSourceError, clearSourceError]);

  function switchTab(next: Tab) {
    tabGenRef.current++;
    setOverviewErrors({});
    setTab(next);
  }

  const refreshLiveRef = useRef(refreshLive);
  useEffect(() => {
    refreshLiveRef.current = refreshLive;
  }, [refreshLive]);

  useEffect(() => {
    if (!autoRefresh) return;
    if (tab !== "overview" && tab !== "budgets") return;

    const tick = () => {
      if (typeof document !== "undefined" && document.hidden) return;
      void refreshLiveRef.current({ fresh: false });
    };
    const id = setInterval(tick, 30_000);
    const onVis = () => {
      if (!document.hidden) void refreshLiveRef.current({ fresh: false });
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      clearInterval(id);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, [autoRefresh, tab]);

  async function loadRange(nextRange: GatewayWindowRange, nextCustom?: GatewayCustomRange) {
    setRange(nextRange);
    setCustomRange(nextRange === "custom" ? nextCustom : undefined);
    setUsersMonth("");
    document.cookie = serializeGatewayRangeCookie(
      nextRange,
      window.location.protocol === "https:",
      nextRange === "custom" ? nextCustom : undefined,
    );
    if (!props.canReadEvents) return;
    setUsageLoading(true);
    const token = beginSourceFetch("usage");
    try {
      const res = await fetch(`/api/gateway/usage?${gatewayUsageQueryString(nextRange, nextCustom)}`);
      if (res.ok) {
        setUsage((await res.json()) as GatewayUsage);
      } else {
        setSourceError("usage", token, `Could not load gateway usage (${res.status}).`);
      }
    } catch {
      setSourceError("usage", token, "Could not reach the platform to load gateway usage.");
    } finally {
      setUsageLoading(false);
    }
  }

  async function loadMonth(month: string) {
    if (!month) {
      await loadRange(range, customRange);
      return;
    }
    setUsersMonth(month);
    if (!props.canReadEvents) return;
    setUsageLoading(true);
    const token = beginSourceFetch("usage");
    try {
      const res = await fetch(`/api/gateway/usage?${gatewayUsageMonthQueryString(month)}`);
      if (res.ok) {
        setUsage((await res.json()) as GatewayUsage);
      } else {
        setSourceError("usage", token, `Could not load monthly gateway usage (${res.status}).`);
      }
    } catch {
      setSourceError("usage", token, "Could not reach the platform to load monthly gateway usage.");
    } finally {
      setUsageLoading(false);
    }
  }

  async function loadSeriesGranularity(nextGranularity: GatewayUsageGranularity, nextUserKey: string = seriesUserKey) {
    setSeriesGranularity(nextGranularity);
    document.cookie = serializeGatewaySeriesGranularityCookie(nextGranularity, window.location.protocol === "https:");
    if (!props.canReadEvents) return;
    setSeriesLoading(true);
    const token = beginSourceFetch("series");
    try {
      const userQs = seriesFilterQuery(nextUserKey);
      const res = await fetch(`/api/gateway/usage/series?granularity=${nextGranularity}${userQs}`);
      if (res.status === 501) {
        setSeriesUnsupported(true);
        setUsageSeries(null);
      } else if (res.ok) {
        setUsageSeries((await res.json()) as GatewayUsageSeries);
      } else {
        setSourceError("series", token, `Could not load usage chart (${res.status}).`);
      }
    } catch {
      setSourceError("series", token, "Could not reach the platform to load usage chart.");
    } finally {
      setSeriesLoading(false);
    }
  }

  async function loadSeriesUser(nextUserKey: string) {
    setSeriesUserKey(nextUserKey);
    if (!props.canReadEvents) return;
    setSeriesLoading(true);
    const token = beginSourceFetch("series");
    try {
      const userQs = seriesFilterQuery(nextUserKey);
      const res = await fetch(`/api/gateway/usage/series?granularity=${seriesGranularity}${userQs}`);
      if (res.status === 501) {
        setSeriesUnsupported(true);
        setUsageSeries(null);
      } else if (res.ok) {
        setUsageSeries((await res.json()) as GatewayUsageSeries);
      } else {
        setSourceError("series", token, `Could not load usage chart (${res.status}).`);
      }
    } catch {
      setSourceError("series", token, "Could not reach the platform to load usage chart.");
    } finally {
      setSeriesLoading(false);
    }
  }

  async function fetchEvents(append: boolean) {
    if (!props.canReadEvents) return;
    setEventsLoading(true);
    const token = beginSourceFetch("events");
    try {
      const qs = new URLSearchParams();
      qs.set("pageSize", "50");
      if (append && nextPageToken) qs.set("pageToken", nextPageToken);
      if (filterOutcome) qs.set("outcome", filterOutcome);
      if (filterModel.trim()) qs.set("model", filterModel.trim());
      const callerFilter = parseCallerFilterValue(filterCaller);
      if (callerFilter.keyId) qs.set("keyId", callerFilter.keyId);
      if (callerFilter.actorId) qs.set("actorId", callerFilter.actorId);
      if (filterGateway) qs.set("gatewayTokenId", filterGateway);
      const res = await fetch(`/api/gateway/events?${qs.toString()}`);
      if (res.ok) {
        const page = (await res.json()) as { events: GatewayEvent[]; nextPageToken: string };
        setEvents(append ? [...events, ...page.events] : page.events);
        setNextPageToken(page.nextPageToken || "");
        setPagedEvents(append);
      } else {
        setSourceError("events", token, `Could not load gateway events (${res.status}).`);
      }
    } catch {
      setSourceError("events", token, "Could not reach the platform to load gateway events.");
    } finally {
      setEventsLoading(false);
    }
  }

  async function viewGatewayEvents(tokenId: string) {
    setFilterGateway(tokenId);
    setPagedEvents(false);
    switchTab("overview");
    if (!props.canReadEvents) return;
    setEventsLoading(true);
    const token = beginSourceFetch("events");
    try {
      const qs = new URLSearchParams();
      qs.set("pageSize", "50");
      if (filterOutcome) qs.set("outcome", filterOutcome);
      if (filterModel.trim()) qs.set("model", filterModel.trim());
      const callerFilter = parseCallerFilterValue(filterCaller);
      if (callerFilter.keyId) qs.set("keyId", callerFilter.keyId);
      if (callerFilter.actorId) qs.set("actorId", callerFilter.actorId);
      if (tokenId) qs.set("gatewayTokenId", tokenId);
      const res = await fetch(`/api/gateway/events?${qs.toString()}`);
      if (res.ok) {
        const page = (await res.json()) as { events: GatewayEvent[]; nextPageToken: string };
        setEvents(page.events);
        setNextPageToken(page.nextPageToken || "");
      } else {
        setSourceError("events", token, `Could not load gateway events (${res.status}).`);
      }
    } catch {
      setSourceError("events", token, "Could not reach the platform to load gateway events.");
    } finally {
      setEventsLoading(false);
    }
  }

  async function viewCallerEvents(callerValue: string) {
    setFilterCaller(callerValue);
    setPagedEvents(false);
    switchTab("overview");
    if (!props.canReadEvents) return;
    setEventsLoading(true);
    const token = beginSourceFetch("events");
    try {
      const qs = new URLSearchParams();
      qs.set("pageSize", "50");
      if (filterOutcome) qs.set("outcome", filterOutcome);
      if (filterModel.trim()) qs.set("model", filterModel.trim());
      const callerFilter = parseCallerFilterValue(callerValue);
      if (callerFilter.keyId) qs.set("keyId", callerFilter.keyId);
      if (callerFilter.actorId) qs.set("actorId", callerFilter.actorId);
      if (filterGateway) qs.set("gatewayTokenId", filterGateway);
      const res = await fetch(`/api/gateway/events?${qs.toString()}`);
      if (res.ok) {
        const page = (await res.json()) as { events: GatewayEvent[]; nextPageToken: string };
        setEvents(page.events);
        setNextPageToken(page.nextPageToken || "");
      } else {
        setSourceError("events", token, `Could not load gateway events (${res.status}).`);
      }
    } catch {
      setSourceError("events", token, "Could not reach the platform to load gateway events.");
    } finally {
      setEventsLoading(false);
    }
  }

  async function refreshPolicies(): Promise<boolean> {
    const res = await fetch("/api/gateway/policies");
    if (!res.ok) return false;
    const data = (await res.json()) as { policies: GatewayPolicy[] };
    setPolicies(data.policies ?? []);
    return true;
  }

  function resetPolicyForm() {
    setPolId("");
    setPolPriority("100");
    setPolEffect("deny");
    setPolEnabled(true);
    setPolDescription("");
    setPolModels("");
    setPolRoles("");
    setPolKeyIds("");
    setPolMcpTools("");
    setPolPaths("");
    setPolRequireApproval(false);
    setPolApprovers("");
    setPolQuorum("any");
    setPolTtlHours("72");
    setPolCaptureDataset("");
    setPolCaptureBodies(false);
  }

  function openCreatePolicy() {
    resetPolicyForm();
    setPolDialogError("");
    setPolDialogMode("create");
  }

  function editPolicy(p: GatewayPolicy) {
    setPolId(p.policyId);
    setPolPriority(String(p.priority));
    setPolEffect(p.effect);
    setPolEnabled(p.enabled);
    setPolDescription(p.description);
    setPolModels(p.models.join(", "));
    setPolRoles(p.roles.join(", "));
    setPolKeyIds(p.keyIds.join(", "));
    setPolMcpTools(p.mcpTools.join(", "));
    setPolPaths(p.paths.join(", "));
    setPolRequireApproval(p.requireApproval);
    setPolApprovers(p.approvers.join(", "));
    setPolQuorum(p.approvalQuorum);
    setPolTtlHours(p.approvalTtlSeconds > 0 ? formatHours(p.approvalTtlSeconds) : "72");
    setPolCaptureDataset(p.captureDataset);
    setPolCaptureBodies(p.captureBodies);
    setPolDialogError("");
    setPolDialogMode("edit");
  }

  async function savePolicy(e: React.FormEvent) {
    e.preventDefault();
    if (polSaving) return;
    const trimmedId = polId.trim();
    if (polDialogMode === "create" && policies.some((p) => p.policyId === trimmedId)) {
      setPolDialogError(`Policy "${trimmedId}" already exists. Use Edit to change it or choose another ID.`);
      return;
    }
    setPolDialogError("");
    setPolError("");
    setPolSaving(true);
    try {
      const res = await fetch("/api/gateway/policies", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          policyId: trimmedId,
          priority: Number(polPriority) || 100,
          enabled: polEnabled,
          effect: polEffect,
          description: polDescription.trim(),
          roles: parseCommaPatterns(polRoles),
          keyIds: parseCommaPatterns(polKeyIds),
          models: parseCommaPatterns(polModels),
          mcpTools: parseCommaPatterns(polMcpTools),
          paths: parseCommaPatterns(polPaths),
          requireApproval: polRequireApproval,
          approvers: parseCommaPatterns(polApprovers),
          approvalQuorum: polQuorum,
          approvalTtlSeconds: Math.round(Number(polTtlHours) * 3600),
          captureDataset: polCaptureDataset.trim(),
          captureBodies: polCaptureBodies,
        }),
      });
      if (!res.ok) {
        const err = (await res.json().catch(() => ({}))) as { message?: string; error?: string };
        setPolDialogError(err.message || err.error || "Failed to save policy.");
        return;
      }
      const wasEdit = polDialogMode === "edit";
      resetPolicyForm();
      setPolDialogMode(null);
      showToast(wasEdit ? `Policy "${trimmedId}" updated` : `Policy "${trimmedId}" created`);
      try {
        const ok = await refreshPolicies();
        if (!ok) setPolError("Policy saved, but the list could not be refreshed. Reload the page.");
      } catch {
        setPolError("Policy saved, but the list could not be refreshed. Reload the page.");
      }
    } catch {
      setPolDialogError("Failed to save policy.");
    } finally {
      setPolSaving(false);
    }
  }

  async function togglePolicy(p: GatewayPolicy) {
    setPolError("");
    const res = await fetch("/api/gateway/policies", {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ ...p, enabled: !p.enabled }),
    });
    if (!res.ok) {
      const err = (await res.json().catch(() => ({}))) as { message?: string };
      setPolError(err.message || "Failed to toggle policy.");
      return;
    }
    showToast(p.enabled ? `Policy "${p.policyId}" disabled` : `Policy "${p.policyId}" enabled`);
    await refreshPolicies();
  }

  async function removePolicy(policyId: string) {
    if (polDeleting) return;
    setPolDeleting(true);
    setPolError("");
    try {
      const res = await fetch(`/api/gateway/policies?policyId=${encodeURIComponent(policyId)}`, {
        method: "DELETE",
      });
      if (!res.ok) {
        setPolError("Failed to delete policy.");
        return;
      }
      setPolicies((prev) => prev.filter((p) => p.policyId !== policyId));
      showToast(`Policy "${policyId}" deleted`);
      try {
        await refreshPolicies();
      } catch {
        // Best-effort resync; local state already reflects the completed deletion.
      }
    } catch {
      setPolError("Failed to delete policy.");
    } finally {
      setPolDeleting(false);
      setPendingDeletePolicy(null);
    }
  }

  async function refreshBudgets(): Promise<boolean> {
    const res = await fetch("/api/gateway/budgets");
    if (!res.ok) return false;
    const data = (await res.json()) as { budgets: GatewayBudget[] };
    setBudgets(data.budgets ?? []);
    return true;
  }

  function resetBudgetForm() {
    setBgtId("");
    setBgtScope("enterprise");
    setBgtScopeId("");
    setBgtPeriod("daily");
    setBgtMaxTokens("");
    setBgtMaxUsd("");
    setBgtEnabled(true);
  }

  function openCreateBudget() {
    resetBudgetForm();
    setBgtDialogError("");
    setBgtDialogMode("create");
  }

  function editBudget(b: GatewayBudget) {
    setBgtId(b.budgetId);
    setBgtScope(b.scopeKind);
    setBgtScopeId(b.scopeId);
    setBgtPeriod(b.period);
    setBgtMaxTokens(b.maxTokens > 0 ? String(b.maxTokens) : "");
    setBgtMaxUsd(b.maxUsdMicros > 0 ? String(b.maxUsdMicros / 1_000_000) : "");
    setBgtEnabled(b.enabled);
    setBgtDialogError("");
    setBgtDialogMode("edit");
  }

  async function saveBudget(e: React.FormEvent) {
    e.preventDefault();
    if (bgtSaving) return;
    const trimmedId = bgtId.trim();
    if (bgtDialogMode === "create" && budgets.some((b) => b.budgetId === trimmedId)) {
      setBgtDialogError(`Budget "${trimmedId}" already exists. Use Edit to change it or choose another ID.`);
      return;
    }
    setBgtDialogError("");
    setBgtError("");
    setBgtSaving(true);
    try {
      const maxTokens = Number(bgtMaxTokens) || 0;
      const maxUsdNum = Number(bgtMaxUsd) || 0;
      const maxUsdMicros = Math.round(maxUsdNum * 1_000_000);
      const res = await fetch("/api/gateway/budgets", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          budgetId: trimmedId,
          scopeKind: bgtScope,
          scopeId: bgtScope === "api_key" ? bgtScopeId.trim() : "",
          period: bgtPeriod,
          maxTokens,
          maxUsdMicros,
          enabled: bgtEnabled,
        }),
      });
      if (!res.ok) {
        const err = (await res.json().catch(() => ({}))) as { message?: string; error?: string };
        setBgtDialogError(err.message || err.error || "Failed to save budget.");
        return;
      }
      const wasEdit = bgtDialogMode === "edit";
      resetBudgetForm();
      setBgtDialogMode(null);
      showToast(wasEdit ? `Budget "${trimmedId}" updated` : `Budget "${trimmedId}" created`);
      try {
        const ok = await refreshBudgets();
        if (!ok) setBgtError("Budget saved, but the list could not be refreshed. Reload the page.");
      } catch {
        setBgtError("Budget saved, but the list could not be refreshed. Reload the page.");
      }
    } catch {
      setBgtDialogError("Failed to save budget.");
    } finally {
      setBgtSaving(false);
    }
  }

  async function removeBudget(budgetId: string) {
    if (bgtDeleting) return;
    setBgtDeleting(true);
    setBgtError("");
    try {
      const res = await fetch(`/api/gateway/budgets?budgetId=${encodeURIComponent(budgetId)}`, {
        method: "DELETE",
      });
      if (!res.ok) {
        setBgtError("Failed to delete budget.");
        return;
      }
      setBudgets((prev) => prev.filter((b) => b.budgetId !== budgetId));
      showToast(`Budget "${budgetId}" deleted`);
      try {
        await refreshBudgets();
      } catch {
        // Best-effort resync; local state already reflects the completed deletion.
      }
    } catch {
      setBgtError("Failed to delete budget.");
    } finally {
      setBgtDeleting(false);
      setPendingDeleteBudget(null);
    }
  }

  const curlSnippet = `curl -s ${props.gatewayPublicURL}/v1/chat/completions \\
  -H "Authorization: Bearer $JENNAH_API_KEY" \\
  -H "Content-Type: application/json" \\
  -d '{
    "model": "gpt-4o-mini",
    "messages": [{"role": "user", "content": "Hello via Jennah Agent gateway"}]
  }'`;

  const openaiSnippet = `import OpenAI from "openai";

const client = new OpenAI({
  apiKey: process.env.JENNAH_API_KEY,
  baseURL: "${props.gatewayPublicURL}/v1",
});`;

  const anthropicSnippet = `import Anthropic from "@anthropic-ai/sdk";

const client = new Anthropic({
  apiKey: process.env.JENNAH_API_KEY,
  baseURL: "${props.gatewayPublicURL}",
});`;

  return (
    <div>
      {!props.planIncludesIt && (
        <section className="card">
          <p style={{ margin: 0 }}>
            Agent gateway governance is included in the Trial, Pro, Scale, Team, and Enterprise plans. On your current plan
            you can view and delete what is already here, but not add or change policies, budgets,
            model prices, or gateway tokens.
            {props.billingHref ? (
              <>
                {" "}
                <a href={props.billingHref}>See your plan</a>.
              </>
            ) : null}
          </p>
        </section>
      )}
      <Tabs.Root
        value={tab}
        onValueChange={(next) => {
          if (next === "prices") setPriceModel("");
          switchTab(next as Tab);
        }}
      >
      <Tabs.List className="gw-tabs" aria-label="Agent gateway sections">
        {(props.canReadEvents || props.canReadPolicies || props.canReadBudgets) && (
          <>
            <div className="gw-tabs-group" role="presentation">
              <span className="gw-tabs-group-label" aria-hidden="true">
                Monitor &amp; govern
              </span>
              {props.canReadEvents && (
                <Tabs.Tab
                  value="overview"
                  className={`btn small${tab === "overview" ? " is-on" : ""}`}
                >
                  Overview &amp; traffic
                </Tabs.Tab>
              )}
              {props.canReadEvents && (
                <Tabs.Tab
                  value="users"
                  className={`btn small${tab === "users" ? " is-on" : ""}`}
                >
                  Users
                </Tabs.Tab>
              )}
              {props.canReadPolicies && (
                <Tabs.Tab
                  value="policies"
                  className={`btn small${tab === "policies" ? " is-on" : ""}`}
                >
                  Policies ({policies.length + operatorPolicies.length})
                </Tabs.Tab>
              )}
              {props.canReadBudgets && (
                <Tabs.Tab
                  value="budgets"
                  className={`btn small${tab === "budgets" ? " is-on" : ""}`}
                >
                  Budgets ({budgets.length})
                </Tabs.Tab>
              )}
            </div>
            <span className="gw-tabs-sep" aria-hidden="true" />
          </>
        )}
        <div className="gw-tabs-group" role="presentation">
          <span className="gw-tabs-group-label" aria-hidden="true">
            Setup
          </span>
          {props.canReadPolicies && (
            <Tabs.Tab
              value="gateways"
              className={`btn small${tab === "gateways" ? " is-on" : ""}`}
            >
              Remote gateways ({activeTokens})
            </Tabs.Tab>
          )}
          <Tabs.Tab
            value="connect"
            className={`btn small${tab === "connect" ? " is-on" : ""}`}
          >
            Connect
          </Tabs.Tab>
          {props.canReadBudgets && (
            <Tabs.Tab
              value="prices"
              className={`btn small${tab === "prices" ? " is-on" : ""}`}
            >
              Model prices ({prices?.length ?? 0})
            </Tabs.Tab>
          )}
        </div>
      </Tabs.List>

      {overviewError && (
        <div className="gw-error" role="alert">
          {overviewError}
        </div>
      )}

      {props.canReadEvents && (
        <Tabs.Panel value="overview">
          {props.status.auditStoragePaused && (
            <section className="card" role="status" style={{ borderColor: "var(--warn, #d97706)" }}>
              <p style={{ margin: 0 }}>
                <strong>Gateway audit event storage is paused</strong> for the rest of this UTC month
                {props.status.monthlyGatewayEventsLimit > 0 ? (
                  <>
                    {" "}
                    ({props.status.monthlyGatewayEventsUsed.toLocaleString("en-US")} /{" "}
                    {props.status.monthlyGatewayEventsLimit.toLocaleString("en-US")} governed events used)
                  </>
                ) : null}
                . Live policy, token and USD budget, and MCP approval enforcement continues uninterrupted.
                {props.billingHref ? (
                  <>
                    {" "}
                    <a href={props.billingHref}>Upgrade your plan</a> to resume storing new audit events now.
                  </>
                ) : null}
              </p>
            </section>
          )}
          {showGetStarted(events, !!(filterOutcome || filterModel.trim() || filterCaller.trim() || filterGateway)) && (
            <section className="card gw-start">
              <h2>Get started</h2>
              <p className="muted" style={{ marginTop: 0 }}>
                No requests have reached the gateway yet. Traffic shows here as soon as one does.
              </p>
              <ol className="gw-start-steps">
                <li>
                  <strong>Create a gateway token</strong> for each gateway you run.{" "}
                  {activeTokens > 0 ? (
                    <span className="gw-pill gw-pill-allow">{activeTokens} active</span>
                  ) : null}
                  {props.canReadPolicies && (
                    <>
                      {" "}
                      <button type="button" className="btn small" onClick={() => switchTab("gateways")}>
                        Remote gateways
                      </button>
                    </>
                  )}
                </li>
                <li>
                  <strong>Run agentgateway</strong> using the{" "}
                  <a href={GATEWAY_GUIDE_URL} target="_blank" rel="noreferrer">
                    gateway guide
                  </a>
                  , or the Terraform modules for AWS and Google Cloud.
                </li>
                <li>
                  <strong>Point your agents at it</strong>, with a Jennah API key where the provider key goes.{" "}
                  <button type="button" className="btn small" onClick={() => switchTab("connect")}>
                    Connect
                  </button>
                </li>
              </ol>
            </section>
          )}
          <div className="gw-filters" style={{ justifyContent: "space-between" }}>
            <div className="muted" style={{ fontSize: 13 }}>
              Default effect: <strong>{props.status.defaultEffect}</strong> &middot; OTLP ingestion:{" "}
              <strong>{props.status.otlpEnabled ? "active" : "off"}</strong> &middot; Retention:{" "}
              <strong>{props.status.eventRetentionDays}d</strong>
              {props.status.monthlyGatewayEventsLimit > 0 && (
                <>
                  {" "}
                  &middot; Monthly events:{" "}
                  <strong>
                    {props.status.monthlyGatewayEventsUsed.toLocaleString("en-US")} /{" "}
                    {props.status.monthlyGatewayEventsLimit.toLocaleString("en-US")}
                  </strong>
                  {props.status.auditStoragePaused && (
                    <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                      audit paused
                    </span>
                  )}
                </>
              )}
            </div>
            <div style={{ display: "flex", gap: 6, alignItems: "center", flexWrap: "wrap" }}>
              {(() => {
                const snapshotTime = usage?.cachedAt ? fmtTimeLocal(new Date(usage.cachedAt)) : lastRefreshed;
                if (!snapshotTime) return null;
                return (
                  <span className="muted" style={{ fontSize: 12 }}>
                    Updated {snapshotTime}{usage?.fromCache ? " (cached)" : ""}
                  </span>
                );
              })()}
              <button
                type="button"
                className={`btn small${autoRefresh ? " is-on" : ""}`}
                aria-pressed={autoRefresh}
                onClick={() => toggleAutoRefresh()}
              >
                Auto-refresh: {autoRefresh ? "30s" : "off"}
              </button>
              <button
                type="button"
                className="btn small with-icon"
                disabled={refreshing || usageLoading || eventsLoading || seriesLoading}
                onClick={() => void refreshLive({ fresh: true })}
              >
                <RefreshIcon />
                {refreshing ? "Refreshing…" : "Refresh"}
              </button>
              <GatewayRangePicker
                range={range}
                custom={customRange}
                disabled={usageLoading}
                minDate={usage?.earliestMonth ? `${usage.earliestMonth}-01` : undefined}
                onChange={(r, c) => void loadRange(r, c)}
              />
            </div>
          </div>

          <div className="gw-kpi-grid">
            <div className="gw-kpi">
              <div className="gw-kpi-label">Total requests</div>
              <div className="gw-kpi-value">{(usage?.totalRequests ?? 0).toLocaleString("en-US")}</div>
              <div className="gw-kpi-sub">
                {(usage?.allowedRequests ?? 0).toLocaleString("en-US")} allowed,{" "}
                {(usage?.errorRequests ?? 0).toLocaleString("en-US")} errors
              </div>
            </div>
            <div className="gw-kpi">
              <div className="gw-kpi-label">Blocked requests</div>
              <div className="gw-kpi-value">{(usage?.deniedRequests ?? 0).toLocaleString("en-US")}</div>
              <div className="gw-kpi-sub">Policy, approval, or budget denials</div>
            </div>
            <div className="gw-kpi">
              <div className="gw-kpi-label">Total tokens</div>
              <div className="gw-kpi-value">{formatTokenCount(usage?.totalTokens ?? 0)}</div>
              <div className="gw-kpi-sub">
                {formatTokenCount(usage?.inputTokens ?? 0)} in / {formatTokenCount(usage?.outputTokens ?? 0)} out
              </div>
            </div>
            <div className="gw-kpi">
              <div className="gw-kpi-label">Estimated USD spend</div>
              <div className="gw-kpi-value">{formatUsdMicros(usage?.usdMicros ?? 0)}</div>
              <div className="gw-kpi-sub">
                {usage && usage.unpricedRequests > 0
                  ? `${usage.unpricedRequests.toLocaleString("en-US")} unpriced model call(s)`
                  : "From your model prices"}
              </div>
            </div>
          </div>

          {usageSeries && (
            <GatewayUsageChart
              series={usageSeries}
              granularity={seriesGranularity}
              initialMetric={props.initialSeriesMetric}
              loading={seriesLoading}
              users={resolvedUsers}
              selectedUserKey={seriesUserKey}
              onUserFilterChange={(uk) => void loadSeriesUser(uk)}
              onGranularityChange={(g) => void loadSeriesGranularity(g)}
              onSelectMonth={(month) => {
                switchTab("users");
                void loadMonth(month);
              }}
            />
          )}

          {usage && (usage.byUser.length > 0 || usage.byKey.length > 0 || usage.byActor.length > 0) && (
            <section className="card">
              <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: 8, marginBottom: 8 }}>
                <h2 style={{ margin: 0 }}>Top callers ({gatewayWindowHeadingLabel(range, customRange)})</h2>
                <button
                  type="button"
                  className="btn small"
                  onClick={() => {
                    setUsersMonth("");
                    switchTab("users");
                  }}
                >
                  View all users
                </button>
              </div>
              <div className="gw-table-wrap">
                <table className="gw-table gw-table-breakdown">
                  <thead>
                    <tr>
                      <th>Caller</th>
                      <th>Requests</th>
                      <th>Input tokens</th>
                      <th>Output tokens</th>
                      <th>Cache tokens</th>
                      <th>Estimated USD</th>
                    </tr>
                  </thead>
                  <tbody>
                    {resolvedUsers.slice(0, 10).map((row) => {
                      const badge = topCallerBadge(row);
                      return (
                        <tr key={row.userKey}>
                          <td title={row.userId || row.userKey || undefined}>
                            {row.displayName}
                            {badge && (
                              <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                                {badge}
                              </span>
                            )}
                          </td>
                          <td>{row.requestCount.toLocaleString("en-US")}</td>
                          <td>{formatTokenCount(row.inputTokens)}</td>
                          <td>{formatTokenCount(row.outputTokens)}</td>
                          <td>{formatTokenCount(row.cachedTokens + row.cacheWriteTokens)}</td>
                          <td>
                            {formatUsdMicros(row.usdMicros)}
                            {row.hasUnpriced && (
                              <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                                unpriced
                              </span>
                            )}
                          </td>
                        </tr>
                      );
                    })}
                  </tbody>
                </table>
              </div>
            </section>
          )}

          {usage && usage.byModel.length > 0 && (
            <section className="card">
              <h2>Top models ({gatewayWindowHeadingLabel(range, customRange)})</h2>
              <div className="gw-table-wrap">
                <table className="gw-table gw-table-breakdown">
                  <thead>
                    <tr>
                      <th>Model</th>
                      <th>Requests</th>
                      <th>Input tokens</th>
                      <th>Output tokens</th>
                      <th>Cache tokens</th>
                      <th>Estimated USD</th>
                    </tr>
                  </thead>
                  <tbody>
                    {usage.byModel.slice(0, 10).map((m) => (
                      <tr key={m.model}>
                        <td>{m.model}</td>
                        <td>{m.requestCount.toLocaleString("en-US")}</td>
                        <td>{formatTokenCount(m.inputTokens)}</td>
                        <td>{formatTokenCount(m.outputTokens)}</td>
                        <td>{formatTokenCount(m.cachedTokens + m.cacheWriteTokens)}</td>
                        <td>
                          {formatUsdMicros(m.usdMicros)}
                          {m.hasUnpriced && (
                            <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                              unpriced
                            </span>
                          )}
                          {m.hasUnpriced && m.usdMicros === 0 && m.model && canWriteBudgets && (
                            <button
                              type="button"
                              className="btn small"
                              style={{ marginLeft: 6 }}
                              aria-label={`Add a price for ${m.model}`}
                              onClick={() => {
                                setPriceModel(m.model);
                                switchTab("prices");
                              }}
                            >
                              Add price
                            </button>
                          )}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
          )}

          <section className="card">
            <h2>Recent traffic</h2>
            <form
              className="gw-filters"
              onSubmit={(e) => {
                e.preventDefault();
                void fetchEvents(false);
              }}
            >
              <Select
                size="small"
                className="gw-select"
                aria-label="Filter by outcome"
                value={filterOutcome}
                onChange={setFilterOutcome}
                options={[
                  { value: "", label: "All outcomes" },
                  { value: "allow", label: "Allow" },
                  { value: "deny", label: "Deny" },
                  { value: "error", label: "Error" },
                ]}
              />
              <input
                className="gw-input"
                aria-label="Filter by model"
                placeholder="Model (exact)"
                value={filterModel}
                onChange={(e) => setFilterModel(e.target.value)}
              />
              {hasCallerOptions ? (() => {
                const callerGroups: SelectOptionGroup[] = [];
                if (callerOptions.observed.length > 0) {
                  callerGroups.push({ label: "Observed callers", options: callerOptions.observed });
                }
                if (callerOptions.otherApiKeys.length > 0) {
                  callerGroups.push({ label: "Other API keys", options: callerOptions.otherApiKeys });
                }
                return (
                  <Select
                    size="small"
                    className="gw-select"
                    aria-label="Filter by caller"
                    value={filterCaller}
                    onChange={setFilterCaller}
                    options={[{ value: "", label: "All callers" }]}
                    groups={callerGroups}
                  />
                );
              })() : (
                <input
                  className="gw-input"
                  aria-label="Filter by API key ID"
                  placeholder="API key ID"
                  value={filterCaller}
                  onChange={(e) => setFilterCaller(e.target.value)}
                />
              )}
              {tokens.length > 0 && (() => {
                const gatewayTokens = tokens.filter((t) => t.kind !== "otlp");
                const otlpTokens = tokens.filter((t) => t.kind === "otlp");
                const sourceGroups: SelectOptionGroup[] = [];
                if (gatewayTokens.length > 0) {
                  sourceGroups.push({
                    label: "Gateways",
                    options: gatewayTokens.map((t) => ({
                      value: t.tokenId,
                      label: `${t.name}${t.revokedAt ? " (revoked)" : ""}`,
                    })),
                  });
                }
                if (otlpTokens.length > 0) {
                  sourceGroups.push({
                    label: "OTLP sinks",
                    options: otlpTokens.map((t) => ({
                      value: t.tokenId,
                      label: `${t.name}${t.revokedAt ? " (revoked)" : ""}`,
                    })),
                  });
                }
                return (
                  <Select
                    size="small"
                    className="gw-select"
                    aria-label="Filter by source"
                    value={filterGateway}
                    onChange={setFilterGateway}
                    options={[{ value: "", label: "All sources" }]}
                    groups={sourceGroups}
                  />
                );
              })()}
              <button
                type="submit"
                className="btn small primary"
                disabled={eventsLoading}
              >
                {eventsLoading ? "Loading..." : "Apply"}
              </button>
            </form>

            {events.length === 0 ? (
              <p className="muted" style={{ marginBottom: 0 }}>
                No gateway traffic recorded yet. Send an LLM or MCP request through agentgateway to see live telemetry here.
              </p>
            ) : (
              <div className="gw-table-wrap">
                <table className="gw-table">
                  <thead>
                    <tr>
                      <th>Time</th>
                      <th>Outcome</th>
                      <th>Source</th>
                      <th>Caller</th>
                      <th>Model / Tool</th>
                      <th>Policy / Reason</th>
                      <th className="gw-num">HTTP</th>
                      <th className="gw-num">Tokens</th>
                      <th className="gw-num">USD</th>
                      <th className="gw-num">Latency</th>
                    </tr>
                  </thead>
                  <tbody>
                    {events.map((ev) => (
                      <tr key={ev.eventId}>
                        <td style={{ whiteSpace: "nowrap" }}>
                          <LocalTime iso={ev.occurredAt} seconds />
                        </td>
                        <td>
                          <span className={`gw-pill gw-pill-${ev.outcome}`}>{ev.outcome}</span>
                        </td>
                        <td style={{ whiteSpace: "nowrap" }}>
                          {gatewayName(ev.gatewayTokenId, tokens)}
                          <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                            {isPassiveOtlpEvent(ev, tokens) ? "OTLP" : "GW"}
                          </span>
                        </td>
                        <td title={ev.keyId || ev.actorId || undefined} style={{ whiteSpace: "nowrap" }}>
                          {callerLabel(ev, apiKeys)}
                          {Boolean(ev.keyId && apiKeys.find((a) => a.keyId === ev.keyId)?.revokedAt) && (
                            <span className="gw-pill gw-pill-muted" style={{ marginLeft: 6 }}>
                              revoked
                            </span>
                          )}
                        </td>
                        <td>{ev.model || ev.mcpTool || ev.path || "-"}</td>
                        <td>
                          {ev.policyId && <div>{ev.policyId}</div>}
                          {ev.reason && <div className="muted" style={{ fontSize: 12 }}>{ev.reason}</div>}
                        </td>
                        <td className="gw-num" style={{ whiteSpace: "nowrap" }}>{ev.httpStatus || "-"}</td>
                        <td className="gw-num" style={{ whiteSpace: "nowrap" }}>{formatTokenCount(eventTotalTokens(ev))}</td>
                        <td className="gw-num" style={{ whiteSpace: "nowrap" }}>
                          {ev.pricingStatus === "unpriced"
                            ? "unpriced"
                            : ev.pricingStatus === "priced"
                              ? formatUsdMicros(ev.usdMicros)
                              : "-"}
                        </td>
                        <td className="gw-num" style={{ whiteSpace: "nowrap" }}>
                          {ev.latencyMs > 0 ? `${ev.latencyMs.toLocaleString("en-US")}ms` : "-"}
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}

            {nextPageToken && (
              <div style={{ marginTop: 12 }}>
                <button
                  type="button"
                  className="btn small"
                  disabled={eventsLoading}
                  onClick={() => fetchEvents(true)}
                >
                  {eventsLoading ? "Loading..." : "Load more"}
                </button>
              </div>
            )}
          </section>
        </Tabs.Panel>
      )}

      {props.canReadPolicies && (
        <Tabs.Panel value="policies">
          {operatorPolicies.length > 0 && (
            <section className="card">
              <h2>Operator guardrails (read-only)</h2>
              <p className="muted" style={{ marginTop: 0, fontSize: 13 }}>
                Configured in deployment YAML with <code>operatorEnforced: true</code>. Evaluated ahead of all enterprise rules.
              </p>
              <div className="gw-table-wrap">
                <table className="gw-table">
                  <thead>
                    <tr>
                      <th>Policy ID</th>
                      <th>Effect</th>
                      <th>Scope</th>
                      <th>Models / Tools / Paths</th>
                    </tr>
                  </thead>
                  <tbody>
                    {operatorPolicies.map((p) => (
                      <tr key={p.policyId}>
                        <td>
                          {p.policyId}{" "}
                          <span className="gw-pill gw-pill-operator">Operator guardrail</span>
                        </td>
                        <td>
                          <span className={`gw-pill gw-pill-${p.effect}`}>{p.effect}</span>
                        </td>
                        <td>{p.description || "Deployment-wide"}</td>
                        <td>
                          <code>
                            {[...p.models, ...p.mcpTools, ...p.paths].join(", ") || "*"}
                          </code>
                        </td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            </section>
          )}

          <section className="card">
            <div className="gw-card-head">
              <h2>Enterprise policies</h2>
              {canWritePolicies && (
                <button type="button" className="btn primary small" onClick={openCreatePolicy}>
                  New policy
                </button>
              )}
            </div>
            {polError && <div className="gw-error" role="alert">{polError}</div>}
            {policies.length === 0 ? (
              <p className="muted" style={{ marginBottom: 0 }}>
                No enterprise policies yet. Requests fall through to deployment defaults ({props.status.defaultEffect}).
              </p>
            ) : (
              <div className="gw-table-wrap">
                <table className="gw-table">
                  <thead>
                    <tr>
                      <th>Priority</th>
                      <th>Policy ID</th>
                      <th>Effect</th>
                      <th>Matchers</th>
                      <th>Options</th>
                      <th>Status</th>
                      {props.canManagePolicies && <th>Actions</th>}
                    </tr>
                  </thead>
                  <tbody>
                    {policies.map((p) => (
                      <tr key={p.policyId}>
                        <td>{p.priority}</td>
                        <td>
                          <div>{p.policyId}</div>
                          {p.description && <div className="muted" style={{ fontSize: 12 }}>{p.description}</div>}
                        </td>
                        <td>
                          <span className={`gw-pill gw-pill-${p.effect}`}>{p.effect}</span>
                        </td>
                        <td style={{ fontSize: 12.5 }}>
                          {p.models.length > 0 && <div>models: <code>{p.models.join(", ")}</code></div>}
                          {p.mcpTools.length > 0 && <div>tools: <code>{p.mcpTools.join(", ")}</code></div>}
                          {p.paths.length > 0 && <div>paths: <code>{p.paths.join(", ")}</code></div>}
                          {p.roles.length > 0 && <div>roles: <code>{p.roles.join(", ")}</code></div>}
                          {p.keyIds.length > 0 && <div>keys: <code>{p.keyIds.join(", ")}</code></div>}
                          {p.models.length === 0 &&
                            p.mcpTools.length === 0 &&
                            p.paths.length === 0 &&
                            p.roles.length === 0 &&
                            p.keyIds.length === 0 && <span className="muted">all requests</span>}
                        </td>
                        <td style={{ fontSize: 12.5 }}>
                          {p.requireApproval && (
                            <div>
                              approval required
                              {p.approvers.length > 0 && (
                                <>
                                  {" "}from {p.approvalQuorum === "all" ? "all" : "any"} of <code>{p.approvers.join(", ")}</code> within{" "}
                                  {formatHours(p.approvalTtlSeconds)} h
                                </>
                              )}
                            </div>
                          )}
                          {needsApprovers(p) && (
                            <div className="gw-error">No approvers, so the tool calls it holds are blocked. Edit it to add some.</div>
                          )}
                          {p.captureDataset && (
                            <div>
                              capture: <code>{p.captureDataset}</code>
                              {p.captureBodies ? " (with bodies)" : " (metadata only)"}
                            </div>
                          )}
                          {!p.requireApproval && !p.captureDataset && <span className="muted">-</span>}
                        </td>
                        <td>
                          <span className={`gw-pill ${p.enabled ? "gw-pill-allow" : "gw-pill-muted"}`}>
                            {p.enabled ? "enabled" : "disabled"}
                          </span>
                        </td>
                        {props.canManagePolicies && (
                          <td style={{ whiteSpace: "nowrap" }}>
                            {canWritePolicies && (
                              <>
                                <button type="button" className="btn small" onClick={() => editPolicy(p)}>
                                  Edit
                                </button>{" "}
                                <button type="button" className="btn small" onClick={() => togglePolicy(p)}>
                                  {p.enabled ? "Disable" : "Enable"}
                                </button>{" "}
                              </>
                            )}
                            <button
                              type="button"
                              className="btn small danger"
                              disabled={polDeleting}
                              onClick={() => setPendingDeletePolicy(p.policyId)}
                            >
                              Delete
                            </button>
                          </td>
                        )}
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </section>
        </Tabs.Panel>
      )}

      {props.canReadBudgets && (
        <Tabs.Panel value="budgets">
          <div className="gw-card-head">
            <h2>Budgets</h2>
            {canWriteBudgets && (
              <button type="button" className="btn primary small" onClick={openCreateBudget}>
                New budget
              </button>
            )}
          </div>
          {bgtError && <div className="gw-error" role="alert">{bgtError}</div>}

          {budgets.length > 0 ? (
            <div className="gw-budget-grid">
              {budgets.map((b) => {
                const tokPct = budgetPercent(b.currentUsage.totalTokens, b.maxTokens);
                const tokState = budgetState(b.currentUsage.totalTokens, b.maxTokens);
                const usdPct = budgetPercent(b.currentUsage.usdMicros, b.maxUsdMicros);
                const usdState = budgetState(b.currentUsage.usdMicros, b.maxUsdMicros);
                return (
                  <div key={b.budgetId} className="gw-budget-card">
                    <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", marginBottom: 6 }}>
                      <strong><code>{b.budgetId}</code></strong>
                      <span className={`gw-pill ${b.enabled ? "gw-pill-allow" : "gw-pill-muted"}`}>
                        {b.period} &middot; {b.enabled ? "active" : "paused"}
                      </span>
                    </div>
                    <div className="muted" style={{ fontSize: 12.5, marginBottom: 10 }}>
                      Scope: {b.scopeKind === "api_key" ? `API key ${b.scopeId}` : "Entire enterprise"}
                    </div>

                    {b.maxTokens > 0 && (
                      <div>
                        <div style={{ display: "flex", justifyContent: "space-between", fontSize: 12.5 }}>
                          <span>Tokens</span>
                          <span>
                            {formatTokenCount(b.currentUsage.totalTokens)} / {formatTokenCount(b.maxTokens)} ({tokPct}%)
                          </span>
                        </div>
                        <div className="gw-bar-track">
                          <div
                            className={`gw-bar-fill${tokState === "ok" ? "" : ` ${tokState}`}`}
                            style={{ width: `${tokPct}%` }}
                          />
                        </div>
                      </div>
                    )}

                    {b.maxUsdMicros > 0 && (
                      <div>
                        <div style={{ display: "flex", justifyContent: "space-between", fontSize: 12.5 }}>
                          <span>USD spend</span>
                          <span>
                            {formatUsdMicros(b.currentUsage.usdMicros)} / {formatUsdMicros(b.maxUsdMicros)} ({usdPct}%)
                          </span>
                        </div>
                        <div className="gw-bar-track">
                          <div
                            className={`gw-bar-fill${usdState === "ok" ? "" : ` ${usdState}`}`}
                            style={{ width: `${usdPct}%` }}
                          />
                        </div>
                      </div>
                    )}

                    {props.canManageBudgets && (
                      <div style={{ marginTop: 10, display: "flex", gap: 6 }}>
                        {canWriteBudgets && (
                          <button type="button" className="btn small" onClick={() => editBudget(b)}>
                            Edit
                          </button>
                        )}
                        <button
                          type="button"
                          className="btn small danger"
                          disabled={bgtDeleting}
                          onClick={() => setPendingDeleteBudget(b.budgetId)}
                        >
                          Delete
                        </button>
                      </div>
                    )}
                  </div>
                );
              })}
            </div>
          ) : (
            <section className="card">
              <p className="muted" style={{ margin: 0 }}>
                No token or USD budgets configured yet. Add a daily or monthly cap to enforce fail-closed HTTP 429 limits on ext_authz.
              </p>
            </section>
          )}
        </Tabs.Panel>
      )}

      {props.canReadBudgets && (
        <Tabs.Panel value="prices">
          <ModelPrices
            key={priceModel}
            prices={prices}
            onPrices={setPrices}
            addModel={priceModel}
            canSet={canWriteBudgets}
            canDelete={props.canManageBudgets}
          />
        </Tabs.Panel>
      )}

      {props.canReadEvents && (
        <Tabs.Panel value="users">
          <GatewayUsers
            usage={usage}
            usageLoading={usageLoading}
            apiKeys={apiKeys}
            range={range}
            customRange={customRange}
            selectedMonth={usersMonth}
            onRangeChange={(r, c) => void loadRange(r, c)}
            onMonthChange={(m) => void loadMonth(m)}
            onInspectTraffic={(callerValue) => {
              void viewCallerEvents(callerValue);
            }}
          />
        </Tabs.Panel>
      )}

      {props.canReadPolicies && (
        <Tabs.Panel value="gateways">
          <RemoteGateways
            tokens={tokens}
            onTokens={setTokens}
            loadFailed={props.initialTokens === null}
            controlPlaneEndpoint={props.status.controlPlaneEndpoint}
            otlpHttpEndpoint={props.status.otlpHttpEndpoint}
            maxTokens={props.status.maxGatewayTokens}
            maxOtlpTokens={props.status.maxOtlpTokens}
            canCreate={canWritePolicies}
            canRevoke={props.canManagePolicies}
            usage={usage}
            usageLoading={usageLoading}
            range={range}
            customRange={customRange}
            eventRetentionDays={props.status.eventRetentionDays}
            onRangeChange={loadRange}
            canReadEvents={props.canReadEvents}
            apiKeys={apiKeys}
            otlpEnabled={props.status.otlpEnabled}
            defaultEffect={props.status.defaultEffect}
            policyCount={policies.length + operatorPolicies.length}
            budgetCount={budgets.length}
            onViewEvents={props.canReadEvents ? viewGatewayEvents : undefined}
          />
        </Tabs.Panel>
      )}

      <Tabs.Panel value="connect">
        <section className="card">
          <h2>Connect to agentgateway</h2>
          <p className="muted" style={{ marginTop: 0 }}>
            Point your OpenAI, Anthropic, or MCP client at <code>{props.gatewayPublicURL}</code> and authenticate with a Jennah API key (<code>jennah_sk_...</code>).
          </p>

          <h3 style={{ fontSize: 14, marginBottom: 4 }}>curl</h3>
          <CopyBlock code={curlSnippet} />

          <h3 style={{ fontSize: 14, marginBottom: 4 }}>OpenAI SDK (TypeScript)</h3>
          <CopyBlock code={openaiSnippet} />

          <h3 style={{ fontSize: 14, marginBottom: 4 }}>Anthropic SDK (TypeScript)</h3>
          <CopyBlock code={anthropicSnippet} />

          {props.status.otlpHttpEndpoint && (
            <>
              <h3 style={{ fontSize: 16, marginTop: 24, marginBottom: 4 }}>OTLP Telemetry Sink (passive audit and usage)</h3>
              <p className="muted" style={{ marginTop: 0 }}>
                Export telemetry directly to <code>{props.status.otlpHttpEndpoint}</code> using a dedicated{" "}
                <code>jennah_gw_...</code> gateway token created in the Remote gateways tab. Passive OTLP exports record
                audit events and daily usage without incrementing inline budgets by default.
              </p>

              <h4 style={{ fontSize: 13.5, marginBottom: 4 }}>Claude Code (OTel logs and metrics)</h4>
              <CopyBlock
                code={`export CLAUDE_CODE_ENABLE_TELEMETRY=1
export OTEL_LOGS_EXPORTER=otlp
export OTEL_METRICS_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT="${props.status.otlpHttpEndpoint}"
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer $JENNAH_GATEWAY_TOKEN"`}
              />

              <h4 style={{ fontSize: 13.5, marginBottom: 4 }}>Claude Platform Console (server-side traces)</h4>
              <CopyBlock
                code={`Endpoint: ${props.status.otlpHttpEndpoint}/v1/traces
Header:   Authorization: Bearer $JENNAH_GATEWAY_TOKEN`}
              />
            </>
          )}
        </section>
      </Tabs.Panel>
      </Tabs.Root>

      {polDialogMode && canWritePolicies && (
        <FormDialog
          title={polDialogMode === "edit" ? `Edit policy "${polId}"` : "New policy"}
          subtitle="Enterprise policies run in priority order (lowest number first) after operator guardrails."
          size="wide"
          busy={polSaving}
          onClose={() => setPolDialogMode(null)}
        >
          {polDialogError && <div className="gw-error" role="alert">{polDialogError}</div>}
          <form onSubmit={savePolicy}>
            <div className="gw-form-grid">
              <div className="gw-field">
                <label htmlFor="pol-id">Policy ID</label>
                <input
                  id="pol-id"
                  className="gw-input"
                  required
                  readOnly={polDialogMode === "edit"}
                  placeholder="deny-expensive-models"
                  value={polId}
                  onChange={(e) => setPolId(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-effect">Effect</label>
                <Select
                  id="pol-effect"
                  className="gw-select"
                  value={polEffect}
                  onChange={(v) => setPolEffect(v as GatewayEffect)}
                  options={[
                    { value: "deny", label: "Deny" },
                    { value: "allow", label: "Allow" },
                  ]}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-priority">Priority (lower runs first)</label>
                <input
                  id="pol-priority"
                  type="number"
                  className="gw-input"
                  value={polPriority}
                  onChange={(e) => setPolPriority(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-desc">Description</label>
                <input
                  id="pol-desc"
                  className="gw-input"
                  placeholder="Block Opus models on dev keys"
                  value={polDescription}
                  onChange={(e) => setPolDescription(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-models">Model globs (comma-separated)</label>
                <input
                  id="pol-models"
                  className="gw-input"
                  placeholder="*opus*, gpt-4o*"
                  value={polModels}
                  onChange={(e) => setPolModels(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-mcp">MCP tool globs (comma-separated)</label>
                <input
                  id="pol-mcp"
                  className="gw-input"
                  placeholder="datasets:*, memory:write"
                  value={polMcpTools}
                  onChange={(e) => setPolMcpTools(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-paths">Path globs (comma-separated)</label>
                <input
                  id="pol-paths"
                  className="gw-input"
                  placeholder="/v1/chat/*, /mcp"
                  value={polPaths}
                  onChange={(e) => setPolPaths(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-roles">Roles (comma-separated)</label>
                <input
                  id="pol-roles"
                  className="gw-input"
                  placeholder="member, admin"
                  value={polRoles}
                  onChange={(e) => setPolRoles(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-keys">API key IDs (comma-separated)</label>
                <input
                  id="pol-keys"
                  className="gw-input"
                  placeholder="key-123"
                  value={polKeyIds}
                  onChange={(e) => setPolKeyIds(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="pol-ds">Capture dataset ID (optional)</label>
                <input
                  id="pol-ds"
                  className="gw-input"
                  placeholder="llm-traces"
                  value={polCaptureDataset}
                  onChange={(e) => {
                    setPolCaptureDataset(e.target.value);
                    if (!e.target.value.trim()) setPolCaptureBodies(false);
                  }}
                />
              </div>
            </div>

            <div style={{ display: "flex", flexWrap: "wrap", gap: 16, marginBottom: 12, fontSize: 13.5 }}>
              <label className="ui-control-label">
                <Switch checked={polEnabled} onCheckedChange={setPolEnabled} />
                <span>Enabled</span>
              </label>
              <label className="ui-control-label">
                <Checkbox
                  checked={polRequireApproval}
                  onCheckedChange={setPolRequireApproval}
                />
                <span>Require human approval</span>
              </label>
              <label className="ui-control-label">
                <Checkbox
                  disabled={!polCaptureDataset.trim()}
                  checked={polCaptureBodies}
                  onCheckedChange={setPolCaptureBodies}
                />
                <span>Capture prompt and response text</span>
              </label>
            </div>

            {polRequireApproval && (
              <>
                <div className="gw-form-grid">
                  <div className="gw-field">
                    <label htmlFor="pol-approvers">Approver emails (comma-separated)</label>
                    <input
                      id="pol-approvers"
                      className="gw-input"
                      placeholder="dana@acme.com, lee@acme.com"
                      value={polApprovers}
                      onChange={(e) => setPolApprovers(e.target.value)}
                    />
                  </div>
                  <div className="gw-field">
                    <label htmlFor="pol-quorum">Who must approve</label>
                    <Select
                      id="pol-quorum"
                      className="gw-select"
                      value={polQuorum}
                      onChange={(v) => setPolQuorum(v as GatewayApprovalQuorum)}
                      options={[
                        { value: "any", label: "Any one approver" },
                        { value: "all", label: "All approvers" },
                      ]}
                    />
                  </div>
                  <div className="gw-field">
                    <label htmlFor="pol-ttl">Approval expires after (hours)</label>
                    <input
                      id="pol-ttl"
                      type="number"
                      min="0.0167"
                      max="720"
                      step="any"
                      required
                      className="gw-input"
                      value={polTtlHours}
                      onChange={(e) => setPolTtlHours(e.target.value)}
                    />
                  </div>
                </div>
                <div className="gw-notice">
                  Approvers are emailed the tool name and its exact arguments, so anything secret in them is emailed
                  too. Each approval lets one identical call through.
                </div>
              </>
            )}

            {polCaptureBodies && (
              <div className="gw-notice">
                {props.status.bodyRedactionActive
                  ? "Prompt and response text will pass through the deployment's active redact.Scrubber before being stored in your enterprise dataset."
                  : "Disclosure: no secrets or PII detector is currently active on this deployment (redact.None). Enabling body capture stores raw prompt and response text in your enterprise dataset."}
              </div>
            )}

            <div className="form-dialog-actions">
              <button
                type="button"
                className="btn small"
                disabled={polSaving}
                onClick={() => setPolDialogMode(null)}
              >
                Cancel
              </button>
              <button type="submit" className="btn primary small" disabled={polSaving}>
                {polSaving ? "Saving…" : polDialogMode === "edit" ? "Save changes" : "Create policy"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}

      {bgtDialogMode && canWriteBudgets && (
        <FormDialog
          title={bgtDialogMode === "edit" ? `Edit budget "${bgtId}"` : "New budget"}
          subtitle="Budgets enforce fail-closed HTTP 429 limits across your enterprise or a single API key."
          busy={bgtSaving}
          onClose={() => setBgtDialogMode(null)}
        >
          {bgtDialogError && <div className="gw-error" role="alert">{bgtDialogError}</div>}
          <form onSubmit={saveBudget}>
            <div className="gw-form-grid">
              <div className="gw-field">
                <label htmlFor="bgt-id">Budget ID</label>
                <input
                  id="bgt-id"
                  className="gw-input"
                  required
                  readOnly={bgtDialogMode === "edit"}
                  placeholder="ent-daily-cap"
                  value={bgtId}
                  onChange={(e) => setBgtId(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="bgt-scope">Scope</label>
                <Select
                  id="bgt-scope"
                  className="gw-select"
                  value={bgtScope}
                  onChange={(v) => setBgtScope(v as GatewayBudgetScope)}
                  options={[
                    { value: "enterprise", label: "Enterprise-wide" },
                    { value: "api_key", label: "Single API key" },
                  ]}
                />
              </div>
              {bgtScope === "api_key" && (
                <div className="gw-field">
                  <label htmlFor="bgt-scope-id">API key ID</label>
                  <input
                    id="bgt-scope-id"
                    className="gw-input"
                    required
                    placeholder="key-id"
                    value={bgtScopeId}
                    onChange={(e) => setBgtScopeId(e.target.value)}
                  />
                </div>
              )}
              <div className="gw-field">
                <label htmlFor="bgt-period">UTC window</label>
                <Select
                  id="bgt-period"
                  className="gw-select"
                  value={bgtPeriod}
                  onChange={(v) => setBgtPeriod(v as GatewayBudgetPeriod)}
                  options={[
                    { value: "daily", label: "Daily (UTC midnight reset)" },
                    { value: "monthly", label: "Monthly (UTC 1st reset)" },
                  ]}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="bgt-tokens">Max tokens (optional)</label>
                <input
                  id="bgt-tokens"
                  type="number"
                  min="0"
                  className="gw-input"
                  placeholder="1000000"
                  value={bgtMaxTokens}
                  onChange={(e) => setBgtMaxTokens(e.target.value)}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="bgt-usd">Max USD spend (optional)</label>
                <input
                  id="bgt-usd"
                  type="number"
                  min="0"
                  step="0.01"
                  className="gw-input"
                  placeholder="50.00"
                  value={bgtMaxUsd}
                  onChange={(e) => setBgtMaxUsd(e.target.value)}
                />
              </div>
            </div>
            <div style={{ marginBottom: 4, fontSize: 13.5 }}>
              <label className="ui-control-label">
                <Switch checked={bgtEnabled} onCheckedChange={setBgtEnabled} />
                <span>Enabled</span>
              </label>
            </div>
            <div className="form-dialog-actions">
              <button
                type="button"
                className="btn small"
                disabled={bgtSaving}
                onClick={() => setBgtDialogMode(null)}
              >
                Cancel
              </button>
              <button type="submit" className="btn primary small" disabled={bgtSaving}>
                {bgtSaving ? "Saving…" : bgtDialogMode === "edit" ? "Save changes" : "Create budget"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}

      {pendingDeletePolicy && (
        <ConfirmDialog
          title={`Delete policy "${pendingDeletePolicy}"?`}
          message={`Delete policy "${pendingDeletePolicy}"? Requests matching it will fall through to remaining policies and the deployment default (${props.status.defaultEffect}).`}
          confirmLabel="Delete policy"
          busy={polDeleting}
          onCancel={() => setPendingDeletePolicy(null)}
          onConfirm={() => void removePolicy(pendingDeletePolicy)}
        />
      )}

      {pendingDeleteBudget && (
        <ConfirmDialog
          title={`Delete budget "${pendingDeleteBudget}"?`}
          message={`Delete budget "${pendingDeleteBudget}"? Token and USD caps enforced by this budget will stop immediately.`}
          confirmLabel="Delete budget"
          busy={bgtDeleting}
          onCancel={() => setPendingDeleteBudget(null)}
          onConfirm={() => void removeBudget(pendingDeleteBudget)}
        />
      )}
    </div>
  );
}
