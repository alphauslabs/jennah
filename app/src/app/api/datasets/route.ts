import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { parseScopeList } from "@/lib/scopes";
import { validateDatasetId } from "@/lib/selectors";

// The datasets BFF surface. The browser calls these routes and never the jennah
// backend directly, so the access token stays server-side.

// GET /api/datasets?page_size=&page_token=
// Reads one page of datasets. The continuation token is passed straight back to
// the caller rather than followed here: an EMPTY token means the walk is
// exhausted, which is a different fact from "this page ended", and only the client
// driving the walk can act on the distinction.
export async function GET(req: NextRequest) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const sizeRaw = req.nextUrl.searchParams.get("page_size");
  const size = sizeRaw ? Number(sizeRaw) : undefined;
  const pageToken = req.nextUrl.searchParams.get("page_token") ?? undefined;

  try {
    const page = await backend.listDatasets(
      token,
      Number.isFinite(size) && (size as number) > 0 ? Math.min(Math.floor(size as number), 200) : undefined,
      pageToken,
    );
    return NextResponse.json(page);
  } catch (e) {
    if (e instanceof backend.BackendError && e.status === 403) {
      return NextResponse.json({ error: "forbidden" }, { status: 403 });
    }
    return NextResponse.json({ error: "list_failed" }, { status: 502 });
  }
}

// POST /api/datasets  { datasetId, displayName?, location?, createApiKey?, apiKeyScopes? }
// Creates a dataset, optionally minting an API key scoped to exactly it, and
// returns the one-time secret when one was minted.
//
// The key path needs iam.apikeys:create on top of datastore.datasets:create; the
// backend enforces both inside its single mint path. A 403 here is therefore
// ambiguous between the two permissions, so the error is passed through with
// enough shape for the client to say which action was refused rather than
// flattening it to "create failed".
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  let datasetId = "";
  let displayName = "";
  let location = "";
  let createApiKey = false;
  let apiKeyScopes: string[] = [];
  try {
    const body = await req.json();
    datasetId = String(body?.datasetId ?? "").trim();
    displayName = String(body?.displayName ?? "").trim();
    location = String(body?.location ?? "").trim();
    createApiKey = body?.createApiKey === true;
    // Shared with the dedicated mint route (POST /api/apikeys): both surfaces mint
    // through the same platform path, so they normalize the scope list the same way
    // rather than each having its own reading of a request body.
    apiKeyScopes = parseScopeList(body?.apiKeyScopes);
  } catch {
    return NextResponse.json({ error: "invalid_body" }, { status: 400 });
  }

  // Validated here as well as in the form: the grammar is load-bearing for
  // authorization (a "." in a dataset id is the selector separator), so it is
  // checked on every path into the call, not only the one with a UI attached.
  const idErr = validateDatasetId(datasetId);
  if (idErr) {
    return NextResponse.json({ error: "invalid_dataset_id", message: idErr }, { status: 400 });
  }

  try {
    const created = await backend.createDataset(
      token,
      datasetId,
      displayName,
      location,
      createApiKey,
      apiKeyScopes,
    );
    return NextResponse.json(created, { headers: { "Cache-Control": "no-store" } });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 409) {
        return NextResponse.json({ error: "already_exists" }, { status: 409 });
      }
      // The PLAN refusing (Free has no application datastore, add-free-tier) is
      // not the ROLE refusing, and the remedy differs: an upgrade, not a permission.
      if (e.status === 403 && e.reason === backend.REASON_ENTITLEMENT_REQUIRED) {
        return NextResponse.json({ error: "plan_required" }, { status: 403 });
      }
      if (e.status === 403) {
        // Distinguish the two refusable acts, since the remedy differs: a missing
        // datasets:create needs a role change, while a missing iam.apikeys:create
        // only blocks the key and the dataset itself would have succeeded.
        return NextResponse.json(
          { error: createApiKey ? "forbidden_with_key" : "forbidden" },
          { status: 403 },
        );
      }
      if (e.status === 400) {
        return NextResponse.json({ error: "rejected", message: e.serverMessage }, { status: 400 });
      }
    }
    return NextResponse.json({ error: "create_failed" }, { status: 502 });
  }
}
