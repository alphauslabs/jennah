"use client";

import { Collapsible } from "@base-ui/react/collapsible";
import {
  columnTypeLabel,
  keyFirst,
  leadingKeyRisk,
  schemaStatusLabel,
  truncationColumnsFor,
} from "@/lib/datastore";
import LocalTime from "./LocalTime";
import type { StudioTab } from "./DatasetWorkbench";

// Shapes mirror lib/backend's schema types. Redeclared here because lib/backend is
// "server-only" and cannot be imported into a client component; the page and the
// BFF route both hand over exactly this camelCase shape.
interface VectorOptions {
  dimensions: number;
  sourceColumn: string;
  embeddingGeneration: string;
}
interface Column {
  name: string;
  type: string;
  nullable: boolean;
  vector: VectorOptions | null;
  managed: boolean;
}
interface Index {
  name: string;
  columns: string[];
  unique: boolean;
}
export interface Table {
  name: string;
  columns: Column[];
  primaryKey: string[];
  indexes: Index[];
  status: string;
  statusDetail: string;
  createdAt: string;
  updatedAt: string;
}
export interface Usage {
  tables: number;
  maxTables: number;
  indexes: number;
  maxIndexes: number;
  maxColumnsPerTable: number;
}
export interface Schema {
  tables: Table[];
  usage: Usage;
}

// DatasetSchema renders the selected table's schema inside the Studio workspace:
// columns (key columns first), types, nullability, vector/managed notes, hotspot
// warnings, indexes, and collapsible platform rules.
export default function DatasetSchema({
  table,
  usage,
  canReadData,
  onBrowseData,
}: {
  table: Table;
  usage: Usage;
  canReadData: boolean;
  onBrowseData?: () => void;
}) {
  const cols = table.columns.length;
  const nearCeiling =
    usage.maxColumnsPerTable > 0 && cols >= usage.maxColumnsPerTable - 2;
  const managedCount = table.columns.filter((c) => c.managed).length;
  const vectorCount = table.columns.filter(
    (c) => c.type === "COLUMN_TYPE_VECTOR",
  ).length;
  const ordered = keyFirst(table.columns, table.primaryKey);
  const keyRisk = leadingKeyRisk(table.columns, table.primaryKey);
  const isReady = table.status === "SCHEMA_STATUS_READY";

  return (
    <div className="ds-schema-pane">
      <div className="ds-schema-toolbar">
        <div className="ds-schema-summary muted">
          <span>
            <strong>{cols}</strong>
            {usage.maxColumnsPerTable > 0 ? ` / ${usage.maxColumnsPerTable}` : ""} column
            {cols === 1 ? "" : "s"}
          </span>
          {managedCount > 0 && <span>({managedCount} platform-managed)</span>}
          {nearCeiling && <span className="ds-near-badge">near ceiling</span>}
          {vectorCount > 0 && (
            <span className="tag">
              {vectorCount} vector{vectorCount === 1 ? "" : "s"}
            </span>
          )}
          {table.updatedAt && table.updatedAt !== table.createdAt && (
            <span>
              · Updated <LocalTime iso={table.updatedAt} />
            </span>
          )}
        </div>
        {isReady && canReadData && onBrowseData && (
          <button
            type="button"
            className="btn small"
            onClick={onBrowseData}
          >
            Query data →
          </button>
        )}
      </div>

      {keyRisk && <KeyRiskNote risk={keyRisk} />}

      <div className="ds-table-wrap ds-schema-table-wrap">
        <table className="ds-table">
          <thead>
            <tr>
              <th>Column</th>
              <th>Type</th>
              <th>Nullability</th>
              <th>Notes</th>
            </tr>
          </thead>
          <tbody>
            {ordered.map((c) => {
              const pkIndex = table.primaryKey.indexOf(c.name);
              return (
                <tr key={c.name}>
                  <td>
                    <span className="ds-col-name">
                      <code>{c.name}</code>
                      {pkIndex >= 0 && (
                        <span className="ds-pk-badge">
                          PK{table.primaryKey.length > 1 ? ` ${pkIndex + 1}` : ""}
                        </span>
                      )}
                    </span>
                  </td>
                  <td>
                    <span className="ds-type-pill">{columnTypeLabel(c.type)}</span>
                  </td>
                  <td className="muted">
                    {c.nullable ? "nullable" : "not null"}
                  </td>
                  <td className="muted">
                    <ColumnNotes column={c} table={table} />
                  </td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>

      {table.indexes.length > 0 && (
        <>
          <h4 className="ds-subhead">Indexes ({table.indexes.length})</h4>
          <div className="ds-table-wrap ds-schema-table-wrap">
            <table className="ds-table">
              <thead>
                <tr>
                  <th>Index</th>
                  <th>Columns</th>
                  <th>Uniqueness</th>
                </tr>
              </thead>
              <tbody>
                {table.indexes.map((i) => (
                  <tr key={i.name}>
                    <td>
                      <code>{i.name}</code>
                    </td>
                    <td>
                      {i.columns.map((c, n) => (
                        <span key={c}>
                          {n > 0 && ", "}
                          <code>{c}</code>
                        </span>
                      ))}
                    </td>
                    <td>
                      {i.unique ? (
                        <span className="tag">unique</span>
                      ) : (
                        <span className="muted">non-unique</span>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </>
      )}

      <PlatformSchemaNotes
        hasManagedCols={managedCount > 0}
        hasIndexes={table.indexes.length > 0}
      />
    </div>
  );
}

// DatasetOverview renders when the dataset root node is selected in the Explorer
// tree (or when the dataset has no tables yet): plan ceilings, all tables summary,
// and CLI declaration guidance.
export function DatasetOverview({
  datasetId,
  schema,
  canReadData,
  onSelectTable,
}: {
  datasetId: string;
  schema: Schema;
  canReadData: boolean;
  onSelectTable: (tableName: string, tab: StudioTab) => void;
}) {
  return (
    <section className="card ds-workspace-card">
      <div className="ds-section-head">
        <div>
          <h2>Dataset overview</h2>
          <p className="muted" style={{ margin: "4px 0 0", fontSize: 13 }}>
            Read-only catalog for <code>{datasetId}</code>. Declare or extend tables
            with <code>jnh datastore declare</code> or <code>DeclareTables</code>{" "}
            (additive-only).
          </p>
        </div>
      </div>

      <UsagePanel usage={schema.usage} />

      {schema.tables.length === 0 ? (
        <div className="ds-empty-panel">
          <p style={{ margin: "0 0 6px" }}>
            <strong>No tables declared yet</strong>
          </p>
          <p className="muted" style={{ margin: 0, fontSize: 13 }}>
            Declare a table using <code>jnh datastore declare</code> or the SDK to
            inspect columns, indexes, and rows here.
          </p>
        </div>
      ) : (
        <>
          <h4 className="ds-subhead">Tables ({schema.tables.length})</h4>
          <div className="ds-table-wrap ds-schema-table-wrap">
            <table className="ds-table">
              <thead>
                <tr>
                  <th>Table</th>
                  <th>Status</th>
                  <th>Primary key</th>
                  <th className="ds-num-col">Columns</th>
                  <th className="ds-num-col">Indexes</th>
                  <th>Declared</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {schema.tables.map((t) => {
                  const status = schemaStatusLabel(t.status);
                  const isReady = t.status === "SCHEMA_STATUS_READY";
                  return (
                    <tr key={t.name}>
                      <td>
                        <button
                          type="button"
                          className="ds-link-btn"
                          onClick={() => onSelectTable(t.name, "schema")}
                        >
                          <code>{t.name}</code>
                        </button>
                      </td>
                      <td>
                        <span className={`status status-${status}`}>{status}</span>
                      </td>
                      <td>
                        {t.primaryKey.length === 0 ? (
                          <span className="muted">-</span>
                        ) : (
                          t.primaryKey.map((k, i) => (
                            <span key={k}>
                              {i > 0 && ", "}
                              <code>{k}</code>
                            </span>
                          ))
                        )}
                      </td>
                      <td className="ds-num-col">{t.columns.length}</td>
                      <td className="ds-num-col">{t.indexes.length}</td>
                      <td className="muted">
                        <LocalTime iso={t.createdAt} />
                      </td>
                      <td>
                        <div className="ds-overview-actions">
                          <button
                            type="button"
                            className="btn small"
                            onClick={() => onSelectTable(t.name, "schema")}
                          >
                            Schema
                          </button>
                          {isReady && canReadData && (
                            <button
                              type="button"
                              className="btn small"
                              onClick={() => onSelectTable(t.name, "data")}
                            >
                              Data
                            </button>
                          )}
                        </div>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        </>
      )}

      <PlatformSchemaNotes
        hasManagedCols={schema.tables.some((t) => t.columns.some((c) => c.managed))}
        hasIndexes={schema.tables.some((t) => t.indexes.length > 0)}
      />
    </section>
  );
}

// UsageCompact sits in the footer of the left Explorer rail so plan ceilings
// stay quietly visible without eating vertical workspace height.
export function UsageCompact({ usage }: { usage: Usage }) {
  return (
    <div className="ds-explorer-foot">
      <div className="ds-explorer-foot-title">Plan ceilings</div>
      <CompactMeter label="Tables" used={usage.tables} max={usage.maxTables} />
      <CompactMeter label="Indexes" used={usage.indexes} max={usage.maxIndexes} />
      {usage.maxColumnsPerTable > 0 && (
        <div className="ds-compact-meter">
          <div className="ds-compact-meter-row">
            <span className="muted">Cols / table</span>
            <span>{usage.maxColumnsPerTable} max</span>
          </div>
        </div>
      )}
    </div>
  );
}

function CompactMeter({
  label,
  used,
  max,
}: {
  label: string;
  used: number;
  max: number;
}) {
  const val =
    max === -1 ? `${used} / ∞` : max === 0 ? `${used}` : `${used} / ${max}`;
  const pct = max > 0 ? Math.min(100, Math.round((used / max) * 100)) : null;
  const near = pct !== null && pct >= 80;
  return (
    <div className="ds-compact-meter">
      <div className="ds-compact-meter-row">
        <span className="muted">{label}</span>
        <span>{val}</span>
      </div>
      {pct !== null && (
        <div className="ds-meter-bar" aria-hidden="true">
          <div
            className={near ? "ds-meter-fill is-warn" : "ds-meter-fill"}
            style={{ width: `${pct}%` }}
          />
        </div>
      )}
    </div>
  );
}

function PlatformSchemaNotes({
  hasManagedCols,
  hasIndexes,
}: {
  hasManagedCols: boolean;
  hasIndexes: boolean;
}) {
  return (
    <Collapsible.Root className="ds-rules-collapsible">
      <Collapsible.Trigger type="button" className="ds-rules-trigger">
        <span>Platform schema notes &amp; guarantees</span>
        <svg
          className="ds-rules-chev"
          viewBox="0 0 12 12"
          width="12"
          height="12"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.6"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M3 4.5L6 7.5L9 4.5" />
        </svg>
      </Collapsible.Trigger>
      <Collapsible.Panel className="ds-rules-panel">
        <ul className="ds-rules-list muted">
          <li>
            <strong>Tenant key prefix:</strong> Primary keys show only what your
            declaration named. The platform prepends your enterprise and dataset
            to every key so rows stay isolated in a contiguous range.
          </li>
          <li>
            <strong>Additive-only DDL:</strong> Declare or extend tables with{" "}
            <code>jnh datastore declare</code> or <code>DeclareTables</code>.
            Dropping or retyping existing columns is not supported.
          </li>
          {hasManagedCols && (
            <li>
              <strong>Platform-managed columns:</strong> Maintained in the same
              transaction as the row they describe. Readable like any other column,
              never writable by a caller.
            </li>
          )}
          {hasIndexes && (
            <li>
              <strong>Dataset-scoped uniqueness:</strong> A unique index is unique
              within this dataset, never across the platform: the dataset prefix
              leads every index key.
            </li>
          )}
        </ul>
      </Collapsible.Panel>
    </Collapsible.Root>
  );
}

// UsagePanel shows full plan ceiling meters inside DatasetOverview.
function UsagePanel({ usage }: { usage: Usage }) {
  const known =
    usage.maxTables !== 0 || usage.maxIndexes !== 0 || usage.maxColumnsPerTable !== 0;
  return (
    <div className="ds-usage">
      <div className="ds-usage-grid">
        <Meter label="Tables" used={usage.tables} max={usage.maxTables} />
        <Meter label="Indexes" used={usage.indexes} max={usage.maxIndexes} />
        <Meter label="Columns / table ceiling" used={null} max={usage.maxColumnsPerTable} />
      </div>
      <p className="muted ds-usage-note">
        {known ? (
          <>
            Published plan ceilings are{" "}
            <strong>reported with their real values but do not refuse declarations yet</strong>.
            Keep schemas within published limits prior to enforcement.
          </>
        ) : (
          <>
            Plan ceilings were not reported with this read, so only current counts are shown.
          </>
        )}
      </p>
    </div>
  );
}

function Meter({
  label,
  used,
  max,
}: {
  label: string;
  used: number | null;
  max: number;
}) {
  const text =
    max === -1
      ? used === null
        ? "Unlimited"
        : `${used} / unlimited`
      : max === 0
        ? used === null
          ? "Not reported"
          : `${used}`
        : used === null
          ? `${max} max`
          : `${used} / ${max}`;

  const pct =
    used !== null && max > 0 ? Math.min(100, Math.round((used / max) * 100)) : null;
  const near = pct !== null && pct >= 80;

  return (
    <div className="ds-meter-card">
      <div className="ds-meter-head">
        <span className="detail-label">{label}</span>
        <span className="ds-meter-val">{text}</span>
      </div>
      {pct !== null && (
        <div className="ds-meter-bar" aria-hidden="true">
          <div
            className={near ? "ds-meter-fill is-warn" : "ds-meter-fill"}
            style={{ width: `${pct}%` }}
          />
        </div>
      )}
    </div>
  );
}

// KeyRiskNote warns that the first key column is likely monotonic.
function KeyRiskNote({
  risk,
}: {
  risk: { column: string; kind: "time" | "int" };
}) {
  const col = <code>{risk.column}</code>;
  return (
    <p className={risk.kind === "time" ? "ds-warn" : "muted ds-note"}>
      {risk.kind === "time" ? (
        <>
          <strong>Write hotspot likely.</strong> The first key column, {col}, is a
          date or time. If new rows mostly arrive in increasing order, every insert
          lands at the end of the table, so write throughput stays capped however
          much data the table holds.
        </>
      ) : (
        <>
          The first key column, {col}, is an integer. If it is a sequence or counter,
          every insert lands at the end of the table and write throughput stays
          capped. A random or hashed id does not have this problem.
        </>
      )}{" "}
      Lead the key with a well-spread column (an id, a hash, or a shard column) and
      put {col} after it on future table declarations.
    </p>
  );
}

function ColumnNotes({ column, table }: { column: Column; table: Table }) {
  if (column.managed) {
    const owner = ownerVectorColumn(column.name, table);
    return (
      <>
        <span className="tag">platform-managed</span>{" "}
        {owner ? (
          <>
            truncation state for <code>{owner}</code>. Readable, never writable.
          </>
        ) : (
          <>maintained by the platform. Readable, never writable.</>
        )}
      </>
    );
  }
  if (column.type === "COLUMN_TYPE_VECTOR" && column.vector) {
    const { dimensions, sourceColumn, embeddingGeneration } = column.vector;
    return (
      <>
        <strong>{dimensions}d</strong> exact width.{" "}
        {sourceColumn ? (
          <>
            Auto-embedded from <code>{sourceColumn}</code> if omitted on commit.
            {embeddingGeneration && (
              <>
                {" "}
                Model gen: <code>{embeddingGeneration}</code>.
              </>
            )}
          </>
        ) : (
          <>Caller-supplied only (required on commit; never auto-generated or NULL).</>
        )}
      </>
    );
  }
  return <span className="muted">—</span>;
}

function ownerVectorColumn(managed: string, table: Table): string | null {
  for (const c of table.columns) {
    if (c.type !== "COLUMN_TYPE_VECTOR") continue;
    const names = truncationColumnsFor(c.name);
    if (managed === names.truncated || managed === names.tokenCount) return c.name;
  }
  return null;
}
