"use client";

import { useEffect, useState } from "react";
import CopyBlock from "@/components/CopyBlock";
import ConfirmDialog from "@/components/ConfirmDialog";
import LocalTime from "@/components/LocalTime";
import { showToast } from "@/lib/toast";
import type { EnterpriseDomain } from "@/lib/backend";

interface Props {
  initialDomains: EnterpriseDomain[];
  loadError: boolean;
  planIncludesIt: boolean;
  billingHref?: string;
  onCountChange?: (count: number) => void;
}

export default function EnterpriseDomains({
  initialDomains,
  loadError,
  planIncludesIt,
  billingHref,
  onCountChange,
}: Props) {
  const [domains, setDomains] = useState<EnterpriseDomain[]>(initialDomains);

  useEffect(() => {
    onCountChange?.(domains.length);
  }, [domains.length, onCountChange]);
  const [input, setInput] = useState("");
  const [busyId, setBusyId] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [verifyErrors, setVerifyErrors] = useState<Record<string, string>>({});

  async function addDomain(e: React.FormEvent) {
    e.preventDefault();
    const trimmed = input.trim();
    if (!trimmed || adding) return;
    setError(null);
    setAdding(true);
    try {
      const res = await fetch("/api/enterprise/domains", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ domain: trimmed }),
      });
      const j = (await res.json().catch(() => ({}))) as { domain?: EnterpriseDomain; message?: string; error?: string };
      if (!res.ok || !j.domain) {
        throw new Error(j.message || `Could not add domain (${res.status}).`);
      }
      setDomains((prev) => [...prev, j.domain!]);
      setInput("");
      showToast(`Domain "${j.domain.domain}" added`);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not add domain.");
    } finally {
      setAdding(false);
    }
  }

  async function verifyDomain(d: EnterpriseDomain) {
    if (busyId) return;
    setVerifyErrors((prev) => {
      const next = { ...prev };
      delete next[d.domainId];
      return next;
    });
    setBusyId(d.domainId);
    try {
      const res = await fetch(`/api/enterprise/domains/${encodeURIComponent(d.domainId)}/verify`, {
        method: "POST",
      });
      const j = (await res.json().catch(() => ({}))) as { domain?: EnterpriseDomain; message?: string };
      if (!res.ok || !j.domain) {
        throw new Error(j.message || "DNS verification failed. Confirm the TXT record is published and retry.");
      }
      setDomains((prev) => prev.map((row) => (row.domainId === d.domainId ? j.domain! : row)));
      showToast(`Domain "${j.domain.domain}" verified`);
    } catch (err) {
      setVerifyErrors((prev) => ({
        ...prev,
        [d.domainId]: err instanceof Error ? err.message : "DNS verification failed.",
      }));
    } finally {
      setBusyId(null);
    }
  }

  const [pendingRemove, setPendingRemove] = useState<EnterpriseDomain | null>(null);

  async function executeRemoveDomain(d: EnterpriseDomain) {
    if (busyId) return;
    setPendingRemove(null);
    setError(null);
    setBusyId(d.domainId);
    try {
      const res = await fetch(`/api/enterprise/domains/${encodeURIComponent(d.domainId)}`, {
        method: "DELETE",
      });
      if (!res.ok) {
        const j = (await res.json().catch(() => ({}))) as { message?: string };
        throw new Error(j.message || `Could not remove domain (${res.status}).`);
      }
      setDomains((prev) => prev.filter((row) => row.domainId !== d.domainId));
      showToast(`Domain "${d.domain}" removed`);
      setVerifyErrors((prev) => {
        const next = { ...prev };
        delete next[d.domainId];
        return next;
      });
    } catch (err) {
      setError(err instanceof Error ? err.message : "Could not remove domain.");
    } finally {
      setBusyId(null);
    }
  }

  function removeDomain(d: EnterpriseDomain) {
    if (busyId) return;
    setPendingRemove(d);
  }

  return (
    <section className="card">
      <h2>Verified email domains</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        Let colleagues with matching Google Workspace accounts discover and explicitly join this enterprise as{" "}
        <code>member</code> after you prove domain ownership via DNS TXT.
      </p>

      {!planIncludesIt && (
        <div className="notice-box" style={{ marginBottom: 16 }}>
          <p style={{ margin: 0 }}>
            Verified-domain self-join requires a paid plan (<code>pro</code>, <code>scale</code>,{" "}
            <code>team</code>, or <code>enterprise</code>).{" "}
            {billingHref ? (
              <a href={billingHref}>Upgrade your plan</a>
            ) : (
              "Upgrade your plan in billing"
            )}{" "}
            to add or verify domains. You can still inspect and remove any previously configured domains below.
          </p>
        </div>
      )}

      {planIncludesIt && (
        <form className="key-create" onSubmit={addDomain}>
          <input
            className="input"
            type="text"
            placeholder="company.com"
            value={input}
            onChange={(e) => setInput(e.target.value)}
            disabled={adding}
            aria-label="Email domain"
          />
          <button className="btn primary" type="submit" disabled={adding || !input.trim()}>
            {adding ? "Adding…" : "Add domain"}
          </button>
        </form>
      )}

      {error && <p className="auth-error" role="alert">{error}</p>}
      {loadError && <p className="muted">Could not load verified email domains right now.</p>}

      {!loadError && domains.length === 0 && (
        <p className="muted" style={{ marginBottom: 0 }}>
          No email domains configured yet.
        </p>
      )}

      {domains.map((d) => (
        <div
          key={d.domainId}
          style={{
            borderTop: "1px solid var(--border, #e5e7eb)",
            paddingTop: 12,
            marginTop: 12,
          }}
        >
          <div className="row">
            <div>
              <div style={{ fontWeight: 600 }}>
                {d.domain}{" "}
                <span className={d.status === "verified" ? "tag tag-active" : "tag"}>
                  {d.status}
                </span>
              </div>
              {d.status === "verified" && d.verifiedAt && (
                <p className="muted" style={{ margin: 0 }}>
                  Verified <LocalTime iso={d.verifiedAt} />
                </p>
              )}
            </div>
            <div style={{ display: "flex", gap: 8 }}>
              {d.status !== "verified" && planIncludesIt && (
                <button
                  className="btn primary small"
                  type="button"
                  onClick={() => verifyDomain(d)}
                  disabled={busyId !== null}
                >
                  {busyId === d.domainId ? "Verifying…" : "Verify"}
                </button>
              )}
              <button
                className="btn danger small"
                type="button"
                onClick={() => removeDomain(d)}
                disabled={busyId !== null}
              >
                Remove
              </button>
            </div>
          </div>

          {d.status !== "verified" && (
            <div style={{ marginTop: 8 }}>
              <p className="muted" style={{ marginBottom: 4 }}>
                Publish this DNS TXT record:
              </p>
              <p className="muted" style={{ margin: "0 0 4px" }}>Host</p>
              <CopyBlock code={d.txtHost} wrap />
              {d.txtValue && (
                <>
                  <p className="muted" style={{ margin: "8px 0 4px" }}>Value</p>
                  <CopyBlock code={d.txtValue} wrap />
                </>
              )}
              {verifyErrors[d.domainId] && (
                <p className="auth-error" role="alert" style={{ marginTop: 8, marginBottom: 0 }}>
                  {verifyErrors[d.domainId]}
                </p>
              )}
            </div>
          )}
        </div>
      ))}

      {pendingRemove && (
        <ConfirmDialog
          title={`Remove "${pendingRemove.domain}"?`}
          message={`Remove verified domain "${pendingRemove.domain}"? Future self-joins stop; existing members stay.`}
          confirmLabel="Remove domain"
          busy={busyId === pendingRemove.domainId}
          onCancel={() => setPendingRemove(null)}
          onConfirm={() => void executeRemoveDomain(pendingRemove)}
        />
      )}
    </section>
  );
}
