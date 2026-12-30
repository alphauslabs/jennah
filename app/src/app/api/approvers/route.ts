import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// GET /api/approvers returns the enterprise's approver allowlist.
// POST /api/approvers { kind, value } admits a non-member address or domain.
//
// MEMBERS ARE NOT ON THIS LIST AND NEED NO ENTRY: they are addressable by virtue
// of membership. The list exists only for non-members, and the console must say so
// where it renders it, or an administrator adds every colleague and widens the
// addressable set for no reason.
//
// Editing is management-class, so an API key can never reach it. The browser here
// always carries a human's session, but the backend refuses a key independently.
export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const entries = await backend.listApprovers(token);
    return NextResponse.json({ entries });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let kind = "";
  let value = "";
  try {
    const body = await req.json();
    kind = String(body?.kind ?? "").trim();
    value = String(body?.value ?? "").trim();
  } catch {
    // Fall through to validation.
  }
  if (kind !== "ALLOWLIST_KIND_EMAIL" && kind !== "ALLOWLIST_KIND_DOMAIN") {
    return NextResponse.json({ error: "invalid_kind" }, { status: 400 });
  }
  if (!value) {
    return NextResponse.json({ error: "value_required" }, { status: 400 });
  }

  try {
    const entry = await backend.addApprover(token, kind, value);
    return NextResponse.json({ entry });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) return NextResponse.json({ error: "forbidden" }, { status: 403 });
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid", message: e.serverMessage }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "add_failed" }, { status: 502 });
  }
}
