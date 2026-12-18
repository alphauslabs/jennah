"use client";

import { useState } from "react";
import CopyBlock from "@/components/CopyBlock";
import SecretDialog from "@/components/SecretDialog";
import {
  GATEWAY_MODULES,
  gatewayDockerRun,
  gatewayPort,
  gatewayModuleURL,
  remoteGatewayConfig,
  type GatewayToken,
} from "@/lib/gateway";

// RemoteGateways lists the tokens that agentgateway instances in the customer's
// own network sign in with, and shows the config such a gateway runs.
export default function RemoteGateways({
  tokens,
  onTokens,
  loadFailed,
  controlPlaneEndpoint,
  maxTokens,
  canCreate,
  canRevoke,
}: {
  tokens: GatewayToken[];
  onTokens: (next: GatewayToken[]) => void;
  loadFailed: boolean;
  controlPlaneEndpoint: string;
  // The plan's limit on active tokens, or 0 when none applies.
  maxTokens: number;
  canCreate: boolean;
  canRevoke: boolean;
}) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [created, setCreated] = useState<{ name: string; rawToken: string } | null>(null);
  const [confirming, setConfirming] = useState("");
  // Counted from the list, so it follows creates and revokes on this page.
  const active = tokens.filter((t) => !t.revokedAt).length;
  const atLimit = maxTokens > 0 && active >= maxTokens;

  async function create(e: React.FormEvent) {
    e.preventDefault();
    setError("");
    setBusy(true);
    try {
      const res = await fetch("/api/gateway/tokens", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: name.trim() }),
      });
      const body = (await res.json().catch(() => ({}))) as {
        token?: GatewayToken;
        rawToken?: string;
        message?: string;
      };
      if (!res.ok || !body.token || !body.rawToken) {
        setError(body.message || "Failed to create the gateway token.");
        return;
      }
      setCreated({ name: body.token.name, rawToken: body.rawToken });
      onTokens([body.token, ...tokens]);
      setName("");
    } catch {
      setError("Failed to create the gateway token.");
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
    } catch {
      setError(`Failed to revoke ${t.name}. It is still active.`);
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h2>Remote gateways</h2>
      <p className="muted" style={{ marginTop: 0 }}>
        Run <code>agentgateway</code> in your own network and have it check each request with Jennah. Create one
        token per gateway, so you can tell their traffic apart and revoke one on its own. Tokens do not expire.
      </p>

      {error && <div className="gw-error" role="alert">{error}</div>}

      {loadFailed ? (
        <p className="gw-error">Gateway tokens could not be loaded. Reload the page to try again.</p>
      ) : tokens.length === 0 ? (
        <p className="muted">No gateway tokens yet.</p>
      ) : (
        <div className="gw-table-wrap" style={{ marginBottom: 16 }}>
          <table className="gw-table">
            <thead>
              <tr>
                <th>Name</th>
                <th>Token</th>
                <th>Status</th>
                <th>Created (UTC)</th>
                <th>Last used (UTC)</th>
                {canRevoke && <th>Actions</th>}
              </tr>
            </thead>
            <tbody>
              {tokens.map((t) => (
                <tr key={t.tokenId}>
                  <td>{t.name}</td>
                  <td><code>jennah_gw_...{t.last4}</code></td>
                  <td>
                    <span className={`gw-pill ${t.revokedAt ? "gw-pill-muted" : "gw-pill-allow"}`}>
                      {t.revokedAt ? "revoked" : "active"}
                    </span>
                  </td>
                  <td style={{ whiteSpace: "nowrap" }}>{when(t.createdAt) || "-"}</td>
                  <td style={{ whiteSpace: "nowrap" }}>{when(t.lastUsedAt) || "never"}</td>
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

      {maxTokens > 0 && !loadFailed && (
        <p className="muted" style={{ fontSize: 13 }}>
          {active} of {maxTokens} active gateway tokens that your plan allows.
          {atLimit && " To add a gateway, revoke a token or move to a plan with more."}
        </p>
      )}

      {canCreate && !atLimit && (
        <form onSubmit={create} className="gw-filters">
          <input
            className="gw-input"
            aria-label="Gateway name"
            required
            placeholder="aws-vpc-prod"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
          <button type="submit" className="btn primary small" disabled={busy || !name.trim()}>
            {busy && !confirming ? "Creating..." : "Create token"}
          </button>
        </form>
      )}

      <h3 style={{ fontSize: 14, marginBottom: 4 }}>agentgateway.yaml</h3>
      <p className="muted" style={{ marginTop: 0, fontSize: 13 }}>
        Set <code>JENNAH_GATEWAY_TOKEN</code> to the token and <code>OPENAI_API_KEY</code> to your provider key in
        the gateway&apos;s environment. Prompts and replies stay in your network: for policy checks, the gateway
        reads the request body itself and sends Jennah only the model, tool, and MCP method names from it, with
        the request&apos;s path and headers. Usage reports carry token counts.
      </p>
      {!controlPlaneEndpoint && (
        <div className="gw-notice">
          This deployment has no public gateway address set, so the config below uses the local Docker Compose
          address. Set <code>gateway.publicControlPlaneURL</code> to the address your gateways can reach.
        </div>
      )}
      <CopyBlock code={remoteGatewayConfig(controlPlaneEndpoint)} />
      <p className="muted" style={{ marginBottom: 0, fontSize: 13 }}>
        Keep <code>failureMode: deny</code>. With <code>allow</code>, a gateway that cannot reach Jennah, or whose
        token is revoked, sends requests on unchecked and passes the caller&apos;s Jennah API key to your provider.
      </p>

      <h3 style={{ fontSize: 14, marginBottom: 4 }}>Run it</h3>
      <p className="muted" style={{ marginTop: 0, fontSize: 13 }}>
        To try it, save the config as <code>agentgateway.yaml</code>, set the two variables in your shell, and run
        one gateway with Docker. Agents then send requests to port {gatewayPort(!controlPlaneEndpoint)} with their
        Jennah API key.
        {!controlPlaneEndpoint && (
          <>
            {" "}
            The command joins the local Docker Compose stack&apos;s network, where the config&apos;s Jennah address
            resolves, and uses port {gatewayPort(true)} because the stack&apos;s own gateway uses 3000.
          </>
        )}
      </p>
      <CopyBlock code={gatewayDockerRun(!controlPlaneEndpoint)} />
      <p className="muted" style={{ fontSize: 13, marginBottom: 4 }}>
        To run it in your cloud, use one of these Terraform modules. Each runs two or more copies behind an address
        that only your network can reach, scales with traffic, and reads the token and provider keys from your
        cloud&apos;s secret manager:
      </p>
      <ul className="muted" style={{ marginTop: 0, fontSize: 13 }}>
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
      <p className="muted" style={{ marginBottom: 0, fontSize: 13 }}>
        The{" "}
        <a href="https://getjennah.alphaus.cloud/docs/gateway/#remote-gateways-in-your-own-network" target="_blank" rel="noreferrer">
          gateway guide
        </a>{" "}
        covers other providers, MCP tools that need approval, and pointing agents at the gateway.
      </p>

      {created && (
        <SecretDialog title={`Token for ${created.name}`} secret={created.rawToken} wrap onClose={() => setCreated(null)}>
          <p className="muted" style={{ marginTop: 0 }}>
            Set it as <code>JENNAH_GATEWAY_TOKEN</code> where this gateway runs.
          </p>
        </SecretDialog>
      )}
    </section>
  );
}

function when(iso: string): string {
  return iso ? iso.replace("T", " ").slice(0, 16) : "";
}
