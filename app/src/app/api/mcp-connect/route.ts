import { NextRequest } from "next/server";
import { handleMcpConnect } from "@/lib/mcpconnecthandler";

// POST /api/mcp-connect
//   { agents?: string[], subjects?: string[], datasets?: string[], memory?: string,
//     approvers?: string[], quorum?: "any" | "all" }
// "Connect via MCP": mints a key that reads exactly the agents, subjects, and
// datasets named, and returns the endpoint URL with the write target and approval
// policy, if any.
export async function POST(req: NextRequest) {
  return handleMcpConnect(req);
}
