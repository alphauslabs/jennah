"use client";

import { useCallback, useEffect, useRef, useState } from "react";
import {
  columnTypeLabel,
  keyFirst,
  leadingKeyRisk,
  schemaStatusLabel,
  truncationColumnsFor,
} from "@/lib/datastore";
import LocalTime from "./LocalTime";
import RefreshIcon from "./RefreshIcon";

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

// POLL_MS is how often a PENDING table is re-read. A schema change is applied
// asynchronously and takes seconds per table, so this exists to spare the reader a
// manual reload while it lands.
const POLL_MS = 3_000;

// DatasetSchema renders a dataset's catalog: tables, columns, indexes, apply status,
// and usage against the tier's ceilings. Read-only, and it says so: declaring a
// table issues DDL, is additive-only, and belongs in version control rather than in
// a browser form, so there is no edit affordance to hunt for.
//
// It polls only while a table is PENDING and stops as soon as none is, so a settled
// schema costs one read.
export default function DatasetSchema({
  datasetId,
  initial,
}: {
  datasetId: string;
  initial: Schema;
}) {
  const [schema, setSchema] = useState<Schema>(initial);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const fetching = useRef(false);
  const abortRef = useRef<AbortController | null>(null);

  const pending = schema.tables.some(
    (t) => t.status === "SCHEMA_STATUS_PENDING",
  );

  const reload = useCallback(async () => {
    if (fetching.current) return;
    fetching.current = true;
    setBusy(true);
    const ctrl = new AbortController();
    abortRef.current = ctrl;
    try {
      const res = await fetch(
        `/api/datasets/${encodeURIComponent(datasetId)}/schema`,
        { cache: "no-store", signal: ctrl.signal },
      );
      if (ctrl.signal.aborted) return;
      if (!res.ok) {
        setError(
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
      setError(null);
    } catch {
      if (!ctrl.signal.aborted) setError("Couldn't refresh the schema.");
    } finally {
      if (abortRef.current === ctrl) {
        abortRef.current = null;
        fetching.current = false;
      }
      if (!ctrl.signal.aborted) setBusy(false);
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

  // Poll only while something is applying, and only while the tab is visible.
  useEffect(() => {
    if (!pending) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "visible") reload();
    }, POLL_MS);
    return () => clearInterval(timer);
  }, [pending, reload]);

  return (
    <section className="card">
      <div className="row" style={{ padding: 0, borderTop: 0 }}>
        <h2 style={{ margin: 0 }}>Schema</h2>
        <button
          className="btn small with-icon"
          type="button"
          onClick={reload}
          disabled={busy}
        >
          <RefreshIcon />
          {busy ? "Refreshing" : "Refresh"}
        </button>
      </div>

      <p className="muted" style={{ marginTop: 8 }}>
        Read-only. Declare tables using{" "}
        <code>jnh datastore declare</code> or the SDK&apos;s{" "}
        <code>DeclareTables</code>. Schema changes are additive-only: new columns
        can be added, while dropping or retyping existing columns is not supported.
      </p>

      {error && (
        <div className="auth-error" role="alert" style={{ margin: "12px 0" }}>
          {error}
        </div>
      )}

      {pending && (
        <p className="muted ds-pending-note">
          <span className="status status-provisioning">pending</span> A schema change
          is applying. This view refreshes every {POLL_MS / 1000} seconds until
          provisioning completes. Rows can be committed once the table status is{" "}
          <code>ready</code>.
        </p>
      )}

      <UsagePanel usage={schema.usage} />

      {schema.tables.length === 0 ? (
        <p className="muted">
          No tables declared in this dataset yet. Declare a table using{" "}
          <code>jnh</code> or the SDK to view its schema here.
        </p>
      ) : (
        schema.tables.map((t) => (
          <TableCard key={t.name} table={t} usage={schema.usage} />
        ))
      )}
    </section>
  );
}

// UsagePanel shows usage against the tier's ceilings.
//
// It states the enforcement position in the API reference's own words rather than
// inventing softer ones, because the point is foreseeability: these ceilings do not
// refuse a declaration today, and a tenant who has been building against an
// unenforced ceiling for months should not discover it on the day it is enforced.
function UsagePanel({ usage }: { usage: Usage }) {
  const known =
    usage.maxTables !== 0 || usage.maxIndexes !== 0 || usage.maxColumnsPerTable !== 0;
  return (
    <div className="ds-usage">
      <div className="ds-usage-row">
        <Meter label="Tables" used={usage.tables} max={usage.maxTables} />
        <Meter label="Indexes" used={usage.indexes} max={usage.maxIndexes} />
        <Meter label="Columns per table" used={null} max={usage.maxColumnsPerTable} />
      </div>
      <p className="muted" style={{ margin: 0 }}>
        {known ? (
          <>
            These are your plan&apos;s published ceilings. Each is{" "}
            <strong>reported with its real value but does not refuse a declaration
            yet</strong>. Ensure schemas remain within published limits prior to
            enforcement.
          </>
        ) : (
          <>
            Your plan&apos;s ceilings were not reported with this read, so only the
            counts above are shown.
          </>
        )}
      </p>
    </div>
  );
}

// Meter renders one ceiling. `used` is null for a ceiling with no dataset-wide count
// to compare against (the column ceiling is per table, so it is compared inside each
// table card instead).
function Meter({
  label,
  used,
  max,
}: {
  label: string;
  used: number | null;
  max: number;
}) {
  // -1 is the platform's "unlimited"; 0 means the read carried no ceiling at all,
  // which is a different fact and must not render as a ceiling of zero.
  const text =
    max === -1
      ? used === null
        ? "unlimited"
        : `${used} of unlimited`
      : max === 0
        ? used === null
          ? "not reported"
          : `${used} (ceiling not reported)`
        : used === null
          ? `${max}`
          : `${used} of ${max}`;
  return (
    <div className="ds-meter">
      <div className="detail-label">{label}</div>
      <div>{text}</div>
    </div>
  );
}

function TableCard({ table, usage }: { table: Table; usage: Usage }) {
  const status = schemaStatusLabel(table.status);
  // Every column counts against the ceiling, managed ones included. That is the
  // platform's rule, and hiding it would understate how close a wide table is.
  const cols = table.columns.length;
  const nearCeiling =
    usage.maxColumnsPerTable > 0 && cols >= usage.maxColumnsPerTable - 2;
  const managedCount = table.columns.filter((c) => c.managed).length;
  const ordered = keyFirst(table.columns, table.primaryKey);
  const keyRisk = leadingKeyRisk(table.columns, table.primaryKey);

  return (
    <div className="ds-table-card">
      <div className="row" style={{ padding: 0, borderTop: 0 }}>
        <h3 style={{ margin: 0 }}>
          <code>{table.name}</code>
        </h3>
        <span className={`status status-${status}`}>{status}</span>
      </div>

      {table.statusDetail && (
        <p className="muted" style={{ marginTop: 4 }}>
          {table.statusDetail}
        </p>
      )}

      <div className="detail-grid" style={{ marginTop: 10 }}>
        <div className="detail-label">Primary key</div>
        <div>
          {table.primaryKey.length === 0 ? (
            "-"
          ) : (
            table.primaryKey.map((k, i) => (
              <span key={k}>
                {i > 0 && ", "}
                <code>{k}</code>
              </span>
            ))
          )}
        </div>

        <div className="detail-label">Columns</div>
        <div>
          {cols}
          {usage.maxColumnsPerTable > 0 && <> of {usage.maxColumnsPerTable}</>}
          {managedCount > 0 && (
            <span className="muted">
              {" "}
              ({managedCount} platform-managed, which count too)
            </span>
          )}
          {nearCeiling && (
            <span className="muted"> (close to your plan&apos;s ceiling)</span>
          )}
        </div>

        <div className="detail-label">Declared</div>
        <div className="muted">
          <LocalTime iso={table.createdAt} />
        </div>

        {table.updatedAt && (
          <>
            <div className="detail-label">Last change</div>
            <div className="muted">
              <LocalTime iso={table.updatedAt} />
            </div>
          </>
        )}
      </div>

      <p className="muted ds-note">
        The key above shows only what your declaration named. The platform prepends
        your enterprise and dataset to it, which is what makes this table&apos;s rows
        a contiguous range it cannot read outside of; that prefix is not something a
        declaration can name or reorder.
      </p>

      {keyRisk && <KeyRiskNote risk={keyRisk} />}

      <div className="ds-table-wrap">
        <table className="ds-table">
          <thead>
            <tr>
              <th>Column</th>
              <th>Type</th>
              <th>Null</th>
              <th>Notes</th>
            </tr>
          </thead>
          <tbody>
            {ordered.map((c) => (
              <tr key={c.name}>
                <td>
                  <code>{c.name}</code>
                </td>
                <td>{columnTypeLabel(c.type)}</td>
                <td>{c.nullable ? "yes" : "no"}</td>
                <td className="muted">
                  <ColumnNotes column={c} table={table} />
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      {managedCount > 0 && (
        <p className="muted ds-note">
          <strong>Platform-managed</strong> columns are maintained by the platform in
          the same transaction as the row they describe. They are readable and are
          returned by queries like any other column, but they cannot be declared,
          altered or written by a caller; a commit that tried would be refused.
        </p>
      )}

      {table.indexes.length > 0 && (
        <>
          <h4 className="ds-subhead">Indexes</h4>
          <div className="ds-table-wrap">
            <table className="ds-table">
              <thead>
                <tr>
                  <th>Index</th>
                  <th>Columns</th>
                  <th>Unique</th>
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
                    <td>{i.unique ? "yes" : "no"}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
          <p className="muted ds-note">
            A unique index is unique within this dataset, never across the
            platform: the dataset clamp leads the index key, so another dataset may
            hold a row with the same value.
          </p>
        </>
      )}
    </div>
  );
}

// KeyRiskNote warns that the first key column is likely monotonic. A TIMESTAMP or
// DATE is stated as a warning; an INT64 may just as well be a random id, so it is
// conditional. Either way the fix is a new table (schema changes are additive-only),
// so the advice is framed for the next declaration.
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
      The platform&apos;s enterprise and dataset prefix does not spread these writes:
      it is the same in every row of this table. Lead the key with a well-spread
      column (an id, a hash, or a shard column) and put {col} after it. The key
      cannot change on an existing table, so this applies to the next table you
      declare.
    </p>
  );
}

// ColumnNotes carries what a writer actually needs to know about a column: whether
// it is the platform's rather than theirs, and for a vector column what must be
// supplied.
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
        <strong>{dimensions}</strong> dimensions, exactly: a value of any other
        width is refused rather than padded or truncated.{" "}
        {sourceColumn ? (
          <>
            Generated server-side from <code>{sourceColumn}</code>: a row committed
            without this vector has it embedded in the same transaction as the row.
            Supply one yourself and it is stored exactly as given, and no model runs.
            {embeddingGeneration && (
              <>
                {" "}
                Stored vectors were produced under <code>{embeddingGeneration}</code>.
              </>
            )}
          </>
        ) : (
          <>
            Caller-supplied only: this column names no source column, so a row
            committed without a vector is an error. It is never generated silently and
            never written as NULL.
          </>
        )}
      </>
    );
  }
  const pk = table.primaryKey.indexOf(column.name);
  if (pk < 0) return null;
  return table.primaryKey.length === 1 ? (
    <>primary key</>
  ) : (
    <>
      primary key, {pk + 1} of {table.primaryKey.length}
    </>
  );
}

// ownerVectorColumn finds the vector column a managed truncation column belongs to,
// so the note can name it. Matched by constructing the managed names from each
// vector column rather than by parsing the managed one, since a vector column name
// may itself contain an underscore.
function ownerVectorColumn(managed: string, table: Table): string | null {
  for (const c of table.columns) {
    if (c.type !== "COLUMN_TYPE_VECTOR") continue;
    const names = truncationColumnsFor(c.name);
    if (managed === names.truncated || managed === names.tokenCount) return c.name;
  }
  return null;
}
