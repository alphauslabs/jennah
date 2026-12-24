import { NextRequest, NextResponse } from "next/server";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { getSession } from "@/lib/session";

export async function POST(
  _req: NextRequest,
  context: { params: Promise<{ grantId: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const { grantId } = await context.params;
  try {
    const out = await backend.revokeOAuthGrant(token, grantId);
    return NextResponse.json(out);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      return NextResponse.json(
        { error: "revoke_failed", message: e.serverMessage },
        { status: e.status },
      );
    }
    return NextResponse.json({ error: "revoke_failed" }, { status: 502 });
  }
}
