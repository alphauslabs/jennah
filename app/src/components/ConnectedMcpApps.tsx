"use client";

import { useState } from "react";
import ConfirmDialog from "@/components/ConfirmDialog";
import { showToast } from "@/lib/toast";
import {
  applyGrantRevoked,
  grantDisplayName,
  isGrantActive,
  revokeGrantErrorMessage,
  type OAuthGrantSummary,
} from "@/lib/oauthgrants";

export default function ConnectedMcpApps({
  initialGrants,
  canViewEnterprise = false,
}: {
  initialGrants: OAuthGrantSummary[];
  canViewEnterprise?: boolean;
}) {
  const [grants, setGrants] = useState<OAuthGrantSummary[]>(initialGrants);
  const [showEnterprise, setShowEnterprise] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const [pendingRevoke, setPendingRevoke] = useState<OAuthGrantSummary | null>(null);
  const [loadingList, setLoadingList] = useState(false);
  const [error, setError] = useState<string | null>(null);

  async function toggleEnterprise(next: boolean) {
    setShowEnterprise(next);
    setLoadingList(true);
    setError(null);
    try {
      const qs = next ? "?enterprise=true" : "";
      const res = await fetch(`/api/oauth/grants${qs}`);
      let body: { grants?: OAuthGrantSummary[]; message?: string } | null = null;
      try {
        body = await res.json();
      } catch {
        // non-JSON
      }
      if (!res.ok || !Array.isArray(body?.grants)) {
        setError(body?.message || `Could not load connected apps (${res.status}).`);
        return;
      }
      setGrants(body.grants);
    } catch {
      setError("Could not load connected apps. Please try again.");
    } finally {
      setLoadingList(false);
    }
  }

  async function revoke(grantId: string) {
    if (busyId) return;
    setBusyId(grantId);
    setError(null);
    try {
      const res = await fetch(`/api/oauth/grants/${encodeURIComponent(grantId)}/revoke`, {
        method: "POST",
      });
      let body: { revokedAt?: string; message?: string } | null = null;
      try {
        body = await res.json();
      } catch {
        // non-JSON
      }
      if (!res.ok) {
        setError(revokeGrantErrorMessage(res.status, body));
        return;
      }
      setGrants((prev) =>
        applyGrantRevoked(prev, grantId, body?.revokedAt || new Date().toISOString()),
      );
      showToast("Connected app revoked");
    } catch {
      setError("Could not revoke connected app. Please try again.");
    } finally {
      setBusyId(null);
      setPendingRevoke(null);
    }
  }

  return (
    <section className="card" style={{ marginTop: 20 }}>
      <div style={{ display: "flex", justifyContent: "space-between", alignItems: "center", gap: 12 }}>
        <div>
          <h2>Connected MCP apps</h2>
          <p className="muted">
            OAuth apps authorized to reach Jennah&apos;s remote <code>/mcp</code> endpoint.
            Revoking an app invalidates its tokens immediately.
          </p>
        </div>
        {canViewEnterprise && (
          <label className="muted" style={{ display: "flex", gap: 6, alignItems: "center", whiteSpace: "nowrap" }}>
            <input
              type="checkbox"
              checked={showEnterprise}
              disabled={loadingList}
              onChange={(e) => toggleEnterprise(e.target.checked)}
            />
            <span>All enterprise apps</span>
          </label>
        )}
      </div>

      {error && (
        <div className="error" role="alert" style={{ marginTop: 12 }}>
          {error}
        </div>
      )}

      {grants.length === 0 ? (
        <p className="muted" style={{ marginTop: 12 }}>
          No connected MCP apps yet.
        </p>
      ) : (
        <div style={{ marginTop: 12, display: "grid", gap: 12 }}>
          {grants.map((g) => {
            const active = isGrantActive(g);
            return (
              <div
                key={g.grantId}
                style={{
                  display: "flex",
                  justifyContent: "space-between",
                  alignItems: "flex-start",
                  gap: 12,
                  padding: "12px 0",
                  borderTop: "1px solid var(--border, #e5e7eb)",
                }}
              >
                <div>
                  <div>
                    <strong>{grantDisplayName(g)}</strong>{" "}
                    <span className="muted">{active ? "Active" : "Revoked"}</span>
                  </div>
                  <div className="muted" style={{ fontSize: 13 }}>
                    Scopes: {g.scopes.join(", ") || "none"}
                  </div>
                  {g.memoryScope && (
                    <div className="muted" style={{ fontSize: 13 }}>
                      Memory target: <code>{g.memoryScope}</code>
                    </div>
                  )}
                  {g.approvers.length > 0 && (
                    <div className="muted" style={{ fontSize: 13 }}>
                      Approvers: {g.approvers.join(", ")} ({g.quorum || "any"})
                    </div>
                  )}
                </div>
                {active && (
                  <button
                    type="button"
                    className="btn danger small"
                    disabled={busyId !== null}
                    onClick={() => setPendingRevoke(g)}
                  >
                    {busyId === g.grantId ? "Revoking…" : "Revoke"}
                  </button>
                )}
              </div>
            );
          })}
        </div>
      )}

      {pendingRevoke && (
        <ConfirmDialog
          title={`Revoke "${grantDisplayName(pendingRevoke)}"?`}
          message={`Revoke OAuth access for "${grantDisplayName(pendingRevoke)}"? Its tokens will be invalidated immediately.`}
          confirmLabel="Revoke app"
          busy={busyId === pendingRevoke.grantId}
          onCancel={() => setPendingRevoke(null)}
          onConfirm={() => void revoke(pendingRevoke.grantId)}
        />
      )}
    </section>
  );
}
