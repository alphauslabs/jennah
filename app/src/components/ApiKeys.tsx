"use client";

import { useEffect, useMemo, useRef, useState } from "react";
import { Collapsible } from "@base-ui/react/collapsible";
import type { ApiKey, Permission } from "@/lib/backend";
import type { Capabilities } from "@/lib/perms";
import Checkbox from "@/components/Checkbox";
import LocalTime from "@/components/LocalTime";
import ConfirmDialog from "@/components/ConfirmDialog";
import DeleteIconButton from "@/components/DeleteIconButton";
import FormDialog from "@/components/FormDialog";
import SecretDialog from "@/components/SecretDialog";
import InlineCopy from "@/components/InlineCopy";
import SelectorReach from "@/components/SelectorReach";
import Tooltip from "@/components/Tooltip";
import { showToast } from "@/lib/toast";
import {
  APP_KEY_SCOPES,
  describeKeyScopes,
  isKeyGrantable,
  keyScopeGroups,
  scopeLabel,
  type ScopeGroup,
} from "@/lib/scopes";
import {
  BLANKET_SELECTOR,
  parseSelectorInput,
  selectorNamespaces,
  type SelectorField,
  type SelectorSets,
} from "@/lib/selectors";

function keyStatus(k: ApiKey): { label: string; cls: string } {
  if (k.revokedAt) return { label: "revoked", cls: "status-revoked" };
  if (k.expiresAt && Date.parse(k.expiresAt) < Date.now()) {
    return { label: "expired", cls: "status-expired" };
  }
  return { label: "active", cls: "status-active" };
}

// ApiKeys manages the enterprise's API keys entirely through the BFF's own
// /api/apikeys routes (the browser never touches the jennah backend directly).
// A freshly minted secret is held only in component state and shown once.
//
// The listing shows live keys by default and keeps revoked ones behind a toggle;
// see showRevoked below for why they are retained but hidden.
//
// A key is minted with BOTH halves of authorization, and this form collects both:
//
//   SCOPE  which permissions it may exercise (the picker below). Left empty, the
//          platform applies the member-equivalent data-plane default. This form
//          used to collect nothing here, which meant Settings could only ever mint
//          a default-scoped key: a key that cannot declare a table, for instance,
//          so an app key had to be minted from the Datasets page instead.
//   REACH  which resources it may touch, collected and reported PER NAMESPACE from
//          the namespace table rather than as hand-written per-family fields: a key
//          that reaches a dataset and no agent is an ordinary key (the Datasets page
//          mints exactly that), and it must read as such rather than as a key that
//          reaches nothing.
export default function ApiKeys({
  initialKeys,
  loadError,
  permissions,
  caps,
}: {
  initialKeys: ApiKey[];
  loadError: boolean;
  // permissions is the platform's permission catalog, which drives the scope
  // picker. Empty when the listing failed, which degrades the picker to a note
  // rather than blocking the mint: a key with no explicit scope is a valid,
  // useful key.
  permissions: Permission[];
  // caps carries every selector capability, one read flag and one manage flag per
  // namespace. Passed whole rather than as two booleans because the number of
  // flags that matter here grows with the namespace table.
  caps: Capabilities;
}) {
  const namespaces = selectorNamespaces();
  const [keys, setKeys] = useState<ApiKey[]>(initialKeys);
  const [label, setLabel] = useState("");
  // The catalog is a fixed prop; group it once.
  const scopeGroups = useMemo(() => keyScopeGroups(permissions), [permissions]);
  // Selected scopes. EMPTY is a meaningful choice, not an unfinished form: it mints
  // a key carrying the member-equivalent data-plane default.
  const [scopes, setScopes] = useState<Set<string>>(new Set());
  // One raw input string per namespace, keyed by the namespace's field name.
  const [reach, setReach] = useState<Partial<Record<SelectorField, string>>>({});
  const [createOpen, setCreateOpen] = useState(false);
  const [dialogError, setDialogError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [newSecret, setNewSecret] = useState<string | null>(null);
  // Revoked keys are hidden by default: revocation is a soft state (the backend
  // retains the row with RevokedAt set, and there is no delete), so an enterprise
  // that rotates keys accumulates dead rows that bury the live ones. They stay one
  // click away rather than gone; the row is the audit record of the revocation.
  const [showRevoked, setShowRevoked] = useState(false);

  // Both error banners render above content that can scroll out of view:
  // - pageErrorRef: a failed revoke when scrolled down a long key list.
  // - dialogErrorRef: a failed mint when ScopePicker is expanded inside the modal.
  const pageErrorRef = useRef<HTMLDivElement>(null);
  const dialogErrorRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (error) revealBanner(pageErrorRef.current);
  }, [error]);
  useEffect(() => {
    if (dialogError) revealBanner(dialogErrorRef.current);
  }, [dialogError]);

  const revokedCount = keys.filter((k) => k.revokedAt).length;
  // Expired keys are NOT filtered with the revoked ones. An expiry is a key that
  // lapsed on its own and may well need re-minting, so it stays in the default
  // view asking to be looked at; a revocation is a decision already carried out.
  const visibleKeys = showRevoked ? keys : keys.filter((k) => !k.revokedAt);

  function openCreate() {
    setLabel("");
    setScopes(new Set());
    setReach({});
    setDialogError(null);
    setError(null);
    setCreateOpen(true);
  }

  function closeCreate() {
    setDialogError(null);
    setCreateOpen(false);
  }

  async function create(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    setDialogError(null);
    // A key's reach is fixed at creation (there is no edit), so a typo here means
    // revoking and re-minting. Catch it before the round trip, per namespace, and
    // name the namespace in the message: one field's error must not read as
    // another's.
    const selectors: SelectorSets = {};
    for (const ns of namespaces) {
      const parsed = parseSelectorInput(reach[ns.field] ?? "", ns);
      if (parsed.error) {
        setDialogError(parsed.error);
        return;
      }
      selectors[ns.field] = parsed.selectors;
    }
    setBusy(true);
    try {
      const res = await fetch("/api/apikeys", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        // An empty scope list is sent as such: the platform reads it as "apply the
        // default bundle", which is what an unscoped key has always meant.
        body: JSON.stringify({ label: label.trim(), scopes: [...scopes], ...selectors }),
      });
      if (!res.ok) throw await createError(res);
      const j = (await res.json()) as { secret: string; key: ApiKey };
      setKeys((prev) => [j.key, ...prev]);
      setCreateOpen(false);
      setNewSecret(j.secret);
      setLabel("");
      setScopes(new Set());
      setReach({});
    } catch (err) {
      setDialogError(err instanceof Error ? err.message : "Could not create the key. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  const [pendingRevokeId, setPendingRevokeId] = useState<string | null>(null);

  async function executeRevoke(keyId: string) {
    if (busy) return;
    setPendingRevokeId(null);
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/apikeys/${encodeURIComponent(keyId)}/revoke`, {
        method: "POST",
      });
      if (!res.ok) throw new Error(`revoke failed (${res.status})`);
      setKeys((prev) =>
        prev.map((k) =>
          k.keyId === keyId ? { ...k, revokedAt: new Date().toISOString() } : k,
        ),
      );
      showToast("API key revoked");
    } catch {
      setError("Could not revoke the key. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  function revoke(keyId: string) {
    if (busy) return;
    setPendingRevokeId(keyId);
  }

  return (
    <div>
      {pendingRevokeId && (
        <ConfirmDialog
          title="Revoke API key?"
          message="Revoke this key? Any client using it will stop working immediately."
          confirmLabel="Revoke key"
          busy={busy}
          onCancel={() => setPendingRevokeId(null)}
          onConfirm={() => void executeRevoke(pendingRevokeId)}
        />
      )}
      {newSecret && (
        <SecretDialog
          title="Your new API key"
          secret={newSecret}
          onClose={() => setNewSecret(null)}
        />
      )}

      {error && (
        <div
          className="auth-error"
          style={{ marginBottom: 16 }}
          ref={pageErrorRef}
          tabIndex={-1}
          role="alert"
        >
          {error}
        </div>
      )}

      <div className="list-actions-bar">
        {revokedCount > 0 && (
          <button
            className={`btn small ${showRevoked ? "is-on" : ""}`}
            type="button"
            aria-pressed={showRevoked}
            onClick={() => setShowRevoked((s) => !s)}
          >
            {showRevoked ? "Hide" : "Show"} revoked ({revokedCount})
          </button>
        )}
        <button className="btn primary small" type="button" disabled={busy} onClick={openCreate}>
          New API key
        </button>
      </div>

      {createOpen && (
        <FormDialog
          title="New API key"
          subtitle="The secret is shown once at creation and cannot be retrieved again."
          size="wide"
          busy={busy}
          onClose={closeCreate}
        >
          {dialogError && (
            <div
              className="auth-error"
              style={{ marginBottom: 12 }}
              ref={dialogErrorRef}
              tabIndex={-1}
              role="alert"
            >
              {dialogError}
            </div>
          )}
          <form className="key-create" onSubmit={create}>
            <input
              className="input"
              type="text"
              placeholder="Key label (e.g. ci-pipeline)"
              value={label}
              onChange={(e) => setLabel(e.target.value)}
              maxLength={120}
              data-autofocus
            />
            {/* Extra space, not a rule, sets the reach fields apart from the label: the
                inputs are already long horizontal lines, and a divider only added to the clutter. */}
            <div className="key-create-gap" aria-hidden="true" />
            {namespaces.map((ns) => (
              <input
                key={ns.id}
                className="input selectors-input"
                type="text"
                // The blanket selector is only offered where the caller holds this
                // namespace's manage permission; suggesting it otherwise advertises a
                // grant the backend will refuse.
                placeholder={`${ns.label} (e.g. ${ns.example}${caps[ns.manageCap] ? `, or ${BLANKET_SELECTOR}` : ""})`}
                value={reach[ns.field] ?? ""}
                onChange={(e) => setReach((prev) => ({ ...prev, [ns.field]: e.target.value }))}
                aria-label={ns.label}
              />
            ))}
            <ScopePicker
              groups={scopeGroups}
              selected={scopes}
              catalogEmpty={permissions.length === 0}
              presetAvailable={APP_KEY_SCOPES.every((id) => isKeyGrantable(id, permissions))}
              busy={busy}
              onChange={setScopes}
            />
            <div className="muted key-create-help">
              <p className="key-create-note">
                Permissions control which operations a key can perform, while reach controls
                which resources it can access. Both are evaluated independently: a key with
                default permissions still cannot access datasets without matching reach selectors.
              </p>
              <p className="key-create-note">
                Reach is configured independently for each resource family. An exact ID
                matches only that resource,{" "}
                <code>prefix.*</code> matches it plus everything under it, and{" "}
                <code>{BLANKET_SELECTOR}</code> matches all resources in that family
                (comma-separated). Keys do not inherit your user access, and reach cannot
                be modified after creation.
              </p>
              {namespaces.map((ns) => (
                <p key={ns.id} className="key-create-reach">
                  <strong>{ns.label}:</strong> leave empty and the key reaches no{" "}
                  {ns.noun}.
                  {caps[ns.manageCap]
                    ? ""
                    : ` You can grant only ${ns.noun} access you already hold; granting every ${ns.noun} needs the ${ns.managePermission} permission.`}
                  {/* What a grant in this namespace CONFERS, where the namespace says so.
                      Read from the table rather than branched on here, so the sentence
                      belongs to the namespace and not to this component. */}
                  {ns.consequence ? ` ${ns.consequence}` : ""}
                </p>
              ))}
            </div>
            <div className="form-dialog-actions" style={{ flexBasis: "100%" }}>
              <button className="btn small" type="button" disabled={busy} onClick={closeCreate}>
                Cancel
              </button>
              <button className="btn primary small" type="submit" disabled={busy}>
                {busy ? "Creating…" : "Create key"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}

      {loadError ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          Couldn&apos;t load existing keys. Try reloading the page.
        </p>
      ) : keys.length === 0 ? (
        <p className="muted" style={{ marginBottom: 0 }}>
          No API keys yet.
        </p>
      ) : (
        <>
          {visibleKeys.length === 0 ? (
            <p className="muted" style={{ marginBottom: 0 }}>
              Every key has been revoked. Show them to review what was revoked and
              when.
            </p>
          ) : (
            <div className="table">
              <div className="table-head key-cols">
                <span>Label</span>
                <span>Key</span>
                <span>Access</span>
                <span>Created</span>
                <span>Last used</span>
                <span>Status</span>
                <span />
              </div>
              {visibleKeys.map((k) => {
                const st = keyStatus(k);
                const revoked = Boolean(k.revokedAt);
                return (
                  <div className="table-row key-cols" key={k.keyId}>
                    <span>{k.label || "-"}</span>
                    <span>
                      <InlineCopy
                        value={k.keyId}
                        display={`…${k.last4 || "????"}`}
                        label="API key ID"
                      />
                    </span>
                    <span>
                      {/* Both halves of the key's authority in one cell, on the same
                          line-per-axis pattern the reach lines use: what it may do,
                          then what it may reach. A column of its own would have made
                          key-cols eight wide, and the two are read together anyway:
                          a scope without reach grants nothing. */}
                      <ScopeReach scopes={k.scopes} />
                      <SelectorReach reach={k} caps={caps} subject="key" />
                    </span>
                    <span className="muted">
                      <LocalTime iso={k.createdAt} />
                    </span>
                    <span className="muted">
                      <LocalTime iso={k.lastUsedAt} />
                    </span>
                    <span>
                      <span className={`status ${st.cls}`}>{st.label}</span>
                    </span>
                    <span style={{ textAlign: "right", display: "flex", justifyContent: "flex-end" }}>
                      {!revoked && (
                        <DeleteIconButton
                          label={
                            k.label
                              ? `Revoke API key "${k.label}"`
                              : `Revoke API key …${k.last4 || k.keyId}`
                          }
                          onClick={() => revoke(k.keyId)}
                          disabled={busy}
                        />
                      )}
                    </span>
                  </div>
                );
              })}
            </div>
          )}
        </>
      )}
    </div>
  );
}

// ScopePicker collects the key's permission half: the catalog's key-grantable
// entries as grouped checkboxes, collapsed behind a summary that states what the
// current selection means.
//
// Collapsed by default, and the default selection is EMPTY, because an unscoped key
// is the right answer for most keys and always was; the picker exists for the
// cases the default cannot express (a key that declares its own tables; a key
// narrowed to read-only). The summary is what keeps that from being a hidden
// setting: it says which of the two a mint is about to produce.
function ScopePicker({
  groups,
  selected,
  catalogEmpty,
  presetAvailable,
  busy,
  onChange,
}: {
  groups: ScopeGroup[];
  selected: Set<string>;
  catalogEmpty: boolean;
  // presetAvailable is false when the deployed platform does not list every
  // permission the app-key preset names. Offering it then would check ids into a
  // request the backend refuses, so the button is withheld rather than left to fail.
  presetAvailable: boolean;
  busy: boolean;
  onChange: (next: Set<string>) => void;
}) {
  function toggle(id: string, on: boolean) {
    const next = new Set(selected);
    if (on) next.add(id);
    else next.delete(id);
    onChange(next);
  }

  return (
    <Collapsible.Root className="key-scopes">
      <Collapsible.Trigger type="button" className="key-scopes-trigger">
        <svg
          className="key-scopes-chevron"
          viewBox="0 0 12 12"
          width="12"
          height="12"
          fill="none"
          stroke="currentColor"
          strokeWidth="1.75"
          strokeLinecap="round"
          strokeLinejoin="round"
          aria-hidden="true"
        >
          <path d="M4.25 2.5L7.75 6L4.25 9.5" />
        </svg>
        <span>
          Permissions{" "}
          <span className="muted">
            {selected.size === 0
              ? "· default (member permissions)"
              : `· ${selected.size} selected (replaces default)`}
          </span>
        </span>
      </Collapsible.Trigger>
      <Collapsible.Panel className="key-scopes-panel" hiddenUntilFound>
        <div className="key-scopes-body">
          {catalogEmpty ? (
            <p className="muted">
              Could not load the permission catalog. Newly created keys will receive
              default member permissions (read/write data and memory without schema changes).
              Reload to try again.
            </p>
          ) : (
            <>
              <p className="muted">
                Leave unselected to use default member permissions. Selecting specific
                permissions <strong>replaces the default set</strong>. API keys cannot hold
                management permissions and cannot be modified after creation.
              </p>
              <div className="key-scope-actions">
                {presetAvailable && (
                  <Tooltip content={APP_KEY_SCOPES.join("\n")}>
                    <span className="tooltip-trigger-wrap" tabIndex={busy ? 0 : undefined}>
                      <button
                        className="btn small"
                        type="button"
                        disabled={busy}
                        onClick={() => onChange(new Set(APP_KEY_SCOPES))}
                      >
                        App key preset (tables + read/write data)
                      </button>
                    </span>
                  </Tooltip>
                )}
                {selected.size > 0 && (
                  <button
                    className="btn small"
                    type="button"
                    disabled={busy}
                    onClick={() => onChange(new Set())}
                  >
                    Reset to default
                  </button>
                )}
              </div>
              <div className="perm-groups">
                {groups.map((g) => (
                  <fieldset className="perm-group" key={g.group}>
                    <legend>{g.group}</legend>
                    {g.perms.map((p) => (
                      <label className="perm-item" key={p.id} title={p.id}>
                        <Checkbox
                          checked={selected.has(p.id)}
                          onCheckedChange={(next) => toggle(p.id, next)}
                          disabled={busy}
                        />
                        <span>
                          {p.resource}:{p.action}
                        </span>
                      </label>
                    ))}
                  </fieldset>
                ))}
              </div>
            </>
          )}
        </div>
      </Collapsible.Panel>
    </Collapsible.Root>
  );
}

// ScopeReach renders a key's stored scope set as one line of the Access cell.
//
// The empty set is NOT rendered as "no permissions": it is a key running on the
// member-equivalent default, which is a working key. Saying "none" would describe
// the opposite of what it can do, the same trap the reach lines avoid in the other
// direction, where empty really does mean nothing.
function ScopeReach({ scopes }: { scopes: string[] }) {
  return (
    <span className="reach-cell">
      <span className="reach-line">
        <span className="reach-ns">scope</span>
        {scopes.length === 0 ? (
          <Tooltip content="No explicit scope: this key holds the member-equivalent data plane, and tracks that bundle rather than a copy of it.">
            <span className="muted">
              {describeKeyScopes(scopes)}
            </span>
          </Tooltip>
        ) : (
          <Tooltip content={scopes.join("\n")}>
            <span className="perm-summary">
              {scopes.slice(0, 2).map((id) => (
                <span className="tag" key={id}>
                  {scopeLabel(id)}
                </span>
              ))}
              {scopes.length > 2 && (
                <span className="muted">+{scopes.length - 2} more</span>
              )}
            </span>
          </Tooltip>
        )}
      </span>
    </span>
  );
}

// revealBanner scrolls a just-rendered banner into view and focuses it. Focus is
// taken without its own scroll so the smooth scroll is the only motion.
function revealBanner(el: HTMLElement | null) {
  if (!el) return;
  el.scrollIntoView({ behavior: "smooth", block: "center" });
  el.focus({ preventScroll: true });
}

// createError turns a failed mint into an Error to show. It prefers the message
// the BACKEND wrote, because anti-escalation runs per namespace and only the
// backend knows which namespace was refused and which permission governs it; a
// single 403 for a multi-namespace mint is otherwise ambiguous, and console-authored
// copy would have to guess (and used to guess "agent").
async function createError(res: Response): Promise<Error> {
  let body: { error?: string; message?: string } = {};
  try {
    body = (await res.json()) as { error?: string; message?: string };
  } catch {
    // no JSON body
  }
  if (body.message) return new Error(body.message);
  if (res.status === 403) {
    return new Error(
      "You can only grant a key permissions and access you hold yourself.",
    );
  }
  return new Error(`Could not create the key (${res.status}).`);
}
