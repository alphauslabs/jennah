"use client";

import { useEffect, useState } from "react";
import ConfirmDialog from "@/components/ConfirmDialog";
import Select from "@/components/Select";
import { showToast } from "@/lib/toast";
import type { ApproverAllowlistEntry } from "@/lib/backend";

// ApproverAllowlist manages who this enterprise's agents may put approvals to
// BESIDES its own members.
//
// The sentence at the top is the most important thing on the panel. Members are
// always addressable and need no entry here; without saying so, an administrator
// adds every colleague and widens the set of addressable NON-members for no
// reason, and widening that set is the one thing this list controls.
//
// Editing is management-class, so an API key can never reach these routes. That is
// the anti-abuse mechanism: an agent must not be able to widen the set of people
// the platform will email on its behalf, or the platform becomes an unbranded
// phishing channel.
export default function ApproverAllowlist({
  initial,
  canManage,
  onCountChange,
}: {
  initial: ApproverAllowlistEntry[];
  canManage: boolean;
  onCountChange?: (count: number) => void;
}) {
  const [entries, setEntries] = useState(initial);

  useEffect(() => {
    onCountChange?.(entries.length);
  }, [entries.length, onCountChange]);
  const [kind, setKind] = useState<"ALLOWLIST_KIND_EMAIL" | "ALLOWLIST_KIND_DOMAIN">(
    "ALLOWLIST_KIND_EMAIL",
  );
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [removingId, setRemovingId] = useState<string | null>(null);
  const [pendingRemove, setPendingRemove] = useState<ApproverAllowlistEntry | null>(null);
  const [error, setError] = useState<string | null>(null);

  async function add(e: React.FormEvent) {
    e.preventDefault();
    if (busy || !value.trim()) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/approvers", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ kind, value: value.trim() }),
      });
      if (!res.ok) {
        const j = (await res.json().catch(() => ({}))) as { message?: string };
        setError(j.message || "Could not add that entry.");
        return;
      }
      const j = (await res.json()) as { entry: ApproverAllowlistEntry };
      setEntries((prev) =>
        prev.some((x) => x.entryId === j.entry.entryId) ? prev : [...prev, j.entry],
      );
      setValue("");
      showToast(`Allowed "${j.entry.value}"`);
    } finally {
      setBusy(false);
    }
  }

  async function remove(entryId: string) {
    if (removingId) return;
    setRemovingId(entryId);
    setError(null);
    try {
      const res = await fetch(`/api/approvers/${encodeURIComponent(entryId)}`, { method: "DELETE" });
      if (!res.ok) {
        setError("Could not remove that entry.");
        return;
      }
      setEntries((prev) => prev.filter((x) => x.entryId !== entryId));
      showToast("Outside approver removed");
    } catch {
      setError("Could not remove that entry.");
    } finally {
      setRemovingId(null);
      setPendingRemove(null);
    }
  }

  return (
    <section className="card">
      <h2>Approvers outside this enterprise</h2>
      <p className="muted">
        Your <strong>members are always addressable</strong> and need no entry here. This list is
        only for people outside the enterprise. Add an address, or a whole domain, before an agent
        can ask them to approve anything.
      </p>

      {entries.length === 0 ? (
        <p className="muted">
          No outside approvers. Requests can only be put to members of this enterprise.
        </p>
      ) : (
        <div className="table">
          <div className="table-head approver-cols">
            <span>Allowed</span>
            <span>Kind</span>
            <span />
          </div>
          {entries.map((e) => (
            <div key={e.entryId} className="table-row approver-cols">
              <span>{e.value}</span>
              <span>{e.kind === "ALLOWLIST_KIND_DOMAIN" ? "Whole domain" : "One address"}</span>
              <div className="ap-actions">
                {canManage && (
                  <button
                    className="btn danger small"
                    type="button"
                    disabled={removingId !== null}
                    onClick={() => setPendingRemove(e)}
                  >
                    {removingId === e.entryId ? "Removing…" : "Remove"}
                  </button>
                )}
              </div>
            </div>
          ))}
        </div>
      )}

      {canManage && (
        <form className="create-actions" onSubmit={add}>
          <Select
            value={kind}
            onChange={(v) => setKind(v as typeof kind)}
            aria-label="Entry kind"
            options={[
              { value: "ALLOWLIST_KIND_EMAIL", label: "One address" },
              { value: "ALLOWLIST_KIND_DOMAIN", label: "Whole domain" },
            ]}
          />
          <input
            className="input"
            value={value}
            onChange={(e) => setValue(e.target.value)}
            placeholder={
              kind === "ALLOWLIST_KIND_DOMAIN" ? "partner.example" : "someone@partner.example"
            }
            aria-label="Address or domain"
          />
          <button className="btn primary" type="submit" disabled={busy || !value.trim()}>
            {busy ? "Adding…" : "Allow"}
          </button>
        </form>
      )}
      {/* A domain entry admits addresses that do not exist yet, which is a bigger
          grant than it looks. Said here rather than in a tooltip nobody opens. */}
      {canManage && kind === "ALLOWLIST_KIND_DOMAIN" && (
        <p className="muted">
          A domain allows every address at that domain, including ones created later.
        </p>
      )}
      {error && <p className="ds-form-error" role="alert">{error}</p>}

      {pendingRemove && (
        <ConfirmDialog
          title={`Remove "${pendingRemove.value}"?`}
          message={
            pendingRemove.kind === "ALLOWLIST_KIND_DOMAIN"
              ? `Remove domain "${pendingRemove.value}" from the outside-approver allowlist? Agents will no longer be able to send new approvals to addresses at that domain.`
              : `Remove "${pendingRemove.value}" from the outside-approver allowlist? Agents will no longer be able to send new approvals to this address.`
          }
          confirmLabel="Remove"
          busy={removingId === pendingRemove.entryId}
          onCancel={() => setPendingRemove(null)}
          onConfirm={() => void remove(pendingRemove.entryId)}
        />
      )}
    </section>
  );
}
