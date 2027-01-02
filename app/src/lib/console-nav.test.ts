import test from "node:test";
import assert from "node:assert/strict";
import { isNavItemActive, resolveConsoleRoute } from "./console-nav";

test("resolveConsoleRoute maps list vs detail routes to activeNav and wide flag", () => {
  assert.deepEqual(resolveConsoleRoute("/"), { activeNav: "agent-gateway", wide: true });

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
