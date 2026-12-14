// Tests for bundle grants in the console (add-ripple-bundle-grant).

import test from "node:test";
import assert from "node:assert/strict";
import { grantLabel, grantLastDay, normalizeGrants, rippleManagedAgents } from "./grants";

test("the last day is the day before the exclusive end", () => {
  assert.equal(grantLastDay("2027-12-01T00:00:00Z"), "2027-11-30");
  assert.equal(grantLastDay("not a time"), "");
});

test("grants read from either wire form, and absent means none", () => {
  assert.deepEqual(normalizeGrants(undefined), []);
  assert.deepEqual(normalizeGrants([{ grant: "managed-agents", source: "ripple", ends_at: "2027-12-01T00:00:00Z" }]), [
    { grant: "managed-agents", source: "ripple", endsAt: "2027-12-01T00:00:00Z" },
  ]);
  assert.deepEqual(normalizeGrants([{ source: "ripple" }]), []);
});

test("the Ripple managed agents grant is found and labelled", () => {
  const gs = normalizeGrants([
    { grant: "other", source: "ripple", endsAt: "2027-12-01T00:00:00Z" },
    { grant: "managed-agents", source: "ripple", endsAt: "2027-12-01T00:00:00Z" },
  ]);
  const g = rippleManagedAgents(gs);
  assert.ok(g);
  assert.equal(grantLabel(g), "Managed agents, included with your Ripple contract until 2027-11-30");
  assert.equal(rippleManagedAgents([]), undefined);
});
