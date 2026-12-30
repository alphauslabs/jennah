import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/members/{userId}/role  { role } | { customRoleId }
// Changes a member's role in the active enterprise. BFF-only. Either a grantable
// built-in role (ROLE_ADMIN | ROLE_MEMBER) or a custom role id; customRoleId
// takes precedence when both are somehow present.
export async function POST(
  req: NextRequest,
  { params }: { params: Promise<{ userId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { userId } = await params;
  if (!userId) {
    return NextResponse.json({ error: "missing_user_id" }, { status: 400 });
  }

  let assignment: backend.RoleAssignment;
  try {
    const body = await req.json();
    const customRoleId = String(body?.customRoleId ?? "").trim();
    if (customRoleId) {
      assignment = { customRoleId };
    } else if (body?.role === "ROLE_ADMIN" || body?.role === "ROLE_MEMBER") {
      assignment = { role: body.role };
    } else {
      return NextResponse.json({ error: "invalid_role" }, { status: 400 });
    }
  } catch {
    return NextResponse.json({ error: "invalid_json" }, { status: 400 });
  }

  try {
    await backend.changeMemberRole(token, userId, assignment);
    return NextResponse.json({ ok: true });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      switch (e.status) {
        case 400:
          // FailedPrecondition (root protected) or InvalidArgument.
          return NextResponse.json({ error: "not_allowed" }, { status: 400 });
        case 403:
          return NextResponse.json({ error: "forbidden" }, { status: 403 });
        case 404:
          return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
    }
    return NextResponse.json({ error: "role_change_failed" }, { status: 502 });
  }
}
