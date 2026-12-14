// Permission-gating tests. Run with `npm test` (node's own test runner, which
// executes TypeScript directly, so there is no build step and no test framework to
// keep in sync with the app's).
//
// These cover the console's authorization SEAM: capabilitiesFor is the one place a
// permission set becomes a set of UI decisions, and every gated control reads its
// flag from here. Testing it is what makes "the console never offers an action the
// platform will refuse" a checkable claim rather than an intention.
//
// Imports are relative, not "@/lib/...": the alias is a bundler feature and node
// resolves paths.

import test from "node:test";
import assert from "node:assert/strict";
import { PERMISSIONS, capabilitiesFor } from "./perms";
import { datasetReach, emptyDatasetKind } from "./datastore";

// The built-in member bundle, as authz/roles.go memberPermissions defines it. A
// member holds the datastore data plane and no management-class permission.
const MEMBER = [
  "agent.agents:create",
  "agent.agents:read",
  "agent.agents:delete",
  "agent.memory:read",
  "agent.memory:write",
  PERMISSIONS.datasetsCreate,
  PERMISSIONS.datasetsRead,
  PERMISSIONS.datasetsDelete,
  PERMISSIONS.schemaRead,
  PERMISSIONS.dataRead,
  "iam.members:read",
  "iam.apikeys:read",
  "billing.plan:read",
];

test("a member is not offered any action needing a permission they lack", () => {
  const caps = capabilitiesFor(MEMBER, "ROLE_MEMBER");

  // Held: the whole datastore data plane, which is what makes the dataset views
  // visible to an ordinary member at all.
  assert.equal(caps.readDatasets, true);
  assert.equal(caps.createDatasets, true);
  assert.equal(caps.deleteDatasets, true);
  assert.equal(caps.readDatasetSchema, true);
  assert.equal(caps.readDatasetData, true);

  // Not held, and each gates a control the platform would refuse:
  //   mintApiKeys                             the create-with-key checkbox
  //   manageDatasetAccess / readDatasetAccess granting and seeing dataset reach
  assert.equal(caps.mintApiKeys, false);
  assert.equal(caps.manageDatasetAccess, false);
  assert.equal(caps.readDatasetAccess, false);
});

test("a custom role holding only datasets:read gets the list and neither nested view", () => {
  // The case the detail page's per-section gating exists for: a caller who can see
  // that a dataset exists but not read its schema or its rows.
  const caps = capabilitiesFor([PERMISSIONS.datasetsRead], "ROLE_UNSPECIFIED");
  assert.equal(caps.readDatasets, true);
  assert.equal(caps.readDatasetSchema, false);
  assert.equal(caps.readDatasetData, false);
  assert.equal(caps.createDatasets, false);
  assert.equal(caps.deleteDatasets, false);
});

test("a custom role without datasets:read loses the nav entry as well as the page", () => {
  const caps = capabilitiesFor(["agent.agents:read"], "ROLE_UNSPECIFIED");
  assert.equal(caps.readDatasets, false);
  // AppShell hides the Datasets link on exactly this flag, so the menu never offers
  // a link that lands on a denial.
  assert.equal(caps.readDatasetSchema, false);
  assert.equal(caps.readDatasetData, false);
});

test("the permission set is authoritative over the built-in role name", () => {
  // A custom role is delivered with role=ROLE_UNSPECIFIED, and an admin-shaped role
  // name must not grant anything the permission set omits.
  const caps = capabilitiesFor([PERMISSIONS.datasetsRead], "ROLE_ADMIN");
  assert.equal(caps.mintApiKeys, false);
  assert.equal(caps.manageDatasetAccess, false);
});

test("the role fallback reproduces the built-in bundles when permissions are absent", () => {
  // Reached when talking to a backend that does not send WhoAmI.permissions. The
  // member fallback must not over-grant: the two management-class flags stay off.
  const member = capabilitiesFor([], "ROLE_MEMBER");
  assert.equal(member.readDatasets, true);
  assert.equal(member.readDatasetSchema, true);
  assert.equal(member.readDatasetData, true);
  assert.equal(member.mintApiKeys, false);
  assert.equal(member.manageDatasetAccess, false);

  const admin = capabilitiesFor([], "ROLE_ADMIN");
  assert.equal(admin.mintApiKeys, true);
  assert.equal(admin.manageDatasetAccess, true);
});

test("adding the datastore flags changes no identity or billing capability", () => {
  // The rollout guard. These views existed before the datastore ones and must behave
  // identically after them, on BOTH resolution paths. A regression here would show up
  // as a member losing the Billing link or an admin losing role management, neither of
  // which any datastore change has a reason to touch.
  const member = capabilitiesFor(MEMBER, "ROLE_MEMBER");
  assert.equal(member.readBilling, true); // billing.plan:read is in the member bundle
  assert.equal(member.readMembers, true);
  assert.equal(member.readAgents, true);
  assert.equal(member.readMemory, true);
  assert.equal(member.readRoles, false);
  assert.equal(member.manageMembers, false);
  assert.equal(member.updateEnterprise, false);

  const fallbackMember = capabilitiesFor([], "ROLE_MEMBER");
  // Deliberately true on the fallback path: reading the plan predates the permission,
  // so a console talking to a backend that sends no permission set must keep showing
  // /billing to ordinary members exactly as it always did.
  assert.equal(fallbackMember.readBilling, true);
  assert.equal(fallbackMember.readMembers, true);
  assert.equal(fallbackMember.inviteMembers, false);

  const fallbackAdmin = capabilitiesFor([], "ROLE_ADMIN");
  assert.equal(fallbackAdmin.readBilling, true);
  assert.equal(fallbackAdmin.manageRoles, true);
  assert.equal(fallbackAdmin.updateEnterprise, true);
});

test("a plain member with no selector gets the no-reach empty state", () => {
  // The default for every new member: the built-in member role's dataset selector
  // set is empty (authz/roles.go ExpandSelectors), so the listing comes back empty
  // and says nothing about whether the enterprise holds datasets.
  const reach = datasetReach({ role: "ROLE_MEMBER", customRoleId: "" });
  assert.equal(reach, "none");
  assert.equal(emptyDatasetKind(reach), "no-reach");

  // And the member still holds every datastore permission, so the page renders its
  // sections rather than a permission notice: the empty state is the whole view.
  const caps = capabilitiesFor(MEMBER, "ROLE_MEMBER");
  assert.equal(caps.readDatasets, true);
});

test("root and admin reach every dataset, so an empty list means none exist", () => {
  for (const role of ["ROLE_ROOT", "ROLE_ADMIN"]) {
    const reach = datasetReach({ role, customRoleId: "" });
    assert.equal(reach, "all", role);
    assert.equal(emptyDatasetKind(reach), "none-exist", role);
  }
});

test("a custom role's reach is unknown, and the empty state says both are possible", () => {
  // Selectors are stored per enterprise and readable only with
  // datastore.access:read, which a custom-role holder typically lacks. Guessing
  // either way would tell them something false.
  const reach = datasetReach({ role: "ROLE_UNSPECIFIED", customRoleId: "role-123" });
  assert.equal(reach, "unknown");
  assert.equal(emptyDatasetKind(reach), "either");
});

test("an unrecognised role never claims certainty about reach", () => {
  assert.equal(datasetReach({ role: "ROLE_FUTURE", customRoleId: "" }), "unknown");
});
