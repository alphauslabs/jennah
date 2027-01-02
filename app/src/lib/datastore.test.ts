// Tests for the datastore filter grammar: that a filter binds its column's DECLARED
// type, and that only the platform's published operator set can be sent.
//
// This is the seam worth testing because the failure it prevents is silent. An INT64
// column filtered as a string compares lexicographically, where "9" > "10": a wrong
// answer that looks like a right one, returned with no error anywhere.

import test from "node:test";
import assert from "node:assert/strict";
import {
  OPERATORS,
  bindValue,
  filterableType,
  isOperator,
  isValue,
  keyFirst,
  leadingKeyRisk,
  renderValue,
  truncationColumnsFor,
  truthyValue,
  valueToCopyText,
  valueToJson,
} from "./datastore";

test("a typed column binds its declared type, not the shape of the input", () => {
  // The same text, "10", against four different columns. Each must bind as its
  // column's type, because that is what decides how the platform orders it.
  const int = bindValue("COLUMN_TYPE_INT64", "10");
  assert.deepEqual(int, { value: { int64Value: "10" } });

  const str = bindValue("COLUMN_TYPE_STRING", "10");
  assert.deepEqual(str, { value: { stringValue: "10" } });

  const float = bindValue("COLUMN_TYPE_FLOAT64", "10");
  assert.deepEqual(float, { value: { float64Value: 10 } });

  const date = bindValue("COLUMN_TYPE_DATE", "2026-08-04");
  assert.deepEqual(date, { value: { dateValue: "2026-08-04" } });
});

test("an int64 stays a string on the wire so 64-bit values survive", () => {
  // 9007199254740993 is 2^53 + 1: unrepresentable as a JS number, so binding it as
  // one would silently change the value being compared.
  const big = "9007199254740993";
  const bound = bindValue("COLUMN_TYPE_INT64", big);
  assert.deepEqual(bound, { value: { int64Value: big } });
  assert.notEqual(String(Number(big)), big); // the reason it is not parsed
});

test("a value that cannot be its column's type is refused, not coerced", () => {
  for (const [type, text] of [
    ["COLUMN_TYPE_INT64", "4.5"],
    ["COLUMN_TYPE_INT64", "twelve"],
    ["COLUMN_TYPE_FLOAT64", ""],
    ["COLUMN_TYPE_BOOL", "yes"],
    ["COLUMN_TYPE_TIMESTAMP", "not a time"],
    ["COLUMN_TYPE_DATE", "04/08/2026"],
    ["COLUMN_TYPE_JSON", "{oops"],
  ] as [string, string][]) {
    const r = bindValue(type, text);
    assert.ok("error" in r, `${type} should refuse ${JSON.stringify(text)}`);
  }
});

test("a bool binds as a bool and tolerates casing", () => {
  assert.deepEqual(bindValue("COLUMN_TYPE_BOOL", "TRUE"), {
    value: { boolValue: true },
  });
  assert.deepEqual(bindValue("COLUMN_TYPE_BOOL", " false "), {
    value: { boolValue: false },
  });
});

test("a timestamp is normalised to RFC3339 UTC", () => {
  const r = bindValue("COLUMN_TYPE_TIMESTAMP", "2026-08-04T09:30:00Z");
  assert.deepEqual(r, { value: { timestampValue: "2026-08-04T09:30:00.000Z" } });
});

test("a string keeps its whitespace, which may be part of the stored value", () => {
  assert.deepEqual(bindValue("COLUMN_TYPE_STRING", " padded "), {
    value: { stringValue: " padded " },
  });
});

test("bytes and vector columns are refused with a reason rather than offered", () => {
  const b = bindValue("COLUMN_TYPE_BYTES", "abc");
  assert.ok("error" in b);
  const v = bindValue("COLUMN_TYPE_VECTOR", "abc");
  assert.ok("error" in v);
  // And the picker leaves them out entirely, so the refusal is a backstop rather
  // than something a user can walk into.
  assert.equal(filterableType("COLUMN_TYPE_BYTES"), false);
  assert.equal(filterableType("COLUMN_TYPE_VECTOR"), false);
  assert.equal(filterableType("COLUMN_TYPE_STRING"), true);
});

test("every bound value is a single-kind Value the BFF will accept", () => {
  for (const [type, text] of [
    ["COLUMN_TYPE_STRING", "x"],
    ["COLUMN_TYPE_INT64", "1"],
    ["COLUMN_TYPE_FLOAT64", "1.5"],
    ["COLUMN_TYPE_BOOL", "true"],
    ["COLUMN_TYPE_TIMESTAMP", "2026-08-04T00:00:00Z"],
    ["COLUMN_TYPE_DATE", "2026-08-04"],
    ["COLUMN_TYPE_JSON", '{"a":1}'],
  ] as [string, string][]) {
    const r = bindValue(type, text);
    assert.ok(!("error" in r), type);
    assert.equal(isValue(r.value), true, type);
  }
});

test("isValue rejects anything that is not exactly one declared kind", () => {
  assert.equal(isValue({ stringValue: "x", int64Value: "1" }), false);
  assert.equal(isValue({ sqlValue: "drop" }), false);
  assert.equal(isValue({}), false);
  assert.equal(isValue(null), false);
  assert.equal(isValue([{ stringValue: "x" }]), false);
});

test("only the platform's published operators are accepted", () => {
  for (const o of OPERATORS) assert.equal(isOperator(o.value), true, o.value);
  // The two the platform deliberately does not have. They were considered and cut
  // on the memory plane's metadata filters, and adding either here would be a second
  // predicate language on one platform.
  assert.equal(isOperator("OPERATOR_NOT_EQUALS"), false);
  assert.equal(isOperator("OPERATOR_LIKE"), false);
  assert.equal(isOperator(""), false);
});

test("a wire value renders, and NULL renders as absent rather than as text", () => {
  assert.equal(renderValue({ stringValue: "hello" }), "hello");
  assert.equal(renderValue({ int64Value: "9007199254740993" }), "9007199254740993");
  assert.equal(renderValue({ boolValue: false }), "false");
  assert.equal(renderValue({ nullValue: true }), null);
  assert.equal(renderValue(undefined), null);
  assert.equal(renderValue({ vectorValue: { values: [0.1, 0.2] } }), "vector[2]");
  // A kind this console has no case for must not render as an empty cell, which
  // would read as NULL.
  assert.equal(renderValue({ futureValue: 1 }), "(unreadable value)");
});

test("truncation state distinguishes truncated, complete, and not measured", () => {
  assert.equal(truthyValue({ boolValue: true }), true);
  assert.equal(truthyValue({ boolValue: false }), false);
  // NULL and absent both mean the platform embedded nothing for this row (the caller
  // supplied the vector), which is not "complete".
  assert.equal(truthyValue({ nullValue: true }), false);
  assert.equal(truthyValue(undefined), false);
});

test("managed truncation columns are named as the platform mints them", () => {
  assert.deepEqual(truncationColumnsFor("embedding"), {
    truncated: "jennah_embedding_truncated",
    tokenCount: "jennah_embedding_token_count",
  });
});

test("key columns lead in declared key order and the rest keep their order", () => {
  const cols = ["a", "b", "id", "c", "tenant"].map((name) => ({ name }));
  assert.deepEqual(
    keyFirst(cols, ["tenant", "id"]).map((c) => c.name),
    ["tenant", "id", "a", "b", "c"],
  );
  assert.deepEqual(
    keyFirst(cols, []).map((c) => c.name),
    ["a", "b", "id", "c", "tenant"],
  );
});

test("only the first key column's type flags a likely monotonic key", () => {
  const cols = [
    { name: "ts", type: "COLUMN_TYPE_TIMESTAMP" },
    { name: "day", type: "COLUMN_TYPE_DATE" },
    { name: "seq", type: "COLUMN_TYPE_INT64" },
    { name: "id", type: "COLUMN_TYPE_STRING" },
  ];
  assert.deepEqual(leadingKeyRisk(cols, ["ts", "id"]), { column: "ts", kind: "time" });
  assert.deepEqual(leadingKeyRisk(cols, ["day"]), { column: "day", kind: "time" });
  assert.deepEqual(leadingKeyRisk(cols, ["seq"]), { column: "seq", kind: "int" });
  assert.equal(leadingKeyRisk(cols, ["id", "ts"]), null);
  assert.equal(leadingKeyRisk(cols, []), null);
});

test("valueToJson preserves wire types and raw bytes/vector data", () => {
  assert.equal(valueToJson({ nullValue: true }), null);
  assert.equal(valueToJson(undefined), null);
  assert.equal(valueToJson({ boolValue: true }), true);
  assert.equal(valueToJson({ boolValue: false }), false);
  assert.equal(valueToJson({ float64Value: 0.5 }), 0.5);
  assert.equal(valueToJson({ float64Value: 0 }), 0);
  assert.equal(valueToJson({ int64Value: "9007199254740993" }), "9007199254740993");
  assert.equal(valueToJson({ stringValue: "hello" }), "hello");
  assert.equal(valueToJson({ timestampValue: "2026-08-04T09:30:00Z" }), "2026-08-04T09:30:00Z");
  assert.equal(valueToJson({ dateValue: "2026-08-04" }), "2026-08-04");
  assert.equal(valueToJson({ bytesValue: "aGVsbG8=" }), "aGVsbG8=");
  assert.deepEqual(valueToJson({ jsonValue: '{"a":1,"ok":true}' }), { a: 1, ok: true });
  assert.equal(valueToJson({ jsonValue: "{not-json" }), "{not-json");
  assert.deepEqual(valueToJson({ vectorValue: { values: [0.1, -0.2] } }), [0.1, -0.2]);
  assert.deepEqual(valueToJson({ vectorValue: {} }), []);
  assert.deepEqual(valueToJson({ futureValue: 1 }), { futureValue: 1 });
});

test("valueToCopyText copies raw bytes base64 and vector arrays instead of placeholders", () => {
  assert.equal(valueToCopyText({ nullValue: true }), null);
  assert.equal(valueToCopyText(undefined), null);
  assert.equal(valueToCopyText({ boolValue: true }), "true");
  assert.equal(valueToCopyText({ float64Value: 0.5 }), "0.5");
  assert.equal(valueToCopyText({ bytesValue: "aGVsbG8=" }), "aGVsbG8=");
  assert.equal(valueToCopyText({ vectorValue: { values: [0.1, 0.2] } }), "[0.1,0.2]");
  assert.equal(valueToCopyText({ jsonValue: '{"a":1}' }), '{"a":1}');
  assert.equal(valueToCopyText({ futureValue: 1 }), '{"futureValue":1}');
});
