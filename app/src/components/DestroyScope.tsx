"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import type { DeletionReceipt } from "@/lib/backend";
import { fmtDateLocal } from "@/lib/format";
import {
  erasureGate,
  erasureLimit,
  erasureReceipt,
  erasureScope,
  erasureUnavailable,
  isSubject,
  type ScopeKind,
} from "@/lib/memoryscopes";

// DestroyScope is the danger-zone control on a scope's detail page, for a scope of
// either kind. One control rather than two, because the operation is one operation:
// the cascade, the receipt, and the absence of an undo are identical, and the kind
// changes only what the copy has to say about consequences.
//
// WHAT IDENTIFIES THE TARGET. Not the id typed into the box below. The identification
// is the READ-BACK rendered above this card by the detail page: the kind, region and
// creation instant the platform holds for this scope. The mistake being guarded
// against is a wrong identifier that EXISTS, and retyping it repeats the mistake
// exactly; a read-back the caller can compare against is the only thing that catches
// it. The typed id is an arming gate, which is a different job, and the copy below is
// careful not to present it as the check.
//
// NO EFFECTS, deliberately. This component runs no `useEffect`, so mounting it,
// re-rendering it, or navigating back to the page cannot issue a request. The
// destruction happens only in `destroy`, from a click, after the gate is armed.
export default function DestroyScope({
  scopeId,
  kind,
  // Where to go once the caller dismisses the receipt. The listing the scope was
  // reached from: "/memories" for an agent workspace, "/subjects" for a subject.
  returnTo,
}: {
  scopeId: string;
  kind: ScopeKind;
  returnTo: string;
}) {
  const router = useRouter();
  const [confirming, setConfirming] = useState(false);
  const [typed, setTyped] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [receipt, setReceipt] = useState<DeletionReceipt | null>(null);

  const armed = typed.trim() === scopeId;
  const subject = isSubject(kind);
  const noun = subject ? "subject" : "agent workspace";
  const limit = erasureLimit(kind);

  async function destroy() {
    if (busy || !armed) return;
    setError(null);
    setBusy(true);
    try {
      const res = await fetch(`/api/scopes/${encodeURIComponent(scopeId)}`, {
        method: "DELETE",
      });
      // A 404 is NOT treated as the outcome that was asked for, and this is the one
      // place where that reading has to be resisted. The BFF route deliberately
      // answers 404 for a scope the caller cannot reach as well as for one that is
      // absent, so that it discloses no scope's existence; a receipt rendered here
      // would therefore attest an erasure to a caller whose delete was refused. No
      // receipt means no attestation, so say what is known instead.
      if (res.status === 404) {
        setError(erasureUnavailable(kind));
        setBusy(false);
        return;
      }
      if (!res.ok) {
        throw new Error(`delete failed (${res.status})`);
      }
      const j = (await res.json().catch(() => ({}))) as { receipt?: DeletionReceipt };
      setReceipt(j.receipt ?? { deletedAt: "" });
    } catch {
      setError(`Could not delete the ${noun}. Please try again.`);
      setBusy(false);
    }
  }

  // The receipt REPLACES the control once the erasure commits, rather than the page
  // navigating away the moment the request returns. The commit instant is the
  // platform's only attestation that the erasure happened, and a redirect that
  // discarded it would leave the caller with a row that vanished and no record: not
  // enough to answer with, if they are answering a request about a person.
  if (receipt) {
    return (
      <section className="card danger-zone">
        <h2>Erased</h2>
        <p style={{ marginTop: 0 }}>
          {erasureReceipt(kind, receipt.deletedAt ? fmtDateLocal(receipt.deletedAt) : "")}
        </p>
        {/* No counts here, and none reconstructed from anything read earlier: see
            lib/memoryscopes.erasureReceipt for why the platform makes no itemised
            claim and why the console must not appear to. */}
        {limit && (
          <p className="muted" style={{ marginTop: 0 }}>
            {limit}
          </p>
        )}
        <button className="btn" type="button" onClick={() => router.push(returnTo)}>
          Back to {subject ? "subjects" : "agents"}
        </button>
      </section>
    );
  }

  return (
    <section className="card danger-zone">
      <h2>Delete {noun}</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        {erasureScope(kind)}
      </p>
      {limit && (
        <p className="muted" style={{ marginTop: 0 }}>
          <strong>{limit}</strong>
        </p>
      )}

      {error && (
        <div className="auth-error" role="alert" style={{ marginBottom: 12 }}>
          {error}
        </div>
      )}

      {!confirming ? (
        <button className="btn danger" type="button" onClick={() => setConfirming(true)}>
          Delete {noun}
        </button>
      ) : (
        <div>
          <p className="muted" style={{ marginTop: 0 }}>
            {/* Names the read-back as the check, so the typing is not mistaken for
                it. A caller who typed the id from memory and never looked up has
                confirmed nothing. The sentence lives in lib/memoryscopes with the
                rest of the destruction copy, where a test can read it. */}
            {erasureGate(kind)}
          </p>
          <label className="field" style={{ marginBottom: 12 }}>
            <span className="field-label">
              Type <code>{scopeId}</code> to unlock
            </span>
            <input
              className="input"
              type="text"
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
                  aria-label={`Deleting ${noun}`}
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
