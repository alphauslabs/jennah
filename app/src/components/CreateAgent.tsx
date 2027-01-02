"use client";

import { useState } from "react";
import { useRouter } from "next/navigation";
import type { Location } from "@/lib/backend";
import FormDialog from "@/components/FormDialog";
import Select from "@/components/Select";
import { showToast } from "@/lib/toast";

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

// CreateAgent is the "spawn a workspace" trigger and modal form on the Agents
// page. It posts to the BFF's /api/agents route (the browser never touches the
// jennah backend directly) and, on success, navigates to the new agent's detail
// page.
//
// `regions` is the server-fetched allowlist, narrowed by the caller to the places
// that serve AGENTS (from ListLocations). When present it drives a picker; region
// stays optional (an empty selection → the server's default region). When the
// list is empty (e.g. the listing was unavailable) the form degrades to a
// free-text region input so creation is never blocked.
export default function CreateAgent({
  regions = [],
  defaultRegion = "",
  inline = false,
}: {
  regions?: Location[];
  defaultRegion?: string;
  inline?: boolean;
}) {
  const router = useRouter();
  const [open, setOpen] = useState(false);
  const [agentInstanceId, setAgentInstanceId] = useState("");
  const [agentName, setAgentName] = useState("");
  const [region, setRegion] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const hasRegions = regions.length > 0;

  function openCreate() {
    setAgentInstanceId("");
    setAgentName("");
    setRegion("");
    setError(null);
    setOpen(true);
  }

  function closeCreate() {
    setError(null);
    setOpen(false);
  }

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
      setOpen(false);
      setAgentInstanceId("");
      setAgentName("");
      setRegion("");
      showToast(`Agent workspace "${id}" created`);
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

  const trigger = (
    <button className="btn primary small" type="button" disabled={busy} onClick={openCreate}>
      New agent workspace
    </button>
  );

  return (
    <>
      {inline ? trigger : <div className="list-actions-bar">{trigger}</div>}

      {open && (
        <FormDialog
          title="New agent workspace"
          subtitle="Create an active workspace in your enterprise and open its memory inspector."
          busy={busy}
          onClose={closeCreate}
        >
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
                  data-autofocus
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
                  <Select
                    aria-label="Region"
                    value={region}
                    onChange={setRegion}
                    options={[
                      {
                        value: "",
                        label: defaultRegion
                          ? `Default region (${defaultRegion})`
                          : "Default region",
                      },
                      ...regions.map((r) => {
                        const base = r.description ? `${r.id} - ${r.description}` : r.id;
                        return {
                          value: r.id,
                          label: r.agents?.isDefault ? `${base} (default)` : base,
                        };
                      }),
                    ]}
                  />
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
            <div className="form-dialog-actions">
              {busy && (
                <span className="spinner" role="status" aria-label="Creating agent workspace" />
              )}
              <button className="btn small" type="button" disabled={busy} onClick={closeCreate}>
                Cancel
              </button>
              <button className="btn primary small" type="submit" disabled={busy}>
                {busy ? "Creating…" : "Create agent workspace"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}
    </>
  );
}
