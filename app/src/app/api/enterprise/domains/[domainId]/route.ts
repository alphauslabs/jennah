import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { externalOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

export async function DELETE(
  req: NextRequest,
  context: { params: Promise<{ domainId: string }> },
) {
  const origin = req.headers.get("origin");
  if (origin && origin !== externalOrigin(req)) {
    return NextResponse.json({ error: "cross_origin" }, { status: 403 });
  }
  const token = await freshAccessToken(await getSession());
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  const { domainId } = await context.params;
  if (!domainId) {
    return NextResponse.json({ error: "missing_domain_id" }, { status: 400 });
  }
  try {
    await backend.removeEnterpriseDomain(token, domainId);
    return NextResponse.json({ removed: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      return NextResponse.json(
        { error: "remove_domain_failed", reason: e.reason, message: e.serverMessage },
        { status: e.status || 502 },
      );
    }
    return NextResponse.json({ error: "remove_domain_failed", reason: "", message: "" }, { status: 502 });
  }
}
