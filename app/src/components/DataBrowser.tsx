"use client";

import { useMemo, useRef, useState } from "react";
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
import type { Schema, Table } from "./DatasetSchema";

// Row is one result row: logical column name -> wire Value.
type Row = Record<string, unknown>;

interface Filter {
  id: number;
  column: string;
  operator: string;
  text: string;
}

const LIMITS = [25, 50, 100, 200];

// DataBrowser is the read-only row reader for one dataset.
//
// Bounded on purpose, to one table with the platform's published operator set,
// ordering and paging. No joins, no free text, no assembling an arbitrary query: if
// that is wanted, it is evidence for the deferred read-only SQL surface rather than
// a reason to grow a query builder in a console.
//
// Read-only for a reason specific to a browser: a row write is transactional across
// tables, and a form shows a caller FIELDS while the thing that is atomic is the
// OPERATION. The honest mitigation for not being able to fix a bad row here is that
// this view makes the bad row visible, which is the harder half.
export default function DataBrowser({
  datasetId,
  schema,
}: {
  datasetId: string;
  schema: Schema;
}) {
  // Only READY tables are offered: a table still applying has no rows to read, and
  // querying one would produce a not-found that looks like a bug.
  const tables = useMemo(
    () => schema.tables.filter((t) => t.status === "SCHEMA_STATUS_READY"),
    [schema.tables],
  );
  const pendingCount = schema.tables.length - tables.length;

  const [tableName, setTableName] = useState(tables[0]?.name ?? "");
  const table = tables.find((t) => t.name === tableName);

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

  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [filterError, setFilterError] = useState<string | null>(null);

  // Vector columns that can be searched from a browser: only one that declares a
  // source column, because a query is embedded server-side from text and the
  // platform will not guess which model to embed with for a column whose vectors it
  // did not produce. A caller-supplied-only column is not offered at all rather than
  // offered and refused.
  const searchable = (table?.columns ?? []).filter(
    (c) => c.type === "COLUMN_TYPE_VECTOR" && c.vector && c.vector.sourceColumn,
  );

  // Columns the grid shows. Vector columns are excluded because the platform does
  // not project them by default (an embedding is large and almost never wanted), and
  // the managed truncation columns are excluded because they are rendered as one
  // legible embedding-state cell instead of two raw ones.
  const managedTruncation = new Set<string>();
  for (const c of table?.columns ?? []) {
    if (c.type === "COLUMN_TYPE_VECTOR") {
      const n = truncationColumnsFor(c.name);
      managedTruncation.add(n.truncated);
      managedTruncation.add(n.tokenCount);
    }
  }
  // Key columns lead, in key order, matching the schema view.
  const gridColumns = keyFirst(table?.columns ?? [], table?.primaryKey ?? [])
    .filter((c) => c.type !== "COLUMN_TYPE_VECTOR" && !managedTruncation.has(c.name))
    .map((c) => c.name);
  const showEmbeddingState = (table?.columns ?? []).some(
    (c) => c.type === "COLUMN_TYPE_VECTOR" && c.vector?.sourceColumn,
  );

  // buildPredicates binds each filter's text as its column's DECLARED type, read
  // from the schema. The type never comes from the shape of what was typed: "10" in
  // an INT64 column must order numerically and in a STRING column
  // lexicographically, and only the schema can say which.
  function buildPredicates(): { where: unknown[] } | { error: string } {
    const where: unknown[] = [];
    for (const f of filters) {
      // An untouched filter row is ignored; a half-filled one is an error rather than
      // a silent skip, because skipping it would return a wider result set than the
      // form appears to describe.
      if (!f.column) continue;
      if (f.text.trim() === "") {
        return { error: `${f.column}: give it a value to compare against.` };
      }
      const col = table?.columns.find((c) => c.name === f.column);
      if (!col) return { error: `No column ${f.column} in ${tableName}.` };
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

  // run reads the first page. Any change to the filters, ordering or limit starts a
  // new walk, which is why it clears the token and the pin rather than reusing them.
  async function run(e?: React.FormEvent) {
    e?.preventDefault();
    if (busy || !table) return;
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
          table: tableName,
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
      setMatches(null);
    } finally {
      setBusy(false);
    }
  }

  async function loadMore() {
    if (busy || !pageToken || !table) return;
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
          table: tableName,
          where: built.where,
          orderBy: orderColumn ? [{ column: orderColumn, descending: orderDesc }] : [],
          limit,
          pageToken,
        },
        readTimestamp: pinnedAt,
      });
      if (!body) return;
      setRows((prev) => [...(prev ?? []), ...((body.rows ?? []) as Row[])]);
      // An EMPTY continuation token means the walk is EXHAUSTED, not that this page
      // ended, which is what lets the button disappear honestly.
      setPageToken(String(body.nextPageToken ?? ""));
    } finally {
      setBusy(false);
    }
  }

  async function search(e: React.FormEvent) {
    e.preventDefault();
    if (busy || !table) return;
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
          table: tableName,
          column,
          queryText: query,
          where: built.where,
          limit,
        },
      });
      if (!body) return;
      setMatches((body.matches ?? []) as { row: Row; distance: number }[]);
      setReadAt(String(body.readTimestamp ?? ""));
    } finally {
      setBusy(false);
    }
  }

  if (schema.tables.length === 0) {
    return (
      <section className="card">
        <h2>Rows</h2>
        <p className="muted" style={{ marginBottom: 0 }}>
          This dataset has no tables yet. Declare a table with <code>jnh</code> or
          the SDK to browse rows here.
        </p>
      </section>
    );
  }

  return (
    <section className="card">
      <h2>Rows</h2>
      <p className="muted">
        Read-only. Rows are written with <code>jnh datastore commit</code> or the
        SDK&apos;s <code>CommitData</code>, which supports atomic multi-table commits.
      </p>

      {pendingCount > 0 && (
        <p className="muted">
          {pendingCount} table{pendingCount === 1 ? "" : "s"} still applying and not
          listed below. They become readable once the schema above says{" "}
          <code>ready</code>.
        </p>
      )}

      <form onSubmit={run} className="ds-query">
        <label className="field">
          <span className="field-label">Table</span>
          <select
            className="input"
            value={tableName}
            onChange={(e) => {
              setTableName(e.target.value);
              // A filter names a column of the table it was written against, so it
              // cannot survive the switch: keeping it would send a column the new
              // table's catalog does not hold.
              setFilters([]);
              setOrderColumn("");
              setVectorColumn("");
              setRows(null);
              setMatches(null);
              setPageToken("");
            }}
          >
            {tables.map((t) => (
              <option key={t.name} value={t.name}>
                {t.name}
              </option>
            ))}
          </select>
        </label>

        {table && (
          <FilterRows
            table={table}
            filters={filters}
            onChange={setFilters}
          />
        )}

        <div className="ds-query-row">
          <label className="field" style={{ flex: 1 }}>
            <span className="field-label">Order by</span>
            <select
              className="input"
              value={orderColumn}
              onChange={(e) => setOrderColumn(e.target.value)}
            >
              <option value="">
                {table && table.primaryKey.length > 0
                  ? `Primary key: ${table.primaryKey.join(", ")} (default)`
                  : "Primary key (default)"}
              </option>
              {gridColumns.map((c) => (
                <option key={c} value={c}>
                  {c}
                </option>
              ))}
            </select>
          </label>
          <label className="field" style={{ width: 140 }}>
            <span className="field-label">Direction</span>
            <select
              className="input"
              value={orderDesc ? "desc" : "asc"}
              onChange={(e) => setOrderDesc(e.target.value === "desc")}
              disabled={!orderColumn}
            >
              <option value="asc">Ascending</option>
              <option value="desc">Descending</option>
            </select>
          </label>
          <label className="field" style={{ width: 120 }}>
            <span className="field-label">Rows</span>
            <select
              className="input"
              value={limit}
              onChange={(e) => setLimit(Number(e.target.value))}
            >
              {LIMITS.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </select>
          </label>
        </div>

        {filterError && (
          <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
            {filterError}
          </div>
        )}

        <button className="btn primary" type="submit" disabled={busy || !table}>
          {busy ? "Reading" : "Read rows"}
        </button>
        <p className="muted" style={{ marginTop: 8 }}>
          Filters combine with AND. Inequality operators and OR are not supported;
          use two filters on the same column for a bounded range. Comparisons are{" "}
          <strong>typed</strong>, and NULL values match no operator.
        </p>
      </form>

      {error && (
        <div className="auth-error" role="alert" style={{ margin: "12px 0" }}>
          {error}
        </div>
      )}

      {rows !== null && table && (
        <>
          <div className="row" style={{ borderTop: 0 }}>
            <span className="muted">
              {rows.length} row{rows.length === 1 ? "" : "s"}
              {pageToken ? "+" : ""}{" "}
              {readAt && (
                <>
                  read at <LocalTime iso={readAt} />
                </>
              )}
            </span>
          </div>
          <RowTable
            rows={rows}
            columns={gridColumns}
            table={table}
            showEmbeddingState={showEmbeddingState}
          />
          {pageToken ? (
            <button
              className="btn small"
              type="button"
              onClick={loadMore}
              disabled={busy}
              style={{ marginTop: 12 }}
            >
              {busy ? "Loading" : "Load more"}
            </button>
          ) : (
            <p className="muted ds-note">
              All matching rows are displayed.
            </p>
          )}
          {pageToken && pinnedAt && (
            <p className="muted ds-note">
              Subsequent pages maintain the snapshot timestamp from the initial read to prevent row shifts during concurrent commits.
            </p>
          )}
        </>
      )}

      {searchable.length > 0 && table && (
        <form onSubmit={search} className="ds-query" style={{ marginTop: 24 }}>
          <h3>Semantic search</h3>
          <p className="muted">
            Ranks rows by cosine distance using server-side embeddings from the
            column&apos;s model. Active filters above are applied before ranking
            results.
          </p>
          <div className="ds-query-row">
            <label className="field" style={{ flex: 1 }}>
              <span className="field-label">Text to match</span>
              <input
                className="input"
                value={query}
                onChange={(e) => setQuery(e.target.value)}
                placeholder="what you are looking for"
                autoComplete="off"
              />
            </label>
            {searchable.length > 1 && (
              <label className="field" style={{ width: 200 }}>
                <span className="field-label">Vector column</span>
                <select
                  className="input"
                  value={vectorColumn || searchable[0].name}
                  onChange={(e) => setVectorColumn(e.target.value)}
                >
                  {searchable.map((c) => (
                    <option key={c.name} value={c.name}>
                      {c.name}
                    </option>
                  ))}
                </select>
              </label>
            )}
          </div>
          <button className="btn" type="submit" disabled={busy || !query.trim()}>
            {busy ? "Searching" : "Search"}
          </button>

          {matches !== null && (
            <>
              <div className="row" style={{ borderTop: 0 }}>
                <span className="muted">
                  {matches.length} nearest row{matches.length === 1 ? "" : "s"}
                </span>
              </div>
              <RowTable
                rows={matches.map((m) => m.row)}
                distances={matches.map((m) => m.distance)}
                columns={gridColumns}
                table={table}
                showEmbeddingState={showEmbeddingState}
              />
              <p className="muted ds-note">
                Smaller distance indicates closer relevance. This ranks top results by similarity; adjust the row limit above to return additional results.
              </p>
            </>
          )}
        </form>
      )}
    </section>
  );
}

// FilterRows is the filter editor: one row per predicate, each a column, an operator
// from the published set, and a value.
function FilterRows({
  table,
  filters,
  onChange,
}: {
  table: Table;
  filters: Filter[];
  onChange: (f: Filter[]) => void;
}) {
  // Columns a filter can name. A bytes column has no text form a user could type and
  // a vector column is ranked rather than compared, so neither is offered. The
  // alternative is offering a control whose every use is refused.
  const columns = keyFirst(table.columns, table.primaryKey).filter((c) =>
    filterableType(c.type),
  );

  const nextFilterId = useRef(1);

  function update(id: number, patch: Partial<Filter>) {
    onChange(filters.map((f) => (f.id === id ? { ...f, ...patch } : f)));
  }

  return (
    <div className="ds-filters">
      <span className="field-label">Filters</span>
      {filters.map((f) => {
        const col = table.columns.find((c) => c.name === f.column);
        return (
          <div className="ds-query-row" key={f.id}>
            <select
              className="input"
              value={f.column}
              onChange={(e) => update(f.id, { column: e.target.value, text: "" })}
              style={{ flex: 1 }}
            >
              <option value="">Choose a column</option>
              {columns.map((c) => (
                <option key={c.name} value={c.name}>
                  {c.name} ({columnTypeLabel(c.type)})
                </option>
              ))}
            </select>
            <select
              className="input"
              value={f.operator}
              onChange={(e) => update(f.id, { operator: e.target.value })}
              style={{ width: 90 }}
            >
              {OPERATORS.map((o) => (
                <option key={o.value} value={o.value}>
                  {o.label}
                </option>
              ))}
            </select>
            <input
              className="input"
              value={f.text}
              onChange={(e) => update(f.id, { text: e.target.value })}
              placeholder={placeholderFor(col?.type)}
              autoComplete="off"
              style={{ flex: 1 }}
            />
            <button
              className="btn small"
              type="button"
              onClick={() => onChange(filters.filter((row) => row.id !== f.id))}
            >
              Remove
            </button>
          </div>
        );
      })}
      <button
        className="btn small"
        type="button"
        onClick={() =>
          onChange([
            ...filters,
            { id: nextFilterId.current++, column: "", operator: "OPERATOR_EQUALS", text: "" },
          ])
        }
      >
        Add a filter
      </button>
    </div>
  );
}

// RowTable renders result rows. `distances` is parallel to `rows` for a vector
// result and absent for a relational one.
function RowTable({
  rows,
  columns,
  table,
  showEmbeddingState,
  distances,
}: {
  rows: Row[];
  columns: string[];
  table: Table;
  showEmbeddingState: boolean;
  distances?: number[];
}) {
  if (rows.length === 0) {
    return (
      <p className="muted">
        No matching rows found.
      </p>
    );
  }
  // Any column the rows carry that the schema did not predict. Shown rather than
  // dropped: a value the console cannot place is still a value, and silently hiding
  // it would misreport the row.
  const extras: string[] = [];
  for (const r of rows) {
    for (const k of Object.keys(r)) {
      if (!columns.includes(k) && !extras.includes(k)) extras.push(k);
    }
  }
  const all = [...columns, ...extras];

  return (
    <div className="ds-scroll">
      <table className="ds-table">
        <thead>
          <tr>
            {distances && <th>Distance</th>}
            {showEmbeddingState && <th>Embedding</th>}
            {all.map((c) => (
              <th key={c}>{c}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr key={i}>
              {distances && <td>{distances[i]?.toFixed(4)}</td>}
              {showEmbeddingState && (
                <td>
                  <EmbeddingState row={r} table={table} />
                </td>
              )}
              {all.map((c) => {
                const text = renderValue(r[c]);
                return (
                  <td key={c}>
                    {text === null ? (
                      <span className="muted">null</span>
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

// EmbeddingState renders a row's server-generated embedding state from the managed
// truncation columns.
//
// It exists because a truncated embedding is invisible otherwise and consequential:
// the stored CONTENT is complete while the stored VECTOR is not, so the tail of that
// row is unreachable by semantic search and the row will simply rank oddly for
// reasons nothing on screen explains.
//
// Three states, kept distinct because the platform keeps them distinct: truncated,
// complete, and NOT MEASURED. The last is a row whose vector the caller supplied,
// where the platform embedded nothing and can attest to nothing.
function EmbeddingState({ row, table }: { row: Row; table: Table }) {
  const parts: React.ReactNode[] = [];
  for (const c of table.columns) {
    if (c.type !== "COLUMN_TYPE_VECTOR" || !c.vector?.sourceColumn) continue;
    const names = truncationColumnsFor(c.name);
    const flag = row[names.truncated];
    const tokens = renderValue(row[names.tokenCount]);
    if (flag === undefined || renderValue(flag) === null) {
      parts.push(
        <span key={c.name} className="tag" title={`${c.name}: not measured`}>
          not measured
        </span>,
      );
      continue;
    }
    if (truthyValue(flag)) {
      parts.push(
        <span
          key={c.name}
          className="status status-failed"
          title={
            tokens
              ? `${c.name}: the model counted ${tokens} tokens in the content it was given, which exceeds its input limit. Split the source and re-commit.`
              : `${c.name}: the embedding was truncated`
          }
        >
          truncated{tokens ? ` (${tokens} tokens)` : ""}
        </span>,
      );
      continue;
    }
    parts.push(
      <span key={c.name} className="status status-active" title={`${c.name}: complete`}>
        complete
      </span>,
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

// queryMessage turns a BFF failure into something that names the actual problem.
//
// The 403 IS resolved to one cause now, and it used not to be. The platform stopped
// overloading it (fix-scope-existence-disclosure): a dataset the caller's selectors do
// not reach is answered as a not-found, so a refusal discloses no dataset's existence,
// and what remains under 403 is the missing PERMISSION. Naming both causes was right
// while both arrived here; keeping it would now send a reader to ask for a selector when
// the answer is datastore.data:read.
//
// The 404 is the one that widened, so it carries the pair: this dataset's catalog does
// not hold what was named, or the caller no longer reaches the dataset at all.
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
      // The platform's own words when it wrote any: they cover both a value that does
      // not match its column and a page token or pinned timestamp it will not accept
      // (a walk left open past the retention window does the latter), and guessing
      // between those in the fallback would send the reader the wrong way.
      return (
        message ||
        "The query was rejected. Check the filter values against their column types, and start a fresh read if this one has been open a while."
      );
    case "no_section":
      return "Nothing to read: choose a table.";
    case "limited":
      // A plan limit: the platform names it and when it resets.
      return (
        (message || "Your plan's query limit was reached.") +
        (retryAfter && retryAfter > 0 ? ` Try again in ${retryAfter}s.` : "")
      );
    default:
      return `Could not read rows (${status}).`;
  }
}
