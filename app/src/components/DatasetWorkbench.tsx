"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSearchParams } from "next/navigation";
import { Tabs } from "@base-ui/react/tabs";
import {
  columnTypeLabel,
  keyFirst,
  schemaStatusLabel,
} from "@/lib/datastore";
import DatasetSchema, {
  DatasetOverview,
  UsageCompact,
  type Schema,
} from "@/components/DatasetSchema";
import DataBrowser from "@/components/DataBrowser";
import LocalTime from "@/components/LocalTime";
import RefreshIcon from "@/components/RefreshIcon";

export type StudioTab = "schema" | "data" | "semantic";

// POLL_MS is how often a PENDING table is re-read. A schema change is applied
// asynchronously and takes seconds per table, so this spares the reader a
// manual reload while it lands — and updates the Explorer tree, Schema, and
// Data tabs together as soon as a table becomes ready.
const POLL_MS = 3_000;

function normalizeStudioTab(
  raw: string | null | undefined,
  fallback: StudioTab,
): StudioTab {
  if (raw === "schema" || raw === "data" || raw === "semantic") return raw;
  // Backward compatibility with ?tab=rows deep links.
  if (raw === "rows") return "data";
  return fallback;
}

export default function DatasetWorkbench({
  datasetId,
  initial,
  canReadData,
}: {
  datasetId: string;
  initial: Schema;
  canReadData: boolean;
}) {
  const [schema, setSchema] = useState<Schema>(initial);
  const [schemaError, setSchemaError] = useState<string | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const [treeFilter, setTreeFilter] = useState("");
  const [expanded, setExpanded] = useState<Record<string, boolean>>({});
  const fetching = useRef(false);
  const abortRef = useRef<AbortController | null>(null);

  const searchParams = useSearchParams();
  const urlTable = searchParams.get("table");

  const defaultTable = useMemo(() => {
    const ready = initial.tables.find((t) => t.status === "SCHEMA_STATUS_READY");
    return ready?.name ?? initial.tables[0]?.name ?? "";
  }, [initial.tables]);

  // "" means the Dataset Overview root node is selected in the Explorer tree.
  const [selectedTableName, setSelectedTableName] = useState<string>(() => {
    if (urlTable === "__overview__") return "";
    if (urlTable && initial.tables.some((t) => t.name === urlTable)) return urlTable;
    return defaultTable;
  });

  // Read `view` first so top-level page tabs (`tab=danger`) stay decoupled; fall
  // back to legacy `tab=rows|data|semantic` deep links.
  const urlTab = normalizeStudioTab(
    searchParams.get("view") ?? searchParams.get("tab"),
    "schema",
  );
  const [tab, setTab] = useState<StudioTab>(urlTab);

  useEffect(() => {
    setTab(urlTab);
  }, [urlTab]);

  useEffect(() => {
    if (!urlTable) return;
    if (urlTable === "__overview__") {
      setSelectedTableName("");
    } else if (schema.tables.some((t) => t.name === urlTable)) {
      setSelectedTableName(urlTable);
    }
  }, [urlTable, schema.tables]);

  const activeTable = useMemo(
    () => schema.tables.find((t) => t.name === selectedTableName) ?? null,
    [schema.tables, selectedTableName],
  );

  const hasSearchableVectors = useMemo(
    () =>
      (activeTable?.columns ?? []).some(
        (c) => c.type === "COLUMN_TYPE_VECTOR" && c.vector?.sourceColumn,
      ),
    [activeTable],
  );

  const effectiveTab: StudioTab =
    tab === "semantic" && !hasSearchableVectors ? "data" : tab;

  function syncUrl(nextTable: string, nextTab: StudioTab) {
    if (typeof window === "undefined") return;
    const url = new URL(window.location.href);
    const legacyTab = url.searchParams.get("tab");
    if (legacyTab && legacyTab !== "danger") url.searchParams.delete("tab");
    if (!nextTable) {
      url.searchParams.set("table", "__overview__");
      url.searchParams.delete("view");
    } else {
      if (nextTable === defaultTable) url.searchParams.delete("table");
      else url.searchParams.set("table", nextTable);
      if (nextTab === "schema") url.searchParams.delete("view");
      else url.searchParams.set("view", nextTab);
    }
    window.history.replaceState(null, "", url.pathname + url.search + url.hash);
  }

  function selectTable(name: string, nextTab?: StudioTab) {
    const resolvedTab = nextTab ?? tab;
    setSelectedTableName(name);
    if (nextTab) setTab(nextTab);
    syncUrl(name, resolvedTab);
  }

  function selectTab(next: StudioTab) {
    setTab(next);
    syncUrl(selectedTableName, next);
  }

  function toggleExpand(tableName: string) {
    setExpanded((prev) => ({ ...prev, [tableName]: !prev[tableName] }));
  }

  const pendingCount = schema.tables.filter(
    (t) => t.status === "SCHEMA_STATUS_PENDING",
  ).length;
  const pending = pendingCount > 0;

  const reloadSchema = useCallback(async () => {
    if (fetching.current) return;
    fetching.current = true;
    setRefreshing(true);
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    try {
      const res = await fetch(
        `/api/datasets/${encodeURIComponent(datasetId)}/schema`,
        { cache: "no-store", signal: ctrl.signal },
      );
      if (ctrl.signal.aborted) return;
      if (!res.ok) {
        setSchemaError(
          res.status === 403
            ? "You no longer hold datastore.schema:read, so this schema cannot be refreshed."
            : res.status === 404
              ? "This dataset is no longer readable. It may have been deleted, or your access to it may have been withdrawn."
              : "Couldn't refresh the schema.",
        );
        return;
      }
      const body = (await res.json()) as { schema: Schema };
      if (ctrl.signal.aborted) return;
      setSchema(body.schema);
      setSchemaError(null);
    } catch {
      if (!ctrl.signal.aborted) setSchemaError("Couldn't refresh the schema.");
    } finally {
      if (abortRef.current === ctrl) {
        abortRef.current = null;
        fetching.current = false;
      }
      if (!ctrl.signal.aborted) setRefreshing(false);
    }
  }, [datasetId]);

  useEffect(() => {
    return () => {
      if (abortRef.current) {
        abortRef.current.abort();
        abortRef.current = null;
        fetching.current = false;
      }
    };
  }, []);

  useEffect(() => {
    if (!pending) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "visible") reloadSchema();
    }, POLL_MS);
    return () => clearInterval(timer);
  }, [pending, reloadSchema]);

  const needle = treeFilter.trim().toLowerCase();
  const filteredTables = needle
    ? schema.tables.filter(
        (t) =>
          t.name.toLowerCase().includes(needle) ||
          t.columns.some((c) => c.name.toLowerCase().includes(needle)),
      )
    : schema.tables;

  return (
    <div className="ds-studio">
      {/* Left Object Explorer (BigQuery / Spanner / pgAdmin tree) */}
      <aside className="ds-explorer" aria-label="Dataset object explorer">
        <div className="ds-explorer-head">
          <span className="ds-explorer-title">Explorer</span>
          <button
            className="ds-icon-btn"
            type="button"
            title="Refresh schema"
            aria-label="Refresh schema"
            onClick={reloadSchema}
            disabled={refreshing}
          >
            <RefreshIcon />
          </button>
        </div>

        {schema.tables.length > 3 && (
          <div className="ds-explorer-search">
            <input
              className="input ds-explorer-input"
              type="search"
              aria-label="Filter tables or columns"
              placeholder="Filter tables or columns…"
              value={treeFilter}
              onChange={(e) => setTreeFilter(e.target.value)}
            />
          </div>
        )}

        <nav className="ds-explorer-tree" aria-label="Dataset tables">
          {/* Dataset root node */}
          <button
            type="button"
            aria-current={activeTable === null ? "true" : undefined}
            className={
              activeTable === null
                ? "ds-tree-node ds-tree-root is-selected"
                : "ds-tree-node ds-tree-root"
            }
            onClick={() => selectTable("")}
          >
            <svg
              className="ds-tree-icon"
              viewBox="0 0 16 16"
              width="14"
              height="14"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.5"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <ellipse cx="8" cy="3.5" rx="5.5" ry="2" />
              <path d="M2.5 3.5v9c0 1.1 2.5 2 5.5 2s5.5-.9 5.5-2v-9" />
              <path d="M2.5 8c0 1.1 2.5 2 5.5 2s5.5-.9 5.5-2" />
            </svg>
            <span className="ds-tree-label" title={datasetId}>
              {datasetId}
            </span>
            <span className="ds-tree-badge">{schema.tables.length}</span>
          </button>

          {/* Tables section */}
          <div className="ds-tree-group-label">
            <span>Tables</span>
            {pending && (
              <span className="ds-tab-pending" aria-label="Schema applying">
                applying
              </span>
            )}
          </div>

          {schema.tables.length === 0 ? (
            <p className="muted ds-tree-empty">No tables declared yet.</p>
          ) : filteredTables.length === 0 ? (
            <p className="muted ds-tree-empty">No matching tables.</p>
          ) : (
            filteredTables.map((t) => {
              const isSelected = activeTable?.name === t.name;
              const isExpanded = Boolean(expanded[t.name]) || Boolean(needle);
              const status = schemaStatusLabel(t.status);
              const orderedCols = keyFirst(t.columns, t.primaryKey);
              const pkSet = new Set(t.primaryKey);
              return (
                <div className="ds-tree-branch" key={t.name}>
                  <div
                    className={
                      isSelected ? "ds-tree-row is-selected" : "ds-tree-row"
                    }
                  >
                    <button
                      type="button"
                      className="ds-tree-chev-btn"
                      aria-label={
                        isExpanded ? `Collapse ${t.name} columns` : `Expand ${t.name} columns`
                      }
                      aria-expanded={isExpanded}
                      onClick={() => toggleExpand(t.name)}
                    >
                      <svg
                        className={isExpanded ? "ds-tree-chev is-open" : "ds-tree-chev"}
                        viewBox="0 0 12 12"
                        width="11"
                        height="11"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="1.6"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                        aria-hidden="true"
                      >
                        <path d="M4.25 2.75L7.75 6L4.25 9.25" />
                      </svg>
                    </button>
                    <button
                      type="button"
                      aria-current={isSelected ? "true" : undefined}
                      className="ds-tree-node ds-tree-table-btn"
                      onClick={() => selectTable(t.name)}
                    >
                      <svg
                        className="ds-tree-icon"
                        viewBox="0 0 16 16"
                        width="13"
                        height="13"
                        fill="none"
                        stroke="currentColor"
                        strokeWidth="1.4"
                        strokeLinecap="round"
                        strokeLinejoin="round"
                        aria-hidden="true"
                      >
                        <rect x="2" y="2.5" width="12" height="11" rx="1.5" />
                        <path d="M2 6h12" />
                        <path d="M6.5 6v7.5" />
                      </svg>
                      <span className="ds-tree-label ds-mono" title={t.name}>
                        {t.name}
                      </span>
                      <span
                        className={`ds-status-dot is-${status}`}
                        title={`Status: ${status}`}
                        aria-hidden="true"
                      />
                      <span className="ds-tree-badge">{t.columns.length}</span>
                    </button>
                  </div>

                  {isExpanded && (
                    <div className="ds-tree-cols">
                      {orderedCols.map((c) => {
                        const isPk = pkSet.has(c.name);
                        return (
                          <button
                            key={c.name}
                            type="button"
                            className="ds-tree-col"
                            title={`${c.name}: ${columnTypeLabel(c.type)}${isPk ? " (primary key)" : ""}`}
                            onClick={() => selectTable(t.name, "schema")}
                          >
                            <span className="ds-tree-col-name">
                              {isPk ? (
                                <span className="ds-tree-pk" aria-label="Primary key">
                                  PK
                                </span>
                              ) : (
                                <span className="ds-tree-bullet" aria-hidden="true">
                                  ·
                                </span>
                              )}
                              <span className="ds-mono">{c.name}</span>
                            </span>
                            <span className="ds-tree-col-type">
                              {shortType(c.type, c.vector?.dimensions)}
                            </span>
                          </button>
                        );
                      })}
                    </div>
                  )}
                </div>
              );
            })
          )}
        </nav>

        <UsageCompact usage={schema.usage} />
      </aside>

      {/* Right Main Workspace */}
      <div className="ds-workspace">
        {schemaError && (
          <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
            {schemaError}
          </div>
        )}

        {pending && (
          <p className="muted ds-pending-note" style={{ marginTop: 0 }}>
            <span className="status status-provisioning">pending</span>
            <span>
              {pendingCount} table{pendingCount === 1 ? " is" : "s are"} applying.
              Refreshing every {POLL_MS / 1000}s until provisioning completes.
            </span>
          </p>
        )}

        {!activeTable ? (
          <DatasetOverview
            datasetId={datasetId}
            schema={schema}
            canReadData={canReadData}
            onSelectTable={(name, targetTab) => selectTable(name, targetTab)}
          />
        ) : (
          <section className="card ds-workspace-card">
            <div className="ds-ws-head">
              <div className="ds-ws-title-row">
                <div className="ds-ws-title">
                  <svg
                    className="ds-tree-icon"
                    viewBox="0 0 16 16"
                    width="16"
                    height="16"
                    fill="none"
                    stroke="currentColor"
                    strokeWidth="1.5"
                    strokeLinecap="round"
                    strokeLinejoin="round"
                    aria-hidden="true"
                  >
                    <rect x="2" y="2.5" width="12" height="11" rx="1.5" />
                    <path d="M2 6h12" />
                    <path d="M6.5 6v7.5" />
                  </svg>
                  <h2>
                    <code>{activeTable.name}</code>
                  </h2>
                  <span
                    className={`status status-${schemaStatusLabel(activeTable.status)}`}
                  >
                    {schemaStatusLabel(activeTable.status)}
                  </span>
                </div>
                <div className="ds-ws-meta muted">
                  <span>
                    PK:{" "}
                    {activeTable.primaryKey.length === 0 ? (
                      "-"
                    ) : (
                      activeTable.primaryKey.map((k, i) => (
                        <span key={k}>
                          {i > 0 && ", "}
                          <code>{k}</code>
                        </span>
                      ))
                    )}
                  </span>
                  <span className="ds-meta-sep" aria-hidden="true">
                    ·
                  </span>
                  <span>
                    {activeTable.columns.length} col
                    {activeTable.columns.length === 1 ? "" : "s"}
                  </span>
                  {activeTable.indexes.length > 0 && (
                    <>
                      <span className="ds-meta-sep" aria-hidden="true">
                        ·
                      </span>
                      <span>
                        {activeTable.indexes.length} index
                        {activeTable.indexes.length === 1 ? "" : "es"}
                      </span>
                    </>
                  )}
                  <span className="ds-meta-sep" aria-hidden="true">
                    ·
                  </span>
                  <span>
                    Declared <LocalTime iso={activeTable.createdAt} />
                  </span>
                </div>
              </div>
              {activeTable.statusDetail && (
                <p className="muted" style={{ margin: "6px 0 0", fontSize: 13 }}>
                  {activeTable.statusDetail}
                </p>
              )}
            </div>

            <Tabs.Root
              value={effectiveTab}
              onValueChange={(next) => selectTab(next as StudioTab)}
            >
              <div className="page-tabs-bar ds-ws-tabs-bar">
                <Tabs.List className="page-tabs" aria-label="Table views">
                  <Tabs.Tab value="schema" className="page-tab">
                    Schema
                    <span className="page-tab-count">
                      {activeTable.columns.length}
                    </span>
                  </Tabs.Tab>
                  <Tabs.Tab value="data" className="page-tab">
                    Data
                  </Tabs.Tab>
                  {hasSearchableVectors && (
                    <Tabs.Tab value="semantic" className="page-tab">
                      Semantic search
                    </Tabs.Tab>
                  )}
                </Tabs.List>
              </div>

              <Tabs.Panel value="schema" keepMounted>
                <DatasetSchema
                  table={activeTable}
                  usage={schema.usage}
                  canReadData={canReadData}
                  onBrowseData={() => selectTab("data")}
                />
              </Tabs.Panel>

              <Tabs.Panel value="data" keepMounted>
                {canReadData ? (
                  <DataBrowser
                    key={activeTable.name}
                    datasetId={datasetId}
                    table={activeTable}
                    mode="relational"
                  />
                ) : (
                  <div className="ds-empty-panel">
                    <p className="muted" style={{ margin: 0, fontSize: 13 }}>
                      Reading rows needs the <code>datastore.data:read</code>{" "}
                      permission, which you don&apos;t hold in this enterprise.
                    </p>
                  </div>
                )}
              </Tabs.Panel>

              {hasSearchableVectors && (
                <Tabs.Panel value="semantic" keepMounted>
                  {canReadData ? (
                  <DataBrowser
                    key={`${activeTable.name}:semantic`}
                    datasetId={datasetId}
                    table={activeTable}
                    mode="semantic"
                  />
                  ) : (
                    <div className="ds-empty-panel">
                      <p className="muted" style={{ margin: 0, fontSize: 13 }}>
                        Searching rows needs the <code>datastore.data:read</code>{" "}
                        permission, which you don&apos;t hold in this enterprise.
                      </p>
                    </div>
                  )}
                </Tabs.Panel>
              )}
            </Tabs.Root>
          </section>
        )}
      </div>
    </div>
  );
}

function shortType(type: string, dims?: number): string {
  switch (type) {
    case "COLUMN_TYPE_STRING":
      return "STR";
    case "COLUMN_TYPE_INT64":
      return "INT64";
    case "COLUMN_TYPE_FLOAT64":
      return "FLOAT";
    case "COLUMN_TYPE_BOOL":
      return "BOOL";
    case "COLUMN_TYPE_TIMESTAMP":
      return "TS";
    case "COLUMN_TYPE_DATE":
      return "DATE";
    case "COLUMN_TYPE_JSON":
      return "JSON";
    case "COLUMN_TYPE_BYTES":
      return "BYTES";
    case "COLUMN_TYPE_VECTOR":
      return dims ? `VEC(${dims})` : "VEC";
    default:
      return columnTypeLabel(type).toUpperCase();
  }
}
