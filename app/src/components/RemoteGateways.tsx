"use client";

import { useState } from "react";
import CopyBlock from "@/components/CopyBlock";
import FormDialog from "@/components/FormDialog";
import GatewayTopology from "@/components/GatewayTopology";
import LocalTime from "@/components/LocalTime";
import SecretDialog from "@/components/SecretDialog";
import Select from "@/components/Select";
import { showToast } from "@/lib/toast";
import {
  GATEWAY_GUIDE_URL,
  GATEWAY_MODULES,
  formatGatewayVersion,
  gatewayModuleURL,
  remoteGatewayHost,
  showRemoteGatewayGuide,
  visibleGatewayTokens,
  type GatewayApiKeyRef,
  type GatewayCustomRange,
  type GatewayEffect,
  type GatewayToken,
  type GatewayTokenKind,
  type GatewayUsage,
  type GatewayWindowRange,
} from "@/lib/gateway";

// RemoteGateways lists the tokens that agentgateway instances in the customer's
// own network sign in with, and shows a setup guide until an active token exists.
export default function RemoteGateways({
  tokens,
  onTokens,
  loadFailed,
  controlPlaneEndpoint,
  otlpHttpEndpoint = "",
  maxTokens,
  maxOtlpTokens = 0,
  canCreate,
  canRevoke,
  usage = null,
  usageLoading = false,
  range = "mtd",
  customRange,
  eventRetentionDays = 90,
  onRangeChange,
  canReadEvents = false,
  apiKeys = [],
  otlpEnabled = false,
  defaultEffect = "allow",
  policyCount = 0,
  budgetCount = 0,
  onViewEvents,
}: {
  tokens: GatewayToken[];
  onTokens: (next: GatewayToken[]) => void;
  loadFailed: boolean;
  controlPlaneEndpoint: string;
  otlpHttpEndpoint?: string;
  // The plan's limit on active inline gateway tokens, or 0 when none applies.
  maxTokens: number;
  // The plan's limit on active OTLP sink tokens, or 0 when none applies.
  maxOtlpTokens?: number;
  canCreate: boolean;
  canRevoke: boolean;
  usage?: GatewayUsage | null;
  usageLoading?: boolean;
  range?: GatewayWindowRange;
  customRange?: GatewayCustomRange;
  eventRetentionDays?: number;
  onRangeChange?: (r: GatewayWindowRange) => void;
  canReadEvents?: boolean;
  apiKeys?: GatewayApiKeyRef[];
  otlpEnabled?: boolean;
  defaultEffect?: GatewayEffect;
  policyCount?: number;
  budgetCount?: number;
  onViewEvents?: (tokenId: string) => void;
}) {
  const [name, setName] = useState("");
  const [kind, setKind] = useState<GatewayTokenKind>("gateway");
  const [createOpen, setCreateOpen] = useState(false);
  const [createError, setCreateError] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [created, setCreated] = useState<{ name: string; kind: GatewayTokenKind; rawToken: string } | null>(null);
  const [confirming, setConfirming] = useState("");
  // Revoked tokens are hidden by default: revocation is a soft state retained
  // for auditability, so hiding them keeps active gateways clear while keeping
  // revoked rows one click away.
  const [showRevoked, setShowRevoked] = useState(false);
  // Counted from the list, so it follows creates and revokes on this page.
  const active = tokens.filter((t) => !t.revokedAt).length;
  const activeGateways = tokens.filter((t) => !t.revokedAt && t.kind !== "otlp").length;
  const activeOtlp = tokens.filter((t) => !t.revokedAt && t.kind === "otlp").length;
  const revokedCount = tokens.length - active;
  const visibleTokens = visibleGatewayTokens(tokens, showRevoked);
  const hasVersion = visibleTokens.some((t) => t.kind !== "otlp" && Boolean(t.lastSeenVersion));
  const atGatewayLimit = maxTokens > 0 && activeGateways >= maxTokens;
  const atOtlpLimit = maxOtlpTokens > 0 && activeOtlp >= maxOtlpTokens;
  const atSelectedLimit = kind === "otlp" ? atOtlpLimit : atGatewayLimit;
  const { host, tls } = remoteGatewayHost(controlPlaneEndpoint);

  function openCreate() {
    setConfirming("");
    if (atGatewayLimit && !atOtlpLimit) {
      setKind("otlp");
    } else if (!atGatewayLimit && atOtlpLimit) {
      setKind("gateway");
    }
    setName("");
    setCreateError("");
    setCreateOpen(true);
  }

  async function create(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    setCreateError("");
    setError("");
    setBusy(true);
    try {
      const res = await fetch("/api/gateway/tokens", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: name.trim(), kind }),
      });
      const body = (await res.json().catch(() => ({}))) as {
        token?: GatewayToken;
        rawToken?: string;
        message?: string;
      };
      if (!res.ok || !body.token || !body.rawToken) {
        setCreateError(body.message || "Failed to create the token.");
        return;
      }
      setCreateOpen(false);
      setCreated({
        name: body.token.name,
        kind: body.token.kind === "otlp" ? "otlp" : "gateway",
        rawToken: body.rawToken,
      });
      onTokens([body.token, ...tokens]);
      setName("");
    } catch {
      setCreateError("Failed to create the token.");
    } finally {
      setBusy(false);
    }
  }

  async function revoke(t: GatewayToken) {
    setError("");
    setBusy(true);
    try {
      const res = await fetch(`/api/gateway/tokens/${encodeURIComponent(t.tokenId)}`, { method: "DELETE" });
      if (!res.ok) {
        setError(`Failed to revoke ${t.name}. It is still active.`);
        return;
      }
      // Revoked now, or already revoked elsewhere: either way it is not active.
      onTokens(
        tokens.map((x) => (x.tokenId === t.tokenId ? { ...x, revokedAt: x.revokedAt || new Date().toISOString() } : x)),
      );
      setConfirming("");
      showToast(`Revoked gateway token "${t.name}"`);
    } catch {
      setError(`Failed to revoke ${t.name}. It is still active.`);
    } finally {
      setBusy(false);
    }
  }

  return (
    <div>
      {!loadFailed && (
        <GatewayTopology
          tokens={tokens}
          showRevoked={showRevoked}
          byGateway={usage?.byGateway ?? []}
          apiKeys={apiKeys}
          controlPlaneEndpoint={controlPlaneEndpoint}
          otlpEnabled={otlpEnabled}
          defaultEffect={defaultEffect}
          policyCount={policyCount}
          budgetCount={budgetCount}
          maxTokens={maxTokens}
          maxOtlpTokens={maxOtlpTokens}
          range={range}
          customRange={customRange}
          eventRetentionDays={eventRetentionDays}
          rangeLoading={usageLoading}
          onRangeChange={onRangeChange}
          canReadEvents={canReadEvents}
          onViewEvents={onViewEvents}
        />
      )}
      {showRemoteGatewayGuide(tokens, loadFailed) && (
        <section className="card gw-start">
          <h2>Set up a remote gateway</h2>
          <p className="muted" style={{ marginTop: 0 }}>
            No active remote gateways yet. Run <code>agentgateway</code> in your own network so prompts, replies,
            and provider keys stay there while Jennah checks policies, approvals, and budgets.
          </p>
          {!controlPlaneEndpoint && (
            <div className="gw-notice">
              This deployment has no public gateway address set, so local gateways use <code>{host}</code>. Set{" "}
              <code>gateway.publicControlPlaneURL</code> to the address remote gateways can reach.
            </div>
          )}
          <ol className="gw-start-steps">
            <li>
              <strong>Create a gateway token</strong> below, one per gateway, so you can tell their traffic apart and
              revoke one on its own.
            </li>
            <li>
              <strong>Configure and run <code>agentgateway</code></strong> using the{" "}
              <a href={GATEWAY_GUIDE_URL} target="_blank" rel="noreferrer">
                gateway guide
              </a>{" "}
              (Amazon Bedrock, GCP Vertex AI, Azure OpenAI / AI Foundry, Gemini, OpenAI, Anthropic, and MCP routes). Point <code>host</code> at{" "}
              <code>{host}</code> ({tls ? "gRPC over TLS" : "gRPC"}) and keep <code>failureMode: deny</code>.
            </li>
            <li>
              <strong>Deploy in your cloud</strong> with the Terraform modules:
              <ul className="muted" style={{ marginTop: 6, marginBottom: 0, fontSize: 13 }}>
                {GATEWAY_MODULES.map((m) => (
                  <li key={m.path}>
                    <strong>{m.cloud}:</strong>{" "}
                    <a href={gatewayModuleURL(m.path)} target="_blank" rel="noreferrer">
                      <code>{m.path}</code>
                    </a>
                    , {m.runs}.
                  </li>
                ))}
              </ul>
            </li>
          </ol>
        </section>
      )}
      <section className="card">
        <div className="gw-card-head">
          <h2>Remote gateways</h2>
          {canCreate && (!atGatewayLimit || !atOtlpLimit) && (
            <button type="button" className="btn primary small" disabled={busy} onClick={openCreate}>
              Create token
            </button>
          )}
        </div>
      <p className="muted" style={{ marginTop: 0 }}>
        Run <code>agentgateway</code> in your own network and have it check each request with Jennah. Create one
        token per gateway, so you can tell their traffic apart and revoke one on its own. Tokens do not expire.
        {otlpHttpEndpoint && (
          <>
            {" "}You can also mint a dedicated token for passive OTLP telemetry sinks pointed at{" "}
            <code>{otlpHttpEndpoint}</code> (<code>/v1/traces</code>, <code>/v1/logs</code>, and{" "}
            <code>/v1/metrics</code>).
          </>
        )}
      </p>

      {error && <div className="gw-error" role="alert">{error}</div>}

      {loadFailed ? (
        <p className="gw-error" role="alert">Gateway tokens could not be loaded. Reload the page to try again.</p>
      ) : tokens.length === 0 ? (
        <p className="muted">No gateway tokens yet.</p>
      ) : (
        <>
          {revokedCount > 0 && (
            <div className="gw-list-bar">
              <button
                type="button"
                className={`btn small${showRevoked ? " is-on" : ""}`}
                aria-pressed={showRevoked}
                onClick={() => setShowRevoked((s) => !s)}
              >
                {showRevoked ? "Hide" : "Show"} revoked ({revokedCount})
              </button>
            </div>
          )}
          {visibleTokens.length === 0 ? (
            <p className="muted">
              No active remote gateways. Show revoked to review previously revoked tokens.
            </p>
          ) : (
            <div className="gw-table-wrap" style={{ marginBottom: 16 }}>
              <table className="gw-table">
                <thead>
                  <tr>
                    <th>Name</th>
                    <th>Type</th>
                    <th>Token</th>
                    <th>Status</th>
                    {hasVersion && <th>Version</th>}
                    <th>Created</th>
                    <th>Last used</th>
                    {canRevoke && <th>Actions</th>}
                  </tr>
                </thead>
                <tbody>
                  {visibleTokens.map((t) => (
                    <tr key={t.tokenId}>
                      <td>{t.name}</td>
                      <td style={{ whiteSpace: "nowrap" }}>
                        <span className={`gw-pill ${t.kind === "otlp" ? "gw-pill-muted" : "gw-pill-allow"}`}>
                          {t.kind === "otlp" ? "OTLP sink" : "Gateway"}
                        </span>
                      </td>
                      <td><code>jennah_gw_...{t.last4}</code></td>
                      <td>
                        <span className={`gw-pill ${t.revokedAt ? "gw-pill-muted" : "gw-pill-allow"}`}>
                          {t.revokedAt ? "revoked" : "active"}
                        </span>
                      </td>
                      {hasVersion && (
                        <td style={{ whiteSpace: "nowrap" }}>
                          {t.kind !== "otlp" && t.lastSeenVersion ? <code>{formatGatewayVersion(t.lastSeenVersion)}</code> : ""}
                        </td>
                      )}
                      <td style={{ whiteSpace: "nowrap" }}><LocalTime iso={t.createdAt} /></td>
                      <td style={{ whiteSpace: "nowrap" }}>{t.lastUsedAt ? <LocalTime iso={t.lastUsedAt} /> : "never"}</td>
                      {canRevoke && (
                        <td>
                          {t.revokedAt ? null : confirming === t.tokenId ? (
                            <>
                              <div style={{ fontSize: 12.5, marginBottom: 6 }}>
                                This gateway stops being accepted. This cannot be undone.
                              </div>
                              <button type="button" className="btn small danger" disabled={busy} onClick={() => revoke(t)}>
                                {busy ? "Revoking..." : `Revoke ${t.name}`}
                              </button>{" "}
                              <button type="button" className="btn small" disabled={busy} onClick={() => setConfirming("")}>
                                Cancel
                              </button>
                            </>
                          ) : (
                            <button
                              type="button"
                              className="btn small danger"
                              disabled={busy}
                              aria-label={`Revoke ${t.name}`}
                              onClick={() => setConfirming(t.tokenId)}
                            >
                              Revoke
                            </button>
                          )}
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      )}

      {(maxTokens > 0 || maxOtlpTokens > 0) && !loadFailed && (
        <p className="muted" style={{ fontSize: 13 }}>
          {maxTokens > 0 && (
            <>
              {activeGateways} of {maxTokens} active gateway tokens
            </>
          )}
          {maxTokens > 0 && maxOtlpTokens > 0 && " | "}
          {maxOtlpTokens > 0 && (
            <>
              {activeOtlp} of {maxOtlpTokens} active OTLP sink tokens
            </>
          )}
          {" "}that your plan allows.
          {atSelectedLimit && " Revoke one of that type, or move to a plan with more."}
        </p>
      )}

      {canCreate && createOpen && (
        <FormDialog
          title="Create gateway token"
          subtitle="Tokens do not expire. The plaintext token is shown once right after creation."
          busy={busy && !confirming}
          onClose={() => setCreateOpen(false)}
        >
          {createError && <div className="gw-error" role="alert">{createError}</div>}
          <form onSubmit={create}>
            <div className="gw-form-grid">
              <div className="gw-field">
                <label htmlFor="gw-tok-kind">Token type</label>
                <Select
                  id="gw-tok-kind"
                  className="gw-select"
                  value={kind}
                  onChange={(v) => setKind(v === "otlp" ? "otlp" : "gateway")}
                  options={[
                    { value: "gateway", label: "Remote gateway (agentgateway)" },
                    { value: "otlp", label: "OTLP telemetry sink (observe-only)" },
                  ]}
                />
              </div>
              <div className="gw-field">
                <label htmlFor="gw-tok-name">Token name</label>
                <input
                  id="gw-tok-name"
                  className="gw-input"
                  required
                  data-autofocus
                  placeholder={kind === "otlp" ? "anthropic-otlp" : "aws-vpc-prod"}
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                />
              </div>
            </div>
            {atSelectedLimit && (
              <p className="muted" style={{ fontSize: 13, margin: "0 0 8px" }}>
                You are at your plan limit for this token type. Revoke one or choose the other type.
              </p>
            )}
            <div className="form-dialog-actions">
              <button
                type="button"
                className="btn small"
                disabled={busy && !confirming}
                onClick={() => setCreateOpen(false)}
              >
                Cancel
              </button>
              <button
                type="submit"
                className="btn primary small"
                disabled={busy || !name.trim() || atSelectedLimit}
              >
                {busy && !confirming ? "Creating…" : "Create token"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}

      {created && (
        <SecretDialog title={`Token for ${created.name}`} secret={created.rawToken} wrap onClose={() => setCreated(null)}>
          {created.kind === "otlp" ? (
            <div className="muted" style={{ marginTop: 0, fontSize: 13 }}>
              <p style={{ marginTop: 0 }}>
                This token is <strong>ingest-only</strong>: it can send OTLP traces, logs, and metrics, and cannot authorize inline <code>ext_authz</code> requests.
              </p>
              <CopyBlock
                wrap
                code={`export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT="${otlpHttpEndpoint || "https://jennah.alphaus.cloud"}"
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer ${created.rawToken}"`}
              />
            </div>
          ) : (
            <p className="muted" style={{ marginTop: 0 }}>
              Set it as <code>JENNAH_GATEWAY_TOKEN</code> where this gateway runs. See the{" "}
              <a href={GATEWAY_GUIDE_URL} target="_blank" rel="noreferrer">
                gateway guide
              </a>{" "}
              for configuration and deployment steps.
            </p>
          )}
        </SecretDialog>
      )}
      </section>
    </div>
  );
}

