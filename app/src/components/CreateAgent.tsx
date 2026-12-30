"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import type { Location } from "@/lib/backend";

// Maps the BFF's machine-readable `code` (see app/api/agents/route.ts) to a
// message. Anything unmapped falls back to a generic retry prompt.
function messageFor(code: string | undefined): string {
  switch (code) {
    case "id_required":
      return "An instance ID is required.";
    case "id_taken":
      return "An agent workspace with that ID already exists in this enterprise.";
    case "invalid_request":
      return "That ID or region isn't valid. Check the region name and try again.";
    default:
      return "Could not create the agent workspace. Please try again.";
  }
}

// CreateAgent is the "spawn a workspace" form on the Agents page. It posts to
// the BFF's /api/agents route (the browser never touches the jennah backend
// directly) and, on success, navigates to the new agent's detail page.
//
// `regions` is the server-fetched allowlist, narrowed by the caller to the places
// that serve AGENTS (from ListLocations). When present it
// drives a picker; region stays optional (an empty selection → the server's
// default region). When the list is empty (e.g. the listing was unavailable) the
// form degrades to a free-text region input so creation is never blocked.
export default function CreateAgent({
  regions = [],
  defaultRegion = "",
}: {
  regions?: Location[];
  defaultRegion?: string;
}) {
  const router = useRouter();
  const [agentInstanceId, setAgentInstanceId] = useState("");
  const [agentName, setAgentName] = useState("");
  const [region, setRegion] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasRegions = regions.length > 0;

  async function create(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    const id = agentInstanceId.trim();
    if (!id) {
      setError(messageFor("id_required"));
      return;
    }
    setError(null);
    setBusy(true);
    try {
      const res = await fetch("/api/agents", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          agentInstanceId: id,
          agentName: agentName.trim(),
          region: region.trim(),
        }),
      });
      if (!res.ok) {
        const j = (await res.json().catch(() => ({}))) as { code?: string };
        setError(messageFor(j.code));
        return;
      }
      // Created (ACTIVE immediately). Go to the new workspace's detail page;
      // router.push into a server component re-fetches, so the list is current
      // when the user navigates back.
      router.push(`/memories/${encodeURIComponent(id)}`);
    } catch {
      setError(messageFor(undefined));
    } finally {
      setBusy(false);
    }
  }

  return (
    <form className="agent-create" onSubmit={create}>
      {error && <div className="auth-error" role="alert">{error}</div>}
      <div className="agent-create-fields">
        <label className="field">
          <span className="field-label">Instance ID</span>
          <input
            className="input"
            type="text"
            placeholder="e.g. support-bot"
            value={agentInstanceId}
            onChange={(e) => setAgentInstanceId(e.target.value)}
            maxLength={120}
            autoComplete="off"
            required
          />
        </label>
        <label className="field">
          <span className="field-label">
            Name <span className="muted">(optional)</span>
          </span>
          <input
            className="input"
            type="text"
            placeholder="Defaults to the ID"
            value={agentName}
            onChange={(e) => setAgentName(e.target.value)}
            maxLength={120}
            autoComplete="off"
          />
        </label>
        <label className="field">
          <span className="field-label">
            Region <span className="muted">(optional)</span>
          </span>
          {hasRegions ? (
            <select
              className="input"
              value={region}
              onChange={(e) => setRegion(e.target.value)}
            >
              <option value="">
                {defaultRegion
                  ? `Default region (${defaultRegion})`
                  : "Default region"}
              </option>
              {regions.map((r) => {
                const label = r.description ? `${r.id} - ${r.description}` : r.id;
                return (
                  <option key={r.id} value={r.id}>
                    {r.agents?.isDefault ? `${label} (default)` : label}
                  </option>
                );
              })}
            </select>
          ) : (
            <input
              className="input"
              type="text"
              placeholder="Default region"
              value={region}
              onChange={(e) => setRegion(e.target.value)}
              maxLength={64}
              autoComplete="off"
            />
          )}
        </label>
      </div>
      <div className="create-actions">
        <button className="btn primary" type="submit" disabled={busy}>
          {busy ? "Creating" : "Create agent workspace"}
        </button>
        {busy && (
          <span className="spinner" role="status" aria-label="Creating agent workspace" />
        )}
      </div>
    </form>
  );
}
