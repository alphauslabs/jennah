"use client";

import { useRef, useState } from "react";
import { Dialog } from "@base-ui/react/dialog";
import {
  OPERATORS,
  bindValue,
  columnTypeLabel,
  filterableType,
  keyFirst,
  renderValue,
  truncationColumnsFor,
  truthyValue,
  type Value,
} from "@/lib/datastore";
import LocalTime from "./LocalTime";
import Select from "@/components/Select";
import Tooltip from "@/components/Tooltip";
import { showToast } from "@/lib/toast";
import type { Table } from "./DatasetSchema";

// Row is one result row: logical column name -> wire Value.
type Row = Record<string, unknown>;

interface Filter {
  id: number;
  column: string;
  operator: string;
  text: string;
}

export type QueryMode = "relational" | "semantic";

const LIMITS = [25, 50, 100, 200];

// DataBrowser is the read-only spreadsheet query & preview pane for one table
// inside the Dataset Studio.
export default function DataBrowser({
  datasetId,
  table,
  mode,
}: {
  datasetId: string;
  table: Table;
  mode: QueryMode;
}) {
  const isReady = table.status === "SCHEMA_STATUS_READY";

  const [filters, setFilters] = useState<Filter[]>([]);
  const [orderColumn, setOrderColumn] = useState("");
  const [orderDesc, setOrderDesc] = useState(false);
  const [limit, setLimit] = useState(25);

  const [rows, setRows] = useState<Row[] | null>(null);
  const [pageToken, setPageToken] = useState("");
  // pinnedAt is the read timestamp the current walk is pinned to. Pages are
  // independently snapshotted otherwise, so a commit landing mid-walk could shift
  // rows between them; pinning makes "load more" continue the same instant.
  const [pinnedAt, setPinnedAt] = useState("");
  const [readAt, setReadAt] = useState("");

  const [query, setQuery] = useState("");
  const [vectorColumn, setVectorColumn] = useState("");
  const [matches, setMatches] = useState<{ row: Row; distance: number }[] | null>(
    null,
  );
  const [inspected, setInspected] = useState<{
    index: number;
    row: Row;
    distance?: number;
  } | null>(null);

  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [filterError, setFilterError] = useState<string | null>(null);

  // Vector columns that can be searched from a browser: only one that declares a
  // source column, because a query is embedded server-side from text.
  const searchable = table.columns.filter(
    (c) => c.type === "COLUMN_TYPE_VECTOR" && c.vector && c.vector.sourceColumn,
  );

  // Columns the grid shows: exclude vector columns and raw managed truncation cols.
  const managedTruncation = new Set<string>();
  for (const c of table.columns) {
    if (c.type === "COLUMN_TYPE_VECTOR") {
      const n = truncationColumnsFor(c.name);
      managedTruncation.add(n.truncated);
      managedTruncation.add(n.tokenCount);
    }
  }
  const gridColumns = keyFirst(table.columns, table.primaryKey)
    .filter((c) => c.type !== "COLUMN_TYPE_VECTOR" && !managedTruncation.has(c.name))
    .map((c) => c.name);
  const showEmbeddingState = table.columns.some(
    (c) => c.type === "COLUMN_TYPE_VECTOR" && c.vector?.sourceColumn,
  );

  function buildPredicates(): { where: unknown[] } | { error: string } {
    const where: unknown[] = [];
    for (const f of filters) {
      if (!f.column) continue;
      if (f.text.trim() === "") {
        return { error: `${f.column}: give it a value to compare against.` };
      }
      const col = table.columns.find((c) => c.name === f.column);
      if (!col) return { error: `No column ${f.column} in ${table.name}.` };
      const bound = bindValue(col.type, f.text);
      if ("error" in bound) return { error: `${f.column}: ${bound.error}` };
      where.push({
        column: f.column,
        operator: f.operator,
        value: bound.value satisfies Value,
      });
    }
    return { where };
  }

  async function post(body: unknown): Promise<Record<string, unknown> | null> {
    const res = await fetch(`/api/datasets/${encodeURIComponent(datasetId)}/query`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      cache: "no-store",
    });
    if (!res.ok) {
      const j = (await res.json().catch(() => ({}))) as {
        error?: string;
        message?: string;
        retryAfter?: number;
      };
      setError(queryMessage(res.status, j.error, j.message, j.retryAfter));
      return null;
    }
    return (await res.json()) as Record<string, unknown>;
  }

  async function run(e?: React.FormEvent) {
    e?.preventDefault();
    if (busy || !isReady) return;
    const built = buildPredicates();
    if ("error" in built) {
      setFilterError(built.error);
      return;
    }
    setFilterError(null);
    setError(null);
    setBusy(true);
    try {
      const body = await post({
        relational: {
          table: table.name,
          where: built.where,
          orderBy: orderColumn ? [{ column: orderColumn, descending: orderDesc }] : [],
          limit,
        },
      });
      if (!body) return;
      setRows((body.rows ?? []) as Row[]);
      setPageToken(String(body.nextPageToken ?? ""));
      setReadAt(String(body.readTimestamp ?? ""));
      setPinnedAt(String(body.readTimestamp ?? ""));
      setInspected(null);
    } finally {
      setBusy(false);
    }
  }

  async function loadMore() {
    if (busy || !pageToken || !isReady) return;
    const built = buildPredicates();
    if ("error" in built) {
      setFilterError(built.error);
      return;
    }
    setBusy(true);
    setError(null);
    try {
      const body = await post({
        relational: {
          table: table.name,
          where: built.where,
          orderBy: orderColumn ? [{ column: orderColumn, descending: orderDesc }] : [],
          limit,
          pageToken,
        },
        readTimestamp: pinnedAt,
      });
      if (!body) return;
      setRows((prev) => [...(prev ?? []), ...((body.rows ?? []) as Row[])]);
      setPageToken(String(body.nextPageToken ?? ""));
    } finally {
      setBusy(false);
    }
  }

  async function search(e: React.FormEvent) {
    e.preventDefault();
    if (busy || !isReady) return;
    const column = vectorColumn || searchable[0]?.name;
    if (!column || !query.trim()) return;
    const built = buildPredicates();
    if ("error" in built) {
      setFilterError(built.error);
      return;
    }
    setFilterError(null);
    setError(null);
    setBusy(true);
    try {
      const body = await post({
        vector: {
          table: table.name,
          column,
          queryText: query,
          where: built.where,
          limit,
        },
      });
      if (!body) return;
      setMatches((body.matches ?? []) as { row: Row; distance: number }[]);
      setReadAt(String(body.readTimestamp ?? ""));
      setInspected(null);
    } finally {
      setBusy(false);
    }
  }

  if (!isReady) {
    return (
      <p className="muted ds-pending-note" style={{ margin: 0 }}>
        <span className="status status-provisioning">pending</span>
        <span>
          <code>{table.name}</code> is still applying. Querying unlocks automatically
          once its status reaches <code>ready</code>.
        </span>
      </p>
    );
  }

  const activeFilterCount = filters.filter((f) => f.column !== "").length;

  return (
    <div className="ds-data-pane">
      <form
        onSubmit={mode === "semantic" ? search : run}
        className="ds-query-panel"
      >
        {mode === "relational" ? (
          <div className="ds-query-bar">
            <label className="field ds-field-order">
              <span className="field-label">Order by</span>
              <Select
                aria-label="Order by"
                value={orderColumn}
                onChange={setOrderColumn}
                options={[
                  {
                    value: "",
                    label:
                      table.primaryKey.length > 0
                        ? `Primary key (${table.primaryKey.join(", ")})`
                        : "Primary key",
                  },
                  ...gridColumns.map((c) => ({ value: c, label: c })),
                ]}
              />
            </label>
            <label className="field ds-field-dir">
              <span className="field-label">Direction</span>
              <Select
                aria-label="Sort direction"
                value={orderDesc ? "desc" : "asc"}
                onChange={(v) => setOrderDesc(v === "desc")}
                disabled={!orderColumn}
                options={[
                  { value: "asc", label: "Ascending ↑" },
                  { value: "desc", label: "Descending ↓" },
                ]}
              />
            </label>
            <label className="field ds-field-limit">
              <span className="field-label">Limit</span>
              <Select
                aria-label="Max rows"
                value={String(limit)}
                onChange={(v) => setLimit(Number(v))}
                options={LIMITS.map((n) => ({ value: String(n), label: String(n) }))}
              />
            </label>
            <div className="ds-query-submit">
              <button className="btn primary ds-run-btn" type="submit" disabled={busy}>
                <svg
                  viewBox="0 0 12 12"
                  width="11"
                  height="11"
                  fill="currentColor"
                  aria-hidden="true"
                >
                  <path d="M3 2l7 4-7 4V2z" />
                </svg>
                {busy ? "Running…" : "Run"}
              </button>
            </div>
          </div>
        ) : (
          <div className="ds-query-bar">
            <label className="field ds-field-semantic">
              <span className="field-label">Query text</span>
              <input
                className="input"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder="Describe what you are looking for…"
                autoComplete="off"
              />
            </label>
            {searchable.length > 1 && (
              <label className="field ds-field-vec">
                <span className="field-label">Vector column</span>
                <Select
                  aria-label="Vector column"
                  value={vectorColumn || searchable[0].name}
                  onChange={setVectorColumn}
                  options={searchable.map((c) => ({ value: c.name, label: c.name }))}
                />
              </label>
            )}
            <label className="field ds-field-limit">
              <span className="field-label">Top K</span>
              <Select
                aria-label="Max rows"
                value={String(limit)}
                onChange={(v) => setLimit(Number(v))}
                options={LIMITS.map((n) => ({ value: String(n), label: String(n) }))}
              />
            </label>
            <div className="ds-query-submit">
              <button
                className="btn primary ds-run-btn"
                type="submit"
                disabled={busy || !query.trim()}
              >
                <svg
                  viewBox="0 0 12 12"
                  width="11"
                  height="11"
                  fill="currentColor"
                  aria-hidden="true"
                >
                  <path d="M3 2l7 4-7 4V2z" />
                </svg>
                {busy ? "Searching…" : "Search"}
              </button>
            </div>
          </div>
        )}

        <FilterRows
          table={table}
          filters={filters}
          activeCount={activeFilterCount}
          onChange={setFilters}
        />

        {filterError && (
          <div className="auth-error" role="alert" style={{ marginTop: 10 }}>
            {filterError}
          </div>
        )}

        <p className="muted ds-query-hint">
          {mode === "relational" ? (
            <>
              Read-only preview. <code>WHERE</code> filters combine with{" "}
              <strong>AND</strong> using typed comparisons (NULL matches no operator).
              Write rows via <code>jnh datastore commit</code>.
            </>
          ) : (
            <>
              Ranks nearest rows by cosine distance using server-side embeddings. Active{" "}
              <code>WHERE</code> filters are applied before ranking.
            </>
          )}
        </p>
      </form>

      {error && (
        <div className="auth-error" role="alert" style={{ margin: "12px 0" }}>
          {error}
        </div>
      )}

      {mode === "relational" ? (
        rows === null ? (
          <div className="ds-empty-panel">
            <p className="muted" style={{ margin: "0 0 12px", fontSize: 13 }}>
              Ready to query <code>{table.name}</code>. Run a preview to inspect up to{" "}
              {limit} rows.
            </p>
            <button
              type="button"
              className="btn small"
              disabled={busy}
              onClick={() => void run()}
            >
              Preview {limit} rows
            </button>
          </div>
        ) : (
          <>
            <div className="ds-results-bar">
              <span className="ds-results-count">
                <strong>
                  {rows.length} row{rows.length === 1 ? "" : "s"}
                  {pageToken ? "+" : ""}
                </strong>
                {readAt && (
                  <span className="muted">
                    {" "}
                    · snapshot <LocalTime iso={readAt} />
                  </span>
                )}
              </span>
              {rows.length > 0 && (
                <span className="muted" style={{ fontSize: 12 }}>
                  Click any row to inspect full values &amp; JSON
                </span>
              )}
            </div>
            <RowTable
              rows={rows}
              columns={gridColumns}
              table={table}
              showEmbeddingState={showEmbeddingState}
              onInspect={(index, row) => setInspected({ index, row })}
            />
            <div className="ds-results-foot">
              {pageToken ? (
                <>
                  <button
                    className="btn small"
                    type="button"
                    onClick={loadMore}
                    disabled={busy}
                  >
                    {busy ? "Loading…" : "Load more"}
                  </button>
                  {pinnedAt && (
                    <span className="muted" style={{ fontSize: 12 }}>
                      Pinned to initial snapshot so concurrent commits don&apos;t shift rows.
                    </span>
                  )}
                </>
              ) : (
                <span className="muted" style={{ fontSize: 12 }}>
                  All matching rows are displayed.
                </span>
              )}
            </div>
          </>
        )
      ) : matches === null ? (
        <div className="ds-empty-panel">
          <p className="muted" style={{ margin: 0, fontSize: 13 }}>
            Enter natural-language text above and click <strong>Search</strong> to rank
            the nearest rows in <code>{table.name}</code>.
          </p>
        </div>
      ) : (
        <>
          <div className="ds-results-bar">
            <span className="ds-results-count">
              <strong>
                {matches.length} nearest row{matches.length === 1 ? "" : "s"}
              </strong>
              {readAt && (
                <span className="muted">
                  {" "}
                  · read at <LocalTime iso={readAt} />
                </span>
              )}
            </span>
            <span className="muted" style={{ fontSize: 12 }}>
              Smaller cosine distance = closer match
            </span>
          </div>
          <RowTable
            rows={matches.map((m) => m.row)}
            distances={matches.map((m) => m.distance)}
            columns={gridColumns}
            table={table}
            showEmbeddingState={showEmbeddingState}
            onInspect={(index, row, distance) =>
              setInspected({ index, row, distance })
            }
          />
        </>
      )}

      {inspected && (
        <RowInspectorDialog
          table={table}
          row={inspected.row}
          rowIndex={inspected.index}
          distance={inspected.distance}
          onClose={() => setInspected(null)}
        />
      )}
    </div>
  );
}

function FilterRows({
  table,
  filters,
  activeCount,
  onChange,
}: {
  table: Table;
  filters: Filter[];
  activeCount: number;
  onChange: (f: Filter[]) => void;
}) {
  const columns = keyFirst(table.columns, table.primaryKey).filter((c) =>
    filterableType(c.type),
  );
  const nextFilterId = useRef(1);

  function update(id: number, patch: Partial<Filter>) {
    onChange(filters.map((f) => (f.id === id ? { ...f, ...patch } : f)));
  }

  return (
    <div className="ds-filters-panel">
      <div className="ds-filters-head">
        <span className="field-label" style={{ margin: 0 }}>
          WHERE
          {activeCount > 0 && (
            <span className="ds-pill-count" style={{ marginLeft: 6 }}>
              {activeCount}
            </span>
          )}
        </span>
        <div className="ds-filters-actions">
          {filters.length > 0 && (
            <button
              className="btn small"
              type="button"
              onClick={() => onChange([])}
            >
              Clear all
            </button>
          )}
          <button
            className="btn small"
            type="button"
            onClick={() =>
              onChange([
                ...filters,
                {
                  id: nextFilterId.current++,
                  column: "",
                  operator: "OPERATOR_EQUALS",
                  text: "",
                },
              ])
            }
          >
            + Add filter
          </button>
        </div>
      </div>

      {filters.length > 0 && (
        <div className="ds-filters-list">
          {filters.map((f) => {
            const col = table.columns.find((c) => c.name === f.column);
            return (
              <div className="ds-filter-row" key={f.id}>
                <Select
                  aria-label="Filter column"
                  value={f.column}
                  onChange={(v) => update(f.id, { column: v, text: "" })}
                  style={{ flex: 1, minWidth: 160 }}
                  options={[
                    { value: "", label: "Choose a column" },
                    ...columns.map((c) => ({
                      value: c.name,
                      label: `${c.name} (${columnTypeLabel(c.type)})`,
                    })),
                  ]}
                />
                <Select
                  aria-label="Filter operator"
                  value={f.operator}
                  onChange={(v) => update(f.id, { operator: v })}
                  style={{ width: 92 }}
                  options={OPERATORS}
                />
                <input
                  className="input"
                  value={f.text}
                  onChange={(e) => update(f.id, { text: e.target.value })}
                  placeholder={placeholderFor(col?.type)}
                  autoComplete="off"
                  style={{ flex: 1.2, minWidth: 160 }}
                />
                <button
                  className="btn small"
                  type="button"
                  aria-label={`Remove ${f.column || "filter"}`}
                  onClick={() => onChange(filters.filter((row) => row.id !== f.id))}
                >
                  Remove
                </button>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

// RowTable renders a BigQuery / Spanner / pgAdmin-style spreadsheet grid with
// sticky row numbers, column type subtitles in headers, and numeric right-alignment.
function RowTable({
  rows,
  columns,
  table,
  showEmbeddingState,
  distances,
  onInspect,
}: {
  rows: Row[];
  columns: string[];
  table: Table;
  showEmbeddingState: boolean;
  distances?: number[];
  onInspect: (index: number, row: Row, distance?: number) => void;
}) {
  if (rows.length === 0) {
    return (
      <div className="ds-empty-panel">
        <p className="muted" style={{ margin: 0, fontSize: 13 }}>
          No matching rows found.
        </p>
      </div>
    );
  }
  const extras: string[] = [];
  for (const r of rows) {
    for (const k of Object.keys(r)) {
      if (!columns.includes(k) && !extras.includes(k)) extras.push(k);
    }
  }
  const all = [...columns, ...extras];
  const pkSet = new Set(table.primaryKey);
  const typeByCol = new Map(table.columns.map((c) => [c.name, c.type]));

  return (
    <div className="ds-scroll ds-scroll-sticky">
      <table className="ds-table ds-grid-table">
        <thead>
          <tr>
            <th className="ds-rownum-col" aria-label="Row number">
              #
            </th>
            {distances && (
              <th className="ds-num-col">
                <div className="ds-th-stack">
                  <span>Distance</span>
                  <span className="ds-th-type">COSINE</span>
                </div>
              </th>
            )}
            {showEmbeddingState && (
              <th>
                <div className="ds-th-stack">
                  <span>Embedding</span>
                  <span className="ds-th-type">STATE</span>
                </div>
              </th>
            )}
            {all.map((c) => {
              const colType = typeByCol.get(c);
              const numeric = isNumericColumn(colType);
              return (
                <th key={c} className={numeric ? "ds-num-col" : undefined}>
                  <div className={numeric ? "ds-th-stack is-num" : "ds-th-stack"}>
                    <span className="ds-col-name">
                      <span>{c}</span>
                      {pkSet.has(c) && <span className="ds-pk-badge">PK</span>}
                    </span>
                    {colType && (
                      <span className="ds-th-type">
                        {columnTypeLabel(colType).toUpperCase()}
                      </span>
                    )}
                  </div>
                </th>
              );
            })}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr
              key={i}
              className="ds-data-row"
              onClick={(e) => {
                if ((e.target as HTMLElement | null)?.closest("button, a")) return;
                onInspect(i, r, distances?.[i]);
              }}
            >
              <td className="ds-rownum-col">
                <button
                  type="button"
                  className="ds-rownum-btn"
                  aria-label={`Inspect row ${i + 1}`}
                  title="Inspect row"
                  onClick={() => onInspect(i, r, distances?.[i])}
                >
                  {i + 1}
                </button>
              </td>
              {distances && (
                <td className="ds-num-col ds-mono">
                  {distances[i]?.toFixed(4)}
                </td>
              )}
              {showEmbeddingState && (
                <td>
                  <EmbeddingState row={r} table={table} />
                </td>
              )}
              {all.map((c) => {
                const text = renderValue(r[c]);
                const numeric = isNumericColumn(typeByCol.get(c));
                return (
                  <td key={c} className={numeric ? "ds-num-col ds-mono" : undefined}>
                    {text === null ? (
                      <span className="ds-null">null</span>
                    ) : (
                      <span className="ds-cell" title={text}>
                        {text}
                      </span>
                    )}
                  </td>
                );
              })}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function isNumericColumn(type?: string): boolean {
  return type === "COLUMN_TYPE_INT64" || type === "COLUMN_TYPE_FLOAT64";
}

// RowInspectorDialog displays all fields of a single result row without
// truncation, pretty-printing JSON columns and offering one-click copy.
function RowInspectorDialog({
  table,
  row,
  rowIndex,
  distance,
  onClose,
}: {
  table: Table;
  row: Row;
  rowIndex: number;
  distance?: number;
  onClose: () => void;
}) {
  const orderedCols = keyFirst(table.columns, table.primaryKey);
  const colTypeMap = new Map(orderedCols.map((c) => [c.name, c.type]));
  const pkSet = new Set(table.primaryKey);
  const keys = [
    ...orderedCols.map((c) => c.name).filter((name) => name in row),
    ...Object.keys(row).filter((k) => !colTypeMap.has(k)),
  ];

  async function copyText(text: string, label: string) {
    try {
      await navigator.clipboard.writeText(text);
      showToast(`Copied ${label}`, "info");
    } catch {
      showToast("Could not copy to clipboard", "error");
    }
  }

  function copyRowJson() {
    const plain: Record<string, unknown> = {};
    for (const k of keys) {
      const rendered = renderValue(row[k]);
      if (rendered === null) {
        plain[k] = null;
      } else if (colTypeMap.get(k) === "COLUMN_TYPE_JSON") {
        try {
          plain[k] = JSON.parse(rendered);
        } catch {
          plain[k] = rendered;
        }
      } else {
        plain[k] = rendered;
      }
    }
    void copyText(JSON.stringify(plain, null, 2), "row JSON");
  }

  return (
    <Dialog.Root
      open
      onOpenChange={(next) => {
        if (!next) onClose();
      }}
    >
      <Dialog.Portal>
        <Dialog.Backdrop className="dialog-backdrop" />
        <Dialog.Viewport className="dialog-viewport">
          <Dialog.Popup className="secret-dialog form-dialog form-dialog--wide ds-row-dialog">
            <div className="form-dialog-head">
              <div>
                <Dialog.Title>
                  Row #{rowIndex + 1} · <code>{table.name}</code>
                </Dialog.Title>
                <Dialog.Description className="muted">
                  {keys.length} field{keys.length === 1 ? "" : "s"}
                  {distance !== undefined ? ` · cosine distance ${distance.toFixed(4)}` : ""}
                </Dialog.Description>
              </div>
              <div style={{ display: "flex", gap: 6, alignItems: "center" }}>
                <button
                  type="button"
                  className="btn small"
                  onClick={copyRowJson}
                >
                  Copy JSON
                </button>
                <button
                  type="button"
                  className="form-dialog-close"
                  aria-label="Close dialog"
                  onClick={onClose}
                >
                  ×
                </button>
              </div>
            </div>

            <div className="ds-inspector-list">
              {keys.map((k) => {
                const raw = renderValue(row[k]);
                const type = colTypeMap.get(k);
                let display = raw;
                let isPre = false;
                if (raw !== null && type === "COLUMN_TYPE_JSON") {
                  try {
                    display = JSON.stringify(JSON.parse(raw), null, 2);
                    isPre = true;
                  } catch {
                    display = raw;
                  }
                } else if (raw !== null && (raw.includes("\n") || raw.length > 140)) {
                  isPre = true;
                }
                return (
                  <div className="ds-inspector-field" key={k}>
                    <div className="ds-inspector-field-head">
                      <span className="ds-col-name">
                        <code>{k}</code>
                        {pkSet.has(k) && <span className="ds-pk-badge">PK</span>}
                        {type && (
                          <span className="ds-type-pill">{columnTypeLabel(type)}</span>
                        )}
                      </span>
                      {raw !== null && (
                        <button
                          type="button"
                          className="btn small"
                          onClick={() => void copyText(raw, k)}
                        >
                          Copy
                        </button>
                      )}
                    </div>
                    <div className="ds-inspector-field-val">
                      {display === null ? (
                        <span className="ds-null">null</span>
                      ) : isPre ? (
                        <pre className="ds-inspector-pre">{display}</pre>
                      ) : (
                        <span className="ds-inspector-text">{display}</span>
                      )}
                    </div>
                  </div>
                );
              })}
            </div>
          </Dialog.Popup>
        </Dialog.Viewport>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

function EmbeddingState({ row, table }: { row: Row; table: Table }) {
  const parts: React.ReactNode[] = [];
  for (const c of table.columns) {
    if (c.type !== "COLUMN_TYPE_VECTOR" || !c.vector?.sourceColumn) continue;
    const names = truncationColumnsFor(c.name);
    const flag = row[names.truncated];
    const tokens = renderValue(row[names.tokenCount]);
    if (flag === undefined || renderValue(flag) === null) {
      parts.push(
        <Tooltip key={c.name} content={`${c.name}: not measured`}>
          <span className="tag">not measured</span>
        </Tooltip>,
      );
      continue;
    }
    if (truthyValue(flag)) {
      parts.push(
        <Tooltip
          key={c.name}
          content={
            tokens
              ? `${c.name}: the model counted ${tokens} tokens in the content it was given, which exceeds its input limit. Split the source and re-commit.`
              : `${c.name}: the embedding was truncated`
          }
        >
          <span className="status status-failed">
            truncated{tokens ? ` (${tokens} tokens)` : ""}
          </span>
        </Tooltip>,
      );
      continue;
    }
    parts.push(
      <Tooltip key={c.name} content={`${c.name}: complete`}>
        <span className="status status-active">complete</span>
      </Tooltip>,
    );
  }
  if (parts.length === 0) return <span className="muted">-</span>;
  return <>{parts}</>;
}

function placeholderFor(type?: string): string {
  switch (type) {
    case "COLUMN_TYPE_INT64":
      return "42";
    case "COLUMN_TYPE_FLOAT64":
      return "3.14";
    case "COLUMN_TYPE_BOOL":
      return "true";
    case "COLUMN_TYPE_TIMESTAMP":
      return "2026-08-04T09:30:00Z";
    case "COLUMN_TYPE_DATE":
      return "2026-08-04";
    case "COLUMN_TYPE_JSON":
      return '{"key":"value"}';
    default:
      return "value";
  }
}

function queryMessage(status: number, code?: string, message?: string, retryAfter?: number): string {
  switch (code) {
    case "forbidden":
      return "Refused. Reading rows needs the datastore.data:read permission, which this account does not hold.";
    case "not_found":
      return (
        message ||
        "Not found. Either the table or a column named here is not in this dataset's " +
          "catalog (reload the page; the schema may have changed), or this dataset is no " +
          "longer one your account reaches."
      );
    case "rejected":
      return (
        message ||
        "The query was rejected. Check the filter values against their column types, and start a fresh read if this one has been open a while."
      );
    case "no_section":
      return "Nothing to read: choose a table.";
    case "limited":
      return (
        (message || "Your plan's query limit was reached.") +
        (retryAfter && retryAfter > 0 ? ` Try again in ${retryAfter}s.` : "")
      );
    default:
      return `Could not read rows (${status}).`;
  }
}
