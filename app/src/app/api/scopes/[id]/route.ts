import { NextRequest, NextResponse } from "next/server";
import { getSession } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { namedScopeRefusal } from "@/lib/memoryscopes";

// One memory scope of either kind. The browser calls this BFF route (never the
// jennah backend directly); the access token stays server-side.
export const dynamic = "force-dynamic";

// GET /api/scopes/{id}
// The point read behind the subject surface's open-by-identifier control. A subject
// population is people-sized, so finding one person by walking pages is not a usable
// path; this resolves an identifier directly.
//
// A scope the caller cannot reach comes back from HERE as 404, exactly as one that
// does not exist, and making them one is this route's job rather than something it
// inherits. The platform answers 403 for the unreachable scope and 404 for the absent
// one, which is an existence oracle over identifiers that name people; see
// `namedScopeRefusal`, which owns that decision for every verb on this route.
export async function GET(
  _req: NextRequest,
  { params }: { params: Promise<{ id: string }> },
) {
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { id } = await params;
  const scopeId = id.trim();
  if (!scopeId) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  try {
    const scope = await backend.getScope(token, scopeId);
    return NextResponse.json({ scope });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      const refusal = namedScopeRefusal(e.status);
      if (refusal) {
        return NextResponse.json({ error: refusal.error }, { status: refusal.status });
      }
    }
    return NextResponse.json({ error: "get_failed" }, { status: 502 });
  }
}

// DELETE /api/scopes/{id}
// Destroys a scope and every memory row beneath it in one transaction, returning the
// receipt: the instant the erasure committed.
//
// For a subject scope this IS subject erasure, and the receipt is the platform's
// only attestation of it. The response carries the receipt through unchanged and adds
// nothing: no count of what was removed, and nothing reconstructed into one, because
// a figure the console assembled itself would read as platform-attested evidence of
// an erasure the platform made no itemised claim about.
//
// Refusals go through `namedScopeRefusal` for the same reason the read does, and NOT
// only for symmetry: an oracle closed on the read and left open on the destroy is not
// closed, since probing for existence works as well with one verb as the other.
export async function DELETE(
  req: NextRequest,
  { params }: { params: Promise<{ id: string }> },
) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  const session = await getSession();
  const token = await freshAccessToken(session);
  if (!token) {
    return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
  }

  const { id } = await params;
  const scopeId = id.trim();
  if (!scopeId) {
    return NextResponse.json({ error: "invalid" }, { status: 400 });
  }

  try {
    const receipt = await backend.deleteScope(token, scopeId);
    return NextResponse.json({ receipt });
  } catch (e) {
    if (e instanceof backend.BackendError) {
      const refusal = namedScopeRefusal(e.status);
      if (refusal) {
        return NextResponse.json({ error: refusal.error }, { status: refusal.status });
      }
    }
    return NextResponse.json({ error: "delete_failed" }, { status: 502 });
  }
}
