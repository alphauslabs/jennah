// Datastore helpers for the console: the parts of the application-datastore
// surface that both a server page and a client component need, and that are worth
// testing without a DOM. Framework-neutral (no "server-only"), no React.
//
// Three concerns live here:
//
//   1. REACH classification, for the default-deny empty state. Dataset access is
//      granted per dataset by a selector, so an empty listing is the normal first
//      experience and the view has to explain WHICH empty it is.
//   2. The published PREDICATE grammar (the operator set and the typed binding of a
//      filter value), mirrored from the platform rather than invented.
//   3. Reading a wire Value back out for display.
//
// The backend is the authority for all three. Everything here mirrors it so the
// browser can present and pre-validate; it is never the only check.

import type { Capabilities } from "./perms";
import {
  emptyListingKind,
  reachFromMembership,
  reachFromSelectors,
  type EmptyListingKind,
  type Reach,
} from "./reach";

// ---------------------------------------------------------------------------
// Reach and the empty state
// ---------------------------------------------------------------------------

// The dataset namespace's spelling of the generic reach helpers in ./reach.ts.
// These are ALIASES, not a second implementation: the rule (blanket means all, an
// empty set means none, a custom role is unknowable from here) is written once
// there, because the subject-scope surface needs the same answer in its own
// namespace and two copies would drift the way the console's two selector
// normalizers once did.
//
// The dataset-shaped names stay because they read better at the call sites that
// already use them, and because "which namespace is this about" is worth saying in
// a type name on a page that also talks about agents.
export type DatasetReach = Reach;
export type EmptyDatasetKind = EmptyListingKind;

// datasetReach resolves the caller's dataset reach from their membership. See
// reach.reachFromMembership for the built-in-role constants it rests on, and for
// why the answer does not depend on which namespace is being asked about.
export function datasetReach(m: { role: string; customRoleId: string }): DatasetReach {
  return reachFromMembership(m);
}

// datasetReachFromSelectors is the same answer derived from an ACTUAL selector set,
// for the cases where one is in hand (a key's or role's reach the caller may read).
export function datasetReachFromSelectors(selectors: string[]): DatasetReach {
  return reachFromSelectors(selectors);
}

// emptyDatasetKind classifies an EMPTY successful listing of datasets. Only call it
// for a listing that succeeded and returned nothing: a failed read is a different
// state (the platform was unreachable) and must not be dressed up as an explanation.
export function emptyDatasetKind(reach: DatasetReach): EmptyDatasetKind {
  return emptyListingKind(reach);
}

// ---------------------------------------------------------------------------
// Schema
// ---------------------------------------------------------------------------

// ColumnType is the wire enum for a declared column's type.
export type ColumnType =
  | "COLUMN_TYPE_STRING"
  | "COLUMN_TYPE_INT64"
  | "COLUMN_TYPE_FLOAT64"
  | "COLUMN_TYPE_BOOL"
  | "COLUMN_TYPE_TIMESTAMP"
  | "COLUMN_TYPE_DATE"
  | "COLUMN_TYPE_BYTES"
  | "COLUMN_TYPE_JSON"
  | "COLUMN_TYPE_VECTOR"
  | "COLUMN_TYPE_UNSPECIFIED";

// columnTypeLabel renders a column type as the short name the documentation uses.
export function columnTypeLabel(t: string): string {
  return t.replace(/^COLUMN_TYPE_/, "").toLowerCase() || "unspecified";
}

// schemaStatusLabel turns a SCHEMA_STATUS_* wire enum into the lowercase token the
// `status status-${label}` CSS modifiers are keyed on, exactly as the agent and
// dataset status labels do.
export function schemaStatusLabel(s: string): string {
  return s.replace(/^SCHEMA_STATUS_/, "").toLowerCase() || "unspecified";
}

// MANAGED_PREFIX is the reserved prefix on every platform-maintained column name
// (backend internal/dsstore/identifier.go managedColumnPrefix). A tenant name may
// not start with it, which is what makes prefix-matching a safe test.
export const MANAGED_PREFIX = "jennah_";

// truncationColumnsFor names the two managed columns that accompany a vector column
// which opted into server-side generation. Mirrors ManagedTruncatedColumn /
// ManagedTokenCountColumn.
export function truncationColumnsFor(vectorColumn: string): {
  truncated: string;
  tokenCount: string;
} {
  return {
    truncated: `${MANAGED_PREFIX}${vectorColumn}_truncated`,
    tokenCount: `${MANAGED_PREFIX}${vectorColumn}_token_count`,
  };
}

// keyFirst orders columns with the primary key's columns first, in declared key
// order (the row's sort order), and every other column after them in its given
// order. Shared by the schema view and the row browser so the two cannot disagree.
export function keyFirst<C extends { name: string }>(
  columns: C[],
  primaryKey: string[],
): C[] {
  const pos = new Map(primaryKey.map((k, i) => [k, i]));
  const rank = (c: C) => pos.get(c.name) ?? primaryKey.length;
  // Array.prototype.sort is stable, so non-key columns keep their order.
  return [...columns].sort((a, b) => rank(a) - rank(b));
}

// leadingKeyRisk reports whether a table's first declared key column is likely to
// be monotonic, which would send every insert to the end of the table.
//
// Only the first column matters. Each declared table is its own physical table
// for one dataset, so the (EnterpriseId, DatasetId) prefix is the same in every
// row and spreads nothing: the first declared column decides where a new row
// lands. A monotonic column later in the key, as in (device_id, ts), is fine.
//
// The schema cannot say whether values arrive in order, only what type they are,
// so this is a type heuristic: "time" for a TIMESTAMP or DATE (almost always event
// or creation time) and "int" for an INT64 (a sequence or counter, or a random id).
export function leadingKeyRisk(
  columns: { name: string; type: string }[],
  primaryKey: string[],
): { column: string; kind: "time" | "int" } | null {
  const first = primaryKey[0];
  if (!first) return null;
  const type = columns.find((c) => c.name === first)?.type;
  if (type === "COLUMN_TYPE_TIMESTAMP" || type === "COLUMN_TYPE_DATE") {
    return { column: first, kind: "time" };
  }
  if (type === "COLUMN_TYPE_INT64") return { column: first, kind: "int" };
  return null;
}

// ---------------------------------------------------------------------------
// Predicates
// ---------------------------------------------------------------------------

// OPERATORS is the platform's PUBLISHED operator set, in full and with nothing
// added (datastore/v1 Predicate.Operator).
//
// What it leaves out is deliberate on the backend and must stay left out here:
// there is no inequality operator and no disjunction, both considered and cut on
// the memory plane's metadata filters rather than overlooked. A bounded range is
// two predicates on the same column; predicates combine conjunctively.
export const OPERATORS = [
  { value: "OPERATOR_EQUALS", label: "=" },
  { value: "OPERATOR_LESS_THAN", label: "<" },
  { value: "OPERATOR_LESS_THAN_OR_EQUAL", label: "≤" },
  { value: "OPERATOR_GREATER_THAN", label: ">" },
  { value: "OPERATOR_GREATER_THAN_OR_EQUAL", label: "≥" },
] as const;

export type Operator = (typeof OPERATORS)[number]["value"];

// isOperator reports whether a raw string is one of the published operators. The
// BFF checks this rather than forwarding whatever arrived: an unknown operator must
// be refused here, not sent on to be interpreted.
export function isOperator(s: string): s is Operator {
  return OPERATORS.some((o) => o.value === s);
}

// Value is one typed column value in the wire shape (datastore/v1 Value), as
// protojson renders it. Exactly one field is ever set.
export type Value =
  | { nullValue: true }
  | { stringValue: string }
  | { int64Value: string } // a JSON string: int64 exceeds 2^53
  | { float64Value: number }
  | { boolValue: boolean }
  | { timestampValue: string } // RFC3339
  | { dateValue: string } // "YYYY-MM-DD"
  | { bytesValue: string } // base64
  | { jsonValue: string }
  | { vectorValue: { values: number[] } };

// VALUE_KINDS is every field name a Value may carry. The BFF uses it to refuse a
// bound value carrying anything else, so the only shapes that reach the platform
// are shapes it defines.
export const VALUE_KINDS = [
  "nullValue",
  "stringValue",
  "int64Value",
  "float64Value",
  "boolValue",
  "timestampValue",
  "dateValue",
  "bytesValue",
  "jsonValue",
  "vectorValue",
] as const;

// isValue reports whether o is a single-field Value in one of the declared kinds.
export function isValue(o: unknown): o is Value {
  if (!o || typeof o !== "object" || Array.isArray(o)) return false;
  const keys = Object.keys(o as Record<string, unknown>);
  return keys.length === 1 && (VALUE_KINDS as readonly string[]).includes(keys[0]);
}

// BindResult is a bound value or the reason the text could not be one.
export type BindResult = { value: Value } | { error: string };

// bindValue turns a filter's raw text into a typed Value for a column of the given
// DECLARED type.
//
// The type comes from the dataset's schema, never from the shape of the input: an
// INT64 column filtered on "10" must bind an int64 so the comparison orders
// numerically (10 > 9), and a STRING column filtered on "10" must bind a string so
// it orders lexicographically. Inferring from the text would silently pick the
// wrong ordering for one of those two, which is precisely the confusion the
// platform's typed comparison exists to remove. That typing is its ONE deliberate
// difference from the memory plane's lexicographic metadata filters.
//
// A column whose type has no sensible text form is refused rather than approximated:
// BYTES needs base64 the console does not ask a user to type, and VECTOR is not
// filterable by equality at all (it is ranked, in the vector section).
export function bindValue(type: string, raw: string): BindResult {
  const text = raw.trim();
  switch (type) {
    case "COLUMN_TYPE_STRING":
      // Not trimmed: a leading or trailing space may be part of the stored value,
      // and this is the one type where the untouched input is the right answer.
      return { value: { stringValue: raw } };
    case "COLUMN_TYPE_INT64": {
      if (!/^-?\d+$/.test(text)) {
        return { error: "This column holds a whole number, e.g. 42 or -7." };
      }
      // Carried as a STRING on the wire (proto3 JSON int64 mapping), so a value
      // past 2^53 survives the round trip instead of being silently rounded. Not
      // parsed to a number here for exactly that reason.
      return { value: { int64Value: text } };
    }
    case "COLUMN_TYPE_FLOAT64": {
      const n = Number(text);
      if (text === "" || !Number.isFinite(n)) {
        return { error: "This column holds a number, e.g. 3.14." };
      }
      return { value: { float64Value: n } };
    }
    case "COLUMN_TYPE_BOOL": {
      const t = text.toLowerCase();
      if (t !== "true" && t !== "false") {
        return { error: 'This column holds true or false.' };
      }
      return { value: { boolValue: t === "true" } };
    }
    case "COLUMN_TYPE_TIMESTAMP": {
      const ms = Date.parse(text);
      if (Number.isNaN(ms)) {
        return { error: "This column holds a timestamp, e.g. 2026-08-04T09:30:00Z." };
      }
      // Normalised to RFC3339 UTC: the gateway parses proto3 JSON timestamps, which
      // a locale-shaped string the browser happened to accept is not.
      return { value: { timestampValue: new Date(ms).toISOString() } };
    }
    case "COLUMN_TYPE_DATE": {
      if (!/^\d{4}-\d{2}-\d{2}$/.test(text)) {
        return { error: "This column holds a calendar date, e.g. 2026-08-04." };
      }
      return { value: { dateValue: text } };
    }
    case "COLUMN_TYPE_JSON": {
      try {
        JSON.parse(text);
      } catch {
        return { error: "This column holds a JSON document; the text above is not valid JSON." };
      }
      return { value: { jsonValue: text } };
    }
    case "COLUMN_TYPE_BYTES":
      return {
        error:
          "A bytes column cannot be filtered from the console; its values are binary. Query it with the SDK or jnh.",
      };
    case "COLUMN_TYPE_VECTOR":
      return {
        error:
          "A vector column is ranked by similarity rather than compared. Use the semantic search below.",
      };
    default:
      return { error: "This column's type is not one the console can filter on." };
  }
}

// filterableType reports whether a column of this type can carry a filter at all,
// so the picker can omit the ones bindValue would only ever refuse.
export function filterableType(type: string): boolean {
  switch (type) {
    case "COLUMN_TYPE_BYTES":
    case "COLUMN_TYPE_VECTOR":
    case "COLUMN_TYPE_UNSPECIFIED":
      return false;
    default:
      return true;
  }
}

// ---------------------------------------------------------------------------
// Reading values back
// ---------------------------------------------------------------------------

// renderValue renders a wire Value as display text. Returns null for an explicit
// SQL NULL so a caller can style it as absent rather than print the word.
//
// It reads whatever field is present rather than switching on a declared type: a
// projected row may carry a managed column the caller never declared, and a value
// the console cannot name must still render as something rather than vanish.
export function renderValue(v: unknown): string | null {
  if (v === null || v === undefined) return null;
  if (typeof v !== "object") return String(v);
  const o = v as Record<string, unknown>;
  if (o.nullValue !== undefined) return null;
  if (o.stringValue !== undefined) return String(o.stringValue);
  if (o.int64Value !== undefined) return String(o.int64Value);
  if (o.float64Value !== undefined) return String(o.float64Value);
  if (o.boolValue !== undefined) return o.boolValue ? "true" : "false";
  if (o.timestampValue !== undefined) return String(o.timestampValue);
  if (o.dateValue !== undefined) return String(o.dateValue);
  if (o.jsonValue !== undefined) return String(o.jsonValue);
  if (o.bytesValue !== undefined) {
    // Base64 on the wire. Shown as its size rather than decoded: the bytes are
    // arbitrary and pasting them into a table cell would corrupt the row's layout
    // and tell the reader nothing.
    const b64 = String(o.bytesValue);
    return `${b64.length} bytes (base64)`;
  }
  if (o.vectorValue !== undefined) {
    const vals = (o.vectorValue as { values?: unknown[] })?.values ?? [];
    return `vector[${vals.length}]`;
  }
  // A kind this console has no case for. Say so rather than render an empty cell,
  // which would read as NULL.
  return "(unreadable value)";
}

// valueToJson extracts a plain JSON-serializable value from a wire Value,
// preserving native JSON types (booleans, floats, parsed JSON documents, vector
// arrays) and raw bytes (base64) instead of display placeholders.
//
// int64 values remain decimal strings (proto3 JSON mapping) so values past
// Number.MAX_SAFE_INTEGER survive without silent rounding.
export function valueToJson(v: unknown): unknown {
  if (v === null || v === undefined) return null;
  if (typeof v !== "object") return v;
  const o = v as Record<string, unknown>;
  if (o.nullValue !== undefined) return null;
  if (o.stringValue !== undefined) return String(o.stringValue);
  if (o.int64Value !== undefined) return String(o.int64Value);
  if (o.float64Value !== undefined) return o.float64Value;
  if (o.boolValue !== undefined) return Boolean(o.boolValue);
  if (o.timestampValue !== undefined) return String(o.timestampValue);
  if (o.dateValue !== undefined) return String(o.dateValue);
  if (o.bytesValue !== undefined) return String(o.bytesValue);
  if (o.jsonValue !== undefined) {
    if (typeof o.jsonValue !== "string") return o.jsonValue;
    try {
      return JSON.parse(o.jsonValue);
    } catch {
      return o.jsonValue;
    }
  }
  if (o.vectorValue !== undefined) {
    const vals = (o.vectorValue as { values?: unknown })?.values;
    return Array.isArray(vals) ? vals : [];
  }
  return v;
}

// valueToCopyText turns a wire Value into clipboard-ready text without display
// placeholders: bytes copy as their raw base64 string and vectors copy as a
// JSON array. Returns null for SQL NULL / absent values.
export function valueToCopyText(v: unknown): string | null {
  if (v === null || v === undefined) return null;
  if (typeof v !== "object") return String(v);
  const o = v as Record<string, unknown>;
  if (o.nullValue !== undefined) return null;
  if (o.bytesValue !== undefined) return String(o.bytesValue);
  if (o.vectorValue !== undefined) {
    const vals = (o.vectorValue as { values?: unknown })?.values;
    return JSON.stringify(Array.isArray(vals) ? vals : []);
  }
  if (o.jsonValue !== undefined) {
    return typeof o.jsonValue === "string"
      ? o.jsonValue
      : JSON.stringify(o.jsonValue);
  }
  if (
    o.stringValue !== undefined ||
    o.int64Value !== undefined ||
    o.float64Value !== undefined ||
    o.boolValue !== undefined ||
    o.timestampValue !== undefined ||
    o.dateValue !== undefined
  ) {
    return renderValue(v);
  }
  return JSON.stringify(v);
}

// truthyValue reports whether a wire Value is boolean true, for reading a managed
// truncation flag. Absent and NULL both mean NOT MEASURED, which the platform
// deliberately distinguishes from "measured, not truncated", so neither is true.
export function truthyValue(v: unknown): boolean {
  if (!v || typeof v !== "object") return false;
  return (v as Record<string, unknown>).boolValue === true;
}
