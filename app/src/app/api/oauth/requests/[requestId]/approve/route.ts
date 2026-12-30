import { NextRequest, NextResponse } from "next/server";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";
import { requireSameOrigin } from "@/lib/http";
import { buildOAuthApprovePayload, parseOAuthConsent } from "@/lib/oauthconsent";
import { getSession } from "@/lib/session";

export async function POST(
  req: NextRequest,
  context: { params: Promise<{ requestId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const { requestId } = await context.params;
  let raw: unknown = {};
  try {
    raw = await req.json();
  } catch {
    return NextResponse.json({ error: "invalid_json", message: "Invalid request body." }, { status: 400 });
  }
  const parsed = parseOAuthConsent(raw);
  if (!parsed.ok) {
    return NextResponse.json({ error: "rejected", message: parsed.error }, { status: 400 });
  }
  try {
    const out = await backend.approveOAuthRequest(
      token,
      requestId,
      buildOAuthApprovePayload(parsed.value),
    );
    return NextResponse.json(out);
  } catch (e) {
    if (e instanceof backend.BackendError && e.status >= 400 && e.status < 500) {
      return NextResponse.json(
        { error: "approve_failed", message: e.serverMessage },
        { status: e.status },
      );
    }
    return NextResponse.json({ error: "approve_failed" }, { status: 502 });
  }
}
