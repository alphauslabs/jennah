import "server-only";
import { NextResponse } from "next/server";
import * as backend from "./backend";

// Shared helpers for the /api/roles BFF routes (collection + item). Kept out of
// the route files themselves because a Next.js route module may only export HTTP
// method handlers and route config, not arbitrary helpers.

// normalizePerms coerces a request body's permission list into an array of
// unique, non-empty ids. The backend is the authority on which ids are valid;
// this only shapes the payload.
export function normalizePerms(raw: unknown): string[] {
  if (!Array.isArray(raw)) return [];
  const seen = new Set<string>();
  for (const v of raw) {
    const s = String(v ?? "").trim();
    if (s) seen.add(s);
  }
  return [...seen];
}

// roleError maps a BackendError to the BFF's own status + machine-readable code
// so the client can show a precise message. Anything else is a 502.
//
// The backend's own message is forwarded on the two statuses where it carries
// something the console cannot reconstruct: a selector refusal names the namespace,
// the governing permission, and which selectors exceeded the caller's own reach.
// With per-namespace anti-escalation, a bare 403 is ambiguous about which namespace
// was refused, and console-authored copy would have to guess. serverMessage is
// empty unless the backend actually wrote text, so the client can fall back to its
// own copy rather than surfacing an HTTP status as an explanation. Narrowly scoped
// to these paths, not adopted as a blanket habit.
export function roleError(e: unknown, fallbackCode: string): NextResponse {
  if (e instanceof backend.BackendError) {
    switch (e.status) {
      case 409:
        return NextResponse.json({ error: "name_taken" }, { status: 409 });
      case 400:
        // InvalidArgument (reserved/invalid name, unknown permission, malformed
        // selector) or FailedPrecondition (role still assigned to a member, on
        // delete).
        return NextResponse.json(
          { error: "invalid", message: e.serverMessage },
          { status: 400 },
        );
      case 403:
        return NextResponse.json(
          { error: "forbidden", message: e.serverMessage },
          { status: 403 },
        );
      case 404:
        return NextResponse.json({ error: "not_found" }, { status: 404 });
    }
  }
  return NextResponse.json({ error: fallbackCode }, { status: 502 });
}
