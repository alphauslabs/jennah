// sortMapKeys: map keys come out in the gateway's (sorted) order. Run with
// `npm test`.
//
// Built from the SDK's own generated descriptors, so the test walks the same
// message shapes the console receives.

import test from "node:test";
import assert from "node:assert/strict";
import { QueryDataResponseSchema } from "jennah-sdk-ts/gen/jennah/datastore/v1/data_pb";
import { GetApprovalResponseSchema } from "jennah-sdk-ts/gen/jennah/approval/v1/approval_pb";
import { enumName, sortMapKeys } from "./wirejson";

test("row columns, a map field inside a repeated message, come out sorted", () => {
  const json = {
    relational: {
      rows: [
        { columns: { seq: { int64Value: "1" }, body: { stringValue: "a" }, note_id: { stringValue: "n1" } } },
        { columns: { note_id: { stringValue: "n2" }, seq: { int64Value: "2" }, body: { stringValue: "b" } } },
      ],
    },
    readTimestamp: "2026-09-29T00:00:00Z",
  };
  const out = sortMapKeys(QueryDataResponseSchema, json) as typeof json;
  for (const row of out.relational.rows) assert.deepEqual(Object.keys(row.columns), ["body", "note_id", "seq"]);
  // Message fields are left where toJson put them.
  assert.deepEqual(Object.keys(out), ["relational", "readTimestamp"]);
});

test("a Struct is sorted all the way down, lists keep their order", () => {
  const json = {
    approval: { payload: { zeta: 1, alpha: { y: 2, b: 1 }, list: [{ k2: 1, k1: 2 }, 3] }, title: "t" },
  };
  const out = sortMapKeys(GetApprovalResponseSchema, json) as {
    approval: { payload: { alpha: Record<string, number>; list: [Record<string, number>, number] } };
  };
  assert.deepEqual(Object.keys(out.approval.payload), ["alpha", "list", "zeta"]);
  assert.deepEqual(Object.keys(out.approval.payload.alpha), ["b", "y"]);
  assert.deepEqual(Object.keys(out.approval.payload.list[0]), ["k1", "k2"]);
  assert.equal(out.approval.payload.list[1], 3);
});

test("enumName keeps names and turns an unknown numeric enum into the fallback", () => {
  assert.equal(enumName("PROVIDER_RIPPLE", "PROVIDER_UNSPECIFIED"), "PROVIDER_RIPPLE");
  // What an SDK older than the enum value renders (the settings-page crash).
  assert.equal(enumName(3, "PROVIDER_UNSPECIFIED"), "PROVIDER_UNSPECIFIED");
  assert.equal(enumName("", "PROVIDER_UNSPECIFIED"), "PROVIDER_UNSPECIFIED");
  assert.equal(enumName(undefined, "X"), "X");
  assert.equal(enumName(null, "X"), "X");
});
