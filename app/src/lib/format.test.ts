import { test } from "node:test";
import assert from "node:assert/strict";
import { fmtDate } from "./format";

test("fmtDate shows minutes, or seconds when asked, in UTC", () => {
  assert.equal(fmtDate("2026-12-19T05:04:09Z"), "2026-12-19 05:04 UTC");
  assert.equal(fmtDate("2026-12-19T05:04:09Z", true), "2026-12-19 05:04:09 UTC");
  assert.equal(fmtDate(""), "-");
});
