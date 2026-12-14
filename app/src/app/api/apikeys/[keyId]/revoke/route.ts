import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// POST /api/apikeys/{keyId}/revoke
// Revokes an API key in the active enterprise. BFF-only; the browser never
// calls the jennah backend directly.
export async function POST(
  _req: NextRequest,
  { params }: { params: Promise<{ keyId: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { keyId } = await params;
  if (!keyId) {
    return NextResponse.json({ error: "missing_key_id" }, { status: 400 });
  }

  try {
    await backend.revokeApiKey(token, keyId);
    return NextResponse.json({ ok: true });
  } catch {
    return NextResponse.json({ error: "revoke_failed" }, { status: 502 });
  }
}
