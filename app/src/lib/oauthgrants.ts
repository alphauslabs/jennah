// Pure helpers for listing and revoking connected MCP OAuth apps.

export interface OAuthGrantSummary {
  grantId: string;
  userId: string;
  enterpriseId: string;
  clientId: string;
  clientName: string;
  scopes: string[];
  agentSelectors: string[];
  datasetSelectors: string[];
  subjectSelectors: string[];
  memoryScope: string;
  approvers: string[];
  quorum: string;
  approvalTtlSeconds: number;
  resource: string;
  createdAt: string;
  lastUsedAt: string;
  revokedAt: string;
}

export function grantDisplayName(g: Pick<OAuthGrantSummary, "clientName" | "clientId">): string {
  return g.clientName.trim() || g.clientId;
}

export function isGrantActive(g: Pick<OAuthGrantSummary, "revokedAt">): boolean {
  return g.revokedAt === "";
}

export function applyGrantRevoked(
  grants: OAuthGrantSummary[],
  grantId: string,
  revokedAt: string,
): OAuthGrantSummary[] {
  return grants.map((g) => (g.grantId === grantId ? { ...g, revokedAt } : g));
}

export function revokeGrantErrorMessage(status: number, body: { message?: string } | null): string {
  if (body?.message) return body.message;
  if (status === 403) return "You do not have permission to revoke this connected app.";
  if (status === 404) return "That connected app was not found.";
  return `Could not revoke connected app (${status}).`;
}
