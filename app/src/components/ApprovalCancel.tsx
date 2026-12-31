"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import ConfirmDialog from "./ConfirmDialog";

// ApprovalCancel withdraws one pending approval from its own page, through the
// same route the approvals list uses, then re-renders the page with the new status.
export default function ApprovalCancel({ approvalId }: { approvalId: string }) {
  const router = useRouter();
  const [busy, setBusy] = useState(false);
  const [confirmOpen, setConfirmOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function cancel() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(`/api/approvals/${encodeURIComponent(approvalId)}/cancel`, { method: "POST" });
      if (res.status === 409) {
        setError("This request is no longer pending.");
      } else if (!res.ok) {
        setError("Could not withdraw the request.");
      }
      router.refresh();
    } catch {
      setError("Could not withdraw the request.");
    } finally {
      setBusy(false);
      setConfirmOpen(false);
    }
  }

  return (
    <>
      <button
        className="btn danger small"
        type="button"
        onClick={() => setConfirmOpen(true)}
        disabled={busy}
      >
        {busy ? "Withdrawing…" : "Withdraw"}
      </button>
      {error && <div className="ds-form-error" role="alert">{error}</div>}
      {confirmOpen && (
        <ConfirmDialog
          title="Withdraw this request?"
          message="Withdraw this approval request? Approvers will no longer be able to answer it."
          confirmLabel="Withdraw"
          busy={busy}
          onCancel={() => setConfirmOpen(false)}
          onConfirm={() => void cancel()}
        />
      )}
    </>
  );
}
