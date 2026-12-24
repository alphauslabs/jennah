"use client";

import { useState, type FormEvent } from "react";
import { splitApprovers, type McpQuorum } from "@/lib/mcpconnect";
import { consentRefusal } from "@/lib/oauthconsent";

export interface ConsentMembership {
  enterpriseId: string;
  enterpriseName: string;
}

export interface ConsentRequestView {
  requestId: string;
  clientId: string;
  clientName: string;
  clientUri: string;
  redirectHost: string;
  isCimd: boolean;
  resource: string;
}

export default function OAuthConsent({
  request,
  memberships,
  defaultEnterpriseId,
}: {
  request: ConsentRequestView;
  memberships: ConsentMembership[];
  defaultEnterpriseId: string;
}) {
  const [enterpriseId, setEnterpriseId] = useState(
    defaultEnterpriseId || memberships[0]?.enterpriseId || "",
  );
  const [agents, setAgents] = useState("");
  const [subjects, setSubjects] = useState("");
  const [datasets, setDatasets] = useState("");
  const [gatewayRead, setGatewayRead] = useState(false);
  const [memory, setMemory] = useState("");
  const [approvers, setApprovers] = useState("");
  const [quorum, setQuorum] = useState<McpQuorum>("any");
  const [approvalTtlSeconds, setApprovalTtlSeconds] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const namedApprovers = splitApprovers(approvers);
  const displayName = request.clientName || request.clientId;

  async function approve(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/oauth/requests/${encodeURIComponent(request.requestId)}/approve`,
        {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({
            enterpriseId,
            agents: splitApprovers(agents),
            subjects: splitApprovers(subjects),
            datasets: splitApprovers(datasets),
            gatewayRead,
            memory: memory.trim(),
            approvers: namedApprovers,
            quorum,
            approvalTtlSeconds: approvalTtlSeconds.trim()
              ? Number(approvalTtlSeconds.trim())
              : 0,
          }),
        },
      );
      let body: { redirectUrl?: string; message?: string } | null = null;
      try {
        body = await res.json();
      } catch {
        // non-JSON response
      }
      if (!res.ok || !body?.redirectUrl) {
        setError(consentRefusal(res.status, body));
        return;
      }
      window.location.assign(body.redirectUrl);
    } catch {
      setError("Could not approve the request. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  async function deny() {
    setBusy(true);
    setError(null);
    try {
      const res = await fetch(
        `/api/oauth/requests/${encodeURIComponent(request.requestId)}/deny`,
        { method: "POST" },
      );
      let body: { redirectUrl?: string; message?: string } | null = null;
      try {
        body = await res.json();
      } catch {
        // non-JSON response
      }
      if (!res.ok || !body?.redirectUrl) {
        setError(consentRefusal(res.status, body));
        return;
      }
      window.location.assign(body.redirectUrl);
    } catch {
      setError("Could not deny the request. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="mcp-connect" onSubmit={approve}>
      <p className="auth-sub">
        <strong>{displayName}</strong> wants access to Jennah&apos;s MCP server
        {request.redirectHost ? (
          <>
            {" "}
            and will redirect back to <code>{request.redirectHost}</code>
          </>
        ) : null}
        .
      </p>
      <p className="muted" style={{ fontSize: 13 }}>
        Client ID: <code>{request.clientId}</code>
        {request.isCimd ? " (verified metadata document)" : ""}
        <br />
        Resource: <code>{request.resource}</code>
      </p>

      {error && (
        <div className="auth-error" role="alert">
          {error}
        </div>
      )}

      <label className="mcp-connect-label" htmlFor="oauth-enterprise">
        Enterprise
      </label>
      <select
        id="oauth-enterprise"
        className="input"
        value={enterpriseId}
        onChange={(e) => setEnterpriseId(e.target.value)}
      >
        {memberships.map((m) => (
          <option key={m.enterpriseId} value={m.enterpriseId}>
            {m.enterpriseName || m.enterpriseId}
          </option>
        ))}
      </select>

      <label className="mcp-connect-label" htmlFor="oauth-agents">
        Agents whose memory it reads{" "}
        <span className="muted">(ids or selectors such as support.*)</span>
      </label>
      <textarea
        id="oauth-agents"
        className="input mcp-connect-approvers"
        rows={2}
        placeholder="support.bot-01"
        value={agents}
        onChange={(e) => setAgents(e.target.value)}
      />

      <label className="mcp-connect-label" htmlFor="oauth-subjects">
        Subjects whose memory it reads <span className="muted">(optional)</span>
      </label>
      <textarea
        id="oauth-subjects"
        className="input mcp-connect-approvers"
        rows={2}
        placeholder="acme.user.*"
        value={subjects}
        onChange={(e) => setSubjects(e.target.value)}
      />

      <label className="mcp-connect-label" htmlFor="oauth-datasets">
        Datasets it reads <span className="muted">(optional)</span>
      </label>
      <textarea
        id="oauth-datasets"
        className="input mcp-connect-approvers"
        rows={2}
        placeholder="guardrail.e2e.*"
        value={datasets}
        onChange={(e) => setDatasets(e.target.value)}
      />

      <label className="mcp-connect-label" style={{ display: "flex", gap: 8, alignItems: "center" }}>
        <input
          type="checkbox"
          checked={gatewayRead}
          onChange={(e) => setGatewayRead(e.target.checked)}
        />
        <span>Allow read-only Agent Gateway access (policies, budgets, and events)</span>
      </label>

      <label className="mcp-connect-label" htmlFor="oauth-memory">
        Memory it remembers into{" "}
        <span className="muted">(optional; pinned for bare /mcp connections)</span>
      </label>
      <input
        id="oauth-memory"
        className="input"
        placeholder="support.bot-01"
        value={memory}
        onChange={(e) => setMemory(e.target.value)}
      />

      <label className="mcp-connect-label" htmlFor="oauth-approvers">
        Approvers <span className="muted">(optional; comma or newline separated emails)</span>
      </label>
      <textarea
        id="oauth-approvers"
        className="input mcp-connect-approvers"
        rows={2}
        placeholder="lead@acme.example"
        value={approvers}
        onChange={(e) => setApprovers(e.target.value)}
      />

      {namedApprovers.length > 0 && (
        <div style={{ display: "flex", gap: 12, flexWrap: "wrap" }}>
          <select
            className="input mcp-connect-quorum"
            aria-label="Quorum"
            value={quorum}
            onChange={(e) => setQuorum(e.target.value as McpQuorum)}
          >
            <option value="any">Any one approver decides</option>
            <option value="all">Every approver must approve</option>
          </select>
          <input
            className="input"
            type="number"
            min={0}
            placeholder="Approval TTL seconds (optional)"
            value={approvalTtlSeconds}
            onChange={(e) => setApprovalTtlSeconds(e.target.value)}
          />
        </div>
      )}

      <p className="muted mcp-connect-note">
        This app receives a revocable, least-privilege token intersected with your live
        membership. It cannot manage API keys, members, roles, or gateway policies.
      </p>

      <div style={{ display: "flex", gap: 12 }}>
        <button className="btn primary" type="submit" disabled={busy}>
          {busy ? "Working…" : "Approve"}
        </button>
        <button className="btn" type="button" disabled={busy} onClick={deny}>
          Deny
        </button>
      </div>
    </form>
  );
}
