import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

export async function POST(
  req: NextRequest,
  context: { params: Promise<{ enterpriseId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const token = await freshAccessToken(await getSession());
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const { enterpriseId } = await context.params;
  if (!enterpriseId) {
    return NextResponse.json({ error: "missing_enterprise_id" }, { status: 400 });
  }
  try {
    const result = await backend.joinEnterpriseByDomain(token, enterpriseId);
    return NextResponse.json(result);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      return NextResponse.json(
        { error: "join_enterprise_failed", reason: e.reason, message: e.serverMessage },
        { status: e.status || 502 },
      );
    }
    return NextResponse.json({ error: "join_enterprise_failed", reason: "", message: "" }, { status: 502 });
  }
}
