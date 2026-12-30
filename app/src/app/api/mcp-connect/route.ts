import { NextRequest } from "next/server";
import { requireSameOrigin } from "@/lib/http";
import { handleMcpConnect } from "@/lib/mcpconnecthandler";

// POST /api/mcp-connect
//   { agents?: string[], subjects?: string[], datasets?: string[], memory?: string,
//     approvers?: string[], quorum?: "any" | "all" }
// "Connect via MCP": mints a key that reads exactly the agents, subjects, and
// datasets named, and returns the endpoint URL with the write target and approval
// policy, if any.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  return handleMcpConnect(req);
}
