"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import type { DeletionReceipt } from "@/lib/backend";
import { fmtDateLocal } from "@/lib/format";
import { showToast } from "@/lib/toast";

// DestroyDataset is the danger-zone control on a dataset's detail page, matching
// DestroyScope on /memories/[id] and /subjects/[id].
//
// NO EFFECTS, deliberately. This component runs no `useEffect`, so mounting it,
// re-rendering it, or navigating back to the page cannot issue a request. The
// destruction happens only in `destroy`, from an explicit click, after the
// typed-ID gate is armed.
export default function DestroyDataset({
  datasetId,
}: {
  datasetId: string;
}) {
  const router = useRouter();
  const [confirming, setConfirming] = useState(false);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [receipt, setReceipt] = useState<DeletionReceipt | null>(null);

  const armed = typed.trim() === datasetId;

  async function destroy() {
    if (busy || !armed) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/datasets/${encodeURIComponent(datasetId)}`, {
        method: "DELETE",
      });
      if (res.status === 404) {
        setError(
          "This dataset could not be deleted — it may already have been deleted, or your access to it may have been withdrawn.",
        );
        setBusy(false);
        return;
      }
      if (res.status === 403) {
        setError("You do not have permission to delete this dataset.");
        setBusy(false);
        return;
      }
      if (!res.ok) {
        throw new Error(`delete failed (${res.status})`);
      }
      const j = (await res.json().catch(() => ({}))) as { receipt?: DeletionReceipt };
      setReceipt(j.receipt ?? { deletedAt: "" });
      showToast(`Dataset "${datasetId}" deleted`);
    } catch {
      setError("Could not delete the dataset. Please try again.");
      setBusy(false);
    }
  }

  // The receipt REPLACES the control once the erasure commits, rather than the page
  // navigating away immediately. The commit instant is the platform's only
  // attestation that the teardown happened, and it exists in this one response.
  if (receipt) {
    return (
      <section className="card danger-zone">
        <h2>Erased</h2>
        <p style={{ marginTop: 0 }}>
          {/* The receipt reports when the teardown committed and nothing more.
              Do NOT reconstruct a table or row count from the catalog here: a
              figure the console assembled itself would read as platform-attested
              evidence of an erasure the platform did not attest to. */}
          Deleted <code>{datasetId}</code>. Every table it held was dropped
          {receipt.deletedAt ? ` at ${fmtDateLocal(receipt.deletedAt)}` : ""}.
        </p>
        <button className="btn" type="button" onClick={() => router.push("/datasets")}>
          Back to datasets
        </button>
      </section>
    );
  }

  return (
    <section className="card danger-zone">
      <h2>Delete dataset</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        Permanently deletes this dataset and drops every table and row it holds.
        This cannot be undone.
      </p>

      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
          {error}
        </div>
      )}

      {!confirming ? (
        <button className="btn danger" type="button" onClick={() => setConfirming(true)}>
          Delete dataset
        </button>
      ) : (
        <div>
          <p className="muted" style={{ marginTop: 0 }}>
            Confirm the dataset ID, location, and creation time above belong to the
            dataset you intend to erase, then type its ID below to unlock the button.
          </p>
          <label className="field" style={{ marginBottom: 12 }}>
            <span className="field-label">
              Type <code>{datasetId}</code> to unlock
            </span>
            <input
              className="input"
              type="text"
              placeholder={datasetId}
              value={typed}
              onChange={(e) => setTyped(e.target.value)}
              autoComplete="off"
              autoFocus
            />
          </label>
          <div className="row" style={{ padding: 0, borderTop: 0, gap: 8 }}>
            <button
              className="btn danger"
              type="button"
              onClick={destroy}
              disabled={busy || !armed}
              style={{ display: "inline-flex", alignItems: "center", gap: 8 }}
            >
              {busy && (
                <span
                  className="spinner"
                  role="status"
                  aria-label="Deleting dataset"
                  style={{
                    width: 14,
                    height: 14,
                    borderColor: "rgba(255, 255, 255, 0.35)",
                    borderTopColor: "var(--danger-solid-ink)",
                  }}
                />
              )}
              {busy ? "Deleting" : "Delete permanently"}
            </button>
            <button
              className="btn small"
              type="button"
              onClick={() => {
                setConfirming(false);
                setTyped("");
                setError(null);
              }}
              disabled={busy}
            >
              Cancel
            </button>
          </div>
        </div>
      )}
    </section>
  );
}
