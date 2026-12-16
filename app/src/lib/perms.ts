// Permission-aware capability resolution for the console. The authoritative
// input is the caller's effective permission set for the active enterprise,
// resolved server-side and delivered on WhoAmI (Identity.permissions). This
// module turns that flat set into the specific capabilities the UI gates on, so
// controls are enabled by the exact permission the backend requires, not by
// inferring from the built-in role. Framework-neutral: computed in the server
// page, passed to client components as plain booleans.

// Catalog permission ids the console gates on. Mirrors the backend's
// method→permission registry (internal/authz/registry.go): each control here is
// enabled by the permission its RPC requires.
export const PERMISSIONS = {
  agentsRead: "agent.agents:read", // ListAgents / GetAgent
  agentsCreate: "agent.agents:create", // CreateAgent
  agentsDelete: "agent.agents:delete", // DeleteAgent
  memoryRead: "agent.memory:read", // QueryMemory / InspectMemory
  membersRead: "iam.members:read", // ListMembers
  membersInvite: "iam.members:invite", // InviteMember / ListInvitations / RevokeInvitation
  membersManage: "iam.members:manage", // ChangeMemberRole / RemoveMember (others)
  rolesRead: "iam.roles:read", // ListRoles / GetRole
  rolesManage: "iam.roles:manage", // CreateRole / UpdateRole / DeleteRole
  accessRead: "agent.access:read", // see a role's or key's agent selectors
  accessManage: "agent.access:manage", // set them (and grant the blanket "*")
  // The SUBJECT selector namespace, a third one alongside agent and dataset. It
  // governs reach over subject-kind memory scopes: the memory the platform holds
  // about one person. Note there is no separate permission for the subject scope
  // LIFECYCLE: creating, reading, listing and destroying a scope of either kind
  // carry the same agent.agents:* permissions, because what varies by kind is the
  // selector namespace that grants reach, not the permission that gates the verb.
  subjectAccessRead: "agent.subjects:read", // see a role's or key's subject selectors
  subjectAccessManage: "agent.subjects:manage", // set them (and grant the blanket "*")
  // The memory VOCABULARY: the entity classes and relation types formation
  // classifies against. A separate pair from agent.memory because authority over
  // what memory says and authority over how it is typed are delegated separately.
  // NOT settings.enterprise:* — that gated this surface until
  // fix-vocabulary-permissions moved it, and a permission named for enterprise
  // settings could not be audited for what it actually conferred.
  vocabularyRead: "agent.vocabulary:read", // GetMemoryVocabulary
  vocabularyManage: "agent.vocabulary:manage", // Declare / RemoveMemoryVocabulary
  enterpriseUpdate: "settings.enterprise:update", // UpdateEnterprise
  billingRead: "billing.plan:read", // GetBillingState
  datasetsRead: "datastore.datasets:read", // ListDatasets / GetDataset
  datasetsCreate: "datastore.datasets:create", // CreateDataset
  datasetsDelete: "datastore.datasets:delete", // DeleteDataset
  schemaRead: "datastore.schema:read", // GetSchema (the schema viewer)
  dataRead: "datastore.data:read", // QueryData (the data browser)
  datasetAccessRead: "datastore.access:read", // see a role's or key's dataset selectors
  datasetAccessManage: "datastore.access:manage", // set them (and grant the blanket "*")
  // apiKeysCreate is the authority to MINT a credential. It is listed here because
  // creating a dataset with a key attached needs it in addition to
  // datasets:create; the backend enforces both (see mintAPIKey), and a form that
  // offered the checkbox without it would only ever produce a denial.
  apiKeysCreate: "iam.apikeys:create", // CreateApiKey, and CreateDataset(create_api_key)
  // Human approvals. Note what is NOT here: there is no decide permission, because
  // authority to decide is capability-based (an emailed token, or being a listed
  // approver) and cannot be granted by a role. The console gates the LISTING and
  // the allowlist; it never gates the decision, which the backend authorizes
  // per-approval.
  approvalsRead: "approval.requests:read", // ListApprovals across the enterprise / GetApproval
  approvalsCancel: "approval.requests:cancel", // CancelApproval
  approversRead: "approval.approvers:read", // ListApprovers
  approversManage: "approval.approvers:manage", // AddApprover / RemoveApprover
  // Gateway governance (agentgateway ext_authz and OTLP telemetry).
  gatewayPoliciesRead: "gateway.policies:read", // GetGatewayStatus / ListGatewayPolicies
  gatewayPoliciesManage: "gateway.policies:manage", // Upsert / DeleteGatewayPolicy
  gatewayBudgetsRead: "gateway.budgets:read", // ListGatewayBudgets
  gatewayBudgetsManage: "gateway.budgets:manage", // Upsert / DeleteGatewayBudget
  gatewayEventsRead: "gateway.events:read", // ListGatewayEvents / GetGatewayUsage
} as const;

// Capabilities is what the caller may do in the active enterprise, one flag per
// gated console control.
export interface Capabilities {
  readAgents: boolean;
  createAgents: boolean;
  deleteAgents: boolean;
  readMemory: boolean;
  readMembers: boolean;
  inviteMembers: boolean;
  manageMembers: boolean;
  readRoles: boolean;
  manageRoles: boolean;
  // readAgentAccess / manageAgentAccess are the SELECTOR layer, orthogonal to the
  // permissions above: those say what kind of operation the caller may perform,
  // these govern seeing and setting WHICH agents a role or key may reach.
  readAgentAccess: boolean;
  manageAgentAccess: boolean;
  // The SUBJECT selector layer, the same orthogonal axis one namespace over. Kept
  // as its own pair rather than folded into the agent one because the backend
  // contains each namespace separately: blanket agent reach grants nothing over a
  // subject scope and cannot fund a subject grant. Nothing holds subject reach until
  // someone grants it, and no migration granted any, so an empty subject reach is the
  // expected state rather than a misconfiguration.
  readSubjectAccess: boolean;
  manageSubjectAccess: boolean;
  updateEnterprise: boolean;
  // readBilling gates the /billing page and its nav entry. Commercial state
  // (tier, owning source, and every bound subscription) is the one read an
  // enterprise may want to withhold from a custom role while leaving the data
  // plane open.
  readBilling: boolean;
  // The approval capabilities. readApprovals widens the approvals page from "what
  // is waiting on ME" (which needs no permission — it returns only what was
  // addressed to the caller) to the enterprise's requests at large.
  readApprovals: boolean;
  cancelApprovals: boolean;
  readApprovers: boolean;
  manageApprovers: boolean;
  // The datastore capabilities. readDatasets gates the /datasets page and its nav
  // entry; note it does NOT imply reaching any dataset; dataset access is
  // default-deny and granted per dataset by a selector, so a caller can hold
  // datasets:read and still see an empty list. That is the common case for a new
  // member, which is why the empty state is a designed view rather than a
  // fallback.
  readDatasets: boolean;
  createDatasets: boolean;
  deleteDatasets: boolean;
  // readDatasetSchema / readDatasetData gate the two views NESTED under a dataset.
  // They are separate flags rather than folded into readDatasets because the
  // backend gates each RPC on its own permission, and a custom role may hold
  // datasets:read (see the list) while holding neither of these. The detail page then
  // shows the dataset and says which permission each missing view needs, rather than
  // rendering a section that would 403.
  readDatasetSchema: boolean;
  readDatasetData: boolean;
  // The dataset SELECTOR layer, the same orthogonal axis as readAgentAccess /
  // manageAgentAccess but in the dataset namespace. Containment is enforced per
  // namespace by the backend, so agent reach never funds dataset reach: these are
  // deliberately separate flags rather than one "manage access".
  readDatasetAccess: boolean;
  manageDatasetAccess: boolean;
  // mintApiKeys is iam.apikeys:create. Management-class, so it is admin-only under
  // both resolution paths and is never carried by an API key at all.
  mintApiKeys: boolean;
  // The memory vocabulary. readVocabulary gates the FETCH and not only the render:
  // a section rendered for a caller who will 403 is the failure mode
  // readDatasetSchema / readDatasetData were split out to avoid, and the same
  // applies here.
  //
  // manageVocabulary is management-class, so it is admin-only under both paths and
  // never carried by a key. Where a caller has the read and not the manage, the
  // vocabulary is shown without an editing affordance rather than hidden.
  readVocabulary: boolean;
  manageVocabulary: boolean;
  // Gateway governance capabilities (LLM proxy page).
  readGatewayPolicies: boolean;
  manageGatewayPolicies: boolean;
  readGatewayBudgets: boolean;
  manageGatewayBudgets: boolean;
  readGatewayEvents: boolean;
}

// capabilitiesFor resolves capabilities from the caller's effective permissions,
// falling back to the built-in role when the permission set is unavailable.
//
// The fallback matters for a clean migration: until the backend ships the
// WhoAmI.permissions field (and for a deployment where auth/RBAC isn't
// configured), `permissions` arrives empty, and we then reproduce the prior
// role-based behavior exactly (root/admin get every admin capability, everyone
// else none) so nothing regresses. Once permissions are present, they are
// authoritative and a custom-role holder is gated by exactly what they hold.
export function capabilitiesFor(permissions: string[], role: string): Capabilities {
  if (permissions.length > 0) {
    const has = (p: string) => permissions.includes(p);
    return {
      readAgents: has(PERMISSIONS.agentsRead),
      createAgents: has(PERMISSIONS.agentsCreate),
      deleteAgents: has(PERMISSIONS.agentsDelete),
      readMemory: has(PERMISSIONS.memoryRead),
      readMembers: has(PERMISSIONS.membersRead),
      inviteMembers: has(PERMISSIONS.membersInvite),
      manageMembers: has(PERMISSIONS.membersManage),
      readRoles: has(PERMISSIONS.rolesRead),
      manageRoles: has(PERMISSIONS.rolesManage),
      readAgentAccess: has(PERMISSIONS.accessRead),
      manageAgentAccess: has(PERMISSIONS.accessManage),
      readSubjectAccess: has(PERMISSIONS.subjectAccessRead),
      manageSubjectAccess: has(PERMISSIONS.subjectAccessManage),
      updateEnterprise: has(PERMISSIONS.enterpriseUpdate),
      readBilling: has(PERMISSIONS.billingRead),
      readDatasets: has(PERMISSIONS.datasetsRead),
      createDatasets: has(PERMISSIONS.datasetsCreate),
      deleteDatasets: has(PERMISSIONS.datasetsDelete),
      readDatasetSchema: has(PERMISSIONS.schemaRead),
      readDatasetData: has(PERMISSIONS.dataRead),
      readDatasetAccess: has(PERMISSIONS.datasetAccessRead),
      manageDatasetAccess: has(PERMISSIONS.datasetAccessManage),
      mintApiKeys: has(PERMISSIONS.apiKeysCreate),
      readVocabulary: has(PERMISSIONS.vocabularyRead),
      manageVocabulary: has(PERMISSIONS.vocabularyManage),
      readApprovals: has(PERMISSIONS.approvalsRead),
      cancelApprovals: has(PERMISSIONS.approvalsCancel),
      readApprovers: has(PERMISSIONS.approversRead),
      manageApprovers: has(PERMISSIONS.approversManage),
      readGatewayPolicies: has(PERMISSIONS.gatewayPoliciesRead),
      manageGatewayPolicies: has(PERMISSIONS.gatewayPoliciesManage),
      readGatewayBudgets: has(PERMISSIONS.gatewayBudgetsRead),
      manageGatewayBudgets: has(PERMISSIONS.gatewayBudgetsManage),
      readGatewayEvents: has(PERMISSIONS.gatewayEventsRead),
    };
  }
  const admin = role === "ROLE_ROOT" || role === "ROLE_ADMIN";
  return {
    // Every built-in role (root/admin/member) can read, create, and delete
    // agents, so the role-based fallback grants all three to all authenticated
    // callers, preserving the prior behavior where the agent list was always
    // fetched and the create/delete controls always shown.
    readAgents: true,
    createAgents: true,
    deleteAgents: true,
    // Every built-in role (root/admin/member) holds agent.memory:read (see
    // internal/authz roles), so the role-based fallback grants memory
    // inspection to all authenticated callers.
    readMemory: true,
    // Every built-in role (root/admin/member) can read members, so the
    // role-based fallback grants it to all authenticated callers, preserving
    // the prior behavior where members were always fetched.
    readMembers: true,
    inviteMembers: admin,
    manageMembers: admin,
    readRoles: admin,
    manageRoles: admin,
    // Both agent.access permissions are held by root/admin only; they are in the
    // full catalog every admin holds, and member's explicit bundle excludes them.
    readAgentAccess: admin,
    manageAgentAccess: admin,
    // Both agent.subjects permissions likewise: in the admin catalog, out of
    // member's bundle. Worth being exact about what these gate: seeing and setting a
    // principal's subject reach, NOT reaching a subject scope. A root/admin caller
    // reaches every subject scope through their blanket selector, not through these.
    readSubjectAccess: admin,
    manageSubjectAccess: admin,
    updateEnterprise: admin,
    // Deliberately NOT admin-gated: billing.plan:read is in every built-in
    // bundle, member included, because reading the plan predates the permission.
    // A console talking to a backend that does not yet send `permissions` must
    // keep showing /billing to ordinary members, exactly as it did before.
    readBilling: true,
    // The datastore trio is in member's explicit bundle (see authz roles.go), so
    // the role fallback grants it to every authenticated caller, mirroring the
    // agents treatment above. Note this grants the ability to CALL the RPCs, not
    // reach into any dataset: the selector layer stays default-deny regardless of
    // which resolution path ran, so the fallback cannot over-expose data.
    readDatasets: true,
    createDatasets: true,
    deleteDatasets: true,
    // datastore.schema:read and datastore.data:read are both in member's explicit
    // bundle (authz roles.go memberPermissions), so the fallback grants them like
    // the trio above. datastore.schema:MANAGE is deliberately not in that bundle
    // and the console never needs it: both nested views are read-only.
    readDatasetSchema: true,
    readDatasetData: true,
    // Both datastore.access permissions are held by root/admin only; they are in
    // the full catalog every admin holds, and member's explicit bundle excludes
    // them, exactly as for agent.access.
    readDatasetAccess: admin,
    manageDatasetAccess: admin,
    // Management-class, and excluded from the member bundle: minting a credential
    // is an admin act.
    mintApiKeys: admin,
    // NO APPROVAL PERMISSION IS IN THE MEMBER BUNDLE (asserted backend-side by
    // TestNoApprovalPermissionIsInTheMemberBundle), so the role-based fallback
    // must not grant any of these to a plain member either — a console that
    // offered the control would only ever produce a denial. Admin-only, matching
    // root/admin holding the whole catalog.
    readApprovals: admin,
    cancelApprovals: admin,
    readApprovers: admin,
    manageApprovers: admin,
    // NEITHER vocabulary permission is in the member bundle (asserted backend-side
    // by TestVocabularyPermissionsAreNotInTheMemberBundle), so the fallback grants
    // both to admins only. The READ is data-plane and therefore grantable to a
    // custom role or a scoped key, exactly like agent.access:read, but a plain
    // member has never held it: before fix-vocabulary-permissions the surface was
    // gated on settings.enterprise:read, which is not in the bundle either. So
    // admin-only here preserves what a member could see, which was nothing.
    readVocabulary: admin,
    manageVocabulary: admin,
    readGatewayPolicies: admin,
    manageGatewayPolicies: admin,
    readGatewayBudgets: admin,
    manageGatewayBudgets: admin,
    readGatewayEvents: admin,
  };
}
