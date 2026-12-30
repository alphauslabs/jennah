import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { parseScopeList } from "@/lib/scopes";
import { normalizeSelectorSets, selectorNamespaces, type SelectorSets } from "@/lib/selectors";

// GET /api/apikeys
// Lists non-secret API key metadata for caller labeling and revoked status.
export async function GET() {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  try {
    const keys = await backend.listApiKeys(token);
    return NextResponse.json({
      keys: keys.map((k) => ({
        keyId: k.keyId,
        label: k.label,
        revokedAt: k.revokedAt,
      })),
    });
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

// POST /api/apikeys  { label, scopes?, <ns>Selectors? per namespace }
// (agentSelectors, datasetSelectors, subjectSelectors; every namespace in the
// selectors table, read generically so a new one needs no edit here)
// Mints a new API key for the active enterprise and returns the one-time secret
// plus its non-secret metadata. The browser calls this BFF route (never the
// jennah backend directly); the access token stays server-side.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let label = "";
  let scopes: string[] = [];
  let selectors: SelectorSets = {};
  try {
    const body = await req.json();
    label = String(body?.label ?? "").trim();
    // Normalized, not validated: which permissions exist, which are
    // management-class, and which the caller holds are all facts only the platform
    // has, and it refuses precisely. Same parse as the dataset mint path, so the two
    // surfaces cannot forward differently-shaped scope lists.
    scopes = parseScopeList(body?.scopes);
    selectors = normalizeSelectorSets(body);
  } catch {
    // empty/invalid body → empty label; the backend picks a default.
  }
  // A key's reach is fixed at creation and cannot be edited afterwards, so an
  // omitted namespace means the key reaches nothing in it, never a blanket
  // default. There is no "leave unchanged" state to preserve here, unlike on a
  // role update, so every namespace is resolved to a concrete set.
  for (const ns of selectorNamespaces()) {
    selectors[ns.field] ??= [];
  }

  try {
    // An EMPTY scope list is forwarded as such: the platform reads it as "apply the
    // member-equivalent data-plane default", which is a real choice the form offers
    // and not an omission for this route to fill in.
    const { secret, key } = await backend.createApiKey(
      token,
      label,
      undefined,
      selectors,
      scopes,
    );
    return NextResponse.json({ secret, key }, { headers: { "Cache-Control": "no-store" } });
  } catch (e) {
    // Preserve the backend's status and its message rather than flattening every
    // failure to 502. Anti-escalation runs PER NAMESPACE, so a refusal already
    // names which namespace was refused and which permission governs it; a 502
    // "create_failed" discards exactly the part the caller needs, and it also made
    // the client's 403 branch unreachable. Same reasoning as /api/datasets.
    if (e instanceof backend.BackendError) {
      if (e.status === 403) {
        return NextResponse.json(
          { error: "forbidden", message: e.serverMessage },
          { status: 403 },
        );
      }
      if (e.status === 400) {
        return NextResponse.json(
          { error: "rejected", message: e.serverMessage },
          { status: 400 },
        );
      }
    }
    return NextResponse.json({ error: "create_failed" }, { status: 502 });
  }
}
