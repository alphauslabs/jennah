import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// DELETE /api/gateway/tokens/{tokenId} revokes the token. revoked is false when
// no active token has that id.
export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ tokenId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { tokenId } = await params;
  if (!tokenId) {
    return NextResponse.json({ error: "token_id_required" }, { status: 400 });
  }
  try {
    return NextResponse.json({ revoked: await backend.revokeGatewayToken(token, tokenId) });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "revoke_failed" }, { status: 502 });
  }
}
