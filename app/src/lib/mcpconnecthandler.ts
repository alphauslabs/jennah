import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { mcpConnectable, mcpEndpointUrl, mcpKeyRequest, parseMcpConnect, publicApiBase } from "@/lib/mcpconnect";

// handleMcpConnect is "Connect via MCP" (rebuild-mcp-surface). It mints a key
// whose reach is exactly what the host may read, through the same CreateApiKey the
// key surface uses, so every rule that governs a key governs this one, and returns
// the one-time secret with the endpoint URL the host is configured with.
export async function handleMcpConnect(req: NextRequest): Promise<NextResponse> {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let raw: unknown = {};
  try {
    raw = await req.json();
  } catch {
    // An empty body names nothing to read, and is refused below.
  }
  const parsed = parseMcpConnect(raw);
  if (!parsed.ok) {
    return NextResponse.json({ error: "rejected", message: parsed.error }, { status: 400 });
  }
  const nothing = mcpConnectable(parsed.value);
  if (nothing) {
    return NextResponse.json({ error: "rejected", message: nothing }, { status: 400 });
  }

  const plan = mcpKeyRequest(parsed.value);
  try {
    const { secret, key } = await backend.createApiKey(token, plan.label, undefined, plan.selectors, plan.scopes);
    return NextResponse.json(
      {
        secret,
        key,
        url: mcpEndpointUrl(publicApiBase(process.env.JENNAH_PUBLIC_API_BASE), parsed.value),
      },
      { headers: { "Cache-Control": "no-store" } },
    );
  } catch (e) {
    // The platform's refusal names what the caller may not confer (reach over the
    // agent or a dataset, or a permission), so it is passed through as the key
    // surface does.
    if (e instanceof backend.BackendError && (e.status === 403 || e.status === 400)) {
      return NextResponse.json(
        { error: e.status === 403 ? "forbidden" : "rejected", message: e.serverMessage },
        { status: e.status },
      );
    }
    return NextResponse.json({ error: "create_failed" }, { status: 502 });
  }
}
