"use client";

import { useEffect, useState } from "react";
import ConfirmDialog from "@/components/ConfirmDialog";
import DeleteIconButton from "@/components/DeleteIconButton";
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
      <p className="muted team-card-sub" style={{ marginTop: 0 }}>
        Your <strong>members are always addressable</strong> and need no entry here. This list is
        only for people outside the enterprise — add an address or whole domain before an agent
        can ask them to approve anything.
      </p>

      {canManage && (
        <form className="team-inline-form" onSubmit={add}>
          <Select
            size="small"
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
          <button className="btn primary small" type="submit" disabled={busy || !value.trim()}>
            {busy ? "Adding…" : "Allow"}
          </button>
        </form>
      )}
      {/* A domain entry admits addresses that do not exist yet, which is a bigger
          grant than it looks. Said here rather than in a tooltip nobody opens. */}
      {canManage && kind === "ALLOWLIST_KIND_DOMAIN" && (
        <p className="muted" style={{ margin: "-6px 0 14px", fontSize: 12.5 }}>
          A domain allows every address at that domain, including ones created later.
        </p>
      )}
      {error && (
        <p className="ds-form-error" role="alert" style={{ marginTop: 0, marginBottom: 12 }}>
          {error}
        </p>
      )}

      {entries.length === 0 ? (
        <div className="ds-empty-panel">
          <p style={{ margin: "0 0 6px" }}>
            <strong>No outside approvers</strong>
          </p>
          <p className="muted" style={{ margin: 0, fontSize: 13 }}>
            Approval requests can only be sent to members of this enterprise.
          </p>
        </div>
      ) : (
        <div className="table">
          <div className="table-head approver-cols">
            <span>Allowed</span>
            <span>Kind</span>
            <span />
          </div>
          {entries.map((e) => (
            <div key={e.entryId} className="table-row approver-cols">
              <span style={{ fontWeight: 500 }}>{e.value}</span>
              <span>
                <span className="tag">
                  {e.kind === "ALLOWLIST_KIND_DOMAIN" ? "Whole domain" : "One address"}
                </span>
              </span>
              <div className="ap-actions">
                {canManage && (
                  <DeleteIconButton
                    label={`Remove ${e.value}`}
                    disabled={removingId !== null}
                    busy={removingId === e.entryId}
                    onClick={() => setPendingRemove(e)}
                  />
                )}
              </div>
            </div>
          ))}
        </div>
      )}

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
