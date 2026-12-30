import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/enterprise  { name }
// Renames the caller's active enterprise. BFF-only. Root/admin gated by the
// backend; a non-admin caller gets a 403 passed through.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let name = "";
  try {
    const body = await req.json();
    name = typeof body?.name === "string" ? body.name : "";
  } catch {
    // invalid body → empty name, rejected below.
  }
  if (!name.trim()) {
    return NextResponse.json({ error: "name_required" }, { status: 400 });
  }

  try {
    const enterprise = await backend.updateEnterprise(token, name);
    return NextResponse.json({ ok: true, enterprise });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json({ error: "not_allowed" }, { status: 403 });
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "invalid_name" }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "update_failed" }, { status: 502 });
  }
}
