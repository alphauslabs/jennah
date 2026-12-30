import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/approvals/{approvalId}/cancel
//
// Withdraws a pending approval, rendering every outstanding emailed link
// unusable. Cancelling an already-terminal approval is a failed precondition
// rather than a silent success: the caller asked to stop something that had
// already happened, and needs to know which.
export async function POST(
  req: NextRequest,
  { params }: { params: Promise<{ approvalId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const { approvalId } = await params;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const approval = await backend.cancelApproval(token, approvalId);
    return NextResponse.json({ approval });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 404) {
        return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
      if (e.status === 400 || e.status === 409) {
        return NextResponse.json({ error: "not_pending" }, { status: 409 });
      }
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
    }
    return NextResponse.json({ error: "cancel_failed" }, { status: 502 });
  }
}
