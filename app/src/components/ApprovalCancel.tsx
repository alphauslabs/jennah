"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";

// ApprovalCancel withdraws one pending approval from its own page, through the
// same route the approvals list uses, then re-renders the page with the new status.
export default function ApprovalCancel({ approvalId }: { approvalId: string }) {
  const router = useRouter();
  const [busy, setBusy] = useState(false);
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
    } finally {
      setBusy(false);
    }
  }

  return (
    <>
      <button className="btn danger small" type="button" onClick={cancel} disabled={busy}>
        {busy ? "Withdrawing…" : "Withdraw"}
      </button>
      {error && <div className="ds-form-error" role="alert">{error}</div>}
    </>
  );
}
