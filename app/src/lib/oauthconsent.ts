// Pure helpers for the /oauth/consent screen, reusing mcpconnect.ts selector
// and scope logic (including optional Agent Gateway read access).

import {
  MCP_GATEWAY_READ_SCOPES,
  mcpConnectable,
  mcpKeyRequest,
  parseMcpConnect,
  type McpQuorum,
} from "./mcpconnect";

export const MAX_OAUTH_APPROVAL_TTL_SECONDS = 30 * 24 * 3600;

export interface OAuthConsentInput {
  enterpriseId: string;
  agents: string[];
  subjects: string[];
  datasets: string[];
  gatewayRead: boolean;
  memory: string;
  approvers: string[];
  quorum: McpQuorum;
  approvalTtlSeconds: number;
}

export interface OAuthApprovePayload {
  enterpriseId: string;
  scopes: string[];
  agentSelectors: string[];
  datasetSelectors: string[];
  subjectSelectors: string[];
  memoryScope: string;
  approvers: string[];
  quorum: string;
  approvalTtlSeconds: number;
}

export function parseOAuthConsent(
  raw: unknown,
): { ok: true; value: OAuthConsentInput } | { ok: false; error: string } {
  const body = (raw ?? {}) as Record<string, unknown>;
  const enterpriseId = String(body.enterpriseId ?? "").trim();
  if (!enterpriseId) {
    return { ok: false, error: "Choose an enterprise to authorize." };
  }
  const gatewayRead = Boolean(body.gatewayRead);
  const parsed = parseMcpConnect(body);
  if (!parsed.ok) return parsed;

  if (!gatewayRead) {
    const err = mcpConnectable(parsed.value);
    if (err) return { ok: false, error: err };
  }

  let approvalTtlSeconds = 0;
  if (body.approvalTtlSeconds !== undefined && body.approvalTtlSeconds !== null && body.approvalTtlSeconds !== "") {
    const n = Number(body.approvalTtlSeconds);
    if (!Number.isInteger(n) || n < 0 || n > MAX_OAUTH_APPROVAL_TTL_SECONDS) {
      return {
        ok: false,
        error: `Approval lifetime must be between 0 and ${MAX_OAUTH_APPROVAL_TTL_SECONDS} seconds.`,
      };
    }
    approvalTtlSeconds = n;
  }
  if (approvalTtlSeconds > 0 && parsed.value.approvers.length === 0) {
    return { ok: false, error: "Approval lifetime requires at least one approver." };
  }

  return {
    ok: true,
    value: {
      enterpriseId,
      ...parsed.value,
      gatewayRead,
      approvalTtlSeconds,
    },
  };
}

export function buildOAuthApprovePayload(input: OAuthConsentInput): OAuthApprovePayload {
  const plan = mcpKeyRequest(input);
  const scopes = [...plan.scopes];
  if (input.gatewayRead) {
    for (const s of MCP_GATEWAY_READ_SCOPES) {
      if (!scopes.includes(s)) scopes.push(s);
    }
  }
  return {
    enterpriseId: input.enterpriseId,
    scopes,
    agentSelectors: plan.selectors.agentSelectors ?? [],
    datasetSelectors: plan.selectors.datasetSelectors ?? [],
    subjectSelectors: plan.selectors.subjectSelectors ?? [],
    memoryScope: input.memory,
    approvers: [...input.approvers],
    quorum: input.approvers.length > 0 ? input.quorum : "",
    approvalTtlSeconds: input.approvers.length > 0 ? input.approvalTtlSeconds : 0,
  };
}

export function consentRefusal(status: number, body: { message?: string } | null): string {
  if (body?.message) return body.message;
  if (status === 403) {
    return "You can only grant access and reach that you hold in the selected enterprise.";
  }
  return `Could not complete authorization (${status}).`;
}
