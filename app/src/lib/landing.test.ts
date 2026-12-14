// Tests for the post-sign-in landing rule.
//
// The seams worth testing are the ones that strand a user in the wrong
// enterprise without any error to show for it: a stale preference (you left the
// enterprise you remembered) silently attempting a switch the backend rejects, a
// preference leaking across accounts on a shared browser, and prompting in the
// middle of a handle-carrying flow that switches enterprise itself.
//
// Imports are relative, not "@/lib/...": the alias is a bundler feature and node
// resolves paths.

import test from "node:test";
import assert from "node:assert/strict";
import {
  formatEnterprisePref,
  loginLanding,
  parseEnterprisePref,
  promptSuppressed,
} from "./landing";

const ONE = [{ enterpriseId: "ent-own" }];
const TWO = [{ enterpriseId: "ent-own" }, { enterpriseId: "ent-work" }];

test("a single-enterprise user is never prompted", () => {
  assert.deepEqual(
    loginLanding({ memberships: ONE, activeEnterpriseId: "ent-own", preferred: "" }),
    { kind: "land" },
  );
  // Not even with a leftover preference from when they had two.
  assert.deepEqual(
    loginLanding({ memberships: ONE, activeEnterpriseId: "ent-own", preferred: "ent-work" }),
    { kind: "land" },
  );
});

test("a multi-enterprise user with no preference is prompted", () => {
  assert.deepEqual(
    loginLanding({ memberships: TWO, activeEnterpriseId: "ent-own", preferred: "" }),
    { kind: "prompt" },
  );
});

test("a remembered enterprise switches silently, and asks for nothing when already active", () => {
  assert.deepEqual(
    loginLanding({ memberships: TWO, activeEnterpriseId: "ent-own", preferred: "ent-work" }),
    { kind: "switch", enterpriseId: "ent-work" },
  );
  assert.deepEqual(
    loginLanding({ memberships: TWO, activeEnterpriseId: "ent-work", preferred: "ent-work" }),
    { kind: "land" },
  );
});

test("a preference that is no longer a membership prompts instead of switching", () => {
  // Left the enterprise (or was removed) since the preference was recorded: a
  // switch would be rejected by the backend, so ask again.
  assert.deepEqual(
    loginLanding({ memberships: TWO, activeEnterpriseId: "ent-own", preferred: "ent-gone" }),
    { kind: "prompt" },
  );
});

test("the preference cookie round-trips, including ids needing escapes", () => {
  const raw = formatEnterprisePref("user:1", "ent/work 2");
  assert.equal(parseEnterprisePref(raw, "user:1"), "ent/work 2");
});

test("the preference is ignored for a different user, or when malformed", () => {
  const raw = formatEnterprisePref("user-a", "ent-work");
  assert.equal(parseEnterprisePref(raw, "user-b"), "");
  assert.equal(parseEnterprisePref("no-separator", "user-a"), "");
  assert.equal(parseEnterprisePref("%zz:ent-work", "user-a"), "");
  assert.equal(parseEnterprisePref("", "user-a"), "");
  assert.equal(parseEnterprisePref(raw, ""), "");
  assert.equal(parseEnterprisePref(undefined, "user-a"), "");
});

test("formatting refuses a half-empty preference", () => {
  assert.equal(formatEnterprisePref("", "ent-work"), "");
  assert.equal(formatEnterprisePref("user-a", ""), "");
});

test("handle-carrying flows suppress the prompt, look-alike paths do not", () => {
  assert.equal(promptSuppressed("/invite"), true);
  assert.equal(promptSuppressed("/invite?token=abc"), true);
  assert.equal(promptSuppressed("/billing/aws/complete?handle=xyz"), true);
  assert.equal(promptSuppressed("/invitees"), false);
  assert.equal(promptSuppressed("/billing"), false);
  assert.equal(promptSuppressed("/datasets"), false);
  assert.equal(promptSuppressed(""), false);
});
