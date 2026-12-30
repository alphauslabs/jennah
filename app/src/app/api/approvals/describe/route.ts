import { NextRequest, NextResponse } from "next/server";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";

// POST /api/approvals/describe  { token }
//
// Renders one approval to the holder of an emailed capability token.
//
// PUBLIC BY DESIGN. No session, no bearer token. The caller is a human who may
// have no jennah account at all (an external approver at another company is an
// ordinary case), so requiring a session here would not be strict, it would be
// impossible. The capability token in the body IS the credential, and the platform
// authenticates it.
//
// THE TOKEN IS NEVER LOGGED. Not on success, not on failure, not in an error
// message returned to the browser. It arrives in a request BODY rather than a URL
// precisely so it stays out of access logs; writing it into an application log
// would give back everything that design bought. The same rule is why failures
// below report a status and nothing more.
//
// Read-only: fetching this changes nothing and spends nothing, so a mail scanner
// that follows the emailed link leaves the approval exactly as it found it.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  let token = "";
  try {
    const body = await req.json();
    token = String(body?.token ?? "").trim();
  } catch {
    // Fall through to the empty check.
  }
  if (!token) {
    return NextResponse.json({ error: "token_required" }, { status: 400 });
  }

  try {
    const view = await backend.describeApprovalByToken(token);
    return NextResponse.json({ view });
  } catch (e) {
    if (e instanceof backend.BackendError && (e.status === 403 || e.status === 404)) {
      // ONE ANSWER FOR EVERY UNUSABLE TOKEN: never issued, already spent,
      // expired, withdrawn. The platform refuses to distinguish them so a caller
      // cannot probe which tokens exist, and the console must not appear to
      // either.
      return NextResponse.json({ error: "unusable" }, { status: 404 });
    }
    return NextResponse.json({ error: "describe_failed" }, { status: 502 });
  }
}
