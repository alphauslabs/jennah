import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// DELETE /api/approvers/{entryId} withdraws an allowlist entry.
//
// Narrows FUTURE addressing only. Approvals already raised keep their approvers
// and their live links: a person part-way through deciding is not made undecidable
// by an administrative edit, and an approval left with an unreachable approver
// would fail closed at its deadline for no reason anyone chose.
export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ entryId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const { entryId } = await params;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    await backend.removeApprover(token, entryId);
    return NextResponse.json({ ok: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) return NextResponse.json({ error: "forbidden" }, { status: 403 });
      if (e.status === 404) return NextResponse.json({ error: "not_found" }, { status: 404 });
    }
    return NextResponse.json({ error: "remove_failed" }, { status: 502 });
  }
}
