import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import * as backend from "@/lib/backend";

// GET /api/datasets/{dataset_id}/schema
// Reads a dataset's logical schema: tables, columns, indexes, apply status, and
// usage against the tier's ceilings. Requires datastore.schema:read.
//
// Nested under the dataset because a schema is a property OF a dataset rather than
// a separate destination, matching both the platform's route shape and the console's
// own /datasets/{id} page.
//
// The page renders the first read server-side; this route exists for the POLL: a
// declaration applies asynchronously, so a table sits at PENDING for seconds and
// the view has to be able to see it turn READY without a manual reload.
//
// Read-only by design. There is no POST here, because declaring a table issues DDL
// and belongs in version control rather than in a browser form.
export async function GET(
  _req: NextRequest,
  { params }: { params: Promise<{ datasetId: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { datasetId } = await params;
  const id = decodeURIComponent(datasetId).trim();
  if (!id) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  try {
    const schema = await backend.getSchema(token, id);
    return NextResponse.json({ schema });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      if (e.status === 404) {
        return NextResponse.json({ error: "not_found" }, { status: 404 });
      }
      if (e.status === 403) {
        // Ambiguous between the permission and the SELECTOR, and deliberately not
        // guessed: datastore.schema:read authorizes the kind of call, a dataset
        // selector decides whether this dataset is reachable. The client says both
        // rather than naming the wrong one.
        return NextResponse.json({ error: "forbidden" }, { status: 403 });
      }
    }
    return NextResponse.json({ error: "schema_failed" }, { status: 502 });
  }
}
