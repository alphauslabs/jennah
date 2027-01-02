"use client";

import { useMemo, useState } from "react";
import type { CustomRole, Permission } from "@/lib/backend";
import type { Capabilities } from "@/lib/perms";
import Checkbox from "@/components/Checkbox";
import LocalTime from "@/components/LocalTime";
import ConfirmDialog from "@/components/ConfirmDialog";
import DeleteIconButton from "@/components/DeleteIconButton";
import FormDialog from "@/components/FormDialog";
import SelectorReach from "@/components/SelectorReach";
import Tooltip from "@/components/Tooltip";
import { searchEscapeAction } from "@/lib/shortcuts";
import { showToast } from "@/lib/toast";
import {
  BLANKET_SELECTOR,
  formatSelectors,
  parseSelectorInput,
  selectorNamespaces,
  type SelectorField,
  type SelectorNamespace,
  type SelectorSets,
} from "@/lib/selectors";

// Roles manages the enterprise's custom roles entirely through the BFF's own
// /api/roles routes (the browser never touches the jennah backend directly). It
// is only rendered for a root/admin caller (the Team page gates it), so
// management controls are always shown. The role list is owned by the parent
// (Team) and passed in as `roles` / `onRolesChange` so the member role dropdown
// and this editor stay in sync: a role created here is immediately assignable
// above. The permission catalog drives the editor's checklist.
export default function Roles({
  roles,
  onRolesChange,
  permissions,
  rolesError,
  canManage,
  caps,
}: {
  roles: CustomRole[];
  onRolesChange: (next: CustomRole[]) => void;
  permissions: Permission[];
  rolesError: boolean;
  // canManage is iam.roles:manage: false means read-only (the caller can list
  // roles via iam.roles:read but not create/edit/delete them), so the editor and
  // mutating controls are hidden.
  canManage: boolean;
  // caps carries one read flag and one manage flag PER selector namespace. Role
  // management deliberately does not include either, so an enterprise can delegate
  // role editing while keeping reach centralized, and can centralize agent reach
  // and dataset reach with different administrators, since the backend enforces the
  // two permissions independently.
  caps: Capabilities;
}) {
  const namespaces = selectorNamespaces();
  const [editing, setEditing] = useState<Editing>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [dialogError, setDialogError] = useState<string | null>(null);
  const [filter, setFilter] = useState("");

  const needle = filter.trim().toLowerCase();
  const shownRoles = needle
    ? roles.filter(
        (r) =>
          r.name.toLowerCase().includes(needle) ||
          r.permissions.some((p) => p.toLowerCase().includes(needle)),
      )
    : roles;

  // Group the catalog by its top-level group for a tidy checklist, each group's
  // permissions sorted by id. Memoized: the catalog is a fixed prop.
  const groups = useMemo(() => groupPermissions(permissions), [permissions]);

  function openCreate() {
    setError(null);
    setDialogError(null);
    setEditing({ mode: "create", name: "", perms: new Set<string>(), selectors: {}, touched: {} });
  }

  function openEdit(role: CustomRole) {
    setError(null);
    setDialogError(null);
    const selectors: Partial<Record<SelectorField, string>> = {};
    for (const ns of namespaces) {
      selectors[ns.field] = formatSelectors(role[ns.field]);
    }
    setEditing({
      mode: "edit",
      roleId: role.roleId,
      originalName: role.name,
      name: role.name,
      perms: new Set(role.permissions),
      selectors,
      // Untouched until the user edits that namespace's field. On save an untouched
      // namespace is OMITTED from the request, which the backend reads as "leave it
      // alone", so renaming a role cannot revoke reach the caller never edited, and
      // tracking it per namespace is what stops an agent-reach edit from clearing
      // dataset reach the caller may not even be able to see.
      touched: {},
    });
  }

  function closeEditor() {
    setEditing(null);
    setDialogError(null);
  }

  async function save(e: React.FormEvent) {
    e.preventDefault();
    if (busy || !editing) return;
    const name = editing.name.trim();
    if (!name) {
      setDialogError("Give the role a name.");
      return;
    }
    const isEdit = editing.mode === "edit";
    // Send a namespace only when this caller may set it AND either its field was
    // edited or the role is new. Omitting the key is what preserves the stored set,
    // and it is decided per namespace: the two are independent grants.
    const selectors: SelectorSets = {};
    for (const ns of namespaces) {
      if (!caps[ns.manageCap]) continue;
      if (isEdit && !editing.touched[ns.field]) continue;
      // Validate before the round trip. The backend re-checks the grammar and
      // enforces anti-escalation per namespace; this only catches a typo early.
      const parsed = parseSelectorInput(editing.selectors[ns.field] ?? "", ns);
      if (parsed.error) {
        setDialogError(parsed.error);
        return;
      }
      selectors[ns.field] = parsed.selectors;
    }
    setBusy(true);
    setDialogError(null);
    const permissions = [...editing.perms];
    try {
      const body: Record<string, unknown> = { name, permissions, ...selectors };
      const res = await fetch(
        isEdit ? `/api/roles/${encodeURIComponent(editing.roleId)}` : "/api/roles",
        {
          method: isEdit ? "PATCH" : "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(body),
        },
      );
      if (!res.ok) throw await saveError(res);
      const { role } = (await res.json()) as { role: CustomRole };
      onRolesChange(
        isEdit
          ? roles.map((r) => (r.roleId === role.roleId ? role : r))
          : [role, ...roles].sort((a, b) => a.name.localeCompare(b.name)),
      );
      setEditing(null);
      showToast(isEdit ? `Role "${role.name}" updated` : `Role "${role.name}" created`);
    } catch (err) {
      setDialogError(err instanceof Error ? err.message : "Could not save the role.");
    } finally {
      setBusy(false);
    }
  }

  const [pendingDelete, setPendingDelete] = useState<CustomRole | null>(null);

  async function executeRemove(role: CustomRole) {
    if (busy) return;
    setPendingDelete(null);
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/roles/${encodeURIComponent(role.roleId)}`, {
        method: "DELETE",
      });
      if (!res.ok) {
        if (res.status === 400) {
          throw new Error(
            "This role is still assigned to a member. Reassign them, then delete it.",
          );
        }
        throw new Error(`delete failed (${res.status})`);
      }
      onRolesChange(roles.filter((r) => r.roleId !== role.roleId));
      showToast(`Role "${role.name}" deleted`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not delete the role.");
    } finally {
      setBusy(false);
    }
  }

  function remove(role: CustomRole) {
    if (busy) return;
    setPendingDelete(role);
  }

  return (
    <div>
      {pendingDelete && (
        <ConfirmDialog
          title={`Delete "${pendingDelete.name}"?`}
          message={`Delete the "${pendingDelete.name}" role? This can't be undone. Members using it must be reassigned first.`}
          confirmLabel="Delete role"
          busy={busy}
          onCancel={() => setPendingDelete(null)}
          onConfirm={() => void executeRemove(pendingDelete)}
        />
      )}
      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 16 }}>
          {error}
        </div>
      )}

      <section className="card">
        <div className="ds-list-head">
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
                aria-label="Filter custom roles"
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key !== "Escape") return;
                  e.preventDefault();
                  if (searchEscapeAction(filter) === "clear") {
                    setFilter("");
                  } else {
                    e.currentTarget.blur();
                  }
                }}
                placeholder="Filter roles by name or permission…"
                autoComplete="off"
              />
            </div>
          </div>
          {canManage && (
            <button className="btn primary small" type="button" disabled={busy} onClick={openCreate}>
              New role
            </button>
          )}
        </div>
        <p className="muted team-card-sub">
          {canManage
            ? "Custom roles let you tailor permissions and resource selectors. You can only grant access you hold yourself."
            : "You can view custom roles in this enterprise but not change them."}
        </p>

        {canManage && editing && (
          <FormDialog
            title={editing.mode === "edit" ? `Edit role "${editing.originalName}"` : "New role"}
            subtitle="You can only grant permissions and resource access you hold yourself."
            size="wide"
            busy={busy}
            onClose={closeEditor}
          >
            {dialogError && (
              <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
                {dialogError}
              </div>
            )}
            <RoleEditor
              editing={editing}
              groups={groups}
              catalogEmpty={permissions.length === 0}
              busy={busy}
              caps={caps}
              onChange={setEditing}
              onSubmit={save}
              onCancel={closeEditor}
            />
          </FormDialog>
        )}

        {rolesError ? (
          <p className="muted" style={{ marginBottom: 0 }}>
            Couldn&apos;t load roles. Try reloading the page.
          </p>
        ) : roles.length === 0 ? (
          <div className="ds-empty-panel">
            <p style={{ margin: "0 0 6px" }}>
              <strong>No custom roles yet</strong>
            </p>
            <p className="muted" style={{ margin: 0, fontSize: 13 }}>
              {canManage
                ? "Create a role to grant a tailored set of permissions and resource selectors."
                : "Ask an admin to create custom roles if tailored permissions are needed."}
            </p>
          </div>
        ) : shownRoles.length === 0 ? (
          <div className="ds-no-match">
            <p style={{ margin: "0 0 6px" }}>
              No custom roles match <strong>&ldquo;{filter.trim()}&rdquo;</strong>.
            </p>
            <button className="btn small" type="button" onClick={() => setFilter("")}>
              Clear filter
            </button>
          </div>
        ) : (
          <div className="table">
            <div className="table-head role-cols">
              <span>Name</span>
              <span>Permissions</span>
              <span>Access</span>
              <span>Updated</span>
              <span />
            </div>
            {shownRoles.map((r) => (
              <div className="table-row role-cols" key={r.roleId}>
                <span title={r.roleId} style={{ fontWeight: 600 }}>
                  {r.name}
                </span>
                <span>
                  <PermissionSummary ids={r.permissions} />
                </span>
                <span>
                  <SelectorReach reach={r} caps={caps} subject="role" />
                </span>
                <span className="muted">
                  <LocalTime iso={r.updatedAt || r.createdAt} />
                </span>
                <span style={{ textAlign: "right", display: "flex", gap: 8, justifyContent: "flex-end" }}>
                  {canManage && (
                    <>
                      <button
                        className="btn small"
                        type="button"
                        onClick={() => openEdit(r)}
                        disabled={busy}
                      >
                        Edit
                      </button>
                      <DeleteIconButton
                        label={`Delete role "${r.name}"`}
                        onClick={() => remove(r)}
                        disabled={busy}
                      />
                    </>
                  )}
                </span>
              </div>
            ))}
          </div>
        )}
      </section>
    </div>
  );
}

// RoleEditor is the create/edit form: a name field plus the permission catalog
// rendered as grouped checkboxes. It's a controlled child; the parent owns the
// `editing` state and this component reports changes back through onChange.
function RoleEditor({
  editing,
  groups,
  catalogEmpty,
  busy,
  caps,
  onChange,
  onSubmit,
  onCancel,
}: {
  editing: EditingState;
  groups: PermGroup[];
  catalogEmpty: boolean;
  busy: boolean;
  caps: Capabilities;
  onChange: (e: Editing) => void;
  onSubmit: (e: React.FormEvent) => void;
  onCancel: () => void;
}) {
  function toggle(id: string, on: boolean) {
    const perms = new Set(editing.perms);
    if (on) perms.add(id);
    else perms.delete(id);
    onChange({ ...editing, perms });
  }

  return (
    <form className="role-editor" onSubmit={onSubmit}>
      <label className="field-label" htmlFor="role-name">
        Role name
      </label>
      <input
        id="role-name"
        className="input"
        type="text"
        placeholder="e.g. billing-viewer"
        value={editing.name}
        onChange={(e) => onChange({ ...editing, name: e.target.value })}
        maxLength={64}
        data-autofocus
        required
      />

      <div className="field-label" style={{ marginTop: 16 }}>
        Permissions{" "}
        <span className="muted" style={{ fontWeight: 400 }}>
          ({editing.perms.size} selected)
        </span>
      </div>
      {catalogEmpty ? (
        <p className="muted" style={{ marginTop: 4 }}>
          Couldn&apos;t load the permission catalog. You can still save the name
          and add permissions once it loads.
        </p>
      ) : (
        <div className="perm-groups">
          {groups.map((g) => (
            <fieldset className="perm-group" key={g.group}>
              <legend>{g.group}</legend>
              {g.perms.map((p) => (
                <label className="perm-item" key={p.id} title={p.id}>
                  <Checkbox
                    checked={editing.perms.has(p.id)}
                    onCheckedChange={(next) => toggle(p.id, next)}
                  />
                  <span>
                    {p.resource}:{p.action}
                  </span>
                  {p.management && <span className="tag">admin</span>}
                </label>
              ))}
            </fieldset>
          ))}
        </div>
      )}

      {selectorNamespaces().map((ns) => (
        <ReachField
          key={ns.id}
          ns={ns}
          editing={editing}
          caps={caps}
          busy={busy}
          onChange={onChange}
        />
      ))}

      <div className="form-dialog-actions">
        <button className="btn small" type="button" onClick={onCancel} disabled={busy}>
          Cancel
        </button>
        <button className="btn primary small" type="submit" disabled={busy}>
          {busy
            ? "Saving…"
            : editing.mode === "edit"
              ? "Save changes"
              : "Create role"}
        </button>
      </div>
    </form>
  );
}

// ReachField is one namespace's reach input inside the editor, or, when the
// caller may not set that namespace's reach, a line saying what the role holds
// and that saving will leave it alone.
//
// The read-only branch is not cosmetic: it is the visible half of the guarantee
// that an untouched namespace is omitted from the request. Rendering it per
// namespace is what makes "I renamed the role and its dataset access survived"
// something the form states rather than something the user has to trust.
function ReachField({
  ns,
  editing,
  caps,
  busy,
  onChange,
}: {
  ns: SelectorNamespace;
  editing: EditingState;
  caps: Capabilities;
  busy: boolean;
  onChange: (e: Editing) => void;
}) {
  const value = editing.selectors[ns.field] ?? "";
  const inputId = `role-selectors-${ns.id}`;
  return (
    <>
      <label className="field-label" htmlFor={inputId} style={{ marginTop: 16, display: "block" }}>
        {ns.label}
      </label>
      {caps[ns.manageCap] ? (
        <>
          <input
            id={inputId}
            className="input selectors-input"
            type="text"
            placeholder={`e.g. ${ns.example}`}
            value={value}
            onChange={(e) =>
              onChange({
                ...editing,
                selectors: { ...editing.selectors, [ns.field]: e.target.value },
                touched: { ...editing.touched, [ns.field]: true },
              })
            }
            disabled={busy}
          />
          <p className="muted" style={{ margin: "6px 0 0", fontSize: 13 }}>
            Specify which {ns.plural} members with this role can access. Use an exact{" "}
            {ns.noun} ID, <code>prefix.*</code> for a subtree, or{" "}
            <code>{BLANKET_SELECTOR}</code> for all {ns.plural}, separated by commas.{" "}
            <strong>Leave empty for no {ns.noun} access.</strong> You can only grant
            access that you hold.
          </p>
          {/* What the grant CONFERS, for a namespace whose resource name does not
              say it on its own. From the table, so the sentence lives with the
              namespace rather than in a branch here. */}
          {ns.consequence ? (
            <p className="muted" style={{ margin: "6px 0 0", fontSize: 13 }}>
              <strong>{ns.consequence}</strong>
            </p>
          ) : null}
        </>
      ) : (
        <p className="muted" style={{ margin: "4px 0 0", fontSize: 13 }}>
          {/* Three states, and the first two must not be merged: "you may not see
              this" is not "there is none". */}
          {!caps[ns.readCap]
            ? `You can't see this role's ${ns.noun} access; that needs the ${ns.readPermission} permission. `
            : value
              ? `Currently: ${value}. `
              : `This role reaches no ${ns.noun}. `}
          Changing it needs the <code>{ns.managePermission}</code> permission, which
          you don&apos;t hold, so saving here leaves it unchanged.
        </p>
      )}
    </>
  );
}

// PermissionSummary renders a role's grants as a few chips with a "+N more"
// overflow, and the full list in the title for hover.
function PermissionSummary({ ids }: { ids: string[] }) {
  if (ids.length === 0) {
    return <span className="muted">No permissions</span>;
  }
  const shown = ids.slice(0, 3);
  const extra = ids.length - shown.length;
  return (
    <Tooltip content={ids.join("\n")}>
      <span className="perm-summary">
        {shown.map((id) => (
          <span className="tag" key={id}>
            {id}
          </span>
        ))}
        {extra > 0 && <span className="muted">+{extra} more</span>}
      </span>
    </Tooltip>
  );
}

// groupPermissions buckets the flat catalog by group, sorting groups and the
// permissions within each for a stable, readable checklist.
function groupPermissions(permissions: Permission[]): PermGroup[] {
  const byGroup = new Map<string, Permission[]>();
  for (const p of permissions) {
    const list = byGroup.get(p.group) ?? [];
    list.push(p);
    byGroup.set(p.group, list);
  }
  return [...byGroup.entries()]
    .map(([group, perms]) => ({
      group,
      perms: perms.slice().sort((a, b) => a.id.localeCompare(b.id)),
    }))
    .sort((a, b) => a.group.localeCompare(b.group));
}

// saveError turns a non-2xx create/update response into a friendly Error.
//
// The backend's own message wins when there is one: anti-escalation runs per
// namespace and only the backend knows which namespace was refused, which
// permission governs it, and which selectors exceeded the caller's reach. The
// fallbacks below are for failures the backend words less well than the console can
// (a taken name), and they deliberately no longer name a namespace: attributing a
// dataset refusal to "agent access" is worse than saying nothing about which.
async function saveError(res: Response): Promise<Error> {
  let body: { error?: string; message?: string } = {};
  try {
    body = (await res.json()) as { error?: string; message?: string };
  } catch {
    // no JSON body
  }
  if (body.message) return new Error(body.message);
  switch (body.error ?? "") {
    case "name_taken":
      return new Error("A role with that name already exists.");
    case "invalid":
      return new Error(
        "That name is reserved for a built-in role, or a selected permission or selector isn't valid.",
      );
    case "forbidden":
      return new Error(
        "You can only grant permissions and resource access you hold yourself.",
      );
    case "not_found":
      return new Error("That role no longer exists. Reload the page.");
    default:
      return new Error(`Could not save the role (${res.status}).`);
  }
}

interface PermGroup {
  group: string;
  perms: Permission[];
}

// Editing is the editor's state: create or edit, the working name, and the
// selected permission ids. null means the editor is closed.
//
// selectors holds the raw text of each namespace's field, and touched records which
// of them the user edited. Both are keyed per namespace, because "replace the stored
// selectors" versus "leave them alone" is decided per namespace: one flag for all
// of them would make editing agent reach clear dataset reach.
interface EditingCommon {
  name: string;
  perms: Set<string>;
  selectors: Partial<Record<SelectorField, string>>;
  touched: Partial<Record<SelectorField, boolean>>;
}
type EditingState =
  | ({ mode: "create" } & EditingCommon)
  | ({ mode: "edit"; roleId: string; originalName: string } & EditingCommon);
type Editing = EditingState | null;
