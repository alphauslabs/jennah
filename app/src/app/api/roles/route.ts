import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { normalizePerms, roleError } from "@/lib/roles";
import { normalizeSelectorSets, selectorNamespaces, type SelectorSets } from "@/lib/selectors";

// GET  /api/roles                                                            → list the active enterprise's custom roles
// POST /api/roles  { name, permissions, <ns>Selectors? per namespace }  → create a custom role
// BFF-only: the browser calls these routes; the access token stays server-side.
// Both underlying RPCs are gated to root/admin on the backend.

export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }
  try {
    const roles = await backend.listRoles(token);
    return NextResponse.json({ roles });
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
  // On create there is no "unchanged" state: an absent namespace means the empty
  // set, which is a role that reaches nothing in it.
  for (const ns of selectorNamespaces()) {
    selectors[ns.field] ??= [];
  }
  if (!name) {
    return NextResponse.json({ error: "missing_name" }, { status: 400 });
  }

  try {
    const role = await backend.createRole(token, name, permissions, selectors);
    return NextResponse.json({ role });
  } catch (e) {
    return roleError(e, "create_failed");
  }
}
