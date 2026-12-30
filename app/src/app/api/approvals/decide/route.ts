import { NextRequest, NextResponse } from "next/server";
import { getSession, isAuthenticated } from "@/lib/session";
import { freshAccessToken } from "@/lib/auth";
import { requireSameOrigin } from "@/lib/http";
import * as backend from "@/lib/backend";
import { parseDecideBody } from "@/lib/approvals";

// POST /api/approvals/decide  { token?, approvalId?, decision, answer?, comment?, seenDigest? }
//
// Records one decision. Two origins, matching the platform's:
//
//   - a capability token from the emailed link (no session), or
//   - a signed-in approver naming the approval id.
//
// THIS IS A DISTINCT REQUEST FROM THE ONE THAT RENDERED THE APPROVAL, and that
// separation is the whole point rather than an implementation detail: mail
// scanners, link-rewriting proxies, and client prefetchers fetch every URL in a
// message, so nothing reachable by a fetch may record a decision. The decision
// value arrives here in a POST body that only an explicit, confirmed submission
// produces.
//
// A question is answered with decision DECISION_VALUE_ANSWER and an answer of
// { choiceIds, text }, or declined with DECISION_VALUE_REJECT. The platform checks
// the answer against the question it stored; this route only checks its shape.
//
// THE TOKEN IS NEVER LOGGED, for the same reason as the describe route.
export async function POST(req: NextRequest) {
  const csrf = requireSameOrigin(req);
  if (csrf) return csrf;
  let raw: unknown = null;
  try {
    raw = await req.json();
  } catch {
    // Fall through to validation, which refuses an empty body.
  }
  const parsed = parseDecideBody(raw);
  if ("error" in parsed) {
    return NextResponse.json({ error: parsed.error }, { status: 400 });
  }
  const { token, approvalId, decision, answer, comment, seenDigest } = parsed;

  // The authenticated path attaches the session's access token; the capability
  // path deliberately attaches nothing. A caller who happens to be signed in AND
  // presents a token gets the token path, which is what the emailed link produces
  // when opened in a browser that also has a console session.
  let accessToken: string | undefined;
  if (!token) {
    const session = await getSession();
    if (!isAuthenticated(session)) {
      return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
    }
    accessToken = (await freshAccessToken(session)) ?? undefined;
    if (!accessToken) {
      return NextResponse.json({ error: "unauthenticated" }, { status: 401 });
    }
  }

  try {
    const res = await backend.submitApprovalDecision(
      {
        token: token || undefined,
        approvalId: approvalId || undefined,
        decision,
        answer,
        comment,
        seenDigest,
      },
      accessToken,
    );
    return NextResponse.json(res);
  } catch (e) {
    if (e instanceof backend.BackendError) {
      // Refused for its own content, such as an answer that does not fit the
      // question. Not "already decided": the link is still usable, and the person
      // can correct the answer and send it again.
      if (e.status === 400 && e.reason === backend.REASON_APPROVAL_INVALID) {
        return NextResponse.json({ error: "invalid_answer" }, { status: 422 });
      }
      // Already decided, withdrawn, or past its deadline. A distinct code from
      // "unusable" because the human CAN be told the outcome: they were a
      // legitimate approver, they were simply not the first.
      if (e.status === 400 || e.status === 409) {
        return NextResponse.json({ error: "already_decided" }, { status: 409 });
      }
      if (e.status === 403 || e.status === 404) {
        return NextResponse.json({ error: "unusable" }, { status: 404 });
      }
    }
    return NextResponse.json({ error: "decide_failed" }, { status: 502 });
  }
}
