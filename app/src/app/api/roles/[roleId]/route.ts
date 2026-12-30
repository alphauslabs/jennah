import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { normalizePerms, roleError } from "@/lib/roles";
import { normalizeSelectorSets, type SelectorSets } from "@/lib/selectors";

// PATCH  /api/roles/{roleId}  { name, permissions, <ns>Selectors? per namespace }
//   → replace a custom role. Each selector field is presence-detectable and
//   INDEPENDENT: omit one to leave the role's reach in that namespace untouched,
//   send an array (possibly empty) to replace it. Only the namespaces actually
//   present in the body are forwarded, so a caller who cannot see dataset reach
//   cannot clear it by renaming the role.
// DELETE /api/roles/{roleId}                        → delete a custom role
// BFF-only; both RPCs are gated to root/admin (iam.roles:manage) on the backend.

export async function PATCH(
  req: NextRequest,
  { params }: { params: Promise<{ roleId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { roleId } = await params;
  if (!roleId) {
    return NextResponse.json({ error: "missing_role_id" }, { status: 400 });
  }

  let name = "";
  let permissions: string[] = [];
  let selectors: SelectorSets = {};
  try {
    const body = await req.json();
    name = String(body?.name ?? "").trim();
    permissions = normalizePerms(body?.permissions);
    selectors = normalizeSelectorSets(body);
  } catch {
    // invalid body → empty name/perms; validated below and by the backend.
  }
  if (!name) {
    return NextResponse.json({ error: "missing_name" }, { status: 400 });
  }

  try {
    const role = await backend.updateRole(token, roleId, name, permissions, selectors);
    return NextResponse.json({ role });
  } catch (e) {
    return roleError(e, "update_failed");
  }
}

export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ roleId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { roleId } = await params;
  if (!roleId) {
    return NextResponse.json({ error: "missing_role_id" }, { status: 400 });
  }

  try {
    await backend.deleteRole(token, roleId);
    return NextResponse.json({ ok: true });
  } catch (e) {
    return roleError(e, "delete_failed");
  }
}
