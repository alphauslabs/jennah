import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// DELETE /api/datasets/{dataset_id}
// Permanently deletes a dataset and every table in it, returning the deletion
// receipt. The browser calls this BFF route (never the jennah backend directly);
// the access token stays server-side.
//
// The receipt is returned to the client rather than swallowed: it names the instant
// the teardown committed, and that instant exists in exactly this one response.
//
// This route lives under the dataset rather than beside it because the schema and
// data surfaces will nest here too: they are properties OF a dataset, not
// separate destinations, and the URL shape is what keeps that true.
export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ datasetId: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { datasetId } = await params;
  const id = datasetId.trim();
  if (!id) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  try {
    const receipt = await backend.deleteDataset(token, id);
    return NextResponse.json({ receipt });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 404) {
        return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
      if (e.status === 403) {
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
    }
    return NextResponse.json({ error: "delete_failed" }, { status: 502 });
  }
}
