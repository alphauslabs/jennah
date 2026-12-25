// "Connect via MCP" (add-remote-mcp, rebuild-mcp-surface): the decisions behind
// the console action that mints a key for an MCP host and shows the endpoint URL
// with it. Pure, so they are unit-tested here; the route only wires them to the
// backend.
//
// The key's reach is what the host can READ: the agents' and subjects' memory and
// the datasets named. The URL is where it can WRITE: `memory=` names the one scope
// remembering writes to, and only when the caller chose it.

import { parseSelectorInput, selectorMatches, selectorNamespaces, type SelectorSets } from "./selectors";

// Reading memory: the scopes themselves (describe_reach lists them, and the
// endpoint checks a configured write target is reachable) and their memory.
export const MCP_SCOPES = ["agent.agents:read", "agent.memory:read"] as const;

// Added only when there is a write target.
export const MCP_WRITE_SCOPES = ["agent.memory:write"] as const;

// Added only when datasets are named: listing them, reading their schemas, and
// reading rows. Nothing that writes.
export const MCP_DATASET_SCOPES = ["datastore.datasets:read", "datastore.schema:read", "datastore.data:read"] as const;

// Added only when approvers are named: raising a request and reading requests.
export const MCP_APPROVAL_SCOPES = ["approval.requests:create", "approval.requests:read"] as const;

// Added when Agent Gateway read access is granted via Connect via MCP or OAuth consent.
export const MCP_GATEWAY_READ_SCOPES = [
  "gateway.policies:read",
  "gateway.budgets:read",
  "gateway.events:read",
] as const;

export const MCP_GATEWAY_SCOPES = MCP_GATEWAY_READ_SCOPES;

// The public origin hosts reach the endpoint at, when the deployment names none.
export const DEFAULT_PUBLIC_API_BASE = "https://jennah.alphaus.cloud";

// How many approvers the form accepts. Far above any real approval, it only bounds
// what a request body can make the route forward.
export const MAX_MCP_APPROVERS = 16;

export type McpQuorum = "any" | "all";

// McpConnect is what a host may read (agents' and subjects' memory, datasets, by
// selector), the one memory scope it may remember into, if any, and who it may
// ask for approval.
export interface McpConnect {
  agents: string[];
  subjects: string[];
  datasets: string[];
  gatewayRead?: boolean;
  memory: string;
  approvers: string[];
  quorum: McpQuorum;
}

// A deliberately loose address check: the platform decides who may be asked (its
// allowlist), and this only stops what cannot be an address at all from reaching
// a URL a person will paste into a host.
const ADDRESS = /^[^\s@,?&#/]+@[^\s@,?&#/]+\.[^\s@,?&#/]+$/;

// parseMcpConnect reads the action's request body: each selector list in its
// namespace's grammar, the write target as one scope id that the memory read reach
// must cover, and the approvers.
export function parseMcpConnect(raw: unknown): { ok: true; value: McpConnect } | { ok: false; error: string } {
  const body = (raw ?? {}) as Record<string, unknown>;
  const list = Array.isArray(body.approvers) ? body.approvers : [];
  const approvers: string[] = [];
  for (const a of list) {
    const addr = String(a ?? "").trim();
    if (!addr) continue;
    if (!ADDRESS.test(addr)) return { ok: false, error: `"${addr}" is not an email address.` };
    if (!approvers.includes(addr.toLowerCase())) approvers.push(addr.toLowerCase());
  }
  if (approvers.length > MAX_MCP_APPROVERS) {
    return { ok: false, error: `At most ${MAX_MCP_APPROVERS} approvers.` };
  }
  const q = String(body.quorum ?? "any").toLowerCase();
  if (q !== "any" && q !== "all") return { ok: false, error: "Quorum must be any or all." };

  const sets: Record<"agents" | "subjects" | "datasets", string[]> = { agents: [], subjects: [], datasets: [] };
  for (const [field, nsId] of [["agents", "agent"], ["subjects", "subject"], ["datasets", "dataset"]] as const) {
    const ns = selectorNamespaces().find((n) => n.id === nsId);
    const rawList = Array.isArray(body[field]) ? (body[field] as unknown[]).map((d) => String(d ?? "")).join(",") : "";
    const parsed = ns ? parseSelectorInput(rawList, ns) : { selectors: [], error: null };
    if (parsed.error) return { ok: false, error: parsed.error };
    sets[field] = parsed.selectors;
  }
  const gatewayRead = Boolean(body.gatewayRead);
  const memory = String(body.memory ?? "").trim();
  if (memory && ![...sets.agents, ...sets.subjects].some((sel) => selectorMatches(sel, memory))) {
    return { ok: false, error: `The scope to remember into, ${memory}, must be among the agents or subjects the host reads.` };
  }
  return { ok: true, value: { ...sets, gatewayRead, memory, approvers, quorum: q } };
}

// mcpKeyRequest is the key the action mints: reach over exactly the agents,
// subjects, and datasets named and nothing else; memory read when any memory is
// named, memory write only with a write target, dataset reads only when datasets
// are named, approval permissions only when approvers are, and gateway read
// permissions only when gatewayRead is enabled.
export function mcpKeyRequest(c: McpConnect): { label: string; scopes: string[]; selectors: SelectorSets } {
  const scopes: string[] = [];
  if (c.agents.length > 0 || c.subjects.length > 0) scopes.push(...MCP_SCOPES);
  if (c.memory) scopes.push(...MCP_WRITE_SCOPES);
  if (c.datasets.length > 0) scopes.push(...MCP_DATASET_SCOPES);
  if (c.approvers.length > 0) scopes.push(...MCP_APPROVAL_SCOPES);
  if (c.gatewayRead) scopes.push(...MCP_GATEWAY_SCOPES);
  const named = [
    c.memory,
    ...c.agents.filter((a) => a !== c.memory),
    ...c.subjects,
    ...c.datasets,
    ...(c.gatewayRead ? ["Agent Gateway"] : []),
  ].filter(Boolean);
  return {
    label: `MCP: ${named.slice(0, 3).join(", ")}${named.length > 3 ? ", ..." : ""}`,
    scopes,
    selectors: { agentSelectors: [...c.agents], datasetSelectors: [...c.datasets], subjectSelectors: [...c.subjects] },
  };
}

// mcpEndpointUrl is the URL a host is configured with: /mcp, with the write target
// and the approval policy, when there are any, in the query string the endpoint
// parses.
export function mcpEndpointUrl(base: string, c: McpConnect): string {
  const url = `${base.replace(/\/+$/, "")}/mcp`;
  const q = new URLSearchParams();
  if (c.memory) q.set("memory", c.memory);
  for (const a of c.approvers) q.append("approver", a);
  if (c.approvers.length > 0) q.set("quorum", c.quorum);
  const s = q.toString();
  return s ? `${url}?${s}` : url;
}

// mcpConnectable reports whether a request gives the host anything to read.
export function mcpConnectable(c: McpConnect): string | null {
  if (c.agents.length === 0 && c.subjects.length === 0 && c.datasets.length === 0 && !c.gatewayRead) {
    return "Choose at least one agent, subject, dataset, or Agent Gateway access for the host to read.";
  }
  return null;
}

// publicApiBase is the configured public origin, or the default.
export function publicApiBase(configured: string | undefined): string {
  const v = (configured ?? "").trim();
  return v === "" ? DEFAULT_PUBLIC_API_BASE : v.replace(/\/+$/, "");
}

// authorizationHeader is the header line a host is configured with, shown and
// copied as one unit so the secret is never separated from how it is presented.
export function authorizationHeader(secret: string): string {
  return `Authorization: Bearer ${secret}`;
}

// splitApprovers reads the form's approver field: addresses separated by commas,
// spaces or new lines.
export function splitApprovers(text: string): string[] {
  return text.split(/[\s,]+/).map((s) => s.trim()).filter((s) => s !== "");
}

// connectRefusal is what a failed connect shows. It prefers the platform's own
// message, which names exactly what the caller may not confer; the fallback for a
// bare 403 names the likely cause on this page, reach over the agent.
export function connectRefusal(status: number, body: { message?: string } | null): string {
  if (body?.message) return body.message;
  if (status === 403) {
    return "You can only grant a key access you hold yourself, and your reach does not cover everything you chose.";
  }
  return `Could not create the key (${status}).`;
}
