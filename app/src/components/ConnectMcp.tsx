"use client";

import { useState, type FormEvent } from "react";
import CopyBlock from "@/components/CopyBlock";
import SecretDialog from "@/components/SecretDialog";
import Select from "@/components/Select";
import { authorizationHeader, connectRefusal, splitApprovers, type McpQuorum } from "@/lib/mcpconnect";

// ConnectMcp is "Connect via MCP" (rebuild-mcp-surface): one form, on the MCP page
// and on an agent's page (where it starts with that agent filled in). It mints a
// key that reads exactly what the caller chooses (agents' and subjects' memory, and
// datasets) and shows the endpoint URL and the Authorization header together, once.
// The URL names where the host may write: the one scope to remember into, if any.
//
// The decisions (which permissions, which reach, the URL, the refusal text) live
// in lib/mcpconnect, where they are tested; this renders them.
export default function ConnectMcp({ agentId = "" }: { agentId?: string }) {
  const [open, setOpen] = useState(agentId === "");
  const [agents, setAgents] = useState(agentId);
  const [subjects, setSubjects] = useState("");
  const [datasets, setDatasets] = useState("");
  const [gatewayRead, setGatewayRead] = useState(false);
  const [memory, setMemory] = useState(agentId);
  const [approvers, setApprovers] = useState("");
  const [quorum, setQuorum] = useState<McpQuorum>("any");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [result, setResult] = useState<{ secret: string; url: string } | null>(null);

  const named = splitApprovers(approvers);

  async function connect(e: FormEvent) {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const res = await fetch("/api/mcp-connect", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          agents: splitApprovers(agents),
          subjects: splitApprovers(subjects),
          datasets: splitApprovers(datasets),
          gatewayRead,
          memory: memory.trim(),
          approvers: named,
          quorum,
        }),
      });
      let body: { secret?: string; url?: string; message?: string } | null = null;
      try {
        body = await res.json();
      } catch {
        // no JSON body
      }
      if (!res.ok || !body?.secret || !body?.url) {
        setError(connectRefusal(res.status, body));
        return;
      }
      setResult({ secret: body.secret, url: body.url });
      setOpen(agentId === "");
    } catch {
      setError("Could not create the key. Please try again.");
    } finally {
      setBusy(false);
    }
  }

  return (
    <section className="card">
      <h2>Connect via MCP</h2>
      <p className="muted">
        Give an MCP host (Claude Code, Cursor, a hosted agent runtime) what Jennah keeps for
        your agents: memory, datasets, approvals, Agent Gateway governance and spend, and managed
        agents. This creates an API key that reads only what you choose below, and shows the URL
        and header to configure the host with.
      </p>

      {error && (
        <div className="error" role="alert">
          {error}
        </div>
      )}

      {!open ? (
        <button className="btn primary" type="button" onClick={() => setOpen(true)}>
          Connect via MCP
        </button>
      ) : (
        <form className="mcp-connect" onSubmit={connect}>
          <label className="mcp-connect-label" htmlFor="mcp-agents">
            Agents whose memory it reads{" "}
            <span className="muted">(agent ids or selectors such as support.*, separated by commas or new lines)</span>
          </label>
          <textarea
            id="mcp-agents"
            className="input mcp-connect-approvers"
            rows={2}
            placeholder="support.bot-01"
            value={agents}
            onChange={(e) => setAgents(e.target.value)}
          />
          <label className="mcp-connect-label" htmlFor="mcp-subjects">
            Subjects whose memory it reads <span className="muted">(optional; subject ids or selectors)</span>
          </label>
          <textarea
            id="mcp-subjects"
            className="input mcp-connect-approvers"
            rows={2}
            placeholder="acme.user.*"
            value={subjects}
            onChange={(e) => setSubjects(e.target.value)}
          />
          <label className="mcp-connect-label" htmlFor="mcp-datasets">
            Datasets it reads <span className="muted">(optional; dataset ids or selectors such as guardrail.e2e.*)</span>
          </label>
          <textarea
            id="mcp-datasets"
            className="input mcp-connect-approvers"
            rows={2}
            placeholder="guardrail.e2e.*"
            value={datasets}
            onChange={(e) => setDatasets(e.target.value)}
          />
          <label className="mcp-connect-label" htmlFor="mcp-gateway-read" style={{ display: "flex", gap: 8, alignItems: "center" }}>
            <input
              id="mcp-gateway-read"
              type="checkbox"
              checked={gatewayRead}
              onChange={(e) => setGatewayRead(e.target.checked)}
            />
            <span>
              <strong>Read Agent Gateway</strong>{" "}
              <span className="muted">
                (read-only access to status, policies, remote gateway tokens, budgets, model prices,
                usage analytics, and audit events)
              </span>
            </span>
          </label>
          <label className="mcp-connect-label" htmlFor="mcp-memory">
            Memory it remembers into{" "}
            <span className="muted">(optional; one agent or subject id from above; leave empty for a host that only reads)</span>
          </label>
          <input
            id="mcp-memory"
            className="input"
            placeholder="support.bot-01"
            value={memory}
            onChange={(e) => setMemory(e.target.value)}
          />
          <label className="mcp-connect-label" htmlFor="mcp-approvers">
            Approvers <span className="muted">(optional; separate addresses with commas or new lines)</span>
          </label>
          <textarea
            id="mcp-approvers"
            className="input mcp-connect-approvers"
            rows={2}
            placeholder="lead@acme.example, ops@acme.example"
            value={approvers}
            onChange={(e) => setApprovers(e.target.value)}
          />
          {named.length > 1 && (
            <Select
              className="mcp-connect-quorum"
              aria-label="Quorum"
              value={quorum}
              onChange={(v) => setQuorum(v as McpQuorum)}
              options={[
                { value: "any", label: "Any one approver decides" },
                { value: "all", label: "Every approver must approve" },
              ]}
            />
          )}
          <p className="muted mcp-connect-note">
            The key&apos;s reach limits what a host can read. Writes go only where the URL says: the
            memory you chose to remember into, and requests to the approvers you named, whom the
            model cannot change.
          </p>
          <div>
            <button className="btn primary" type="submit" disabled={busy}>
              {busy ? "Working…" : "Create key and connect"}
            </button>{" "}
            {agentId && (
              <button className="btn" type="button" disabled={busy} onClick={() => setOpen(false)}>
                Cancel
              </button>
            )}
          </div>
        </form>
      )}

      {result && (
        <SecretDialog title="Connect via MCP" secret={authorizationHeader(result.secret)} wrap onClose={() => setResult(null)}>
          <p>Endpoint URL:</p>
          <CopyBlock code={result.url} wrap />
          <p>Authorization header:</p>
        </SecretDialog>
      )}
    </section>
  );
}
