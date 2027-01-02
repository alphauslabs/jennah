"use client";

import { useEffect, useState } from "react";
import { useSearchParams } from "next/navigation";
import { Tabs } from "@base-ui/react/tabs";
import type {
  Member,
  Invitation,
  Role,
  RoleAssignment,
  CustomRole,
  Permission,
  EnterpriseDomain,
  ApproverAllowlistEntry,
} from "@/lib/backend";
import type { Capabilities } from "@/lib/perms";
import { roleLabel } from "@/lib/format";
import { searchEscapeAction } from "@/lib/shortcuts";
import LocalTime from "@/components/LocalTime";
import ConfirmDialog from "@/components/ConfirmDialog";
import DeleteIconButton from "@/components/DeleteIconButton";
import Select, { type SelectOptionGroup } from "@/components/Select";
import Tooltip from "@/components/Tooltip";
import FormDialog from "@/components/FormDialog";
import Roles from "@/components/Roles";
import EnterpriseDomains from "@/components/EnterpriseDomains";
import ApproverAllowlist from "@/components/ApproverAllowlist";
import SecretDialog from "@/components/SecretDialog";
import { showToast } from "@/lib/toast";

// Team manages the enterprise's members, invitations, and (for a root/admin
// caller) custom roles, entirely through the BFF's own /api/members,
// /api/invitations and /api/roles routes (the browser never touches the jennah
// backend directly). It owns the custom-role list so the member role dropdown
// and the roles editor stay in sync: a role created in the editor below is
// immediately assignable in the members table above.
export type TeamTab = "members" | "roles" | "domains" | "approvers";

function normalizeTeamTab(raw: string | null | undefined, available: readonly TeamTab[]): TeamTab {
  return raw && available.includes(raw as TeamTab) ? (raw as TeamTab) : "members";
}

export default function Team({
  initialMembers,
  initialInvitations,
  initialRoles,
  permissions,
  membersError,
  invitesError,
  rolesError,
  caps,
  selfUserId,
  initialDomains = [],
  domainsError = false,
  planIncludesDomains = false,
  billingHref,
  initialApprovers = [],
}: {
  initialMembers: Member[];
  initialInvitations: Invitation[];
  initialRoles: CustomRole[];
  permissions: Permission[];
  membersError: boolean;
  invitesError: boolean;
  rolesError: boolean;
  caps: Capabilities;
  selfUserId: string;
  initialDomains?: EnterpriseDomain[];
  domainsError?: boolean;
  planIncludesDomains?: boolean;
  billingHref?: string;
  initialApprovers?: ApproverAllowlistEntry[];
}) {
  const showDomains = caps.manageMembers;
  const showApprovers = caps.readApprovers;
  const availableTabs: TeamTab[] = [
    "members",
    ...(caps.readRoles ? (["roles"] as const) : []),
    ...(showDomains ? (["domains"] as const) : []),
    ...(showApprovers ? (["approvers"] as const) : []),
  ];
  const searchParams = useSearchParams();
  const urlTab = normalizeTeamTab(searchParams.get("tab"), availableTabs);
  const [tab, setTab] = useState<TeamTab>(urlTab);

  useEffect(() => {
    setTab(urlTab);
  }, [urlTab]);

  const [members, setMembers] = useState<Member[]>(initialMembers);
  const [invites, setInvites] = useState<Invitation[]>(initialInvitations);
  const [roles, setRoles] = useState<CustomRole[]>(initialRoles);
  const [domainCount, setDomainCount] = useState<number>(initialDomains.length);
  const [approverCount, setApproverCount] = useState<number>(initialApprovers.length);
  const [email, setEmail] = useState("");
  const [inviteRole, setInviteRole] = useState<Role>("ROLE_MEMBER");
  const [inviteOpen, setInviteOpen] = useState(false);
  const [inviteError, setInviteError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [newToken, setNewToken] = useState<string | null>(null);
  const [memberFilter, setMemberFilter] = useState("");

  const memberNeedle = memberFilter.trim().toLowerCase();
  const shownMembers = memberNeedle
    ? members.filter((m) => {
        const label = memberRoleLabel(m, roles).toLowerCase();
        return (
          (m.email || "").toLowerCase().includes(memberNeedle) ||
          label.includes(memberNeedle)
        );
      })
    : members;

  function selectTab(next: TeamTab) {
    setTab(next);
    if (typeof window !== "undefined") {
      const url = new URL(window.location.href);
      if (next === "members") url.searchParams.delete("tab");
      else url.searchParams.set("tab", next);
      window.history.replaceState(null, "", url.pathname + url.search + url.hash);
    }
  }

  function openInvite() {
    setEmail("");
    setInviteRole("ROLE_MEMBER");
    setInviteError(null);
    setError(null);
    setInviteOpen(true);
  }

  function closeInvite() {
    setInviteError(null);
    setInviteOpen(false);
  }

  async function invite(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    setInviteError(null);
    setBusy(true);
    try {
      const res = await fetch("/api/invitations", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ email: email.trim(), role: inviteRole }),
      });
      if (res.status === 409) throw new Error("That person is already a member or already invited.");
      if (!res.ok) throw new Error(`invite failed (${res.status})`);
      const j = (await res.json()) as { token: string; invitation: Invitation };
      setInvites((prev) => [j.invitation, ...prev]);
      setInviteOpen(false);
      setNewToken(j.token);
      setEmail("");
      setInviteRole("ROLE_MEMBER");
    } catch (err) {
      setInviteError(err instanceof Error ? err.message : "Could not create the invitation.");
    } finally {
      setBusy(false);
    }
  }

  const [confirmAction, setConfirmAction] = useState<{
    title: string;
    message: string;
    confirmLabel: string;
    run: () => void;
  } | null>(null);

  async function executeRevokeInvite(invitationId: string) {
    if (busy) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/invitations/${encodeURIComponent(invitationId)}/revoke`, {
        method: "POST",
      });
      if (!res.ok) throw new Error(`revoke failed (${res.status})`);
      setInvites((prev) => prev.filter((i) => i.invitationId !== invitationId));
      showToast("Invitation revoked");
    } catch {
      setError("Could not revoke the invitation. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  function revokeInvite(invitationId: string) {
    if (busy) return;
    setConfirmAction({
      title: "Revoke invitation?",
      message: "Revoke this invitation? Its link will stop working immediately.",
      confirmLabel: "Revoke invitation",
      run: () => void executeRevokeInvite(invitationId),
    });
  }

  // changeRole assigns either a built-in role or a custom one. The <select>
  // encodes its choice as "b:<ROLE_ENUM>" or "c:<roleId>" so the two spaces
  // don't collide; we decode it here into the RoleAssignment the BFF expects.
  async function changeRole(userId: string, encoded: string) {
    if (busy) return;
    const assignment: RoleAssignment = encoded.startsWith("c:")
      ? { customRoleId: encoded.slice(2) }
      : { role: encoded.slice(2) as Role };
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/members/${encodeURIComponent(userId)}/role`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(assignment),
      });
      if (res.status === 403) {
        throw new Error("You can only assign roles whose permissions you hold yourself.");
      }
      if (!res.ok) throw new Error(`role change failed (${res.status})`);
      setMembers((prev) =>
        prev.map((m) =>
          m.userId === userId
            ? "customRoleId" in assignment
              ? { ...m, role: "ROLE_UNSPECIFIED", customRoleId: assignment.customRoleId }
              : { ...m, role: assignment.role, customRoleId: "" }
            : m,
        ),
      );
      showToast("Member role updated");
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not change the role. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  // Only the current owner may transfer ownership; not an admin, whose
  // permissions are otherwise identical. Derived from the members list rather than
  // `caps`, because no permission expresses ownership: it is an identity, and the
  // backend re-checks it against live state regardless of what this UI shows.
  const selfIsRoot = members.some((m) => m.userId === selfUserId && m.role === "ROLE_ROOT");

  async function executeTransferOwnership(userId: string, label: string) {
    if (busy) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/members/${encodeURIComponent(userId)}/root`, { method: "POST" });
      // Each refusal gets its own sentence: a bare status code sent us looking for
      // a permissions bug when the real answer was "that row is stale".
      switch (res.status) {
        case 403:
          throw new Error(
            "Only the current owner can transfer ownership. If the owner changed while this page was open, reload and try again.",
          );
        case 404:
          throw new Error(
            `${label} is no longer a member of this enterprise, so ownership cannot be transferred to them. ` +
              `Reload the page to see the current members.`,
          );
        case 400:
          throw new Error(`${label} is already the owner of this enterprise.`);
      }
      if (!res.ok) throw new Error(`Could not transfer ownership (${res.status}).`);
      // Move the badge locally: target becomes owner, the caller becomes admin.
      setMembers((prev) =>
        prev.map((m) => {
          if (m.userId === userId) return { ...m, role: "ROLE_ROOT", customRoleId: "" };
          if (m.userId === selfUserId) return { ...m, role: "ROLE_ADMIN", customRoleId: "" };
          return m;
        }),
      );
      showToast(`Ownership transferred to ${label}`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not transfer ownership. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  function transferOwnership(userId: string, label: string) {
    if (busy) return;
    setConfirmAction({
      title: `Transfer ownership to ${label}?`,
      message:
        `Make ${label} the owner of this enterprise?\n\n` +
        `You will become an admin. Only the owner can transfer ownership, so ` +
        `${label} would have to hand it back.`,
      confirmLabel: "Transfer ownership",
      run: () => void executeTransferOwnership(userId, label),
    });
  }

  async function executeRemove(userId: string) {
    if (busy) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/members/${encodeURIComponent(userId)}`, { method: "DELETE" });
      if (!res.ok) throw new Error(`remove failed (${res.status})`);
      setMembers((prev) => prev.filter((m) => m.userId !== userId));
      showToast("Member removed");
    } catch {
      setError("Could not remove the member. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  function remove(userId: string, label: string) {
    if (busy) return;
    setConfirmAction({
      title: `Remove ${label}?`,
      message: `Remove ${label} from this enterprise? They will lose access immediately.`,
      confirmLabel: "Remove member",
      run: () => void executeRemove(userId),
    });
  }

  return (
    <div>
      {confirmAction && (
        <ConfirmDialog
          title={confirmAction.title}
          message={confirmAction.message}
          confirmLabel={confirmAction.confirmLabel}
          busy={busy}
          onCancel={() => setConfirmAction(null)}
          onConfirm={() => {
            const action = confirmAction;
            setConfirmAction(null);
            action.run();
          }}
        />
      )}
      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 16 }}>
          {error}
        </div>
      )}

      <Tabs.Root value={tab} onValueChange={(next) => selectTab(next as TeamTab)}>
        {availableTabs.length > 1 && (
          <div className="page-tabs-bar">
            <Tabs.List className="page-tabs" aria-label="Team sections">
              <Tabs.Tab value="members" className="page-tab">
                Members
                <span className="page-tab-count">{members.length}</span>
              </Tabs.Tab>
              {caps.readRoles && (
                <Tabs.Tab value="roles" className="page-tab">
                  Roles
                  <span className="page-tab-count">{roles.length}</span>
                </Tabs.Tab>
              )}
              {showDomains && (
                <Tabs.Tab value="domains" className="page-tab">
                  Domains
                  <span className="page-tab-count">{domainCount}</span>
                </Tabs.Tab>
              )}
              {showApprovers && (
                <Tabs.Tab value="approvers" className="page-tab">
                  Approvers
                  <span className="page-tab-count">{approverCount}</span>
                </Tabs.Tab>
              )}
            </Tabs.List>
          </div>
        )}

        <Tabs.Panel value="members" keepMounted>
          {newToken && (
            <SecretDialog
              title="Your invite link"
              secret={inviteLink(newToken)}
              onClose={() => setNewToken(null)}
            />
          )}

          {caps.inviteMembers && inviteOpen && (
            <FormDialog
              title="Invite a teammate"
              subtitle="Creates a one-time invite link shown once after creation. We don't email it for you — copy and share it directly."
              busy={busy}
              onClose={closeInvite}
            >
              {inviteError && (
                <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
                  {inviteError}
                </div>
              )}
              <form onSubmit={invite}>
                <div className="agent-create-fields">
                  <label className="field">
                    <span className="field-label">Email</span>
                    <input
                      className="input"
                      type="email"
                      placeholder="teammate@company.com"
                      value={email}
                      onChange={(e) => setEmail(e.target.value)}
                      maxLength={320}
                      data-autofocus
                      required
                    />
                  </label>
                  <label className="field" style={{ flex: "0 0 160px" }}>
                    <span className="field-label">Role</span>
                    <Select
                      aria-label="Invite role"
                      value={inviteRole}
                      onChange={(v) => setInviteRole(v as Role)}
                      options={[
                        { value: "ROLE_MEMBER", label: "Member" },
                        { value: "ROLE_ADMIN", label: "Admin" },
                      ]}
                    />
                  </label>
                </div>
                <div className="form-dialog-actions">
                  <button className="btn small" type="button" disabled={busy} onClick={closeInvite}>
                    Cancel
                  </button>
                  <button className="btn primary small" type="submit" disabled={busy}>
                    {busy ? "Creating…" : "Create invite link"}
                  </button>
                </div>
              </form>
            </FormDialog>
          )}

          <section className="card">
            <div className="ds-list-head">
              {caps.readMembers && (
                <div className="ds-search-bar">
                  <div className="ds-search-wrap">
                    <svg
                      className="ds-search-icon"
                      viewBox="0 0 24 24"
                      fill="none"
                      stroke="currentColor"
                      strokeWidth="1.75"
                      strokeLinecap="round"
                      strokeLinejoin="round"
                      aria-hidden="true"
                    >
                      <circle cx="11" cy="11" r="7" />
                      <path d="M21 21l-4.35-4.35" />
                    </svg>
                    <input
                      className="input ds-search-input"
                      type="search"
                      aria-label="Filter members"
                      value={memberFilter}
                      onChange={(e) => setMemberFilter(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key !== "Escape") return;
                        e.preventDefault();
                        if (searchEscapeAction(memberFilter) === "clear") {
                          setMemberFilter("");
                        } else {
                          e.currentTarget.blur();
                        }
                      }}
                      placeholder="Filter members by email or role…"
                      autoComplete="off"
                    />
                  </div>
                </div>
              )}
              {caps.inviteMembers && (
                <button
                  className="btn primary small"
                  type="button"
                  disabled={busy}
                  onClick={openInvite}
                >
                  Invite teammate
                </button>
              )}
            </div>

            {!caps.readMembers ? (
              <p className="muted" style={{ margin: 0 }}>
                You don&apos;t have permission to view members.
              </p>
            ) : membersError ? (
              <p className="muted" style={{ margin: 0 }}>
                Couldn&apos;t load members. Try reloading the page.
              </p>
            ) : members.length === 0 ? (
              <div className="ds-empty-panel">
                <p style={{ margin: "0 0 6px" }}>
                  <strong>No members yet</strong>
                </p>
                <p className="muted" style={{ margin: 0, fontSize: 13 }}>
                  {caps.inviteMembers
                    ? "Use Invite teammate above to create a one-time invite link."
                    : "Ask an enterprise admin to invite teammates."}
                </p>
              </div>
            ) : shownMembers.length === 0 ? (
              <div className="ds-no-match">
                <p style={{ margin: "0 0 6px" }}>
                  No members match <strong>&ldquo;{memberFilter.trim()}&rdquo;</strong>.
                </p>
                <button
                  className="btn small"
                  type="button"
                  onClick={() => setMemberFilter("")}
                >
                  Clear filter
                </button>
              </div>
            ) : (
              <div className="table">
                <div className="table-head member-cols">
                  <span>Member</span>
                  <span>Role</span>
                  <span>Joined</span>
                  <span />
                </div>
                {shownMembers.map((m) => {
                  const isRoot = m.role === "ROLE_ROOT";
                  const isSelf = m.userId === selfUserId;
                  // Owner and the caller's own row are not manageable here (the
                  // single owner is fixed; self-management avoids foot-guns).
                  const manageable = caps.manageMembers && !isRoot && !isSelf;
                  const initial = (m.email || "?").trim().charAt(0).toUpperCase();
                  return (
                    <div className="table-row member-cols" key={m.userId}>
                      <span className="team-member-cell" title={m.email || m.userId}>
                        <span className="team-avatar" aria-hidden="true">
                          {initial}
                        </span>
                        <span className="team-member-email">{m.email || "-"}</span>
                        {isSelf && <span className="tag">You</span>}
                      </span>
                      <span style={{ overflow: "visible" }}>
                        {manageable ? (
                          (() => {
                            const roleGroups: SelectOptionGroup[] = [
                              {
                                label: "Built-in",
                                options: [
                                  { value: "b:ROLE_MEMBER", label: "Member" },
                                  { value: "b:ROLE_ADMIN", label: "Admin" },
                                ],
                              },
                            ];
                            const customOpts = roles.map((r) => ({
                              value: `c:${r.roleId}`,
                              label: r.name,
                            }));
                            // Keep the current custom role selectable even if it's
                            // missing from the list (e.g. it failed to load).
                            if (
                              m.customRoleId &&
                              !roles.some((r) => r.roleId === m.customRoleId)
                            ) {
                              customOpts.push({
                                value: `c:${m.customRoleId}`,
                                label: m.customRoleId,
                              });
                            }
                            if (customOpts.length > 0) {
                              roleGroups.push({
                                label: "Custom roles",
                                options: customOpts,
                              });
                            }
                            return (
                              <Select
                                size="small"
                                aria-label={`Role for ${m.email || m.userId}`}
                                value={roleValue(m)}
                                onChange={(v) => changeRole(m.userId, v)}
                                disabled={busy}
                                groups={roleGroups}
                                style={{ maxWidth: 180 }}
                              />
                            );
                          })()
                        ) : (
                          <span className={`status status-raw ${isRoot ? "status-active" : ""}`}>
                            {memberRoleLabel(m, roles)}
                          </span>
                        )}
                      </span>
                      <span className="muted">
                        <LocalTime iso={m.joinedAt} />
                      </span>
                      {/* Flex, not a plain span: `.table-row span` clips with
                          text-overflow, which renders a stray "..." over the buttons
                          once this cell holds more than one. Matches Roles.tsx. */}
                      <span style={{ textAlign: "right", display: "flex", gap: 8, justifyContent: "flex-end" }}>
                        {selfIsRoot && !isRoot && !isSelf && (
                          <Tooltip content="Make this member the owner; you become an admin">
                            <span className="tooltip-trigger-wrap" tabIndex={busy ? 0 : undefined}>
                              <button
                                className="btn small"
                                type="button"
                                onClick={() => transferOwnership(m.userId, m.email || "this member")}
                                disabled={busy}
                              >
                                Make owner
                              </button>
                            </span>
                          </Tooltip>
                        )}
                        {manageable && (
                          <DeleteIconButton
                            label={`Remove ${m.email || "member"}`}
                            onClick={() => remove(m.userId, m.email || "this member")}
                            disabled={busy}
                          />
                        )}
                      </span>
                    </div>
                  );
                })}
              </div>
            )}
          </section>

          {caps.inviteMembers && (invites.length > 0 || invitesError) && (
            <section className="card">
              <div className="gw-card-head">
                <div style={{ display: "inline-flex", alignItems: "center", gap: 8 }}>
                  <h2 style={{ margin: 0 }}>Pending invitations</h2>
                  {!invitesError && (
                    <span className="page-tab-count">{invites.length}</span>
                  )}
                </div>
              </div>
              <p className="muted team-card-sub">
                One-time invite links are shown once at creation and accepted while signed in.
              </p>
              {invitesError ? (
                <p className="muted" style={{ marginBottom: 0 }}>
                  Couldn&apos;t load invitations. Try reloading the page.
                </p>
              ) : (
                <div className="table">
                  <div className="table-head invite-cols">
                    <span>Email</span>
                    <span>Role</span>
                    <span>Invited</span>
                    <span>Expires</span>
                    <span />
                  </div>
                  {invites.map((i) => (
                    <div className="table-row invite-cols" key={i.invitationId}>
                      <span>{i.email}</span>
                      <span>
                        <span className="status status-raw">{roleLabel(i.role)}</span>
                      </span>
                      <span className="muted">
                        <LocalTime iso={i.createdAt} />
                      </span>
                      <span className="muted">
                        <LocalTime iso={i.expiresAt} />
                      </span>
                      <span style={{ textAlign: "right", display: "flex", justifyContent: "flex-end" }}>
                        <DeleteIconButton
                          label={`Revoke invitation for ${i.email}`}
                          onClick={() => revokeInvite(i.invitationId)}
                          disabled={busy}
                        />
                      </span>
                    </div>
                  ))}
                </div>
              )}
            </section>
          )}
        </Tabs.Panel>

      {caps.readRoles && (
        <Tabs.Panel value="roles" keepMounted>
          <Roles
            roles={roles}
            onRolesChange={setRoles}
            permissions={permissions}
            rolesError={rolesError}
            canManage={caps.manageRoles}
            caps={caps}
          />
        </Tabs.Panel>
      )}
      {showDomains && (
        <Tabs.Panel value="domains" keepMounted>
          <EnterpriseDomains
            initialDomains={initialDomains}
            loadError={domainsError}
            planIncludesIt={planIncludesDomains}
            billingHref={billingHref}
            onCountChange={setDomainCount}
          />
        </Tabs.Panel>
      )}
      {showApprovers && (
        <Tabs.Panel value="approvers" keepMounted>
          <ApproverAllowlist
            initial={initialApprovers}
            canManage={caps.manageApprovers}
            onCountChange={setApproverCount}
          />
        </Tabs.Panel>
      )}
      </Tabs.Root>
    </div>
  );
}

// roleValue encodes a member's current role for the <select>: "c:<roleId>" for a
// custom role, otherwise "b:<ROLE_ENUM>" for a built-in one.
function roleValue(m: Member): string {
  return m.customRoleId ? `c:${m.customRoleId}` : `b:${m.role}`;
}

// memberRoleLabel is the read-only label for a non-manageable member's role: a
// built-in role's display name, or a custom role's name (falling back to its id
// when the role list didn't load).
function memberRoleLabel(m: Member, roles: CustomRole[]): string {
  if (m.customRoleId) {
    return roles.find((r) => r.roleId === m.customRoleId)?.name ?? m.customRoleId;
  }
  return roleLabel(m.role);
}

// inviteLink builds the shareable accept URL for a one-time invite token,
// pointing at the console's own accept page. Relative to the current origin so
// it works across environments without a configured base URL.
function inviteLink(token: string): string {
  if (typeof window !== "undefined") {
    return `${window.location.origin}/invite?token=${encodeURIComponent(token)}`;
  }
  return `/invite?token=${encodeURIComponent(token)}`;
}
