import test from "node:test";
import assert from "node:assert/strict";
import {
  enterpriseSwitchReturnTo,
  identityShellFingerprint,
  isNavItemActive,
  resolveConsoleRoute,
  type ShellIdentitySnapshot,
} from "./console-nav";

test("resolveConsoleRoute maps list vs detail routes to activeNav and wide flag", () => {
  assert.deepEqual(resolveConsoleRoute("/"), { activeNav: "agent-gateway", wide: true });
  assert.deepEqual(resolveConsoleRoute("/", [], { canReadGateway: true }), {
    activeNav: "agent-gateway",
    wide: true,
  });
  assert.deepEqual(resolveConsoleRoute("/", [], { canReadGateway: false }), {
    activeNav: "agent-gateway",
    wide: false,
  });

  assert.deepEqual(resolveConsoleRoute("/memories"), { activeNav: "agents", wide: false });
  assert.deepEqual(resolveConsoleRoute("/memories/"), { activeNav: "agents", wide: false });
  assert.deepEqual(resolveConsoleRoute("/memories/ws-123"), { activeNav: "agents", wide: true });

  assert.deepEqual(resolveConsoleRoute("/subjects"), { activeNav: "subjects", wide: false });
  assert.deepEqual(resolveConsoleRoute("/subjects/sub-1"), { activeNav: "subjects", wide: true });

  assert.deepEqual(resolveConsoleRoute("/datasets"), { activeNav: "datasets", wide: false });
  assert.deepEqual(resolveConsoleRoute("/datasets/ds-1"), { activeNav: "datasets", wide: true });

  assert.deepEqual(resolveConsoleRoute("/approvals"), { activeNav: "approvals", wide: false });
  assert.deepEqual(resolveConsoleRoute("/approvals/ap-1"), { activeNav: "approvals", wide: false });

  assert.deepEqual(resolveConsoleRoute("/team"), { activeNav: "team", wide: false });
  assert.deepEqual(resolveConsoleRoute("/settings"), { activeNav: "settings", wide: false });
  assert.deepEqual(resolveConsoleRoute("/mcp"), { activeNav: "settings", wide: false });
  assert.deepEqual(resolveConsoleRoute("/mcp/setup"), { activeNav: "settings", wide: false });

  const exts = [
    { id: "billing", href: "/billing" },
    { id: "guardrails", href: "/guardrails" },
  ];
  assert.deepEqual(resolveConsoleRoute("/billing", exts), { activeNav: "billing", wide: false });
  assert.deepEqual(resolveConsoleRoute("/billing/invoices", exts), { activeNav: "billing", wide: false });
  assert.deepEqual(resolveConsoleRoute("/unknown", exts), { activeNav: "", wide: false });
});

test("isNavItemActive handles exact root, nested prefixes, trailing slashes, and extraPrefixes", () => {
  assert.equal(isNavItemActive("/", "/"), true);
  assert.equal(isNavItemActive("/memories", "/"), false);

  assert.equal(isNavItemActive("/memories", "/memories"), true);
  assert.equal(isNavItemActive("/memories/", "/memories"), true);
  assert.equal(isNavItemActive("/memories/abc", "/memories"), true);
  assert.equal(isNavItemActive("/memories-other", "/memories"), false);

  assert.equal(isNavItemActive("/settings", "/settings", ["/mcp"]), true);
  assert.equal(isNavItemActive("/mcp", "/settings", ["/mcp"]), true);
  assert.equal(isNavItemActive("/mcp/oauth", "/settings", ["/mcp"]), true);
  assert.equal(isNavItemActive("/mcps", "/settings", ["/mcp"]), false);
});

test("enterpriseSwitchReturnTo keeps section routes and maps detail routes to their parent list", () => {
  assert.equal(enterpriseSwitchReturnTo("/"), "/");
  assert.equal(enterpriseSwitchReturnTo("/team"), "/team");
  assert.equal(enterpriseSwitchReturnTo("/team/"), "/team");
  assert.equal(enterpriseSwitchReturnTo("/approvals"), "/approvals");
  assert.equal(enterpriseSwitchReturnTo("/approvals/ap-1"), "/approvals");
  assert.equal(enterpriseSwitchReturnTo("/memories"), "/memories");
  assert.equal(enterpriseSwitchReturnTo("/memories/ws-123"), "/memories");
  assert.equal(enterpriseSwitchReturnTo("/subjects"), "/subjects");
  assert.equal(enterpriseSwitchReturnTo("/subjects/sub-1"), "/subjects");
  assert.equal(enterpriseSwitchReturnTo("/datasets"), "/datasets");
  assert.equal(enterpriseSwitchReturnTo("/datasets/ds-1"), "/datasets");
  assert.equal(enterpriseSwitchReturnTo("/settings"), "/settings");
  assert.equal(enterpriseSwitchReturnTo("/mcp"), "/mcp");
  assert.equal(enterpriseSwitchReturnTo("/billing"), "/billing");
  assert.equal(enterpriseSwitchReturnTo("/guardrails/gr-1"), "/guardrails");
  assert.equal(enterpriseSwitchReturnTo("//evil.example"), "/");
});

test("identityShellFingerprint is order-insensitive and changes when permissions, enterprise names, or entitlement change", () => {
  const base: ShellIdentitySnapshot = {
    name: "Alice",
    email: "alice@example.com",
    memberships: [
      { enterpriseId: "ent-b", enterpriseName: "Beta", role: "ROLE_MEMBER", customRoleId: "" },
      { enterpriseId: "ent-a", enterpriseName: "Alpha", role: "ROLE_ADMIN", customRoleId: "" },
    ],
    permissions: ["datastore.datasets:read", "agents:read"],
    entitlement: {
      tier: "pro",
      trialEndsAt: "",
      trialActive: true,
      gatewayStopsAt: "",
    },
  };

  const reordered: ShellIdentitySnapshot = {
    ...base,
    memberships: [base.memberships[1], base.memberships[0]],
    permissions: ["agents:read", "datastore.datasets:read"],
  };
  assert.equal(
    identityShellFingerprint(base, "ent-a"),
    identityShellFingerprint(reordered, "ent-a"),
  );

  // Removing a permission changes the fingerprint.
  assert.notEqual(
    identityShellFingerprint(base, "ent-a"),
    identityShellFingerprint({ ...base, permissions: ["agents:read"] }, "ent-a"),
  );

  // Renaming an enterprise changes the fingerprint.
  assert.notEqual(
    identityShellFingerprint(base, "ent-a"),
    identityShellFingerprint(
      {
        ...base,
        memberships: [
          base.memberships[0],
          { ...base.memberships[1], enterpriseName: "Alpha Renamed" },
        ],
      },
      "ent-a",
    ),
  );

  // Changing entitlement (e.g. gatewayStopsAt or tier) changes the fingerprint.
  const withStop: ShellIdentitySnapshot = {
    ...base,
    entitlement: { ...base.entitlement, gatewayStopsAt: "2027-02-01T00:00:00Z" },
  };
  assert.notEqual(
    identityShellFingerprint(base, "ent-a"),
    identityShellFingerprint(withStop, "ent-a", Date.parse("2027-01-15T00:00:00Z")),
  );

  // Crossing gatewayStopsAt flips grace -> stopped and changes the fingerprint
  // even when the entitlement string itself is unchanged.
  assert.notEqual(
    identityShellFingerprint(withStop, "ent-a", Date.parse("2027-01-31T23:59:59Z")),
    identityShellFingerprint(withStop, "ent-a", Date.parse("2027-02-01T00:00:01Z")),
  );
});
